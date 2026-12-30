/*
 * pgraft_apply.c
 * Raft log application to PostgreSQL
 *
 * This module applies committed Raft log entries to the local PostgreSQL
 * database, enabling 100% Raft-based replication (like etcd).
 *
 * Key features:
 * - Apply entries on ALL nodes (leader + followers)
 * - Use SPI to execute SQL on local PostgreSQL
 * - Track applied index for crash recovery
 * - No PostgreSQL streaming replication needed
 */

#include "postgres.h"
#include "../include/pgraft_apply.h"
#include "../include/pgraft_auth.h"
#include "../include/pgraft_client.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_kv_v1.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_version.h"

#include "executor/spi.h"
#include "utils/snapmgr.h"
#include "utils/builtins.h"
#include "utils/memutils.h"
#include "storage/proc.h"
#include "access/xact.h"
#include "miscadmin.h"
#include "catalog/pg_type.h"

#include <string.h>
#include <stdlib.h>
/* Use separate JSON parsing module to avoid naming conflicts */

/* JSON parsing functions are now in pgraft_json.c */

/* Upper bound on a pipe-delimited serialized entry (see pgraft_serialize_log_entry). */
#define PGRAFT_SERIALIZED_ENTRY_MAX 8192

/*
 * Apply a committed Raft entry to local PostgreSQL
 * Called on BOTH leader and followers after Raft commits
 */
int
pgraft_apply_entry_to_postgres(uint64 raft_index, uint64 raft_term, const char *data, size_t len)
{
	PgRaftLogEntry *entry;
	int			ret;
	bool		push_active_snap = false;
	MemoryContext oldcontext;
	MemoryContext apply_context;

	elog(DEBUG1, "pgraft: applying raft entry " UINT64_FORMAT " to PostgreSQL (len=%zu)",
		 raft_index, len);

	/* Defensive: nothing to apply for empty/NULL payloads (e.g. Raft no-op
	 * entries committed on leader election).  Avoid dereferencing data[0]. */
	if (data == NULL || len == 0)
	{
		elog(DEBUG1, "pgraft: skipping empty raft entry " UINT64_FORMAT, raft_index);
		pgraft_record_applied_index(raft_index);
		return PGRAFT_APPLY_OK;
	}

	/* Create a memory context for this operation */
	apply_context = AllocSetContextCreate(CurrentMemoryContext,
										  "PgRaft Apply Context",
										  ALLOCSET_DEFAULT_SIZES);
	oldcontext = MemoryContextSwitchTo(apply_context);

	/* Check if this is a KV operation (JSON format) */
	if (data[0] == '{')
	{
		ret = pgraft_apply_kv_operation(raft_index, raft_term, data, len);
		if (ret != PGRAFT_APPLY_RETRY)
		{
			/* Applied, or rejected on every node alike: move past it. */
			pgraft_record_applied_index(raft_index);
		}
		
		/* Clean up memory context */
		MemoryContextSwitchTo(oldcontext);
		MemoryContextDelete(apply_context);
		return ret;
	}

	/*
	 * Everything below replicates SQL through SPI, which requires a database
	 * connection and an open transaction.  The pgraft background worker
	 * registers with BGWORKER_SHMEM_ACCESS only - it never calls
	 * BackgroundWorkerInitializeConnection() and never starts a transaction -
	 * so GetTransactionSnapshot()/SPI_connect() below cannot legally run in
	 * this process.  Refuse explicitly instead of crashing on the first
	 * non-JSON entry that shows up.
	 *
	 * Note this is also the only reason arbitrary replicated SQL is not being
	 * executed here; if SQL replication is ever wired up, the entry's origin
	 * and the role it should run as both need to be established first.
	 */
	if (!IsTransactionState())
	{
		/*
		 * Every node's worker lacks a database connection, so this entry is
		 * refused identically everywhere: reject it and move on, rather than
		 * retrying an entry that can never apply.
		 */
		elog(WARNING, "pgraft: rejecting SQL raft entry " UINT64_FORMAT
			 ": the pgraft worker has no database connection "
			 "(only shared-memory key/value entries can be applied)",
			 raft_index);
		MemoryContextSwitchTo(oldcontext);
		MemoryContextDelete(apply_context);
		if (pgraft_kv_advance_applied_index((int64_t) raft_index) != PGRAFT_KV_OK)
			return PGRAFT_APPLY_RETRY;
		pgraft_record_applied_index(raft_index);
		return PGRAFT_APPLY_REJECTED;
	}

	/* Parse Raft entry for SQL operations */
	entry = pgraft_parse_log_entry(data, len);
	if (entry == NULL)
	{
		elog(WARNING, "pgraft: failed to parse raft entry " UINT64_FORMAT, raft_index);
		MemoryContextSwitchTo(oldcontext);
		MemoryContextDelete(apply_context);
		return -1;
	}

	elog(DEBUG1, "pgraft: parsed entry " UINT64_FORMAT ": op=%d, sql='%s'",
		 raft_index, entry->op, entry->sql);

	/* Set up snapshot if needed (for consistency) */
	if (!ActiveSnapshotSet())
	{
		PushActiveSnapshot(GetTransactionSnapshot());
		push_active_snap = true;
	}

	/* Connect to SPI */
	if (SPI_connect() != SPI_OK_CONNECT)
	{
		elog(WARNING, "pgraft: SPI_connect failed for entry " UINT64_FORMAT, raft_index);
		if (push_active_snap)
			PopActiveSnapshot();
		MemoryContextSwitchTo(oldcontext);
		MemoryContextDelete(apply_context);
		return -1;
	}

	/* Execute the SQL from Raft log */
	ret = SPI_execute(entry->sql, false, 0);

	if (ret < 0)
	{
		elog(WARNING, "pgraft: SPI_execute failed for entry " UINT64_FORMAT ": %s (ret=%d)",
			 raft_index, entry->sql, ret);
		SPI_finish();
		if (push_active_snap)
			PopActiveSnapshot();
		MemoryContextSwitchTo(oldcontext);
		MemoryContextDelete(apply_context);
		return -1;
	}

	/* Record that we applied this entry */
	pgraft_record_applied_index(raft_index);

	/* Disconnect SPI */
	SPI_finish();

	if (push_active_snap)
		PopActiveSnapshot();

	elog(DEBUG1, "pgraft: applied entry " UINT64_FORMAT ": %s (rows=%lu)",
		 raft_index, entry->sql, (unsigned long) SPI_processed);

	/* Clean up memory context */
	MemoryContextSwitchTo(oldcontext);
	MemoryContextDelete(apply_context);

	return 0;
}

/*
 * Parse Raft log entry from serialized data
 * Simple format: index|term|op|database|schema|sql
 */
PgRaftLogEntry *
pgraft_parse_log_entry(const char *data, size_t len)
{
	PgRaftLogEntry *entry;
	char	   *copy;
	char	   *token;
	int			field;

	if (data == NULL || len == 0)
	{
		elog(WARNING, "pgraft: empty log entry data");
		return NULL;
	}

	/* Try JSON format first - use json-c library */
	if (data[0] == '{')
	{
		return pgraft_json_parse_log_entry(data, len);
	}

	/* Allocate entry structure */
	entry = (PgRaftLogEntry *) palloc0(sizeof(PgRaftLogEntry));

	/* Make a copy of the data for parsing */
	copy = palloc(len + 1);
	memcpy(copy, data, len);
	copy[len] = '\0';

	/*
	 * Split on '|' by hand rather than with strtok_r.
	 *
	 * strtok_r treats a run of delimiters as one, so an empty database or
	 * schema field silently shifted every later field left and the SQL ended
	 * up parsed as the schema.  It also stops at the first delimiter inside
	 * the SQL text; the last field therefore has to take the entire remainder
	 * of the buffer, separators included.
	 */
	token = copy;
	for (field = 0; field < 6; field++)
	{
		char	   *sep;

		if (field == 5)
		{
			/* Final field: everything that is left, '|' characters included. */
			strlcpy(entry->sql, token, sizeof(entry->sql));
			break;
		}

		sep = strchr(token, '|');
		if (sep == NULL)
		{
			pfree(copy);
			elog(WARNING, "pgraft: incomplete log entry (only %d of 6 fields)", field);
			pfree(entry);
			return NULL;
		}
		*sep = '\0';

		switch (field)
		{
			case 0:				/* index */
				entry->index = strtoull(token, NULL, 10);
				break;
			case 1:				/* term */
				entry->term = strtoull(token, NULL, 10);
				break;
			case 2:				/* op */
				entry->op = atoi(token);
				break;
			case 3:				/* database */
				strlcpy(entry->database, token, sizeof(entry->database));
				break;
			case 4:				/* schema */
				strlcpy(entry->schema, token, sizeof(entry->schema));
				break;
		}

		token = sep + 1;
	}

	pfree(copy);

	return entry;
}

/*
 * JSON parser for log entries using json-c library
 * Format: {"type": "kv_put", "key": "test", "value": "data", "timestamp": 123, "client_id": "pg_123"}
 */
/* Manual JSON parsing removed - using json-c library functions */

/*
 * Serialize Raft log entry for transmission
 * Format: index|term|op|database|schema|sql
 */
char *
pgraft_serialize_log_entry(PgRaftLogEntry *entry, size_t *out_len)
{
	char	   *result;
	int			len;

	if (entry == NULL)
	{
		if (out_len)
			*out_len = 0;
		return NULL;
	}

	/* Allocate buffer for serialized entry */
	result = (char *) palloc(PGRAFT_SERIALIZED_ENTRY_MAX);

	/* Format: index|term|op|database|schema|sql */
	len = snprintf(result, PGRAFT_SERIALIZED_ENTRY_MAX,
				   UINT64_FORMAT "|" UINT64_FORMAT "|%d|%s|%s|%s",
				   entry->index,
				   entry->term,
				   entry->op,
				   entry->database,
				   entry->schema,
				   entry->sql);

	/*
	 * snprintf reports what it *would* have written, so clamp before handing
	 * the length back; otherwise a truncated entry reports a length past the
	 * end of the buffer.
	 */
	if (len < 0)
	{
		pfree(result);
		if (out_len)
			*out_len = 0;
		return NULL;
	}
	if (len >= PGRAFT_SERIALIZED_ENTRY_MAX)
	{
		elog(WARNING, "pgraft: serialized log entry truncated (%d bytes needed, %d available)",
			 len, PGRAFT_SERIALIZED_ENTRY_MAX);
		len = PGRAFT_SERIALIZED_ENTRY_MAX - 1;
	}

	if (out_len)
		*out_len = (size_t) len;

	return result;
}

/*
 * Record applied index in shared memory (for crash recovery)
 */
void
pgraft_record_applied_index(uint64 index)
{
	pgraft_worker_state_t *worker_state;

	worker_state = pgraft_worker_get_state();
	if (!worker_state) {
		elog(WARNING, "pgraft: failed to get worker state for recording applied index");
		return;
	}

	/*
	 * Plain atomic store: the field is not covered by the worker-state
	 * spinlock (which guards the command/status queues), and a single 64-bit
	 * counter needs no lock of its own.
	 */
	pg_atomic_write_u64(&worker_state->last_applied_index, index);

	elog(DEBUG2, "pgraft: recorded applied index " UINT64_FORMAT " in shared memory", index);
}

/*
 * Get last applied index
 */
uint64
pgraft_get_applied_index(void)
{
	pgraft_worker_state_t *worker_state;
	uint64 last_applied;

	worker_state = pgraft_worker_get_state();
	if (!worker_state) {
		elog(WARNING, "pgraft: failed to get worker state for getting applied index");
		return 0;
	}

	last_applied = pg_atomic_read_u64(&worker_state->last_applied_index);

	return last_applied;
}

/*
 * Initialize application layer
 */
void
pgraft_apply_init(void)
{
	elog(LOG, "pgraft: initializing application layer");
	/* Nothing to do for now */
}

/*
 * Cleanup application layer
 */
void
pgraft_apply_shutdown(void)
{
	elog(LOG, "pgraft: shutting down application layer");
	/* Nothing to do for now */
}

/*
 * Whether a transaction was sent to this node.
 *
 * Every node works out the same outcome from the raft entry, but only the
 * node the transaction was sent to has a backend waiting, and only that node
 * has a command queued under the entry's client id.
 */
static bool
pgraft_apply_txn_is_ours(const char *client_id)
{
	pgraft_command_t cmd;

	return client_id != NULL &&
		pgraft_find_command_by_client_id(client_id, &cmd) &&
		cmd.type == COMMAND_KV_TXN;
}

/*
 * Leave the outcome of a transaction for the backend that is waiting for it.
 *
 * The outcome must be in place before the command is marked applied, which is
 * what wakes the backend.  The transaction has been applied, so nothing here
 * may fail it: if its responses cannot be put together, for lack of memory,
 * the backend is told only which branch was taken, and the revision.
 */
static void
pgraft_apply_post_txn_result(const char *client_id,
							 const pgraft_kv_txn_result_t *txn_result)
{
	MemoryContext caller_ctx = CurrentMemoryContext;
	char	   *volatile response = NULL;

	if (!txn_result->incomplete)
	{
		PG_TRY();
		{
			response = pgraft_json_create_kv_txn_result(txn_result);
		}
		PG_CATCH();
		{
			MemoryContextSwitchTo(caller_ctx);
			EmitErrorReport();
			FlushErrorState();
		}
		PG_END_TRY();
	}

	pgraft_kv_post_result(client_id, txn_result->succeeded,
						  txn_result->revision, response);
	if (response != NULL)
		pfree(response);
}

/*
 * Whether a transaction may put keys on the leases it names, in whichever
 * branch.  user is NULL for a client that is not limited by its roles; what
 * others may do depends on their prefix, and is checked with the put.
 */
static bool
pgraft_apply_may_use_leases(const char *user, const pgraft_kv_txn_t *txn)
{
	int			i;

	if (user == NULL)
		return true;
	for (i = 0; i < txn->nsuccess + txn->nfailure; i++)
	{
		const pgraft_kv_txn_op_t *op = (i < txn->nsuccess) ?
			&txn->success[i] : &txn->failure[i - txn->nsuccess];

		if (op->type == PGRAFT_KV_TXN ? !pgraft_apply_may_use_leases(user, op->txn) :
			(op->lease_id != 0 && !pgraft_auth_may_use_lease(user, op->lease_id)))
			return false;
	}
	return true;
}

/*
 * Apply an entry that grants, revokes or expires leases, and tell the Go
 * layer, which keeps the time of every lease in case this node leads.
 *
 * Returns a PGRAFT_KV_* code, and for an entry refused on every node alike
 * the reason in *reject_reason.
 */
static int
pgraft_apply_lease_entry(uint64 raft_index, uint64 raft_term,
						 const char *type, const char *json_data,
						 const char **reject_reason)
{
	pgraft_lease_entry_t entry;
	pgraft_kv_lease_ref_t revoked;
	int			rc;
	int64_t		k;
	int			i;

	if (pgraft_json_parse_lease_entry(json_data, type, &entry) != 0)
	{
		*reject_reason = "malformed lease entry";
		return PGRAFT_KV_REJECTED;
	}

	if (strcmp(type, "lease_expire") == 0)
	{
		/*
		 * Only the leader that found the leases expired may expire them.  Its
		 * proposal can end up in the log of a later term, passed on to the
		 * next leader, which gave every lease its full time again and may
		 * have answered a keepalive since.  Every node sees the same two
		 * terms, so all of them ignore the entry or none does.
		 */
		if ((uint64) entry.term != raft_term)
		{
			elog(LOG, "pgraft: ignoring raft entry " UINT64_FORMAT ", which expires leases of term " INT64_FORMAT " in term " UINT64_FORMAT,
				 raft_index, entry.term, raft_term);
			return pgraft_kv_advance_applied_index((int64_t) raft_index);
		}
	}
	else if (strcmp(type, "lease_revoke") == 0)
	{
		if (!pgraft_auth_may_use_lease(pgraft_json_get_string_field(json_data, "auth_user"),
									   entry.lease_id))
		{
			*reject_reason = "the lease has keys the client may not delete";
			return PGRAFT_KV_DENIED;
		}

		/*
		 * A client that is limited to a prefix must not delete other keys in
		 * this way.  Only here is it certain which keys the lease has.
		 */
		if (entry.key_prefix != NULL)
		{
			pgraft_kv_lease_t lease;
			pgraft_kv_key_t *keys;
			pgraft_kv_key_t prefix;

			if (pgraft_kv_lease_lookup(entry.lease_id, &lease, &keys, &prefix))
			{
				if (entry.key_prefix != NULL &&
					(prefix.len < entry.key_prefix_len ||
					 memcmp(prefix.data, entry.key_prefix, entry.key_prefix_len) != 0))
				{
					*reject_reason = "the lease was not granted to a client with this prefix";
					return PGRAFT_KV_DENIED;
				}
				for (k = 0; k < lease.num_keys; k++)
				{
					if (keys[k].len < entry.key_prefix_len ||
						memcmp(keys[k].data, entry.key_prefix, entry.key_prefix_len) != 0)
					{
						*reject_reason = "the lease has keys the client may not delete";
						return PGRAFT_KV_DENIED;
					}
				}
			}
		}

		revoked.lease_id = entry.lease_id;
		revoked.grant_index = 0;
		entry.leases = &revoked;
		entry.nleases = 1;
	}

	/*
	 * Between these two calls the Go layer makes no statement about a lease,
	 * so it never answers from a state the store has already left.  If the
	 * entry has to be tried again, that lasts until it has been applied.
	 */
	pgraft_go_lease_changing();
	if (strcmp(type, "lease_grant") == 0)
	{
		rc = pgraft_kv_lease_grant(entry.lease_id, entry.ttl, entry.key_prefix,
								   entry.key_prefix_len, (int64_t) raft_index);
		if (rc == PGRAFT_KV_OK)
			pgraft_go_lease_granted(entry.lease_id, entry.ttl, raft_index);
		else if (rc == PGRAFT_KV_LEASE_EXISTS)
			*reject_reason = psprintf("lease " INT64_FORMAT " already exists",
									  entry.lease_id);
		else if (rc == PGRAFT_KV_REJECTED)
			*reject_reason = "invalid lease ID or time to live";
	}
	else
	{
		rc = pgraft_kv_lease_revoke(entry.leases, entry.nleases, (int64_t) raft_index);
		if (rc == PGRAFT_KV_OK || rc == PGRAFT_KV_NO_LEASE)
		{
			for (i = 0; i < entry.nleases; i++)
				pgraft_go_lease_removed(entry.leases[i].lease_id,
										(uint64) entry.leases[i].grant_index);
		}

		/* A lease that has expired may well have been revoked before. */
		if (rc == PGRAFT_KV_NO_LEASE && strcmp(type, "lease_expire") == 0)
			rc = PGRAFT_KV_OK;
	}
	if (rc != PGRAFT_KV_NO_MEMORY)
		pgraft_go_lease_changed();

	if (rc == PGRAFT_KV_NO_LEASE)
		*reject_reason = psprintf("lease " INT64_FORMAT " does not exist",
								  entry.lease_id);
	return rc;
}

/*
 * Apply KV operation from JSON data
 *
 * Returns PGRAFT_APPLY_OK, PGRAFT_APPLY_REJECTED (the entry is invalid in a
 * way every node sees alike; the applied index still moves past it) or
 * PGRAFT_APPLY_RETRY (a local failure; the caller must retry this entry
 * before applying anything later).
 */
int
pgraft_apply_kv_operation(uint64 raft_index, uint64 raft_term, const char *json_data, size_t len)
{
	char *key = NULL;
	char *value = NULL;
	char *client_id = NULL;
	char *type = NULL;
	const char *reject_reason = NULL;
	int64_t lease_id = 0;
	bool from_v2 = false;
	int op_type = -1;
	int kv_result = PGRAFT_KV_OK;
	int result = PGRAFT_APPLY_OK;
	int auth_status = 0;
	bool awaited = false;
	pgraft_kv_txn_result_t txn_result;
	const pgraft_kv_txn_result_t *outcome = NULL;
	
	elog(DEBUG1, "pgraft: applying KV operation from raft entry " UINT64_FORMAT, raft_index);
	
	client_id = pgraft_json_get_string_field(json_data, "client_id");
	
	/*
	 * Already reflected in the store: a redelivery.  Applying it again would
	 * bump versions a second time.
	 */
	if ((int64_t) raft_index <= pgraft_kv_get_last_applied_index())
	{
		if (client_id)
			pgraft_mark_command_applied(client_id);
		goto done;
	}
	
	/* Whether a request on the client port of this node waits for the entry. */
	awaited = client_id != NULL && pgraft_go_client_awaits(client_id);

	type = pgraft_json_get_string_field(json_data, "type");

	/*
	 * Before the cluster has its ID the entries are those of 2.x.  What that
	 * release refused has to be refused here too, or this node would come to
	 * another store than one that applied the entry before its upgrade.
	 */
	if (type != NULL && strcmp(type, "cluster_id") != 0 &&
		pgraft_kv_get_cluster_id() == 0)
	{
		from_v2 = true;
		reject_reason = pgraft_kv_v1_type_refusal(type);
		if (reject_reason != NULL)
		{
			result = PGRAFT_APPLY_REJECTED;
			goto finish;
		}
	}

	/*
	 * What a client may do was checked before the entry was proposed.  If the
	 * users or roles have changed since, that has to be done again.
	 */
	if (pgraft_auth_outdated(client_id, json_data))
	{
		kv_result = PGRAFT_KV_AUTH_REFUSED;
		auth_status = PGRAFT_AUTH_CHANGED;
		reject_reason = pgraft_auth_message(auth_status);
		goto finish;
	}

	/* A change of the client users and roles */
	if (type != NULL && strcmp(type, "auth") == 0)
	{
		kv_result = pgraft_auth_apply(json_data, (int64) raft_index,
									  &auth_status, &reject_reason);
		goto finish;
	}

	/* A conditional write or a transaction has its own form and its own result. */
	if (type != NULL && strcmp(type, "kv_txn") == 0)
	{
		pgraft_kv_txn_t txn;
		char	   *errmsg = NULL;

		if (pgraft_json_parse_kv_txn(json_data, true, &txn, &errmsg) != 0)
		{
			reject_reason = errmsg ? errmsg : "malformed transaction";
			result = PGRAFT_APPLY_REJECTED;
		}
		else if (pgraft_kv_auth_revision() > 0 &&
				 !pgraft_apply_may_use_leases(pgraft_json_get_string_field(json_data, "auth_user"),
											  &txn))
			kv_result = PGRAFT_KV_DENIED;
		else
		{
			/* What it read is copied only where somebody waits for it. */
			bool		ours = pgraft_apply_txn_is_ours(client_id);

			kv_result = pgraft_kv_txn_apply(&txn, (int64_t) raft_index,
											ours || awaited, &txn_result);
			if (kv_result == PGRAFT_KV_OK && ours)
				pgraft_apply_post_txn_result(client_id, &txn_result);
			outcome = &txn_result;
		}
		if (kv_result == PGRAFT_KV_NO_LEASE)
			reject_reason = "a put names a lease that does not exist";
		else if (kv_result == PGRAFT_KV_DENIED)
			reject_reason = "a put names a lease that the client may not use";
		goto finish;
	}

	if (type != NULL && (strcmp(type, "lease_grant") == 0 ||
						 strcmp(type, "lease_revoke") == 0 ||
						 strcmp(type, "lease_expire") == 0))
	{
		kv_result = pgraft_apply_lease_entry(raft_index, raft_term, type,
											 json_data, &reject_reason);
		goto finish;
	}

	/* A compaction drops old history and changes no key. */
	if (type != NULL && strcmp(type, "kv_compact") == 0)
	{
		int64_t		revision;

		if (!pgraft_json_get_int64_field(json_data, "revision", &revision))
		{
			reject_reason = "compaction without a revision";
			result = PGRAFT_APPLY_REJECTED;
		}
		else
		{
			kv_result = pgraft_kv_apply_compaction(revision, (int64_t) raft_index);
			if (kv_result == PGRAFT_KV_REJECTED)
				reject_reason = "compaction to a revision that has not been reached";
		}
		goto finish;
	}

	/* The leader tells the members the cluster ID, or one asks for it. */
	if (type != NULL && strcmp(type, "cluster_id") == 0)
	{
		char	   *id = pgraft_json_get_string_field(json_data, "cluster_id");
		int64_t		settle = 0;

		(void) pgraft_json_get_int64_field(json_data, "settle", &settle);
		if (id != NULL)
			kv_result = pgraft_kv_set_cluster_id(strtoll(id, NULL, 10),
												 settle != 0,
												 (int64_t) raft_index);
		else
		{
			pgraft_cluster_id_requested();

			/*
			 * Before there is an ID, only entries of 2.x move the applied
			 * index: pgraft_worker_cluster_id() tells by it whether the store
			 * comes from there.
			 */
			if (pgraft_kv_get_cluster_id() == 0)
				pgraft_kv_advance_log_position((int64_t) raft_index);
			else
				kv_result = pgraft_kv_advance_applied_index((int64_t) raft_index);
		}
		if (kv_result == PGRAFT_KV_REJECTED)
			reject_reason = "malformed cluster ID entry";
		goto finish;
	}

	/* Every member supports a higher cluster version. */
	if (type != NULL && strcmp(type, "cluster_version") == 0)
	{
		kv_result = pgraft_version_apply(raft_index, raft_term, json_data);
		if (kv_result == PGRAFT_KV_REJECTED)
			reject_reason = "malformed cluster version entry";
		goto finish;
	}

	/* Parse JSON to extract operation details using json-c */
	if (pgraft_json_parse_kv_operation(json_data, len, &op_type, &key, &value, &lease_id) != 0) {
		reject_reason = "malformed key/value entry";
		result = PGRAFT_APPLY_REJECTED;
		goto done;
	}
	
	switch (op_type) {
		case PGRAFT_KV_PUT:
			if (!key || !value) {
				reject_reason = "key/value PUT entry without key or value";
				result = PGRAFT_APPLY_REJECTED;
				break;
			}
			if (from_v2 &&
				(reject_reason = pgraft_kv_v1_put_refusal(key, value)) != NULL)
			{
				result = PGRAFT_APPLY_REJECTED;
				break;
			}
			kv_result = pgraft_kv_put(key, value, lease_id, (int64_t) raft_index);
			if (kv_result == PGRAFT_KV_NO_LEASE)
				reject_reason = psprintf("lease " INT64_FORMAT " does not exist", lease_id);
			break;
		case PGRAFT_KV_DELETE:
			if (!key) {
				reject_reason = "key/value DELETE entry without key";
				result = PGRAFT_APPLY_REJECTED;
				break;
			}
			kv_result = pgraft_kv_delete_local(key, (int64_t) raft_index);
			if (kv_result == PGRAFT_KV_NOT_FOUND)
			{
				/* Key was not there: the same no-op on every node. */
				elog(DEBUG1, "pgraft: KV DELETE for missing key '%s'", key);
				kv_result = PGRAFT_KV_OK;
			}
			break;
		default:
			reject_reason = "unsupported key/value operation";
			result = PGRAFT_APPLY_REJECTED;
			break;
	}
	
finish:
	if (result == PGRAFT_APPLY_OK)
	{
		if (kv_result == PGRAFT_KV_OK)
			elog(DEBUG1, "pgraft: applied KV entry " UINT64_FORMAT, raft_index);
		else if (kv_result == PGRAFT_KV_NO_LEASE ||
				 kv_result == PGRAFT_KV_LEASE_EXISTS ||
				 kv_result == PGRAFT_KV_DENIED ||
				 kv_result == PGRAFT_KV_AUTH_REFUSED)
		{
			/*
			 * An answer to the client rather than a bad entry: a lease may
			 * well expire while a put that names it is under way.  The entry
			 * did nothing, on every node alike.
			 */
			elog(DEBUG1, "pgraft: raft entry " UINT64_FORMAT " changed nothing: %s",
				 raft_index, reject_reason);
			if (pgraft_kv_advance_applied_index((int64_t) raft_index) != PGRAFT_KV_OK)
				result = PGRAFT_APPLY_RETRY;
			else if (client_id)
				pgraft_mark_command_rejected(client_id, reject_reason);
			goto done;
		}
		else if (kv_result == PGRAFT_KV_REJECTED)
		{
			/* The key is empty or too long, on every node alike. */
			if (reject_reason == NULL)
				reject_reason = "key/value entry refused by the store (invalid key)";
			result = PGRAFT_APPLY_REJECTED;
		}
		else
			result = PGRAFT_APPLY_RETRY;	/* no shared memory for it here */
	}
	
	if (result == PGRAFT_APPLY_REJECTED)
	{
		elog(WARNING, "pgraft: rejecting raft entry " UINT64_FORMAT ": %s",
			 raft_index, reject_reason);
		/* Move the applied index past it, like any other entry. */
		if (pgraft_kv_advance_applied_index((int64_t) raft_index) != PGRAFT_KV_OK)
			result = PGRAFT_APPLY_RETRY;
		else if (client_id)
			pgraft_mark_command_rejected(client_id, reject_reason);
	}
	else if (result == PGRAFT_APPLY_OK && client_id)
	{
		/*
		 * Let a backend waiting in pgraft.kv_put()/kv_delete() on this node
		 * know that its entry has been committed and applied.
		 */
		pgraft_mark_command_applied(client_id);
	}

done:
	/* An entry that is to be retried has no outcome yet. */
	if (awaited && result != PGRAFT_APPLY_RETRY)
	{
		int			status = PGRAFT_CLIENT_OK;

		if (result == PGRAFT_APPLY_REJECTED)
			status = PGRAFT_CLIENT_FAILED;
		else if (kv_result == PGRAFT_KV_NO_LEASE)
			status = PGRAFT_CLIENT_NO_LEASE;
		else if (kv_result == PGRAFT_KV_LEASE_EXISTS)
			status = PGRAFT_CLIENT_LEASE_EXISTS;
		else if (kv_result == PGRAFT_KV_DENIED)
			status = PGRAFT_CLIENT_DENIED;
		else if (kv_result == PGRAFT_KV_AUTH_REFUSED)
			status = PGRAFT_CLIENT_AUTH + auth_status;
		pgraft_client_post_outcome(client_id, status, reject_reason, outcome);
	}

	if (key) pfree(key);
	if (value) pfree(value);
	if (client_id) pfree(client_id);
	if (type) pfree(type);
	
	return result;
}

/*
 * Note: KV operations (put/get/delete) are implemented in pgraft_kv.c
 * This module focuses on applying Raft log entries to PostgreSQL
 */

