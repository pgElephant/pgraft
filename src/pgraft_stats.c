/*-------------------------------------------------------------------------
 *
 * pgraft_stats.c
 *      Cumulative raft and replication statistics
 *
 * The counters are kept by the Go layer, which lives in the background
 * worker.  The worker fetches them about twice a second and adds what is new
 * to totals in shared memory, where any backend can read them.  Keeping the
 * totals outside the Go layer means they survive a restart of the worker and
 * can be reset from SQL without a call into Go.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "access/htup_details.h"
#include "fmgr.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/builtins.h"
#include "utils/timestamp.h"
#include "utils/tuplestore.h"

#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_stats.h"

/* Totals since the last reset, and the peers as last reported. */
typedef struct pgraft_stats_shared
{
	slock_t		mutex;

	TimestampTz reset_time;

	uint64		proposals;
	uint64		proposals_failed;
	uint64		entries_committed;
	uint64		entries_applied;
	uint64		leader_changes;
	uint64		elections;
	uint64		snapshots_sent;
	uint64		snapshots_received;
	uint64		peer_send_failures;
	uint64		commits_timed;
	uint64		commit_time_us;
	uint64		apply_time_us;

	/* Not cumulative: replaced at every collection, untouched by a reset. */
	uint64		last_index;
	int			num_peers;
	pgraft_go_peer_stats peers[PGRAFT_STATS_MAX_PEERS];
}			pgraft_stats_shared;

static pgraft_stats_shared *g_stats = NULL;

/*
 * Entries this process has applied, and the time they waited, for GET
 * /metrics.  Unlike the totals above these are never reset.
 */
static uint64 worker_entries_applied = 0;
static uint64 worker_apply_time_us = 0;

PG_FUNCTION_INFO_V1(pgraft_get_stats);
PG_FUNCTION_INFO_V1(pgraft_get_peer_stats);
PG_FUNCTION_INFO_V1(pgraft_stats_reset);

Size
pgraft_stats_shmem_size(void)
{
	return MAXALIGN(sizeof(pgraft_stats_shared));
}

/*
 * Create or attach to the statistics.  Called from the shmem startup hook
 * with AddinShmemInitLock held.
 */
void
pgraft_stats_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	g_stats = (pgraft_stats_shared *) ShmemInitStruct("pgraft_stats",
													  pgraft_stats_shmem_size(),
													  &found);
	if (!found)
	{
		memset(g_stats, 0, sizeof(pgraft_stats_shared));
		SpinLockInit(&g_stats->mutex);
		g_stats->reset_time = GetCurrentTimestamp();
	}
}

static pgraft_stats_shared *
pgraft_stats_get(void)
{
	if (g_stats == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft shared memory is not initialized"),
				 errhint("pgraft must be listed in shared_preload_libraries.")));

	return g_stats;
}

/*
 * What a counter gained since it was last read.  The Go layer's counters
 * only grow; one that is lower than before belongs to a Go layer that was
 * started again, so all of it is new.
 */
static inline uint64
counter_delta(unsigned long long cur, unsigned long long prev)
{
	return (cur >= prev) ? (uint64) (cur - prev) : (uint64) cur;
}

/*
 * Tell the Go layer what GET /metrics shows of the store, so that a request
 * need not wait for the worker.
 */
static void
pgraft_stats_report_store(void)
{
	pgraft_client_store_report report;

	memset(&report, 0, sizeof(report));
	pgraft_kv_get_report(&report);
	report.entries_applied = worker_entries_applied;
	report.apply_time_us = worker_apply_time_us;
	pgraft_go_client_report(&report);
}

void
pgraft_stats_collect(void)
{
	static pgraft_go_stats prev;
	static pgraft_go_stats cur;
	pgraft_stats_shared *stats = g_stats;
	int			npeers;

	if (stats == NULL)
		return;

	memset(&cur, 0, sizeof(cur));
	if (pgraft_go_get_stats(&cur) != 0)
	{
		/* Raft is not running: there is no leader's view to show. */
		SpinLockAcquire(&stats->mutex);
		stats->num_peers = 0;
		SpinLockRelease(&stats->mutex);
		return;
	}

	npeers = cur.num_peers;
	if (npeers < 0)
		npeers = 0;
	if (npeers > PGRAFT_STATS_MAX_PEERS)
		npeers = PGRAFT_STATS_MAX_PEERS;

	SpinLockAcquire(&stats->mutex);
	stats->proposals += counter_delta(cur.proposals, prev.proposals);
	stats->proposals_failed += counter_delta(cur.proposals_failed, prev.proposals_failed);
	stats->entries_committed += counter_delta(cur.entries_committed, prev.entries_committed);
	stats->leader_changes += counter_delta(cur.leader_changes, prev.leader_changes);
	stats->elections += counter_delta(cur.elections, prev.elections);
	stats->snapshots_sent += counter_delta(cur.snapshots_sent, prev.snapshots_sent);
	stats->snapshots_received += counter_delta(cur.snapshots_received, prev.snapshots_received);
	stats->peer_send_failures += counter_delta(cur.peer_send_failures, prev.peer_send_failures);
	stats->commits_timed += counter_delta(cur.commits_timed, prev.commits_timed);
	stats->commit_time_us += counter_delta(cur.commit_time_us, prev.commit_time_us);
	stats->last_index = (uint64) cur.last_index;
	stats->num_peers = npeers;
	if (npeers > 0)
		memcpy(stats->peers, cur.peers, npeers * sizeof(pgraft_go_peer_stats));
	SpinLockRelease(&stats->mutex);

	/* These are shown by pgraft.get_cluster_status(), which is never reset. */
	pgraft_core_count_activity((int64) counter_delta(cur.messages, prev.messages),
							   (int64) counter_delta(cur.heartbeats_sent, prev.heartbeats_sent),
							   (int64) counter_delta(cur.elections, prev.elections));

	prev = cur;

	pgraft_stats_report_store();
}

void
pgraft_stats_count_applied(int64 enqueued_at)
{
	pgraft_stats_shared *stats = g_stats;
	int64		elapsed = 0;

	if (stats == NULL)
		return;

	if (enqueued_at > 0)
	{
		elapsed = (int64) GetCurrentTimestamp() - enqueued_at;
		if (elapsed < 0)
			elapsed = 0;		/* the clock was set back */
	}

	worker_entries_applied++;
	worker_apply_time_us += (uint64) elapsed;

	SpinLockAcquire(&stats->mutex);
	stats->entries_applied++;
	stats->apply_time_us += (uint64) elapsed;
	SpinLockRelease(&stats->mutex);
}

/*
 * pgraft.get_stats()
 *
 * Totals since the last pgraft.stats_reset(), or since the server started.
 */
Datum
pgraft_get_stats(PG_FUNCTION_ARGS)
{
	pgraft_stats_shared *stats = pgraft_stats_get();
	pgraft_stats_shared snap;
	TupleDesc	tupdesc;
	Datum		values[13];
	bool		nulls[13];

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	tupdesc = BlessTupleDesc(tupdesc);

	/* Copy the counters only; the peers are not needed here. */
	SpinLockAcquire(&stats->mutex);
	memcpy(&snap, stats, offsetof(pgraft_stats_shared, last_index));
	SpinLockRelease(&stats->mutex);

	memset(nulls, 0, sizeof(nulls));
	values[0] = Int64GetDatum((int64) snap.proposals);
	values[1] = Int64GetDatum((int64) snap.proposals_failed);
	values[2] = Int64GetDatum((int64) snap.entries_committed);
	values[3] = Int64GetDatum((int64) snap.entries_applied);
	values[4] = Int64GetDatum((int64) snap.leader_changes);
	values[5] = Int64GetDatum((int64) snap.elections);
	values[6] = Int64GetDatum((int64) snap.snapshots_sent);
	values[7] = Int64GetDatum((int64) snap.snapshots_received);
	values[8] = Int64GetDatum((int64) snap.peer_send_failures);
	values[9] = Int64GetDatum((int64) snap.commits_timed);
	values[10] = Float8GetDatum((double) snap.commit_time_us / 1000.0);
	values[11] = Float8GetDatum((double) snap.apply_time_us / 1000.0);
	values[12] = TimestampTzGetDatum(snap.reset_time);

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

static const char *
peer_state_name(int state)
{
	switch (state)
	{
		case PGRAFT_PEER_STATE_PROBE:
			return "probe";
		case PGRAFT_PEER_STATE_REPLICATE:
			return "replicate";
		case PGRAFT_PEER_STATE_SNAPSHOT:
			return "snapshot";
	}
	return "unknown";
}

/*
 * pgraft.get_peer_stats()
 *
 * One row for every other member, as the leader sees it.  Only the leader
 * tracks its peers, so any other node returns no rows.
 */
Datum
pgraft_get_peer_stats(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	pgraft_stats_shared *stats = pgraft_stats_get();
	pgraft_go_peer_stats peers[PGRAFT_STATS_MAX_PEERS];
	uint64		last_index;
	int			npeers;
	int			i;

	InitMaterializedSRF(fcinfo, 0);

	SpinLockAcquire(&stats->mutex);
	last_index = stats->last_index;
	npeers = stats->num_peers;
	if (npeers > 0)
		memcpy(peers, stats->peers, npeers * sizeof(pgraft_go_peer_stats));
	SpinLockRelease(&stats->mutex);

	for (i = 0; i < npeers; i++)
	{
		pgraft_go_peer_stats *peer = &peers[i];
		Datum		values[10];
		bool		nulls[10];

		memset(nulls, 0, sizeof(nulls));
		values[0] = Int64GetDatum((int64) peer->node_id);
		values[1] = CStringGetTextDatum(peer_state_name(peer->state));
		values[2] = Int64GetDatum((int64) peer->match_index);
		values[3] = Int64GetDatum((int64) peer->next_index);
		values[4] = Int64GetDatum(last_index > peer->match_index ?
								  (int64) (last_index - peer->match_index) : 0);
		if (peer->last_contact_ms >= 0)
			values[5] = Int64GetDatum((int64) peer->last_contact_ms);
		else
			nulls[5] = true;
		values[6] = BoolGetDatum(peer->active != 0);
		values[7] = BoolGetDatum(peer->is_learner != 0);
		values[8] = Int32GetDatum(peer->oldest_version);
		values[9] = Int32GetDatum(peer->latest_version);
		nulls[8] = nulls[9] = (peer->latest_version == 0);

		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
	}

	return (Datum) 0;
}

/*
 * pgraft.stats_reset()
 *
 * Zero the totals on this node.  What the leader knows of its peers is not
 * a total and stays.
 */
Datum
pgraft_stats_reset(PG_FUNCTION_ARGS)
{
	pgraft_stats_shared *stats = pgraft_stats_get();
	TimestampTz now = GetCurrentTimestamp();

	SpinLockAcquire(&stats->mutex);
	stats->proposals = 0;
	stats->proposals_failed = 0;
	stats->entries_committed = 0;
	stats->entries_applied = 0;
	stats->leader_changes = 0;
	stats->elections = 0;
	stats->snapshots_sent = 0;
	stats->snapshots_received = 0;
	stats->peer_send_failures = 0;
	stats->commits_timed = 0;
	stats->commit_time_us = 0;
	stats->apply_time_us = 0;
	stats->reset_time = now;
	SpinLockRelease(&stats->mutex);

	PG_RETURN_VOID();
}
