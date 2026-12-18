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
#include "../include/pgraft_kv.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_json.h"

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

/* How long pgraft.kv_put()/kv_delete() wait for their entry to be applied. */
#define PGRAFT_KV_WAIT_TIMEOUT_MS	10000
#define PGRAFT_KV_WAIT_POLL_MS		10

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
replicate_kv_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value)
{
	static uint64 call_counter = 0;
	char		client_id[64];
	pgraft_command_t cmd;
	TimestampTz deadline;

	snprintf(client_id, sizeof(client_id), "pg_%d_" UINT64_FORMAT,
			 MyProcPid, ++call_counter);

	/* Raises ERROR if this node is not the leader or the queue is full. */
	if (pgraft_kv_queue_operation(op_type, key, value, client_id) != 0)
		return KV_OUTCOME_FAILED;

	deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
										   PGRAFT_KV_WAIT_TIMEOUT_MS);
	for (;;)
	{
		CHECK_FOR_INTERRUPTS();

		if (pgraft_find_command_by_client_id(client_id, &cmd))
		{
			if (cmd.status == COMMAND_STATUS_APPLIED)
				return KV_OUTCOME_APPLIED;
			if (cmd.status == COMMAND_STATUS_FAILED)
			{
				ereport(WARNING,
						(errmsg("pgraft_kv: operation on key \"%s\" failed: %s",
								key, cmd.error_message)));
				return KV_OUTCOME_FAILED;
			}
		}

		if (GetCurrentTimestamp() >= deadline)
		{
			ereport(WARNING,
					(errmsg("pgraft_kv: operation on key \"%s\" was not confirmed within %d ms",
							key, PGRAFT_KV_WAIT_TIMEOUT_MS),
					 errdetail("It may still be committed later."),
					 errhint("Check pgraft.command_status for client_id \"%s\".",
							 client_id)));
			return KV_OUTCOME_UNKNOWN;
		}

		(void) WaitLatch(MyLatch,
						 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
						 PGRAFT_KV_WAIT_POLL_MS,
						 PG_WAIT_EXTENSION);
		ResetLatch(MyLatch);
	}
}

/*
 * PUT operation - store a key/value pair
 * Usage: SELECT pgraft.kv_put('mykey', 'myvalue');
 */
Datum
pgraft_kv_put_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	text *value_text;
	char *key;
	char *value;
	kv_outcome outcome;
	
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
	
	if (strlen(key) >= 256) {
		elog(WARNING, "pgraft_kv: key too long (max 255 characters, got %zu)", strlen(key));
		PG_RETURN_BOOL(false);
	}
	
	if (strlen(value) >= 1024) {
		elog(WARNING, "pgraft_kv: value too long (max 1023 characters, got %zu)", strlen(value));
		PG_RETURN_BOOL(false);
	}
	
	/* Check for invalid characters in key */
	if (strpbrk(key, "\r\n\t")) {
		elog(WARNING, "pgraft_kv: key contains invalid characters (null, newline, tab, or carriage return)");
		PG_RETURN_BOOL(false);
	}
	
	/* Replicate the operation */
	outcome = replicate_kv_operation(PGRAFT_KV_PUT, key, value);
	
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
 */
Datum
pgraft_kv_get_sql(PG_FUNCTION_ARGS)
{
	text *key_text;
	char *key;
	char value[1024];
	int64_t version;
	int result;
	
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
	
	/* Get the value */
	result = pgraft_kv_get(key, value, sizeof(value), &version);
	
	pfree(key);
	
	if (result == 0) {
		PG_RETURN_TEXT_P(cstring_to_text(value));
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
	
	if (strlen(key) >= 256) {
		elog(WARNING, "pgraft_kv: key too long (max 255 characters, got %zu)", strlen(key));
		PG_RETURN_BOOL(false);
	}
	
	/* Check for invalid characters in key */
	if (strpbrk(key, "\r\n\t")) {
		elog(WARNING, "pgraft_kv: key contains invalid characters (null, newline, tab, or carriage return)");
		PG_RETURN_BOOL(false);
	}
	
	/* Replicate the operation */
	outcome = replicate_kv_operation(PGRAFT_KV_DELETE, key, NULL);
	
	pfree(key);
	
	/* NULL: queued, but the outcome is not known yet */
	if (outcome == KV_OUTCOME_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == KV_OUTCOME_APPLIED);
}

/*
 * EXISTS operation - check if key exists
 * Usage: SELECT pgraft.kv_exists('mykey');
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
	
	/* Check existence */
	exists = pgraft_kv_exists(key);
	
	pfree(key);
	
	PG_RETURN_BOOL(exists);
}

/*
 * LIST_KEYS operation - list all keys as JSON array
 * Usage: SELECT pgraft.kv_list_keys();
 */
Datum
pgraft_kv_list_keys_sql(PG_FUNCTION_ARGS)
{
	char keys_json[8192];
	
	elog(DEBUG1, "pgraft_kv: LIST_KEYS operation");
	
	/* Get keys as JSON */
	pgraft_kv_list_keys(keys_json, sizeof(keys_json));
	
	PG_RETURN_TEXT_P(cstring_to_text(keys_json));
}

/*
 * Get key/value store statistics as JSON
 * Usage: SELECT pgraft.kv_stats();
 */
Datum
pgraft_kv_stats_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_store_t stats;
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
	pgraft_kv_store_t *store_copy;
	TupleDesc tupdesc;
	Datum values[8];
	bool nulls[8] = {false};
	HeapTuple tuple;
	int active_entries = 0, deleted_entries = 0;

	/*
	 * Take a consistent, locked snapshot of the store rather than reading the
	 * live shared-memory struct field-by-field, which could otherwise observe
	 * torn counters or a num_entries that races with a concurrent writer.
	 */
	store_copy = (pgraft_kv_store_t *) palloc(sizeof(pgraft_kv_store_t));
	if (pgraft_kv_get_stats(store_copy) != 0) {
		pfree(store_copy);
		elog(ERROR, "pgraft_kv: key/value store not initialized");
		PG_RETURN_NULL();
	}

	/* Build tuple descriptor */
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	/* Calculate active vs deleted entries */
	for (int i = 0; i < store_copy->num_entries; i++) {
		if (store_copy->entries[i].deleted)
			deleted_entries++;
		else
			active_entries++;
	}

	/* Prepare values */
	values[0] = Int32GetDatum(store_copy->num_entries);
	values[1] = Int64GetDatum(store_copy->total_operations);
	values[2] = Int64GetDatum(store_copy->last_applied_index);
	values[3] = Int64GetDatum(store_copy->puts);
	values[4] = Int64GetDatum(store_copy->deletes);
	values[5] = Int64GetDatum(store_copy->gets);
	values[6] = Int32GetDatum(active_entries);
	values[7] = Int32GetDatum(deleted_entries);

	/* Build and return tuple */
	tuple = heap_form_tuple(tupdesc, values, nulls);
	pfree(store_copy);
	PG_RETURN_DATUM(HeapTupleGetDatum(tuple));
}

/*
 * COMPACT operation - remove deleted entries and optimize storage
 * Usage: SELECT pgraft.kv_compact();
 */
Datum
pgraft_kv_compact_sql(PG_FUNCTION_ARGS)
{
	elog(DEBUG1, "pgraft_kv: COMPACT operation");
	
	/* Perform compaction */
	pgraft_kv_compact();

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