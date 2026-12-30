/*-------------------------------------------------------------------------
 *
 * pgraft_client_kv.c
 *      Key/value requests of the client port, and the outcome of its writes
 *
 * The Go layer speaks etcd's API with the clients (src/client_etcd.go).  Here
 * the background worker reads the store for it, and tells it what the
 * entries it proposed did when they are applied.
 *
 * Both go in a binary form, as keys and values may hold any bytes.  Numbers
 * are big-endian, and a string is its length in 32 bits and its bytes.
 *
 *   entry   := string key, string value, int64 create_revision,
 *              int64 mod_revision, int64 version, int64 lease
 *   range   := int64 count, byte more, int32 n, n entries
 *   key range := string start, byte has_end, string end
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "libpq/pqformat.h"

#include "../include/pgraft_auth.h"
#include "../include/pgraft_client.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_kv.h"

/*
 * Most bytes that a read of one range returns.  In the form in which it is
 * sent, with the lengths of the strings, it still fits a StringInfo.
 */
#define PGRAFT_CLIENT_MAX_RANGE		((int64_t) 512 * 1024 * 1024)

static void
send_string(StringInfo buf, const char *data, size_t len)
{
	pq_sendint32(buf, (uint32) len);
	appendBinaryStringInfo(buf, data, (int) len);
}

static void
send_entry(StringInfo buf, const pgraft_kv_item_t *item)
{
	/* There is no value in a read of keys only or a delete. */
	send_string(buf, item->key, item->key_len);
	send_string(buf, item->value ? item->value : "",
				item->value ? item->value_len : 0);
	pq_sendint64(buf, item->create_revision);
	pq_sendint64(buf, item->mod_revision);
	pq_sendint64(buf, item->version);
	pq_sendint64(buf, item->lease_id);
}

static void
send_range(StringInfo buf, const pgraft_kv_range_result_t *range)
{
	int64_t		i;

	pq_sendint64(buf, range->count);
	pq_sendint8(buf, range->more ? 1 : 0);
	pq_sendint32(buf, (uint32) range->nitems);
	for (i = 0; i < range->nitems; i++)
		send_entry(buf, &range->items[i]);
}

/*
 * Start to read a request.  The pq_getmsg functions raise an ERROR at the end
 * of the data.
 */
static void
begin_request(StringInfo msg, const char *data, size_t len)
{
	msg->data = unconstify(char *, data);
	msg->len = (int) len;
	msg->maxlen = 0;
	msg->cursor = 0;
}

/* Read a range of keys: string start, byte has_end, string end. */
static void
get_key_range(StringInfo msg, pgraft_kv_range_t *range)
{
	bool		has_end;

	range->start_len = pq_getmsgint(msg, 4);
	range->start = pq_getmsgbytes(msg, (int) range->start_len);
	has_end = pq_getmsgbyte(msg) != 0;
	range->end_len = pq_getmsgint(msg, 4);
	range->end = pq_getmsgbytes(msg, (int) range->end_len);
	if (!has_end)
		range->end = NULL;
}

/*
 * Read a range.
 *
 * Request: int64 limit, int64 revision, byte keys_only, byte count_only, key
 * range.
 * Answer: int64 store revision, range.
 */
int
pgraft_client_range(const char *data, size_t len, StringInfo answer)
{
	pgraft_kv_range_options_t options;
	pgraft_kv_range_result_t result;
	pgraft_kv_range_t range;
	StringInfoData msg;

	begin_request(&msg, data, len);
	memset(&options, 0, sizeof(options));
	options.limit = pq_getmsgint64(&msg);
	options.revision = pq_getmsgint64(&msg);
	options.keys_only = pq_getmsgbyte(&msg) != 0;
	options.count_only = pq_getmsgbyte(&msg) != 0;
	options.max_bytes = PGRAFT_CLIENT_MAX_RANGE;

	get_key_range(&msg, &range);

	switch (pgraft_kv_read_range(&range, &options, &result))
	{
		case PGRAFT_KV_OK:
			break;
		case PGRAFT_KV_FUTURE_REVISION:
			appendStringInfo(answer, "revision " INT64_FORMAT " has not been reached",
							 options.revision);
			return PGRAFT_CLIENT_FUTURE;
		case PGRAFT_KV_PAST_REVISION:
			appendStringInfo(answer, "revision " INT64_FORMAT " is no longer kept",
							 options.revision);
			return PGRAFT_CLIENT_COMPACTED;
		case PGRAFT_KV_TOO_LARGE:
			appendStringInfo(answer, "the range is larger than %d MB; read fewer keys at a time",
							 (int) (PGRAFT_CLIENT_MAX_RANGE / (1024 * 1024)));
			return PGRAFT_CLIENT_TOO_LARGE;
		default:
			appendStringInfoString(answer, "the store cannot be read");
			return PGRAFT_CLIENT_FAILED;
	}

	/* A read of the past has that revision in its result. */
	pq_sendint64(answer, options.revision > 0 ? pgraft_kv_get_revision() : result.revision);
	send_range(answer, &result);
	return PGRAFT_CLIENT_OK;
}

/*
 * Read the changes made after a revision.
 *
 * Request: int64 after_revision, int64 max_bytes, byte want_prev, byte
 * current_puts, key range.
 * Answer: int64 revision up to which the answer is complete, int32 n, n events
 *   event := byte type (PGRAFT_KV_PUT ...), byte has_prev, entry, entry before
 * where the second entry is there only with has_prev.  If changes after
 * after_revision are no longer kept the status is PGRAFT_CLIENT_COMPACTED, and
 * the answer is int64 oldest revision whose changes are.
 */
int
pgraft_client_events(const char *data, size_t len, StringInfo answer)
{
	pgraft_kv_event_options_t options;
	pgraft_kv_event_result_t result;
	pgraft_kv_range_t range;
	StringInfoData msg;
	int64_t		after_revision;
	int64_t		i;

	begin_request(&msg, data, len);
	memset(&options, 0, sizeof(options));
	after_revision = pq_getmsgint64(&msg);
	options.max_bytes = (size_t) pq_getmsgint64(&msg);
	options.want_prev = pq_getmsgbyte(&msg) != 0;
	options.current_puts = pq_getmsgbyte(&msg) != 0;
	get_key_range(&msg, &range);

	if (pgraft_kv_read_events(&range, after_revision, &options,
							  &result) == PGRAFT_KV_PAST_REVISION)
	{
		pq_sendint64(answer, result.oldest_revision);
		return PGRAFT_CLIENT_COMPACTED;
	}

	pq_sendint64(answer, result.revision);
	pq_sendint32(answer, (uint32) result.nevents);
	for (i = 0; i < result.nevents; i++)
	{
		const pgraft_kv_event_item_t *event = &result.events[i];
		bool		has_prev = event->has_prev && options.want_prev;

		pq_sendint8(answer, (uint8) event->type);
		pq_sendint8(answer, has_prev ? 1 : 0);
		send_entry(answer, &event->kv);
		if (has_prev)
			send_entry(answer, &event->prev);
	}
	return PGRAFT_CLIENT_OK;
}

/*
 * What a client can be told about the store.
 *
 * No request data.  Answer: int64 store revision, int64 cluster ID or 0,
 * int64 size of the store in bytes.
 */
int
pgraft_client_status(const char *data, size_t len, StringInfo answer)
{
	int64_t		revision;
	int64_t		total_bytes;

	(void) data;
	(void) len;

	pgraft_kv_get_size(&revision, &total_bytes);
	pq_sendint64(answer, revision);
	pq_sendint64(answer, pgraft_kv_get_cluster_id());
	pq_sendint64(answer, total_bytes);
	return PGRAFT_CLIENT_OK;
}

/*
 * Describe a lease.
 *
 * Request: int64 lease ID.
 * Answer: int64 store revision, int64 time to live granted, string prefix of
 * the client it was granted for or empty, int32 n, n strings, the keys
 * attached to it.
 */
int
pgraft_client_lease(const char *data, size_t len, StringInfo answer)
{
	StringInfoData msg;
	pgraft_kv_lease_t lease;
	pgraft_kv_key_t *keys;
	pgraft_kv_key_t prefix;
	int64_t		lease_id;
	int64_t		i;

	begin_request(&msg, data, len);
	lease_id = pq_getmsgint64(&msg);
	if (!pgraft_kv_lease_lookup(lease_id, &lease, &keys, &prefix))
	{
		appendStringInfo(answer, "lease " INT64_FORMAT " does not exist", lease_id);
		return PGRAFT_CLIENT_NO_LEASE;
	}

	pq_sendint64(answer, pgraft_kv_get_revision());
	pq_sendint64(answer, lease.ttl);
	send_string(answer, prefix.data ? prefix.data : "", prefix.len);
	pq_sendint32(answer, (uint32) lease.num_keys);
	for (i = 0; i < lease.num_keys; i++)
		send_string(answer, keys[i].data, keys[i].len);
	return PGRAFT_CLIENT_OK;
}

/*
 * List the leases.
 *
 * Request: string prefix the client is limited to, or empty, and for a client
 * that is limited by its roles, string user.  It is told of the leases that
 * have keys, all of which it may write: whose a lease without keys is, is not
 * known.
 * Answer: int64 store revision, int32 n, n int64 lease IDs.
 */
int
pgraft_client_leases(const char *data, size_t len, StringInfo answer)
{
	pgraft_kv_lease_t *leases;
	StringInfoData msg;
	const char *prefix;
	int			prefix_len;
	int64_t		n;
	int64_t		kept = 0;
	int64_t		i;

	begin_request(&msg, data, len);
	prefix_len = pq_getmsgint(&msg, 4);
	prefix = pq_getmsgbytes(&msg, prefix_len);
	leases = pgraft_kv_lease_list(prefix_len > 0 ? prefix : NULL,
								  (size_t) prefix_len, &n);
	if (msg.cursor < msg.len)
	{
		int			user_len = pq_getmsgint(&msg, 4);
		char	   *user = pnstrdup(pq_getmsgbytes(&msg, user_len), user_len);

		for (i = 0; i < n; i++)
		{
			if (leases[i].num_keys > 0 &&
				pgraft_auth_may_use_lease(user, leases[i].lease_id))
				leases[kept++] = leases[i];
		}
		n = kept;
	}
	pq_sendint64(answer, pgraft_kv_get_revision());
	pq_sendint32(answer, (uint32) n);
	for (i = 0; i < n; i++)
		pq_sendint64(answer, leases[i].lease_id);
	return PGRAFT_CLIENT_OK;
}

/*
 * Check a raft entry against the store and the members before the leader
 * proposes it: whether there is room for it, and whether every member takes
 * keys as long as those in it.  The request is the entry, and there is no
 * answer.
 */
int
pgraft_client_check_write(const char *data, size_t len, StringInfo answer)
{
	pgraft_kv_txn_t txn;
	char	   *type = pgraft_json_get_string_field(data, "type");
	char	   *error = NULL;
	bool		is_grant = type != NULL && strcmp(type, "lease_grant") == 0;

	if (pgraft_kv_long_key_refused(data, len))
	{
		appendStringInfoString(answer, PGRAFT_KV_LONG_KEY_REFUSAL);
		return PGRAFT_CLIENT_LONG_KEY;
	}

	if (type != NULL && strcmp(type, "auth") == 0 && !pgraft_kv_auth_has_memory(len))
	{
		appendStringInfoString(answer, "there is not enough dynamic shared memory");
		return PGRAFT_CLIENT_NO_SPACE;
	}
	if (!is_grant && (type == NULL || strcmp(type, "kv_txn") != 0))
		return PGRAFT_CLIENT_OK;

	if (!is_grant && pgraft_json_parse_kv_txn(data, true, &txn, &error) != 0)
	{
		appendStringInfo(answer, "malformed entry: %s", error ? error : "unknown error");
		return PGRAFT_CLIENT_FAILED;
	}
	if (!pgraft_kv_txn_has_room(is_grant ? NULL : &txn))
	{
		appendStringInfoString(answer, "the key/value store is full (pgraft.quota_backend_bytes)");
		return PGRAFT_CLIENT_NO_SPACE;
	}
	if (!(is_grant ? pgraft_kv_lease_has_memory() : pgraft_kv_txn_has_memory(&txn)))
	{
		appendStringInfoString(answer, "there is not enough dynamic shared memory");
		return PGRAFT_CLIENT_NO_SPACE;
	}
	return PGRAFT_CLIENT_OK;
}

/*
 * Tell the Go layer what the entry proposed under client_id did.
 *
 * With status PGRAFT_CLIENT_OK the outcome is that of a transaction, or empty
 * for an entry that has none:
 *
 *   int64 store revision, byte succeeded, int32 n, n responses
 *   response := byte type (PGRAFT_KV_PUT ...), int64 deleted,
 *               byte succeeded, int32 nested, range
 *
 * With PGRAFT_CLIENT_TOO_LARGE the entry was carried out as well, but its
 * outcome is only a message that says so.  With another status it is the
 * reason why the entry was refused.
 *
 * The entry has been applied, so nothing here may fail it: an ERROR, which
 * can only be for lack of memory, is reported to the client instead.
 */
void
pgraft_client_post_outcome(const char *client_id, int status, const char *reason,
						   const pgraft_kv_txn_result_t *result)
{
	MemoryContext caller_ctx = CurrentMemoryContext;
	volatile bool posted = false;

	if (status != PGRAFT_CLIENT_OK || result == NULL)
	{
		if (reason == NULL)
			reason = "";
		pgraft_go_client_outcome(client_id, status, reason, strlen(reason));
		return;
	}
	if (result->too_large)
	{
		int			max_mb = (int) (PGRAFT_KV_TXN_MAX_RESULT / (1024 * 1024));
		char		message[160];

		if (result->changed)
			snprintf(message, sizeof(message),
					 "the request was carried out as revision " INT64_FORMAT ", but its result is larger than %d MB",
					 (int64) result->revision, max_mb);
		else
			snprintf(message, sizeof(message),
					 "the request changed nothing, and its result is larger than %d MB",
					 max_mb);
		pgraft_go_client_outcome(client_id, PGRAFT_CLIENT_TOO_LARGE, message, strlen(message));
		return;
	}

	PG_TRY();
	{
		if (!result->incomplete)
		{
			StringInfoData buf;
			int			i;

			initStringInfo(&buf);
			pq_sendint64(&buf, result->revision);
			pq_sendint8(&buf, result->succeeded ? 1 : 0);
			pq_sendint32(&buf, (uint32) result->nresponses);
			for (i = 0; i < result->nresponses; i++)
			{
				const pgraft_kv_txn_response_t *resp = &result->responses[i];

				pq_sendint8(&buf, (uint8) resp->type);
				pq_sendint64(&buf, resp->deleted);
				pq_sendint8(&buf, resp->succeeded ? 1 : 0);
				pq_sendint32(&buf, (uint32) resp->nested);
				send_range(&buf, &resp->range);
			}
			pgraft_go_client_outcome(client_id, PGRAFT_CLIENT_OK, buf.data, buf.len);
			posted = true;
		}
	}
	PG_CATCH();
	{
		MemoryContextSwitchTo(caller_ctx);
		FlushErrorState();
	}
	PG_END_TRY();

	if (!posted)
		pgraft_go_client_outcome(client_id, PGRAFT_CLIENT_NO_ANSWER, "", 0);
}
