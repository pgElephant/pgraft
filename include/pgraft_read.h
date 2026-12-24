/*
 * pgraft_read.h
 * Consistent (linearizable) reads of the key/value store
 */

#ifndef PGRAFT_READ_H
#define PGRAFT_READ_H

#include "postgres.h"
#include "port/atomics.h"

/*
 * Backends ask the raft layer for a read index through these counters.
 *
 * A backend takes the next number from "requested" and waits until "served"
 * has reached it.  The raft layer, in the background worker, looks at
 * "requested", asks raft for one read index and then publishes it in "index",
 * followed by the number it had seen in "served".  So every backend that
 * asked before a round began is answered by that round, however many there
 * are, and nothing goes through the command queue, where a read would wait
 * behind writes and hold them up.
 *
 * The counters are never reset while the server runs.  A backend that finds
 * the index of a later round than its own is still right to use it, because
 * a later read index covers everything an earlier one does.
 */
typedef struct pgraft_read_state
{
	pg_atomic_uint64 requested;	/* numbers handed out to backends */
	pg_atomic_uint64 served;	/* highest number answered */
	pg_atomic_uint64 index;		/* read index of the last round */
} pgraft_read_state_t;

Size		pgraft_read_shmem_size(void);
void		pgraft_read_init_shared_memory(void);

/*
 * Wait until the store of this node holds every write that was committed
 * anywhere in the cluster before the call, so that a read of the store made
 * after it returns is linearizable.  Works on every member that receives the
 * log: leader, follower and learner.
 *
 * Bounded by pgraft.write_timeout and ended by a cancel request.  Raises an
 * ERROR if it cannot be done; it returns only when the read is safe.  Every
 * function that offers consistent reads calls this before it reads.
 */
void		pgraft_wait_for_consistent_read(void);

/*
 * Callbacks from the Go layer: the highest number a backend is waiting on,
 * and the outcome of a round.  Lock-free and safe on any thread.
 */
extern PGDLLEXPORT unsigned long long pgraft_read_requested_from_go(void);
extern PGDLLEXPORT void pgraft_read_served_from_go(unsigned long long served,
												   unsigned long long read_index);

#endif							/* PGRAFT_READ_H */
