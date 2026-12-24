/*-------------------------------------------------------------------------
 *
 * pgraft_watch.c
 *      Watches on the key/value store: the SQL functions that read and
 *      compact its history, and the worker that announces changes with NOTIFY
 *
 * The history itself is part of the store; see pgraft_kv.c.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "access/xact.h"
#include "commands/async.h"
#include "fmgr.h"
#include "funcapi.h"
#include "lib/stringinfo.h"
#include "libpq/pqsignal.h"
#include "mb/pg_wchar.h"
#include "miscadmin.h"
#include "pgstat.h"
#include "postmaster/bgworker.h"
#include "postmaster/interrupt.h"
#include "tcop/tcopprot.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/json.h"
#include "utils/memutils.h"
#include "utils/timestamp.h"

#include "../include/pgraft_core.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_kv.h"

PG_FUNCTION_INFO_V1(pgraft_kv_watch_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_watch_range_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_watch_prefix_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_history_sql);
PG_FUNCTION_INFO_V1(pgraft_kv_compact_revision_sql);

/* The channel changes are announced on */
#define PGRAFT_NOTIFY_CHANNEL		"pgraft_kv"

/* Most events the notify worker reads, and so announces, at a time */
#define PGRAFT_NOTIFY_BATCH			1000

/* How long it sleeps at most, so that it notices a reload */
#define PGRAFT_NOTIFY_NAP_MS		10000

/*
 * Return the events of a range as rows.  The arguments from argno on are the
 * ones the watch functions have in common: after_revision, max_events,
 * wait_ms and progress.
 */
static Datum
return_events(FunctionCallInfo fcinfo, const pgraft_kv_range_t *range, int argno)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	int64_t		after_revision = PG_GETARG_INT64(argno);
	int32		wait_ms = PG_GETARG_INT32(argno + 2);
	bool		progress = PG_GETARG_BOOL(argno + 3);
	pgraft_kv_event_options_t options;
	pgraft_kv_event_result_t result;
	Datum		values[9];
	bool		nulls[9];
	int64_t		i;

	memset(&options, 0, sizeof(options));
	options.limit = PG_GETARG_INT64(argno + 1);
	options.want_prev = true;

	if (after_revision < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: after_revision cannot be negative")));
	if (options.limit < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: max_events cannot be negative"),
				 errhint("Pass 0 to read without a limit.")));
	if (wait_ms < -1)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: wait_ms cannot be less than -1"),
				 errhint("Pass 0 not to wait, or -1 to wait without limit.")));

	InitMaterializedSRF(fcinfo, 0);

	if (pgraft_kv_wait_events(range, after_revision, &options, wait_ms,
							  &result) == PGRAFT_KV_PAST_REVISION)
		ereport(ERROR,
				(errcode(PGRAFT_ERRCODE_COMPACTED),
				 errmsg("pgraft_kv: the changes after revision " INT64_FORMAT " have been compacted",
						after_revision),
				 errdetail("The oldest revision whose changes are still available is " INT64_FORMAT ".",
						   result.oldest_revision),
				 errhint("Read the current state, and watch from the revision that read reports.")));

	for (i = 0; i < result.nevents; i++)
	{
		pgraft_kv_event_item_t *event = &result.events[i];

		CHECK_FOR_INTERRUPTS();

		memset(values, 0, sizeof(values));
		memset(nulls, 0, sizeof(nulls));
		values[0] = Int64GetDatum(event->revision);
		values[1] = CStringGetTextDatum(event->type == PGRAFT_KV_PUT ? "put" : "delete");
		values[2] = PointerGetDatum(cstring_to_text_with_len(event->kv.key,
															 event->kv.key_len));
		if (event->kv.value != NULL)
			values[3] = PointerGetDatum(cstring_to_text_with_len(event->kv.value,
																 event->kv.value_len));
		else
			nulls[3] = true;
		values[4] = Int64GetDatum(event->kv.create_revision);
		values[5] = Int64GetDatum(event->kv.mod_revision);
		values[6] = Int64GetDatum(event->kv.version);
		if (event->has_prev)
			values[7] = PointerGetDatum(cstring_to_text_with_len(event->prev.value,
																 event->prev.value_len));
		else
			nulls[7] = true;
		values[8] = Int64GetDatum(event->prev_revision);

		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);

		/* There may be many; do not keep three copies of them. */
		pfree(DatumGetPointer(values[1]));
		pfree(DatumGetPointer(values[2]));
		pfree(event->kv.key);
		if (event->kv.value != NULL)
		{
			pfree(DatumGetPointer(values[3]));
			pfree(event->kv.value);
		}
		if (event->has_prev)
		{
			pfree(DatumGetPointer(values[7]));
			pfree(event->prev.key);
			pfree(event->prev.value);
		}
	}

	if (progress)
	{
		memset(values, 0, sizeof(values));
		memset(nulls, true, sizeof(nulls));
		values[0] = Int64GetDatum(result.revision);
		values[1] = CStringGetTextDatum("progress");
		nulls[0] = nulls[1] = false;
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
	}

	return (Datum) 0;
}

/*
 * WATCH - the changes of one key after a revision
 * Usage: SELECT * FROM pgraft.kv_watch('mykey', 12);
 */
Datum
pgraft_kv_watch_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;

	/* The first string after key is key and its terminator. */
	range.start = text_to_cstring(PG_GETARG_TEXT_PP(0));
	range.start_len = strlen(range.start);
	range.end = range.start;
	range.end_len = range.start_len + 1;

	return return_events(fcinfo, &range, 1);
}

/*
 * WATCH RANGE - the changes of the keys from start_key up to end_key
 * Usage: SELECT * FROM pgraft.kv_watch_range('a', 'b', 12);
 */
Datum
pgraft_kv_watch_range_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;
	char	   *end = text_to_cstring(PG_GETARG_TEXT_PP(1));

	/* An empty end_key leaves the end open. */
	range.start = text_to_cstring(PG_GETARG_TEXT_PP(0));
	range.start_len = strlen(range.start);
	range.end = (end[0] != '\0') ? end : NULL;
	range.end_len = strlen(end);

	return return_events(fcinfo, &range, 2);
}

/*
 * WATCH PREFIX - the changes of the keys that start with a prefix
 * Usage: SELECT * FROM pgraft.kv_watch_prefix('config/', 12, wait_ms => 5000);
 */
Datum
pgraft_kv_watch_prefix_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_range_t range;
	char	   *prefix = text_to_cstring(PG_GETARG_TEXT_PP(0));

	pgraft_kv_range_prefix(&range, prefix, strlen(prefix));
	return return_events(fcinfo, &range, 1);
}

/*
 * HISTORY - how far back the history of this node goes, and its size
 * Usage: SELECT * FROM pgraft.kv_history();
 */
Datum
pgraft_kv_history_sql(PG_FUNCTION_ARGS)
{
	pgraft_kv_history_stats_t stats;
	TupleDesc	tupdesc;
	Datum		values[4];
	bool		nulls[4] = {false, false, false, false};

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft_kv: return type must be a row type");

	pgraft_kv_get_history_stats(&stats);
	values[0] = Int64GetDatum(stats.oldest_revision);
	values[1] = Int64GetDatum(stats.revision);
	values[2] = Int64GetDatum(stats.num_events);
	values[3] = Int64GetDatum(stats.bytes);

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * COMPACT - drop the changes before a revision, on every node
 * Usage: SELECT pgraft.kv_compact(12);
 *
 * Returns true, or NULL if the outcome is not known.
 */
Datum
pgraft_kv_compact_revision_sql(PG_FUNCTION_ARGS)
{
	static uint64 call_counter = 0;
	int64_t		revision = PG_GETARG_INT64(0);
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;

	snprintf(client_id, sizeof(client_id), "pg_%d_h%llx_" UINT64_FORMAT,
			 MyProcPid, (unsigned long long) MyStartTimestamp, ++call_counter);

	/* Raises an ERROR if this is not the leader or the revision will not do. */
	(void) pgraft_kv_queue_compaction(revision, client_id);

	switch (pgraft_wait_for_command(client_id, pgraft_wait_event_kv_apply(), &cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			PG_RETURN_BOOL(true);
		case PGRAFT_WAIT_FAILED:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: the compaction failed: %s", cmd.error_message)));
			break;
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft_kv: the compaction was not confirmed within %d ms",
					pgraft_write_timeout),
			 errdetail("It may still be committed later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	PG_RETURN_NULL();
}

/*
 * The notify worker.
 *
 * The raft worker has no database connection, so it cannot run NOTIFY.  This
 * one is connected to pgraft.notify_database and follows the history like any
 * other watcher.  It sends one notification for each revision.  A
 * notification only says that there is something to read: it can be lost
 * while a session is not connected, and a session that wakes up reads the
 * changes themselves with a watch function.
 */

/* How many events, from the i-th on, have the same revision as that one */
static int64_t
count_revision_events(const pgraft_kv_event_result_t *result, int64_t i)
{
	int64_t		n = 1;

	while (i + n < result->nevents &&
		   result->events[i + n].revision == result->events[i].revision)
		n++;
	return n;
}

/*
 * Announce the events of *result, or, if there are none, only that the store
 * is at "revision", for a listener that may have missed something.
 */
static void
send_notifications(const pgraft_kv_event_result_t *result, int64_t revision)
{
	StringInfoData payload;
	int64_t		i = 0;

	SetCurrentStatementStartTimestamp();
	StartTransactionCommand();
	pgstat_report_activity(STATE_RUNNING, "sending pgraft_kv notifications");
	initStringInfo(&payload);

	if (result->nevents == 0)
	{
		appendStringInfo(&payload, "{\"revision\": " INT64_FORMAT "}", revision);
		Async_Notify(PGRAFT_NOTIFY_CHANNEL, payload.data);
	}

	while (i < result->nevents)
	{
		const pgraft_kv_event_item_t *event = &result->events[i];
		int64_t		n = count_revision_events(result, i);

		resetStringInfo(&payload);
		appendStringInfo(&payload, "{\"revision\": " INT64_FORMAT ", \"changes\": " INT64_FORMAT,
						 event->revision, n);

		/*
		 * Name the key if there is only one, which keeps the payload far
		 * below NOTIFY's limit.  A key written in a database with another
		 * encoding may not be valid text in this one.
		 */
		if (n == 1)
		{
			appendStringInfo(&payload, ", \"type\": \"%s\"",
							 event->type == PGRAFT_KV_PUT ? "put" : "delete");
			if (pg_verifymbstr(event->kv.key, (int) event->kv.key_len, true))
			{
				appendStringInfoString(&payload, ", \"key\": ");
				escape_json(&payload, event->kv.key);
			}
		}
		appendStringInfoChar(&payload, '}');
		Async_Notify(PGRAFT_NOTIFY_CHANNEL, payload.data);
		i += n;
	}

	CommitTransactionCommand();
	pgstat_report_activity(STATE_IDLE, NULL);
	pgstat_report_stat(true);
}

PGDLLEXPORT void
pgraft_notify_main(Datum main_arg)
{
	pgraft_kv_range_t everything = {"", 0, NULL, 0};
	pgraft_kv_event_options_t options;
	pgraft_kv_event_result_t result;
	MemoryContext batch_ctx;
	int64_t		sent;

	(void) main_arg;

	pqsignal(SIGTERM, die);
	pqsignal(SIGHUP, SignalHandlerForConfigReload);
	BackgroundWorkerUnblockSignals();

	BackgroundWorkerInitializeConnection(pgraft_guc_notify_database, NULL, 0);

	/* Nothing is lost with a notification that a crash takes back. */
	SetConfigOption("synchronous_commit", "off", PGC_USERSET, PGC_S_OVERRIDE);

	memset(&options, 0, sizeof(options));
	options.limit = PGRAFT_NOTIFY_BATCH;
	options.keys_only = true;

	batch_ctx = AllocSetContextCreate(TopMemoryContext, "pgraft notify",
									  ALLOCSET_DEFAULT_SIZES);

	/* What changed while no worker was running went unannounced. */
	memset(&result, 0, sizeof(result));
	sent = pgraft_kv_get_revision();
	send_notifications(&result, sent);

	ereport(LOG,
			(errmsg("pgraft: sending notifications of key/value changes in database \"%s\"",
					pgraft_guc_notify_database)));

	for (;;)
	{
		int			rc;

		CHECK_FOR_INTERRUPTS();
		if (ConfigReloadPending)
		{
			ConfigReloadPending = false;
			ProcessConfigFile(PGC_SIGHUP);
		}

		MemoryContextSwitchTo(batch_ctx);
		MemoryContextReset(batch_ctx);

		rc = pgraft_kv_wait_events(&everything, sent, &options,
								   PGRAFT_NOTIFY_NAP_MS, &result);

		if (rc != PGRAFT_KV_OK || result.store_revision < sent)
		{
			/* Too far behind, or the store was reset: start from here. */
			sent = result.store_revision;
			result.nevents = 0;
			send_notifications(&result, sent);
			continue;
		}

		if (result.nevents > 0)
			send_notifications(&result, 0);
		sent = result.revision;
	}
}

/*
 * Register the notify worker if pgraft.notify_database is set.  Only called
 * from _PG_init() while shared_preload_libraries is being processed.
 */
void
pgraft_register_notify_worker(void)
{
	BackgroundWorker worker;

	if (pgraft_guc_notify_database == NULL || pgraft_guc_notify_database[0] == '\0')
		return;

	memset(&worker, 0, sizeof(worker));
	worker.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
	/* A standby cannot send notifications, nor receive any. */
	worker.bgw_start_time = BgWorkerStart_RecoveryFinished;
	worker.bgw_restart_time = pgraft_guc_worker_restart_delay;
	snprintf(worker.bgw_library_name, BGW_MAXLEN, "pgraft");
	snprintf(worker.bgw_function_name, BGW_MAXLEN, "pgraft_notify_main");
	snprintf(worker.bgw_name, BGW_MAXLEN, "pgraft notify worker");
	snprintf(worker.bgw_type, BGW_MAXLEN, "pgraft notify");
	RegisterBackgroundWorker(&worker);
}
