/*-------------------------------------------------------------------------
 *
 * pgraft_lease.c
 *      Leases: SQL functions and the requests they make to the Go layer
 *
 * Granting and revoking a lease are writes like any other: a raft entry that
 * every node applies to its store (pgraft_kv.c).  How much of a lease is left
 * is not in the store.  Only the leader knows that, in the Go layer
 * (lease.go), so a keepalive is a question to the Go layer of the leader.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "catalog/pg_type.h"
#include "fmgr.h"
#include "funcapi.h"
#include "mb/pg_wchar.h"
#include "miscadmin.h"
#include "storage/ipc.h"
#include "storage/latch.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "utils/timestamp.h"
#include "utils/tuplestore.h"
#include "utils/wait_event.h"

#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_lease.h"

PG_FUNCTION_INFO_V1(pgraft_lease_grant_sql);
PG_FUNCTION_INFO_V1(pgraft_lease_keepalive_sql);
PG_FUNCTION_INFO_V1(pgraft_lease_revoke_sql);
PG_FUNCTION_INFO_V1(pgraft_lease_time_to_live_sql);
PG_FUNCTION_INFO_V1(pgraft_lease_list_sql);

/* Set by the shmem startup hook. */
static pgraft_lease_state_t *g_lease_state = NULL;

/*
 * How long a waiting backend sleeps between two looks: a keepalive takes
 * about as long as a message to the other nodes and back.
 */
#define PGRAFT_LEASE_POLL_MIN_MS	1
#define PGRAFT_LEASE_POLL_MAX_MS	10
#define PGRAFT_LEASE_POLL_QUICK		20	/* looks before slowing down */

/* Bound on one request when pgraft.write_timeout is 0; it is then repeated. */
#define PGRAFT_LEASE_REQUEST_MS		10000

Size
pgraft_lease_shmem_size(void)
{
	return MAXALIGN(sizeof(pgraft_lease_state_t));
}

void
pgraft_lease_init_shared_memory(void)
{
	bool		found;
	int			i;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	g_lease_state = (pgraft_lease_state_t *)
		ShmemInitStruct("pgraft_lease_state", sizeof(pgraft_lease_state_t), &found);
	if (!found)
	{
		memset(g_lease_state, 0, sizeof(pgraft_lease_state_t));
		pg_atomic_init_u64(&g_lease_state->requested, 0);
		for (i = 0; i < PGRAFT_LEASE_SLOTS; i++)
			pg_atomic_init_u32(&g_lease_state->slots[i].state,
							   PGRAFT_LEASE_SLOT_FREE);
	}
}

/* Move a slot from one state to another, unless it is not in the first. */
static bool
pgraft_lease_slot_move(pgraft_lease_slot_t *slot, uint32 from, uint32 to)
{
	/* A full barrier, so what was written before is seen with the state. */
	return pg_atomic_compare_exchange_u32(&slot->state, &from, to);
}

/*
 * EXPORTED FOR GO.  Runs on a Go thread: must not log, lock or allocate.
 */
PGDLLEXPORT unsigned long long
pgraft_lease_requested_from_go(void)
{
	if (g_lease_state == NULL)
		return 0;
	return (unsigned long long) pg_atomic_read_u64(&g_lease_state->requested);
}

/*
 * EXPORTED FOR GO.  Runs on a Go thread: must not log, lock or allocate.
 */
PGDLLEXPORT int
pgraft_lease_take_from_go(pgraft_lease_request *req)
{
	int			i;

	if (g_lease_state == NULL)
		return 0;

	for (i = 0; i < PGRAFT_LEASE_SLOTS; i++)
	{
		pgraft_lease_slot_t *slot = &g_lease_state->slots[i];

		if (pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_REQUESTED,
								   PGRAFT_LEASE_SLOT_TAKEN))
		{
			req->slot = i;
			req->op = slot->op;
			req->lease_id = (long long) slot->lease_id;
			req->timeout_ms = slot->timeout_ms;
			return 1;
		}
	}
	return 0;
}

/*
 * EXPORTED FOR GO.  Runs on a Go thread: must not log, lock or allocate.
 */
PGDLLEXPORT void
pgraft_lease_answer_from_go(int slotno, int status, long long value)
{
	pgraft_lease_slot_t *slot = &g_lease_state->slots[slotno];

	slot->status = status;
	slot->value = (int64) value;
	if (!pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_TAKEN,
								PGRAFT_LEASE_SLOT_DONE))
		(void) pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_ABANDONED,
									  PGRAFT_LEASE_SLOT_FREE);
}

void
pgraft_lease_requests_attach(void)
{
	int			i;

	for (i = 0; i < PGRAFT_LEASE_SLOTS; i++)
	{
		uint32		state = pg_atomic_read_u32(&g_lease_state->slots[i].state);

		if (state == PGRAFT_LEASE_SLOT_TAKEN || state == PGRAFT_LEASE_SLOT_ABANDONED)
			pgraft_lease_answer_from_go(i, PGRAFT_LEASE_UNCONFIRMED, 0);
	}
}

void
pgraft_lease_load(void)
{
	pgraft_kv_lease_t *leases;
	pgraft_go_lease *list;
	int64_t		nleases;
	int64_t		i;

	leases = pgraft_kv_lease_list(NULL, 0, &nleases);
	list = palloc_extended((Size) Max(nleases, 1) * sizeof(pgraft_go_lease),
						   MCXT_ALLOC_HUGE);
	for (i = 0; i < nleases; i++)
	{
		list[i].lease_id = (long long) leases[i].lease_id;
		list[i].ttl = (long long) leases[i].ttl;
		list[i].grant_index = (unsigned long long) leases[i].grant_index;
	}
	pgraft_go_lease_load(list, (size_t) nleases);
	pfree(list);
	pfree(leases);
}

static uint32
pgraft_wait_event_lease(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftLease");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

/* Give up a slot, whatever has become of the request in it. */
static void
pgraft_lease_release_slot(int code, Datum arg)
{
	pgraft_lease_slot_t *slot = &g_lease_state->slots[DatumGetInt32(arg)];

	(void) code;

	/* In the order in which the Go layer could be changing it meanwhile */
	if (pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_REQUESTED,
							   PGRAFT_LEASE_SLOT_FREE) ||
		pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_TAKEN,
							   PGRAFT_LEASE_SLOT_ABANDONED))
		return;
	pg_atomic_write_u32(&slot->state, PGRAFT_LEASE_SLOT_FREE);
}

/*
 * Sleep between two looks.  Returns false once deadline, if not 0, has
 * passed.  Raises an ERROR for a cancel request or if raft is not running.
 */
static bool
pgraft_lease_nap(int looks, TimestampTz deadline)
{
	long		sleep_ms = (looks < PGRAFT_LEASE_POLL_QUICK) ?
		PGRAFT_LEASE_POLL_MIN_MS : PGRAFT_LEASE_POLL_MAX_MS;

	CHECK_FOR_INTERRUPTS();
	if (pgraft_worker_get_state()->status != WORKER_STATUS_RUNNING)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft: raft is not running on this node"),
				 errhint("Check the server log for messages from the pgraft worker.")));
	if (deadline != 0 && GetCurrentTimestamp() >= deadline)
		return false;

	(void) WaitLatch(MyLatch,
					 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
					 sleep_ms, pgraft_wait_event_lease());
	ResetLatch(MyLatch);
	return true;
}

/* Claim a free slot.  Returns its number, or -1 if there is none in time. */
static int
pgraft_lease_claim_slot(TimestampTz deadline)
{
	int			looks;
	int			i;

	for (looks = 0;; looks++)
	{
		for (i = 0; i < PGRAFT_LEASE_SLOTS; i++)
		{
			if (pgraft_lease_slot_move(&g_lease_state->slots[i],
									   PGRAFT_LEASE_SLOT_FREE,
									   PGRAFT_LEASE_SLOT_CLAIMED))
				return i;
		}
		if (!pgraft_lease_nap(looks, deadline))
			return -1;
	}
}

/* Make the request in a claimed slot and wait for the answer. */
static int
pgraft_lease_wait_answer(pgraft_lease_slot_t *slot, int op, int64 lease_id,
						 TimestampTz deadline, int64 *value)
{
	int			looks;

	slot->op = op;
	slot->lease_id = lease_id;
	slot->timeout_ms = (pgraft_write_timeout > 0) ? pgraft_write_timeout :
		PGRAFT_LEASE_REQUEST_MS;
	(void) pgraft_lease_slot_move(slot, PGRAFT_LEASE_SLOT_CLAIMED,
								  PGRAFT_LEASE_SLOT_REQUESTED);
	pg_atomic_fetch_add_u64(&g_lease_state->requested, 1);

	for (looks = 0;; looks++)
	{
		if (pg_atomic_read_u32(&slot->state) == PGRAFT_LEASE_SLOT_DONE)
		{
			pg_read_barrier();
			*value = slot->value;
			return slot->status;
		}
		if (!pgraft_lease_nap(looks, deadline))
			return PGRAFT_LEASE_UNCONFIRMED;
	}
}

/*
 * Ask the Go layer about a lease and wait for the answer, for as long as
 * pgraft.write_timeout allows.  Returns a PGRAFT_LEASE_* status; with
 * PGRAFT_LEASE_OK the answer is in *value.
 */
static int
pgraft_lease_ask(int op, int64 lease_id, int64 *value)
{
	volatile int status = PGRAFT_LEASE_UNCONFIRMED;
	const TimestampTz deadline = (pgraft_write_timeout > 0) ?
		TimestampTzPlusMilliseconds(GetCurrentTimestamp(), pgraft_write_timeout) : 0;
	const int	slotno = pgraft_lease_claim_slot(deadline);

	if (slotno < 0)
		return PGRAFT_LEASE_UNCONFIRMED;

	/* On any way out the slot must be given back, or it would be lost. */
	PG_ENSURE_ERROR_CLEANUP(pgraft_lease_release_slot, Int32GetDatum(slotno));
	{
		status = pgraft_lease_wait_answer(&g_lease_state->slots[slotno], op,
										  lease_id, deadline, value);
	}
	PG_END_ENSURE_ERROR_CLEANUP(pgraft_lease_release_slot, Int32GetDatum(slotno));
	pgraft_lease_release_slot(0, Int32GetDatum(slotno));

	return status;
}

static void
pgraft_lease_check_id(int64 lease_id)
{
	if (lease_id <= 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: lease ID must be positive")));
}

/*
 * Replicate the grant or the revoke of a lease and wait for the outcome.
 * cmd->error_message says why it failed.
 */
static pgraft_wait_result
pgraft_lease_replicate(COMMAND_TYPE cmd_type, int64 lease_id, int64 ttl,
					   char *client_id, pgraft_command_t *cmd)
{
	pgraft_kv_make_client_id(client_id);
	pgraft_kv_queue_lease(cmd_type, lease_id, ttl, client_id);
	return pgraft_wait_for_command(client_id, pgraft_wait_event_kv_apply(), cmd);
}

/*
 * Shortest time to live granted, in seconds.  As in etcd it is one and a half
 * election timeouts: a client could not keep a shorter lease alive across an
 * ordinary change of leader.
 */
static int64
pgraft_lease_min_ttl(void)
{
	return ((int64) pgraft_guc_election_timeout * 3 + 1999) / 2000;
}

/*
 * Grant a lease and return its ID.
 * Usage: SELECT pgraft.lease_grant(30);
 *        SELECT pgraft.lease_grant(30, 1234);
 */
Datum
pgraft_lease_grant_sql(PG_FUNCTION_ARGS)
{
	int64		ttl = PG_GETARG_INT64(0);
	int64		lease_id = PG_GETARG_INT64(1);
	int64		min_ttl = pgraft_lease_min_ttl();
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;

	if (ttl <= 0 || ttl > PGRAFT_KV_MAX_LEASE_TTL)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: time to live must be between 1 and " INT64_FORMAT " seconds",
						PGRAFT_KV_MAX_LEASE_TTL)));
	if (lease_id < 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: lease ID must not be negative"),
				 errhint("Use 0, or leave it out, to have one chosen.")));

	pgraft_kv_check_leader();

	if (ttl < min_ttl)
	{
		ereport(NOTICE,
				(errmsg("pgraft_kv: time to live raised from " INT64_FORMAT " to " INT64_FORMAT " seconds",
						ttl, min_ttl),
				 errdetail("The shortest is one and a half times pgraft.election_timeout.")));
		ttl = min_ttl;
	}

	/* Random, so that no node has to know which IDs are in use. */
	while (lease_id == 0)
	{
		if (!pg_strong_random(&lease_id, sizeof(lease_id)))
			elog(ERROR, "pgraft_kv: could not generate a lease ID");
		lease_id &= PG_INT64_MAX;
	}

	switch (pgraft_lease_replicate(COMMAND_LEASE_GRANT, lease_id, ttl,
								   client_id, &cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			break;
		case PGRAFT_WAIT_FAILED:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: lease not granted: %s", cmd.error_message)));
			break;
		case PGRAFT_WAIT_TIMED_OUT:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: lease " INT64_FORMAT " was not confirmed within %d ms",
							lease_id, pgraft_write_timeout),
					 errdetail("It may still be granted later, and then expires if it is not kept alive."),
					 errhint("Check pgraft.command_status for client_id \"%s\".",
							 client_id)));
			break;
	}

	PG_RETURN_INT64(lease_id);
}

/*
 * Start a lease's time to live again.  Returns the time to live, or 0 if the
 * lease does not exist (any more).
 * Usage: SELECT pgraft.lease_keepalive(1234);
 */
Datum
pgraft_lease_keepalive_sql(PG_FUNCTION_ARGS)
{
	int64		lease_id = PG_GETARG_INT64(0);
	int64		ttl = 0;

	pgraft_lease_check_id(lease_id);

	for (;;)
	{
		switch (pgraft_lease_ask(PGRAFT_LEASE_KEEPALIVE, lease_id, &ttl))
		{
			case PGRAFT_LEASE_OK:
				PG_RETURN_INT64(ttl);

			case PGRAFT_LEASE_NOT_LEADER:
				pgraft_kv_check_leader();

				/* Not known here yet, or it leads again in a new term */
				ereport(ERROR,
						(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
						 errmsg("pgraft_kv: the leader changed during the keepalive of lease " INT64_FORMAT,
								lease_id),
						 errhint("Try again on the current leader.")));
				break;

			default:
				/* Without a limit, go on until there is a majority again. */
				if (pgraft_write_timeout == 0)
					continue;
				ereport(ERROR,
						(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
						 errmsg("pgraft_kv: keepalive of lease " INT64_FORMAT " was not confirmed within %d ms",
								lease_id, pgraft_write_timeout),
						 errdetail("The leader could not reach a majority of the voting members.")));
				break;
		}
	}
}

/*
 * Revoke a lease, which deletes the keys attached to it.  Like kv_put(),
 * returns NULL if the outcome is not known.
 * Usage: SELECT pgraft.lease_revoke(1234);
 */
Datum
pgraft_lease_revoke_sql(PG_FUNCTION_ARGS)
{
	int64		lease_id = PG_GETARG_INT64(0);
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;

	pgraft_lease_check_id(lease_id);

	switch (pgraft_lease_replicate(COMMAND_LEASE_REVOKE, lease_id, 0,
								   client_id, &cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			PG_RETURN_BOOL(true);
		case PGRAFT_WAIT_FAILED:
			ereport(WARNING,
					(errmsg("pgraft_kv: lease not revoked: %s", cmd.error_message)));
			PG_RETURN_BOOL(false);
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft_kv: revoke of lease " INT64_FORMAT " was not confirmed within %d ms",
					lease_id, pgraft_write_timeout),
			 errdetail("It may still be committed later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	PG_RETURN_NULL();
}

/*
 * Describe a lease: the time to live granted, how much of it is left and the
 * keys attached to it.  Only the leader knows what is left; elsewhere that is
 * NULL.  Everything is NULL if this node has no such lease.
 * Usage: SELECT * FROM pgraft.lease_time_to_live(1234);
 */
Datum
pgraft_lease_time_to_live_sql(PG_FUNCTION_ARGS)
{
	int64		lease_id = PG_GETARG_INT64(0);
	pgraft_kv_lease_t lease;
	TupleDesc	tupdesc;
	Datum		values[3] = {0};
	bool		nulls[3] = {true, true, true};
	pgraft_kv_key_t *keys;
	int64		remaining = 0;

	pgraft_lease_check_id(lease_id);
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	tupdesc = BlessTupleDesc(tupdesc);

	/* Ask first: what is left must not be that of a lease granted later. */
	if (pgraft_worker_get_state()->status == WORKER_STATUS_RUNNING &&
		pgraft_lease_ask(PGRAFT_LEASE_REMAINING, lease_id, &remaining) == PGRAFT_LEASE_OK)
		nulls[1] = (remaining < 0);

	if (pgraft_kv_lease_lookup(lease_id, &lease, &keys, NULL))
	{
		Datum	   *elems;
		int64		i;

		if (lease.num_keys > (int64) (MaxAllocSize / sizeof(Datum)))
			ereport(ERROR,
					(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
					 errmsg("pgraft_kv: lease " INT64_FORMAT " has too many keys to list",
							lease_id)));
		elems = palloc(Max(lease.num_keys, 1) * sizeof(Datum));
		for (i = 0; i < lease.num_keys; i++)
			elems[i] = CStringGetTextDatum(pgraft_kv_bytes_to_text(keys[i].data, keys[i].len,
																   GetDatabaseEncoding()));

		values[0] = Int64GetDatum(lease.ttl);
		nulls[0] = false;
		values[1] = Int64GetDatum(remaining);
		values[2] = PointerGetDatum(construct_array(elems, (int) lease.num_keys,
													TEXTOID, -1, false, TYPALIGN_INT));
		nulls[2] = false;
	}
	else
		nulls[1] = true;

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * List the leases this node has.
 * Usage: SELECT * FROM pgraft.lease_list();
 */
Datum
pgraft_lease_list_sql(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	pgraft_kv_lease_t *leases;
	int64_t		nleases;
	int64_t		i;

	InitMaterializedSRF(fcinfo, 0);

	leases = pgraft_kv_lease_list(NULL, 0, &nleases);
	for (i = 0; i < nleases; i++)
	{
		Datum		values[3];
		bool		nulls[3] = {false, false, false};

		CHECK_FOR_INTERRUPTS();
		values[0] = Int64GetDatum(leases[i].lease_id);
		values[1] = Int64GetDatum(leases[i].ttl);
		values[2] = Int64GetDatum(leases[i].num_keys);
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
	}

	return (Datum) 0;
}
