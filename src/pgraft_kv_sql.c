#include "postgres.h"
#include "fmgr.h"
#include "utils/builtins.h"
#include "utils/timestamp.h"
#include "miscadmin.h"
#include "storage/latch.h"
#include "utils/wait_event.h"
#include "storage/proc.h"
#include "access/tupdesc.h"
#include "funcapi.h"
#include "mb/pg_wchar.h"
#include "utils/jsonb.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_read.h"

/* Prototypes for PostgreSQL functions */

/* Function information for PostgreSQL */
PG_FUNCTION_INFO_V1(pgraft_kv_put_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_get_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_delete_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_exists_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_list_keys_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_stats_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_get_stats_table);
PG_FUNCTION_INFO_V1(pgraft_kv_compact_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_reset_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_put_if_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_delete_if_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_txn_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_get_entry_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_revision_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_range_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_get_prefix_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_count_range_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_count_prefix_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_delete_prefix_sql);

/* Outcome of a replicated key/value operation */
typedef enum
{
	KV_OUTCOME_APPLIED,			/* committed and applied on this node */
	KV_OUTCOME_FAILED,			/* the worker could not propose it */
	KV_OUTCOME_UNKNOWN			/* not confirmed before the timeout */
} kv_outcome;

/*
 * Replicate a KV operation through Raft and wait for its outcome.
 *
 * The operation is queued for the background worker under a client id that
 * is unique to this call.  The worker records in the command status buffer
 * whether it could propose the entry, and marks the command applied once the
 * entry has been committed and applied to this node's store.  Returning as
 * soon as the command was queued, as this used to, reported success for
 * writes that never happened.
 */
static kv_outcome
replicate_kv_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value,
					   int64_t lease_id)
{
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;

	pgraft_kv_make_client_id(client_id);

	/*
	 * Raises ERROR if this node is not the leader, the entry is larger than
	 * pgraft.max_request_bytes, the store is full or the queue is.
	 */
	if (pgraft_kv_queue_operation(op_type, key, value, lease_id, client_id) != 0)
		return KV_OUTCOME_FAILED;

	switch (pgraft_wait_for_command(client_id, pgraft_wait_event_kv_apply(),
									&cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			return KV_OUTCOME_APPLIED;
		case PGRAFT_WAIT_FAILED:
			ereport(WARNING,
					(errmsg("pgraft_kv: operation on key \"%s\" failed: %s",
							pgraft_kv_key_excerpt(key), cmd.error_message)));
			return KV_OUTCOME_FAILED;
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft_kv: operation on key \"%s\" was not confirmed within %d ms",
					pgraft_kv_key_excerpt(key), pgraft_write_timeout),
			 errdetail("It may still be committed later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	return KV_OUTCOME_UNKNOWN;
}

/*
 * A key or a value as text.  Clients of the etcd API may store bytes that are
 * not text in this database's encoding; those are shown as bytea is.
 */
static text *
bytes_to_text(const char *data, size_t len)
{
	char	   *str = pgraft_kv_bytes_to_text(data, len, GetDatabaseEncoding());
	text	   *result = cstring_to_text(str);

	pfree(str);
	return result;
}

/*
 * Carry out the "consistent" argument that the read functions take as an
 * optional last one.  If it is given as true, wait until this node's store
 * holds everything committed so far, or raise an ERROR; the caller then reads
 * the store as it always does.
 */
static void
consistent_read_if_asked(FunctionCallInfo fcinfo, int argno)
{
	if (PG_NARGS() > argno && !PG_ARGISNULL(argno) && PG_GETARG_BOOL(argno))
		pgraft_wait_for_consistent_read();
}

/*
 * PUT operation - store a key/value pair
 * Usage: SELECT pgraft.kv_put('mykey', 'myvalue');
 *        SELECT pgraft.kv_put('mykey', 'myvalue', lease_id);
 */
Datum
pgraft_kv_put_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	text *value_text;
	char *key;
	char *value;
	int64 lease_id = 0;
	kv_outcome outcome;
	
	/* The lease to attach the key to; 0 is none, as without the argument */
	if (PG_NARGS() > 2 && !PG_ARGISNULL(2))
		lease_id = PG_GETARG_INT64(2);
	if (lease_id < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: lease ID must not be negative")));
	
	/* Handle NULL values properly - check before getting arguments */
	if (PG_ARGISNULL(0)) {
		elog(WARNING, "pgraft_kv: key cannot be NULL");
		PG_RETURN_BOOL(false);
	}
	
	if (PG_ARGISNULL(1)) {
		elog(WARNING, "pgraft_kv: value cannot be NULL");
		PG_RETURN_BOOL(false);
	}
	
	/* Now safe to get the arguments */
	key_text = PG_GETARG_TEXT_PP(0);
	value_text = PG_GETARG_TEXT_PP(1);
	
	key = text_to_cstring(key_text);
	value = text_to_cstring(value_text);
	
	elog(DEBUG1, "pgraft_kv: PUT operation: key='%s'", key);
	
	/* Validate inputs with comprehensive error checking */
	if (strlen(key) == 0) {
		elog(WARNING, "pgraft_kv: key cannot be empty");
		PG_RETURN_BOOL(false);
	}
	
	if (strlen(key) > PGRAFT_KV_MAX_KEY_LEN) {
		elog(WARNING, "pgraft_kv: key too long (max %d bytes, got %zu)", PGRAFT_KV_MAX_KEY_LEN, strlen(key));
		PG_RETURN_BOOL(false);
	}
	
	/* Check for invalid characters in key */
	if (strpbrk(key, "\r\n\t")) {
		elog(WARNING, "pgraft_kv: key contains invalid characters (null, newline, tab, or carriage return)");
		PG_RETURN_BOOL(false);
	}
	
	/* Replicate the operation */
	outcome = replicate_kv_operation(PGRAFT_KV_PUT, key, value, lease_id);
	
	pfree(key);
	pfree(value);
	
	/* NULL: queued, but the outcome is not known yet */
	if (outcome == KV_OUTCOME_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == KV_OUTCOME_APPLIED);
}

/*
 * GET operation - retrieve value for a key
 * Usage: SELECT pgraft.kv_get('mykey');
 *        SELECT pgraft.kv_get('mykey', consistent => true);
 */
Datum
pgraft_kv_get_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	char *key;
	pgraft_kv_item_t item;
	bool found;
	
	/* Handle NULL values properly - check before getting arguments */
	if (PG_ARGISNULL(0)) {
		elog(WARNING, "pgraft_kv: key cannot be NULL");
		PG_RETURN_NULL();
	}
	
	/* Now safe to get the argument */
	key_text = PG_GETARG_TEXT_PP(0);
	key = text_to_cstring(key_text);
	
	elog(DEBUG1, "pgraft_kv: GET operation: key='%s'", key);
	
	/* Validate inputs */
	if (strlen(key) == 0) {
		elog(WARNING, "pgraft_kv: key cannot be empty");
		PG_RETURN_NULL();
	}
	
	consistent_read_if_asked(fcinfo, 1);

	/* Get the value */
	found = pgraft_kv_get_entry(key, &item, NULL);
	
	pfree(key);
	
	if (found) {
		PG_RETURN_TEXT_P(bytes_to_text(item.value, item.value_len));
	} else {
		PG_RETURN_NULL();
	}
}

/*
 * DELETE operation - delete a key
 * Usage: SELECT pgraft.kv_delete('mykey');
 */
Datum
pgraft_kv_delete_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	char *key;
	kv_outcome outcome;
	
	/* Handle NULL values properly - check before getting arguments */
	if (PG_ARGISNULL(0)) {
		elog(WARNING, "pgraft_kv: key cannot be NULL");
		PG_RETURN_BOOL(false);
	}
	
	/* Now safe to get the argument */
	key_text = PG_GETARG_TEXT_PP(0);
	key = text_to_cstring(key_text);
	
	elog(DEBUG1, "pgraft_kv: DELETE operation: key='%s'", key);
	
	/* Validate inputs with comprehensive error checking */
	if (strlen(key) == 0) {
		elog(WARNING, "pgraft_kv: key cannot be empty");
		PG_RETURN_BOOL(false);
	}
	
	if (strlen(key) > PGRAFT_KV_MAX_KEY_LEN) {
		elog(WARNING, "pgraft_kv: key too long (max %d bytes, got %zu)", PGRAFT_KV_MAX_KEY_LEN, strlen(key));
		PG_RETURN_BOOL(false);
	}
	
	/* Check for invalid characters in key */
	if (strpbrk(key, "\r\n\t")) {
		elog(WARNING, "pgraft_kv: key contains invalid characters (null, newline, tab, or carriage return)");
		PG_RETURN_BOOL(false);
	}
	
	/* Replicate the operation */
	outcome = replicate_kv_operation(PGRAFT_KV_DELETE, key, NULL, 0);
	
	pfree(key);
	
	/* NULL: queued, but the outcome is not known yet */
	if (outcome == KV_OUTCOME_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == KV_OUTCOME_APPLIED);
}

/*
 * EXISTS operation - check if key exists
 * Usage: SELECT pgraft.kv_exists('mykey');
 *        SELECT pgraft.kv_exists('mykey', consistent => true);
 */
Datum
pgraft_kv_exists_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	char *key;
	bool exists;
	
	/* Handle NULL values properly - check before getting arguments */
	if (PG_ARGISNULL(0)) {
		elog(WARNING, "pgraft_kv: key cannot be NULL");
		PG_RETURN_BOOL(false);
	}
	
	/* Now safe to get the argument */
	key_text = PG_GETARG_TEXT_PP(0);
	key = text_to_cstring(key_text);
	
	elog(DEBUG1, "pgraft_kv: EXISTS operation: key='%s'", key);
	
	/* Validate inputs */
	if (strlen(key) == 0) {
		elog(WARNING, "pgraft_kv: key cannot be empty");
		PG_RETURN_BOOL(false);
	}
	
	consistent_read_if_asked(fcinfo, 1);

	/* Check existence */
	exists = pgraft_kv_exists(key);
	
	pfree(key);
	
	PG_RETURN_BOOL(exists);
}

/*
 * LIST_KEYS operation - list all keys as JSON array
 * Usage: SELECT pgraft.kv_list_keys();
 *        SELECT pgraft.kv_list_keys(consistent => true);
 */
Datum
pgraft_kv_list_keys_sql(PG_FUNCTION_ARGS)
{
	elog(DEBUG1, "pgraft_kv: LIST_KEYS operation");

	consistent_read_if_asked(fcinfo, 0);

	PG_RETURN_TEXT_P(cstring_to_text(pgraft_kv_list_keys()));
}

/*
 * Get key/value store statistics as JSON
 * Usage: SELECT pgraft.kv_stats();
 */
Datum
pgraft_kv_stats_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_counters_t stats;
	char stats_json[2048];
	int result;
	
	elog(DEBUG1, "pgraft_kv: STATS operation");
	
	/* Get statistics */
	result = pgraft_kv_get_stats(&stats);
	if (result != 0) {
		elog(ERROR, "pgraft_kv: failed to get statistics");
		PG_RETURN_NULL();
	}
	
	/* Build JSON response using json-c library */
	if (pgraft_json_create_kv_stats(&stats, stats_json, sizeof(stats_json)) != 0) {
		elog(ERROR, "pgraft_kv: failed to create JSON stats");
		PG_RETURN_NULL();
	}
	
	PG_RETURN_TEXT_P(cstring_to_text(stats_json));
}

/*
 * Get key/value store statistics as table
 * Usage: SELECT * FROM pgraft.kv_get_stats();
 */
Datum
pgraft_kv_get_stats_table(PG_FUNCTION_ARGS)
{
	pgraft_kv_counters_t stats;
	TupleDesc tupdesc;
	Datum values[9];
	bool nulls[9] = {false};
	HeapTuple tuple;

	/* A consistent snapshot of the counters, taken under the store lock. */
	if (pgraft_kv_get_stats(&stats) != 0) {
		elog(ERROR, "pgraft_kv: key/value store not initialized");
		PG_RETURN_NULL();
	}

	/* Build tuple descriptor */
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	/* Prepare values */
	values[0] = Int32GetDatum(stats.num_entries);
	values[1] = Int64GetDatum(stats.total_operations);
	values[2] = Int64GetDatum(stats.last_applied_index);
	values[3] = Int64GetDatum(stats.puts);
	values[4] = Int64GetDatum(stats.deletes);
	values[5] = Int64GetDatum(stats.gets);
	values[6] = Int32GetDatum(stats.active_entries);
	values[7] = Int32GetDatum(stats.deleted_entries);
	values[8] = Int64GetDatum(stats.total_bytes);

	/* Build and return tuple */
	tuple = heap_form_tuple(tupdesc, values, nulls);
	PG_RETURN_DATUM(HeapTupleGetDatum(tuple));
}

/*
 * COMPACT operation - kept for compatibility
 * Usage: SELECT pgraft.kv_compact();
 *
 * The history of changes is compacted by itself and by the form of this
 * function that takes a revision; there is nothing else to compact.
 */
Datum
pgraft_kv_compact_sql(PG_FUNCTION_ARGS)
{
	PG_RETURN_BOOL(true);
}

/*
 * RESET operation - clear all key/value pairs
 * Usage: SELECT pgraft.kv_reset();
 */
Datum
pgraft_kv_reset_sql(PG_FUNCTION_ARGS)
{
	/*
	 * kv_reset() clears only this node's copy and applied index without going
	 * through raft, so it is refused while raft is running here.
	 */
	pgraft_kv_check_local_write_allowed("pgraft.kv_reset()");
	
	/* Perform reset */
	pgraft_kv_reset();

	PG_RETURN_BOOL(true);
}
/*
 * Replicate a transaction through Raft and wait for its outcome.
 *
 * Like replicate_kv_operation(), but a transaction has more to report than
 * whether it was applied: which branch was taken, the store revision, and
 * what its operations did.  The worker works that out when it applies the
 * entry, as every node does, and leaves it for us under our client id before
 * it marks the command applied.
 *
 * The client id of a plain write need only be unique on this node.  This one
 * selects an outcome, and every node sees the client id of every entry, so it
 * also carries this backend's start time: the entry of a backend on another
 * node, or of an earlier backend with the same process ID, must not match.
 *
 * An invalid transaction and one that could not be proposed raise an ERROR.
 * Returns KV_OUTCOME_APPLIED with the outcome, or KV_OUTCOME_UNKNOWN after a
 * WARNING.  A caller that needs no more than succeeded and revision passes
 * NULL for response, which may be missing if it was too large for the memory
 * there is.
 */
static kv_outcome
replicate_kv_txn(const pgraft_kv_txn_t *txn, bool *succeeded, int64_t *revision,
				 char **response)
{
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;
	char	   *invalid;
	char	   *document = NULL;

	invalid = pgraft_kv_txn_validate(txn);
	if (invalid != NULL)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: invalid transaction: %s", invalid)));

	pgraft_kv_make_client_id(client_id);

	/* Raises ERROR; see replicate_kv_operation(). */
	(void) pgraft_kv_queue_txn(txn, client_id);

	switch (pgraft_wait_for_command(client_id, pgraft_wait_event_kv_apply(),
									&cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			if (pgraft_kv_take_result(client_id, succeeded, revision, &document))
			{
				if (document == NULL && response != NULL)
				{
					ereport(WARNING,
							(errmsg("pgraft_kv: the transaction was applied, but its result is too large"),
							 errdetail("The \"%s\" operations were carried out.",
									   *succeeded ? "success" : "failure"),
							 errhint("What a transaction reads can have at most %d MB, and there must be shared memory for the result.",
									 (int) (PGRAFT_KV_TXN_MAX_RESULT / (1024 * 1024)))));
					return KV_OUTCOME_UNKNOWN;
				}
				if (response != NULL)
					*response = document;
				return KV_OUTCOME_APPLIED;
			}
			ereport(WARNING,
					(errmsg("pgraft_kv: the transaction was applied, but its result is not available"),
					 errhint("Read the keys it touched to see which branch was taken.")));
			return KV_OUTCOME_UNKNOWN;
		case PGRAFT_WAIT_FAILED:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: the transaction failed: %s",
							cmd.error_message)));
			break;
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft_kv: the transaction was not confirmed within %d ms",
					pgraft_write_timeout),
			 errdetail("It may still be committed later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	return KV_OUTCOME_UNKNOWN;
}

/*
 * Run a write of one key that depends on the key's modification revision,
 * and return (succeeded, revision).  Both are NULL if the outcome is not
 * known.
 */
static Datum
conditional_write(FunctionCallInfo fcinfo, int op_type, char *key, char *value,
				  int64 expected_revision)
{
	pgraft_kv_txn_t txn;
	pgraft_kv_compare_t compare;
	pgraft_kv_txn_op_t op;
	TupleDesc	tupdesc;
	Datum		values[2];
	bool		nulls[2] = {false, false};
	bool		succeeded = false;
	int64_t		revision = 0;

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	if (expected_revision < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: expected_revision cannot be negative"),
				 errhint("Pass 0 for a key that must not exist.")));

	/* A key that does not exist has modification revision 0. */
	memset(&compare, 0, sizeof(compare));
	compare.key = key;
	compare.key_len = strlen(key);
	compare.target = PGRAFT_KV_TARGET_MOD;
	compare.op = PGRAFT_KV_CMP_EQUAL;
	compare.number = expected_revision;

	memset(&op, 0, sizeof(op));
	op.type = op_type;
	op.key = key;
	op.key_len = strlen(key);
	op.value = value;
	op.value_len = value ? strlen(value) : 0;

	memset(&txn, 0, sizeof(txn));
	txn.ncompares = 1;
	txn.compares = &compare;
	txn.nsuccess = 1;
	txn.success = &op;

	if (replicate_kv_txn(&txn, &succeeded, &revision, NULL) == KV_OUTCOME_APPLIED)
	{
		values[0] = BoolGetDatum(succeeded);
		values[1] = Int64GetDatum(revision);
	}
	else
	{
		values[0] = values[1] = (Datum) 0;
		nulls[0] = nulls[1] = true;
	}

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * PUT IF - store a value if the key is at the expected revision
 * Usage: SELECT * FROM pgraft.kv_put_if('mykey', 'myvalue', 12);
 */
Datum
pgraft_kv_put_if_sql(PG_FUNCTION_ARGS)
{
	return conditional_write(fcinfo, PGRAFT_KV_PUT,
							 text_to_cstring(PG_GETARG_TEXT_PP(0)),
							 text_to_cstring(PG_GETARG_TEXT_PP(1)),
							 PG_GETARG_INT64(2));
}

/*
 * DELETE IF - delete a key if it is at the expected revision
 * Usage: SELECT * FROM pgraft.kv_delete_if('mykey', 12);
 */
Datum
pgraft_kv_delete_if_sql(PG_FUNCTION_ARGS)
{
	return conditional_write(fcinfo, PGRAFT_KV_DELETE,
							 text_to_cstring(PG_GETARG_TEXT_PP(0)), NULL,
							 PG_GETARG_INT64(1));
}

/*
 * TXN - compare keys and apply one of two lists of operations, atomically
 * Usage: SELECT pgraft.kv_txn('{"compare": [...], "success": [...], "failure": [...]}');
 *
 * Returns the outcome as jsonb, or NULL if it is not known.
 */
Datum
pgraft_kv_txn_sql(PG_FUNCTION_ARGS)
{
	Jsonb	   *jb = PG_GETARG_JSONB_P(0);
	pgraft_kv_txn_t txn;
	char	   *document;
	char	   *why = NULL;
	char	   *response = NULL;
	bool		succeeded;
	int64_t		revision;

	document = JsonbToCString(NULL, &jb->root, VARSIZE(jb));
	if (pgraft_json_parse_kv_txn(document, false, &txn, &why) != 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: invalid transaction: %s",
						why ? why : "malformed document")));

	if (replicate_kv_txn(&txn, &succeeded, &revision, &response) != KV_OUTCOME_APPLIED)
		PG_RETURN_NULL();

	PG_RETURN_DATUM(DirectFunctionCall1(jsonb_in,
										CStringGetDatum(pgraft_json_fit_encoding(response,
																				 GetDatabaseEncoding()))));
}

/*
 * GET ENTRY - read a key with its revisions
 * Usage: SELECT * FROM pgraft.kv_get_entry('mykey');
 *        SELECT * FROM pgraft.kv_get_entry('mykey', consistent => true);
 *
 * Always returns one row.  revision is the store revision the read saw; the
 * other columns are NULL if the key does not exist.
 */
Datum
pgraft_kv_get_entry_sql(PG_FUNCTION_ARGS)
{
	char	   *key = text_to_cstring(PG_GETARG_TEXT_PP(0));
	pgraft_kv_item_t item;
	TupleDesc	tupdesc;
	Datum		values[5];
	bool		nulls[5];
	int64_t		revision = 0;

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	memset(values, 0, sizeof(values));
	memset(nulls, true, sizeof(nulls));

	consistent_read_if_asked(fcinfo, 1);

	if (pgraft_kv_get_entry(key, &item, &revision))
	{
		values[0] = PointerGetDatum(bytes_to_text(item.value, item.value_len));
		values[1] = Int64GetDatum(item.create_revision);
		values[2] = Int64GetDatum(item.mod_revision);
		values[3] = Int64GetDatum(item.version);
		memset(nulls, false, sizeof(nulls));
	}
	values[4] = Int64GetDatum(revision);
	nulls[4] = false;

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * REVISION - the store revision
 * Usage: SELECT pgraft.kv_revision();
 *        SELECT pgraft.kv_revision(consistent => true);
 */
Datum
pgraft_kv_revision_sql(PG_FUNCTION_ARGS)
{
	consistent_read_if_asked(fcinfo, 0);

	PG_RETURN_INT64(pgraft_kv_get_revision());
}

/*
 * Set *range to the keys from start_key up to, but not including, end_key.
 * An empty end_key leaves the end open.
 */
static void
set_key_range(pgraft_kv_range_t *range, text *start_key, text *end_key)
{
	char	   *end = text_to_cstring(end_key);

	range->start = text_to_cstring(start_key);
	range->start_len = strlen(range->start);
	range->end = (end[0] != '\0') ? end : NULL;
	range->end_len = strlen(end);
}

/* Set *range to the keys that start with prefix. */
static void
set_prefix_range(pgraft_kv_range_t *range, text *prefix)
{
	char	   *str = text_to_cstring(prefix);

	pgraft_kv_range_prefix(range, str, strlen(str));
}

/*
 * Read a range for one of the functions below.  All of them read the store
 * here and nowhere else.
 */
static void
read_range(const pgraft_kv_range_t *range,
		   const pgraft_kv_range_options_t *options,
		   pgraft_kv_range_result_t *result)
{
	if (options->limit < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: max_keys cannot be negative"),
				 errhint("Pass 0 to read without a limit.")));
	if (options->revision < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: at_revision cannot be negative"),
				 errhint("Pass 0 to read the current revision.")));

	switch (pgraft_kv_read_range(range, options, result))
	{
		case PGRAFT_KV_FUTURE_REVISION:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: this node has not reached revision " INT64_FORMAT,
							options->revision),
					 errdetail("The store is at revision " INT64_FORMAT ".",
							   result->revision)));
			break;
		case PGRAFT_KV_PAST_REVISION:
			ereport(ERROR,
					(errcode(PGRAFT_ERRCODE_COMPACTED),
					 errmsg("pgraft_kv: revision " INT64_FORMAT " is no longer available",
							options->revision),
					 errdetail("The store is at revision " INT64_FORMAT ", and the oldest revision that can still be read is " INT64_FORMAT ".",
							   result->revision, result->oldest_revision)));
			break;
		default:
			break;
	}
}

/*
 * Return the keys of a range as rows.  The arguments from argno on are those
 * kv_range() and kv_get_prefix() have in common: max_keys, keys_only,
 * start_after, at_revision and consistent.
 */
static Datum
return_range(FunctionCallInfo fcinfo, pgraft_kv_range_t *range, int argno)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	pgraft_kv_range_options_t options;
	pgraft_kv_range_result_t result;
	char	   *start_after = text_to_cstring(PG_GETARG_TEXT_PP(argno + 2));
	int64_t		i;

	memset(&options, 0, sizeof(options));
	options.limit = PG_GETARG_INT64(argno);
	options.keys_only = PG_GETARG_BOOL(argno + 1);
	options.revision = PG_GETARG_INT64(argno + 3);
	if (start_after[0] != '\0')
		pgraft_kv_range_after(range, start_after);

	InitMaterializedSRF(fcinfo, 0);

	consistent_read_if_asked(fcinfo, argno + 4);
	read_range(range, &options, &result);

	for (i = 0; i < result.nitems; i++)
	{
		pgraft_kv_item_t *item = &result.items[i];
		Datum		values[8];
		bool		nulls[8];

		CHECK_FOR_INTERRUPTS();

		memset(nulls, 0, sizeof(nulls));
		values[0] = PointerGetDatum(bytes_to_text(item->key, item->key_len));
		if (item->value != NULL)
			values[1] = PointerGetDatum(bytes_to_text(item->value, item->value_len));
		else
		{
			values[1] = (Datum) 0;
			nulls[1] = true;
		}
		values[2] = Int64GetDatum(item->create_revision);
		values[3] = Int64GetDatum(item->mod_revision);
		values[4] = Int64GetDatum(item->version);
		values[5] = BoolGetDatum(result.more);
		values[6] = Int64GetDatum(result.count);
		values[7] = Int64GetDatum(result.revision);

		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);

		/* The range may be large; do not keep three copies of it. */
		pfree(DatumGetPointer(values[0]));
		pfree(item->key);
		if (item->value != NULL)
		{
			pfree(DatumGetPointer(values[1]));
			pfree(item->value);
		}
	}

	return (Datum) 0;
}

/*
 * Return (count, revision) for a range.  The arguments from argno on are
 * at_revision and consistent.
 */
static Datum
return_count(FunctionCallInfo fcinfo, const pgraft_kv_range_t *range, int argno)
{
	pgraft_kv_range_options_t options;
	pgraft_kv_range_result_t result;
	TupleDesc	tupdesc;
	Datum		values[2];
	bool		nulls[2] = {false, false};

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	memset(&options, 0, sizeof(options));
	options.count_only = true;
	options.revision = PG_GETARG_INT64(argno);
	consistent_read_if_asked(fcinfo, argno + 1);
	read_range(range, &options, &result);

	values[0] = Int64GetDatum(result.count);
	values[1] = Int64GetDatum(result.revision);
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * RANGE - read the keys from start_key up to end_key, in key order
 * Usage: SELECT * FROM pgraft.kv_range('a', 'b');
 */
Datum
pgraft_kv_range_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;

	set_key_range(&range, PG_GETARG_TEXT_PP(0), PG_GETARG_TEXT_PP(1));
	return return_range(fcinfo, &range, 2);
}

/*
 * GET PREFIX - read the keys that start with a prefix, in key order
 * Usage: SELECT * FROM pgraft.kv_get_prefix('config/');
 */
Datum
pgraft_kv_get_prefix_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;

	set_prefix_range(&range, PG_GETARG_TEXT_PP(0));
	return return_range(fcinfo, &range, 1);
}

/*
 * COUNT RANGE, COUNT PREFIX - the number of keys, without reading them
 * Usage: SELECT * FROM pgraft.kv_count_prefix('config/');
 */
Datum
pgraft_kv_count_range_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;

	set_key_range(&range, PG_GETARG_TEXT_PP(0), PG_GETARG_TEXT_PP(1));
	return return_count(fcinfo, &range, 2);
}

Datum
pgraft_kv_count_prefix_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;

	set_prefix_range(&range, PG_GETARG_TEXT_PP(0));
	return return_count(fcinfo, &range, 1);
}

/*
 * DELETE PREFIX - delete every key that starts with a prefix
 * Usage: SELECT * FROM pgraft.kv_delete_prefix('config/');
 *
 * A transaction with one operation, so it is one raft entry and at most one
 * revision.  Returns (deleted, revision), both NULL if the outcome is not
 * known.
 */
Datum
pgraft_kv_delete_prefix_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_txn_t txn;
	pgraft_kv_txn_op_t op;
	TupleDesc	tupdesc;
	Datum		values[2] = {(Datum) 0, (Datum) 0};
	bool		nulls[2] = {true, true};
	bool		succeeded = false;
	int64_t		revision = 0;
	char	   *response = NULL;

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	memset(&op, 0, sizeof(op));
	op.type = PGRAFT_KV_DELETE;
	op.key = text_to_cstring(PG_GETARG_TEXT_PP(0));
	op.key_len = strlen(op.key);
	op.span = PGRAFT_KV_SPAN_PREFIX;

	/* Too easily an unset variable to be taken as "delete everything". */
	if (op.key[0] == '\0')
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: the prefix to delete cannot be empty"),
				 errhint("To delete every key, use pgraft.kv_txn() with a delete that has \"key\": \"\" and \"from_key\": true.")));

	memset(&txn, 0, sizeof(txn));
	txn.nsuccess = 1;
	txn.success = &op;

	if (replicate_kv_txn(&txn, &succeeded, &revision, &response) == KV_OUTCOME_APPLIED)
	{
		values[0] = Int64GetDatum(pgraft_json_get_txn_deleted(response));
		values[1] = Int64GetDatum(revision);
		nulls[0] = nulls[1] = false;
	}

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}
