/*-------------------------------------------------------------------------
 *
 * pgraft_lease.h
 *      Leases: SQL functions and the requests they make to the Go layer
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_LEASE_H
#define PGRAFT_LEASE_H

#include "postgres.h"
#include "port/atomics.h"

#include "pgraft_lease_go.h"

/*
 * A keepalive is not a raft entry, so it does not go through the command
 * queue, where it would wait behind writes.  A backend puts it in a slot of
 * shared memory, a goroutine of the background worker takes it out and
 * another one answers it there.
 *
 * state says whose turn it is, and is only changed by compare and exchange:
 *
 *	FREE		nobody uses the slot
 *	CLAIMED		a backend is filling it in
 *	REQUESTED	waiting to be taken by the Go layer
 *	TAKEN		the Go layer is working on it
 *	DONE		answered; the backend reads the answer and frees the slot
 *	ABANDONED	the backend has gone; the Go layer frees the slot
 */
typedef enum
{
	PGRAFT_LEASE_SLOT_FREE = 0,
	PGRAFT_LEASE_SLOT_CLAIMED,
	PGRAFT_LEASE_SLOT_REQUESTED,
	PGRAFT_LEASE_SLOT_TAKEN,
	PGRAFT_LEASE_SLOT_DONE,
	PGRAFT_LEASE_SLOT_ABANDONED
} pgraft_lease_slot_state;

typedef struct pgraft_lease_slot
{
	pg_atomic_uint32 state;		/* pgraft_lease_slot_state */
	int			op;
	int64		lease_id;
	int			timeout_ms;
	int			status;			/* answer: PGRAFT_LEASE_OK and so on */
	int64		value;			/* answer */
} pgraft_lease_slot_t;

/* Requests at one time.  Further ones wait for a slot. */
#define PGRAFT_LEASE_SLOTS			256

typedef struct pgraft_lease_state
{
	pg_atomic_uint64 requested; /* requests ever made, so that the Go layer
								 * can tell cheaply that there is none */
	pgraft_lease_slot_t slots[PGRAFT_LEASE_SLOTS];
} pgraft_lease_state_t;

Size		pgraft_lease_shmem_size(void);
void		pgraft_lease_init_shared_memory(void);

/*
 * For the background worker: answer what the previous worker left unanswered,
 * and hand all leases in the store to the Go layer.
 */
void		pgraft_lease_requests_attach(void);
void		pgraft_lease_load(void);

/*
 * Callbacks from the Go layer: how many requests have ever been made, take
 * one (returns 0 if there is none), and answer it.  Lock-free and safe on any
 * thread.
 */
extern PGDLLEXPORT unsigned long long pgraft_lease_requested_from_go(void);
extern PGDLLEXPORT int pgraft_lease_take_from_go(pgraft_lease_request *req);
extern PGDLLEXPORT void pgraft_lease_answer_from_go(int slot, int status, long long value);

#endif							/* PGRAFT_LEASE_H */
