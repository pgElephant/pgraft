/*-------------------------------------------------------------------------
 *
 * pgraft_read.c
 *      Consistent (linearizable) reads of the key/value store
 *
 * A read of this node's store can miss writes that the cluster has already
 * committed.  A consistent read first obtains a read index: the leader's
 * commit index, which the leader hands out only after a majority of the
 * voters has confirmed that it still is the leader.  Once this node has
 * applied the log up to that index, its store holds every write that was
 * committed before the read began.
 *
 * The raft side is readIndexer in pgraft_go.go.  This file is the backend's
 * side and the shared memory between the two.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"
#include "miscadmin.h"
#include "storage/latch.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "utils/timestamp.h"
#include "utils/wait_event.h"

#include "../include/pgraft_core.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_read.h"

/* Set by the shmem startup hook. */
static pgraft_read_state_t *g_read_state = NULL;

/*
 * How long a waiting backend sleeps between two looks.  A round takes about
 * as long as a message to the other nodes and back, so look often at first.
 */
#define PGRAFT_READ_POLL_MIN_MS		1
#define PGRAFT_READ_POLL_MAX_MS		10
#define PGRAFT_READ_POLL_QUICK		20	/* looks before slowing down */

Size
pgraft_read_shmem_size(void)
{
	return MAXALIGN(sizeof(pgraft_read_state_t));
}

void
pgraft_read_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	g_read_state = (pgraft_read_state_t *)
		ShmemInitStruct("pgraft_read_state", sizeof(pgraft_read_state_t), &found);
	if (!found)
	{
		pg_atomic_init_u64(&g_read_state->requested, 0);
		pg_atomic_init_u64(&g_read_state->served, 0);
		pg_atomic_init_u64(&g_read_state->index, 0);
	}
}

/*
 * EXPORTED FOR GO.  Runs on a Go thread: must not log, lock or allocate.
 */
PGDLLEXPORT unsigned long long
pgraft_read_requested_from_go(void)
{
	if (g_read_state == NULL)
		return 0;
	return (unsigned long long) pg_atomic_read_u64(&g_read_state->requested);
}

/*
 * EXPORTED FOR GO.  Runs on a Go thread: must not log, lock or allocate.
 * Only the goroutine that runs the rounds calls it.
 */
PGDLLEXPORT void
pgraft_read_served_from_go(unsigned long long served, unsigned long long read_index)
{
	if (g_read_state == NULL)
		return;

	/* A backend that sees the number must see the index that goes with it. */
	pg_atomic_write_u64(&g_read_state->index, (uint64) read_index);
	pg_write_barrier();
	pg_atomic_write_u64(&g_read_state->served, (uint64) served);
}

static uint32
pgraft_wait_event_consistent_read(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftConsistentRead");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

/*
 * Raise the error for a consistent read that ran out of time.  read_index is
 * 0 if no read index was obtained.
 */
static void
pgraft_consistent_read_timed_out(uint64 read_index)
{
	int64_t		leader_id;

	if (read_index > 0)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft: consistent read failed: this node did not catch up within %d ms",
						pgraft_write_timeout),
				 errdetail("The read needs the raft log applied up to index " UINT64_FORMAT ", and this node is at " UINT64_FORMAT ".",
						   read_index, (uint64) pgraft_kv_get_log_position())));

	leader_id = pgraft_core_get_leader_id();
	ereport(ERROR,
			(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
			 errmsg("pgraft: consistent read failed: no leader confirmed it within %d ms",
					pgraft_write_timeout),
			 leader_id > 0 ?
			 errdetail("The last known leader is node %lld, but it did not answer or could not reach a majority of the voting members.",
					   (long long) leader_id) :
			 errdetail("This node knows of no leader."),
			 errhint("A read that is not consistent returns what this node has applied, which may be out of date.")));
}

void
pgraft_wait_for_consistent_read(void)
{
	pgraft_worker_state_t *worker = pgraft_worker_get_state();
	TimestampTz deadline = 0;
	uint64		ticket = 0;
	uint64		read_index = 0;
	bool		have_index = false;
	int			looks;

	if (pgraft_write_timeout > 0)
		deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
											   pgraft_write_timeout);

	for (looks = 0;; looks++)
	{
		long		sleep_ms;

		CHECK_FOR_INTERRUPTS();

		/* Without the worker nobody answers, so do not wait for a timeout. */
		if (worker->status != WORKER_STATUS_RUNNING)
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft: consistent read failed: raft is not running on this node"),
					 errhint("Check the server log for messages from the pgraft worker.")));

		/* A full barrier, so nothing read below is older than the request. */
		if (ticket == 0)
			ticket = pg_atomic_fetch_add_u64(&g_read_state->requested, 1) + 1;

		if (!have_index &&
			pg_atomic_read_u64(&g_read_state->served) >= ticket)
		{
			pg_read_barrier();
			read_index = pg_atomic_read_u64(&g_read_state->index);
			have_index = true;
		}

		/*
		 * The store's own applied index will not do here: it moves only with
		 * key/value entries, and the read index may be that of a membership
		 * change or of the empty entry a new leader starts its term with.
		 */
		if (have_index && (uint64) pgraft_kv_get_log_position() >= read_index)
			return;

		sleep_ms = (looks < PGRAFT_READ_POLL_QUICK) ?
			PGRAFT_READ_POLL_MIN_MS : PGRAFT_READ_POLL_MAX_MS;
		if (deadline != 0)
		{
			TimestampTz now = GetCurrentTimestamp();

			if (now >= deadline)
				pgraft_consistent_read_timed_out(read_index);
			sleep_ms = Min(sleep_ms, (long) ((deadline - now + 999) / 1000));
		}

		/* A cancel or termination request sets the latch. */
		(void) WaitLatch(MyLatch,
						 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
						 sleep_ms,
						 pgraft_wait_event_consistent_read());
		ResetLatch(MyLatch);
	}
}
