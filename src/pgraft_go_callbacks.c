/*
 * pgraft_go_callbacks.c
 * C callbacks that can be called from Go library
 *
 * These functions are exported so the Go library can call them to interact
 * with the pgraft extension.
 *
 * All are declared PGDLLEXPORT.  The extension is linked with
 * -fvisibility=hidden, so without it these symbols are NOT exported from the
 * module at all: the Go library is built with -Wl,-undefined,dynamic_lookup on
 * macOS and binds them lazily from the global namespace, so the call resolves
 * to address 0 and segfaults on first use.
 *
 * IMPORTANT: everything reachable from here may run on a Go-managed thread
 * rather than on the PostgreSQL background worker's main thread.  That means
 * NO elog()/ereport() at any level, no palloc, no LWLocks, and no
 * ShmemInitStruct().  Keep these shims thin and keep the functions they call
 * (see pgraft_enqueue_apply_entry) free of all of the above.
 */

#include "postgres.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_apply.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_guc.h"

/*
 * Callback from Go when a Raft entry is committed.
 * Enqueues the entry for application by the background worker.
 *
 * Returns PGRAFT_ENQUEUE_OK (0) once the entry is in the queue,
 * PGRAFT_ENQUEUE_RETRY (1) when the queue has no room yet and the caller must
 * try again later, and PGRAFT_ENQUEUE_TOO_LARGE (-1) for a payload that can
 * never fit.
 *
 * EXPORTED FOR GO. Runs on a Go thread: must not log or allocate.
 */
PGDLLEXPORT int
pgraft_enqueue_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, const char *data, unsigned long data_len)
{
	return pgraft_enqueue_apply_entry((uint64) raft_index, (uint64) raft_term, data, (size_t) data_len);
}

/*
 * Queue a committed entry too large for a slot of the apply queue.  data is
 * a malloc'd copy of data_len bytes followed by a NUL; when this returns
 * PGRAFT_ENQUEUE_OK the worker owns it, otherwise (RETRY) the caller still
 * does.
 *
 * EXPORTED FOR GO. Runs on a Go thread: must not log or allocate.
 */
PGDLLEXPORT int
pgraft_enqueue_large_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, char *data, unsigned long data_len)
{
	return pgraft_enqueue_large_apply_entry((uint64) raft_index, (uint64) raft_term, data, (size_t) data_len);
}

/*
 * Largest entry payload a slot of the apply queue carries itself.  The Go
 * layer hands over anything larger by pointer.
 *
 * EXPORTED FOR GO.  Pure; safe on any thread.
 */
PGDLLEXPORT unsigned long
pgraft_apply_inline_payload_from_go(void)
{
	return (unsigned long) PGRAFT_APPLY_INLINE_PAYLOAD;
}

/*
 * Largest entry that may be proposed: pgraft.max_request_bytes.  The Go layer
 * refuses to propose anything bigger.
 *
 * EXPORTED FOR GO.  Reads one integer that only a configuration reload in
 * this process changes, so it is safe on any thread.
 */
PGDLLEXPORT unsigned long
pgraft_apply_max_payload_from_go(void)
{
	return (unsigned long) pgraft_guc_max_request_bytes;
}

/*
 * pgraft.log_level, as one of the PGRAFT_LOG_* values.  The Go layer reads it
 * when raft is initialized and again from every pgraft_go_tick(), which the
 * worker calls after it has processed a configuration reload.
 *
 * EXPORTED FOR GO.  Reads one integer that only a configuration reload in
 * this process changes, so it is safe on any thread.
 */
PGDLLEXPORT int
pgraft_log_level_from_go(void)
{
	return pgraft_guc_log_level;
}

/*
 * pgraft.max_log_entries: how many entries the Go layer keeps behind a
 * snapshot when it compacts the raft log.
 *
 * EXPORTED FOR GO.  Reads one integer that only a configuration reload in
 * this process changes, so it is safe on any thread.
 */
PGDLLEXPORT unsigned long
pgraft_log_keep_entries_from_go(void)
{
	return (unsigned long) pgraft_max_log_entries;
}

/*
 * Highest Raft index already applied to this node's state machine, read from
 * the persisted key/value store.  The Go layer uses this to set raft's
 * Config.Applied so that a restart does not redeliver - and re-apply - the
 * entire committed history.
 *
 * EXPORTED FOR GO.  Called once during initialization, from the same thread
 * that invoked pgraft_go_init_config(), so the spinlock read inside
 * pgraft_kv_get_last_applied_index() is safe here.
 */
PGDLLEXPORT unsigned long long
pgraft_applied_index_from_go(void)
{
	int64_t		applied = pgraft_kv_get_last_applied_index();

	if (applied < 0)
		return 0;

	return (unsigned long long) applied;
}

/*
 * Queue the restore of a raft snapshot taken at raft_index, in log order with
 * the committed entries.  data is a malloc'd image (from C.CBytes); when this
 * returns PGRAFT_ENQUEUE_OK the worker owns it, otherwise (RETRY) the caller
 * still does.
 *
 * EXPORTED FOR GO. Runs on a Go thread: must not log or allocate.
 */
PGDLLEXPORT int
pgraft_enqueue_snapshot_restore_from_go(unsigned long long raft_index, char *data, unsigned long data_len)
{
	return pgraft_enqueue_snapshot_restore((uint64) raft_index, data, (size_t) data_len);
}

/*
 * Ask the worker to serialize the state machine once it has applied entry
 * raft_index, the last entry queued before this request.  Returns
 * PGRAFT_ENQUEUE_OK or PGRAFT_ENQUEUE_RETRY.
 *
 * EXPORTED FOR GO. Runs on a Go thread: must not log or allocate.
 */
PGDLLEXPORT int
pgraft_enqueue_snapshot_take_from_go(unsigned long long raft_index)
{
	return pgraft_enqueue_snapshot_take((uint64) raft_index);
}

/*
 * Collect a state-machine image the worker serialized in answer to
 * pgraft_enqueue_snapshot_take_from_go().  Returns NULL if there is none
 * yet; otherwise sets *raft_index and *data_len and returns a malloc'd buffer
 * that the caller must free().
 *
 * EXPORTED FOR GO. Runs on a Go thread: lock-free, no logging.
 */
PGDLLEXPORT char *
pgraft_take_snapshot_from_go(unsigned long long *raft_index, unsigned long *data_len)
{
	uint64		index = 0;
	size_t		len = 0;
	char	   *data;

	data = pgraft_snapshot_take(&index, &len);
	if (data != NULL)
	{
		*raft_index = (unsigned long long) index;
		*data_len = (unsigned long) len;
	}
	return data;
}

/*
 * Note that entry raft_index had nothing to apply to the store, in order
 * with the entries that do.  Returns PGRAFT_ENQUEUE_OK or
 * PGRAFT_ENQUEUE_RETRY.
 *
 * EXPORTED FOR GO. Runs on a Go thread: must not log or allocate.
 */
PGDLLEXPORT int
pgraft_enqueue_position_from_go(unsigned long long raft_index)
{
	return pgraft_enqueue_position((uint64) raft_index);
}

/*
 * Raft index up to which this node's store reflects the log, counting the
 * entries that do not touch the store.
 *
 * EXPORTED FOR GO.  Lock-free; safe on any thread.
 */
PGDLLEXPORT unsigned long long
pgraft_log_position_from_go(void)
{
	return (unsigned long long) pgraft_kv_get_log_position();
}

/*
 * The store revision, for the watches of the client port, which look at it to
 * see whether there is anything to read.
 *
 * EXPORTED FOR GO.  Lock-free; safe on any thread.
 */
PGDLLEXPORT long long
pgraft_revision_from_go(void)
{
	return (long long) pgraft_kv_peek_revision();
}
