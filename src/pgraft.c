/*-------------------------------------------------------------------------
 *
 * pgraft.c
 *      Main pgraft extension file with clean modular architecture
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

/* Use separate JSON parsing module to avoid naming conflicts */

#include "postgres.h"
#include "fmgr.h"
#include "miscadmin.h"
#include "storage/shmem.h"
#include "storage/ipc.h"
#include "storage/lwlock.h"
#include "storage/fd.h"
#include "lib/stringinfo.h"
#include "utils/elog.h"
#include "utils/builtins.h"
#include "postmaster/bgworker.h"
#include "postmaster/interrupt.h"
#include "tcop/tcopprot.h"
#include "access/xact.h"
#include "access/xlog.h"
#include "storage/proc.h"
#include "storage/latch.h"
#include "libpq/pqsignal.h"
#include "utils/guc.h"
#include "utils/ps_status.h"
#include "utils/wait_event.h"
#include "utils/timestamp.h"
#include "utils/memutils.h"
#include <time.h>
#include <unistd.h>

#include "../include/pgraft.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_state.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_sql.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_apply.h"
#include "../include/pgraft_stats.h"
#include "../include/pgraft_read.h"
#include "../include/pgraft_client.h"
#include "../include/pgraft_auth.h"
#include "../include/pgraft_lease.h"
#include "../include/pgraft_version.h"

/* Function declarations */
/* Forward declarations */
static int pgraft_add_node_system(int node_id, const char *address, int port,
								  bool learner);
static int pgraft_promote_learner_system(int node_id);
static int pgraft_remove_node_system(int node_id);
static int pgraft_transfer_leadership_system(int node_id, char *reason, size_t reason_size);
static void pgraft_worker_process_command(pgraft_command_t *cmd, pgraft_worker_state_t *state);
static void pgraft_worker_apply_committed(void);
static void pgraft_worker_compact_history(void);
static void pgraft_worker_report_drops(pgraft_worker_state_t *state);
/* Function declaration moved to header */

/* Extension cleanup function */
void _PG_fini(void);

PG_MODULE_MAGIC;

/*
 * Worker loop cadence.  Raft's clock does not depend on it: ticks come from
 * a goroutine of their own, every pgraft.tick_interval.
 */
#define PGRAFT_WORKER_NAP_MS 100

/* Emit periodic worker diagnostics roughly once a minute. */
#define PGRAFT_WORKER_REPORT_TICKS 600

/* How often a member that lacks the cluster ID asks for it */
#define PGRAFT_CLUSTER_ID_ASK_MS 60000

#if PG_VERSION_NUM < 150000
#error "pgraft requires PostgreSQL 15 or later"
#endif

static shmem_request_hook_type prev_shmem_request_hook = NULL;
static shmem_startup_hook_type prev_shmem_startup_hook = NULL;

/*
 * Background worker state in shared memory.  Set once by
 * pgraft_worker_init_shared_memory() from the shmem startup hook; inherited by
 * every forked child, and re-established per backend under EXEC_BACKEND
 * because the hook runs again there.
 */
static pgraft_worker_state_t *g_worker_state = NULL;

/*
 * Shared memory request hook
 */
static void
pgraft_shmem_request_hook(void)
{
	/* Call previous hook first */
	if (prev_shmem_request_hook)
		prev_shmem_request_hook();
	
	/* Request shared memory for core system */
	RequestAddinShmemSpace(sizeof(pgraft_cluster_t));
	
	/* Request shared memory for Go state persistence */
	RequestAddinShmemSpace(sizeof(pgraft_go_state_t));
	
	/* Request shared memory for key/value store */
	RequestAddinShmemSpace(sizeof(pgraft_kv_store_t));
	
	/* Request shared memory for background worker state */
	RequestAddinShmemSpace(sizeof(pgraft_worker_state_t));

	/* Request shared memory for the statistics */
	RequestAddinShmemSpace(pgraft_stats_shmem_size());

	/* Request shared memory for consistent reads */
	RequestAddinShmemSpace(pgraft_read_shmem_size());

	/* Request shared memory for lease keepalives */
	RequestAddinShmemSpace(pgraft_lease_shmem_size());
	
	/* LWLocks for the key/value store */
	RequestNamedLWLockTranche("pgraft_kv", 3);

	elog(LOG, "pgraft: shared memory request hook completed");
}


/*
 * Shared memory startup hook
 */
static void
pgraft_shmem_startup_hook(void)
{
	/*
	 * Chain to whoever installed a startup hook before us.  Without this,
	 * every extension listed earlier in shared_preload_libraries silently
	 * loses its shared memory initialization: our hook becomes the head of
	 * the chain and theirs is never reached, so they go on to dereference
	 * memory that was never set up.  The request hook above already chains;
	 * this one must too, or the pair is asymmetric and the request half is
	 * the only reason the segment is even the right size.
	 */
	if (prev_shmem_startup_hook)
		prev_shmem_startup_hook();

	elog(LOG, "pgraft: shared memory startup hook called");

	/*
	 * Every ShmemInitStruct() below follows the "look it up, and initialize it
	 * if we created it" pattern, which is only safe while AddinShmemInitLock
	 * is held exclusively.  Without it two processes can race: one gets
	 * found == false and starts initializing while the other gets
	 * found == true and immediately uses a spinlock that SpinLockInit() has
	 * not reached yet.
	 */
	LWLockAcquire(AddinShmemInitLock, LW_EXCLUSIVE);

	pgraft_core_init_shared_memory();
	pgraft_state_init_shared_memory();
	pgraft_go_init_shared_memory();
	pgraft_kv_init_shared_memory();
	pgraft_worker_init_shared_memory();
	pgraft_stats_init_shared_memory();
	pgraft_read_init_shared_memory();
	pgraft_lease_init_shared_memory();

	LWLockRelease(AddinShmemInitLock);

	elog(LOG, "pgraft: all shared memory structures initialized");
}

/*
 * Extension initialization
 */
void
_PG_init(void)
{
	/*
	 * pgraft needs shared memory and a background worker, and both can only
	 * be set up while the postmaster is loading shared_preload_libraries.
	 * Loaded any later (CREATE EXTENSION, LOAD, a function call) there is no
	 * shared memory to attach to, and registering a dynamic worker from here
	 * only produced a chain of workers, each loading the library, registering
	 * yet another worker and then failing, until max_worker_processes was
	 * exhausted.  Refuse instead, and say what to do about it.
	 */
	if (!process_shared_preload_libraries_in_progress)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft must be loaded via shared_preload_libraries"),
				 errhint("Add pgraft to shared_preload_libraries in postgresql.conf and restart the server.")));

	elog(LOG, "pgraft: initializing extension version %s", PGRAFT_VERSION);

	/* Install shared memory request hook */
	prev_shmem_request_hook = shmem_request_hook;
	shmem_request_hook = pgraft_shmem_request_hook;
	elog(LOG, "pgraft: shared memory request hook installed");

	/* Install shared memory startup hook */
	prev_shmem_startup_hook = shmem_startup_hook;
	shmem_startup_hook = pgraft_shmem_startup_hook;
	elog(LOG, "pgraft: shared memory startup hook installed");

	/*
	 * Register GUC variables.  A removed setting is an error, and so that a
	 * misspelled or unknown pgraft.* name does not pass for a setting, the
	 * prefix is reserved once every setting is defined.
	 */
	pgraft_reject_removed_settings();
	pgraft_register_guc_variables();
#if PG_VERSION_NUM >= 150000
	MarkGUCPrefixReserved("pgraft");
#else
	EmitWarningsOnPlaceholders("pgraft");
#endif
	elog(LOG, "pgraft: guc variables registered");

	/* Register background worker */
	pgraft_register_worker();
	pgraft_register_notify_worker();
	elog(LOG, "pgraft: background worker registration completed");

	elog(LOG, "pgraft: extension initialized successfully");
}

/*
 * Register the background worker.  Only called from _PG_init() while
 * shared_preload_libraries is being processed.
 */
void
pgraft_register_worker(void)
{
	BackgroundWorker worker;

	Assert(process_shared_preload_libraries_in_progress);

	memset(&worker, 0, sizeof(BackgroundWorker));

	worker.bgw_flags = BGWORKER_SHMEM_ACCESS;
	/* Use ConsistentState instead of RecoveryFinished so worker starts on standbys too */
	worker.bgw_start_time = BgWorkerStart_ConsistentState;
	/* After a failure the node is out of the cluster until this has passed. */
	worker.bgw_restart_time = pgraft_guc_worker_restart_delay;

	/* Entry via library + symbol */
	snprintf(worker.bgw_library_name, BGW_MAXLEN, "pgraft");          /* .so name */
	snprintf(worker.bgw_function_name, BGW_MAXLEN, "pgraft_main");    /* symbol */

	snprintf(worker.bgw_name, BGW_MAXLEN, "pgraft worker");
	snprintf(worker.bgw_type, BGW_MAXLEN, "pgraft");
	worker.bgw_main_arg = (Datum) 0;
	worker.bgw_notify_pid = 0;

	RegisterBackgroundWorker(&worker);
	elog(LOG, "pgraft: background worker registered (will start after consistent state)");
}

/*
 * Exit callback for the background worker.
 *
 * Once the worker is gone nothing keeps the leader and term in shared memory
 * or in cluster_state.json current, yet SQL functions would go on reporting
 * them.  Clear the shared state and remove the file, so that a dead worker's
 * last leader is not reported as the current one.
 */
static void
pgraft_worker_on_exit(int code, Datum arg)
{
	pgraft_cluster_t *cluster;
	const char *data_dir;
	char		filepath[MAXPGPATH];

	(void) code;
	(void) arg;

	cluster = pgraft_core_get_shared_memory();
	SpinLockAcquire(&cluster->mutex);
	cluster->leader_id = -1;
	cluster->initialized = false;
	strlcpy(cluster->state, "stopped", sizeof(cluster->state));
	SpinLockRelease(&cluster->mutex);

	pgraft_set_worker_latch(NULL);
	pgraft_worker_get_state()->status = WORKER_STATUS_STOPPED;

	data_dir = pgraft_data_dir();
	if (data_dir)
	{
		snprintf(filepath, sizeof(filepath), "%s/cluster_state.json", data_dir);
		(void) unlink(filepath);
	}
}

/* How often the worker publishes this node's state while a write waits. */
#define PGRAFT_APPEND_POLL_MS	200

/*
 * Wait until the entry just proposed has been committed or raft gives up on
 * it, and return the result.
 *
 * The wait can take many seconds when the other members are out of reach.
 * Sessions must learn in the meantime that this node has lost the leadership,
 * so the state they read is refreshed all along.  Later commands wait, which
 * keeps the writes in order.
 *
 * Committed entries are applied all along, too.  This node may lead again
 * before the wait is over, and it can confirm neither a consistent read nor
 * the keepalive of a lease while its store falls behind the log.
 */
static int
pgraft_worker_append_wait(void)
{
	int			result;

	while ((result = pgraft_go_append_poll(PGRAFT_APPEND_POLL_MS)) == PGRAFT_GO_APPEND_PENDING)
	{
		CHECK_FOR_INTERRUPTS();
		pgraft_update_shared_memory_from_go();
		pgraft_stats_collect();
		pgraft_worker_apply_committed();
	}
	return result;
}

/*
 * Propose a key/value entry to raft, wait for its outcome, and set the
 * command's status.
 *
 * COMPLETED means that raft has been handed the entry.  The status stays that
 * way if the outcome is not known: the entry may be committed yet, and is then
 * marked applied, so the session goes on waiting for as long as it is
 * prepared to.  Only an entry that cannot be committed any more is FAILED.
 */
static void
pgraft_worker_append(pgraft_command_t *cmd, const char *opname,
					 char *data, int length)
{
	int			result;

	result = pgraft_go_append_start(data, length);
	if (result == 0)
	{
		cmd->status = COMMAND_STATUS_COMPLETED;
		pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);

		result = pgraft_worker_append_wait();
	}

	if (result == PGRAFT_GO_APPEND_TIMED_OUT || result == PGRAFT_GO_APPEND_STOPPED)
		elog(WARNING, "pgraft: KV %s operation was not confirmed by raft (result=%d); it may still be committed",
			 opname, result);
	else if (result < 0)
	{
		cmd->status = COMMAND_STATUS_FAILED;
		snprintf(cmd->error_message, sizeof(cmd->error_message),
				 "Failed to replicate KV %s operation through Raft (result=%d)",
				 opname, result);
		elog(WARNING, "pgraft: %s", cmd->error_message);
	}
	else
		elog(DEBUG1, "pgraft: KV %s operation successfully replicated", opname);
}

/*
 * Record that a membership change failed with the given result of the Go
 * layer.  "what" describes the change, as in "remove node 3".
 */
static void
pgraft_membership_change_failed(pgraft_command_t *cmd, int result, const char *what)
{
	cmd->status = COMMAND_STATUS_FAILED;
	switch (result)
	{
		case PGRAFT_GO_CHANGE_PENDING:
			snprintf(cmd->error_message, sizeof(cmd->error_message),
					 "Could not %s %d: an earlier membership change is still in progress; try again once it has finished",
					 what, cmd->node_id);
			break;
		case PGRAFT_GO_TIMED_OUT:
			snprintf(cmd->error_message, sizeof(cmd->error_message),
					 "Could not %s %d in time: the change is not committed yet and may still take effect",
					 what, cmd->node_id);
			break;
		default:
			snprintf(cmd->error_message, sizeof(cmd->error_message),
					 "Failed to %s %d", what, cmd->node_id);
			break;
	}
}

/*
 * Carry out one command taken from the command queue and record its outcome
 * in the status buffer.  Called by the worker inside PG_TRY.
 */
static void
pgraft_worker_process_command(pgraft_command_t *cmd, pgraft_worker_state_t *state)
{
	int			rc;

	switch (cmd->type)
	{
		case COMMAND_ADD_NODE:
			/*
			 * pgraft_add_node_system returns once the configuration change has
			 * been applied here, so success means the change is in effect.
			 */
			rc = pgraft_add_node_system(cmd->node_id, cmd->address, cmd->port, false);
			if (rc == PGRAFT_GO_WRONG_ROLE)
			{
				cmd->status = COMMAND_STATUS_FAILED;
				snprintf(cmd->error_message, sizeof(cmd->error_message),
						 "Node %d is a learner; promote it with pgraft.promote_learner()",
						 cmd->node_id);
			}
			else if (rc != 0)
				pgraft_membership_change_failed(cmd, rc, "add node");
			else
				cmd->status = COMMAND_STATUS_APPLIED;
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;

		case COMMAND_ADD_LEARNER:
			rc = pgraft_add_node_system(cmd->node_id, cmd->address, cmd->port, true);
			if (rc == PGRAFT_GO_WRONG_ROLE)
			{
				cmd->status = COMMAND_STATUS_FAILED;
				snprintf(cmd->error_message, sizeof(cmd->error_message),
						 "Node %d is already a voting member", cmd->node_id);
			}
			else if (rc != 0)
				pgraft_membership_change_failed(cmd, rc, "add learner");
			else
				cmd->status = COMMAND_STATUS_APPLIED;
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;

		case COMMAND_PROMOTE_LEARNER:
			rc = pgraft_promote_learner_system(cmd->node_id);
			if (rc == PGRAFT_GO_NOT_CAUGHT_UP)
			{
				cmd->status = COMMAND_STATUS_FAILED;
				snprintf(cmd->error_message, sizeof(cmd->error_message),
						 "Node %d has not caught up with the leader and was not promoted",
						 cmd->node_id);
			}
			else if (rc == PGRAFT_GO_WRONG_ROLE)
			{
				cmd->status = COMMAND_STATUS_FAILED;
				snprintf(cmd->error_message, sizeof(cmd->error_message),
						 "Node %d is not a member of the cluster", cmd->node_id);
			}
			else if (rc != 0)
				pgraft_membership_change_failed(cmd, rc, "promote node");
			else
				cmd->status = COMMAND_STATUS_APPLIED;
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;
			
		case COMMAND_REMOVE_NODE:
			rc = pgraft_remove_node_system(cmd->node_id);
			if (rc == PGRAFT_GO_LAST_VOTER)
			{
				/* Raises an error in the session that asked for it. */
				snprintf(cmd->error_message, sizeof(cmd->error_message),
						 "cannot remove node %d, the only voting member of the cluster",
						 cmd->node_id);
				pgraft_refuse_command(cmd->timestamp, cmd->error_message);
				break;
			}
			if (rc != 0)
				pgraft_membership_change_failed(cmd, rc, "remove node");
			else
				cmd->status = COMMAND_STATUS_APPLIED;
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;

		case COMMAND_TRANSFER_LEADERSHIP:
			{
				int			new_leader;

				/*
				 * Returns once the new leader is known here, or the transfer
				 * has failed.  node_id 0 lets raft's most up to date follower
				 * take over; record which one it was.
				 */
				new_leader = pgraft_transfer_leadership_system(cmd->node_id,
															   cmd->error_message,
															   sizeof(cmd->error_message));
				if (new_leader > 0)
				{
					cmd->node_id = new_leader;
					cmd->status = COMMAND_STATUS_APPLIED;
					pgraft_set_command_node(cmd->timestamp, new_leader);
				}
				else
					cmd->status = COMMAND_STATUS_FAILED;
				pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			}
			break;

		case COMMAND_KV_PUT:
		case COMMAND_KV_DELETE:
		case COMMAND_KV_TXN:
		case COMMAND_KV_COMPACT:
		case COMMAND_LEASE_GRANT:
		case COMMAND_LEASE_REVOKE:
		case COMMAND_AUTH:
			{
				const char *opname = (cmd->type == COMMAND_KV_PUT) ? "PUT" :
					(cmd->type == COMMAND_KV_DELETE) ? "DELETE" :
					(cmd->type == COMMAND_KV_TXN) ? "TXN" :
					(cmd->type == COMMAND_KV_COMPACT) ? "COMPACT" :
					(cmd->type == COMMAND_LEASE_GRANT) ? "LEASE GRANT" :
					(cmd->type == COMMAND_LEASE_REVOKE) ? "LEASE REVOKE" : "AUTH";
				char	   *payload;

				elog(DEBUG1, "pgraft: processing KV %s for key=%s", opname, cmd->kv_key);

				/*
				 * The backend built the raft entry and left it in the store's
				 * memory area.  Take it out even if it cannot be proposed, so
				 * that it is freed.
				 */
				payload = pgraft_kv_take_payload(cmd->kv_payload, cmd->kv_payload_len);
				cmd->kv_payload = InvalidDsaPointer;

				if (payload == NULL)
				{
					/* Fail just this command; an ERROR would be no better. */
					cmd->status = COMMAND_STATUS_FAILED;
					snprintf(cmd->error_message, sizeof(cmd->error_message),
							 "Could not read the raft entry for KV %s operation", opname);
					elog(WARNING, "pgraft: %s", cmd->error_message);
				}
				else if (pgraft_go_is_loaded() &&
						 pgraft_kv_long_key_refused(payload, cmd->kv_payload_len))
				{
					/* Reported by the session that waits for the command. */
					cmd->status = COMMAND_STATUS_FAILED;
					strlcpy(cmd->error_message, PGRAFT_KV_LONG_KEY_REFUSAL,
							sizeof(cmd->error_message));
				}
				else if (pgraft_go_is_loaded() && cmd->type == COMMAND_AUTH &&
						 !pgraft_go_cluster_supports(PGRAFT_FEATURE_AUTH_STORE))
				{
					/* One that skips the entry would not enforce the rights. */
					cmd->status = COMMAND_STATUS_FAILED;
					snprintf(cmd->error_message, sizeof(cmd->error_message),
							 "not every member is known to support client users in the store");
				}
				else if (pgraft_go_is_loaded())
				{
					/* Replicate through Raft */
					pgraft_worker_append(cmd, opname, payload, (int) cmd->kv_payload_len);
				}
				else
				{
					cmd->status = COMMAND_STATUS_FAILED;
					snprintf(cmd->error_message, sizeof(cmd->error_message),
							 "Go layer not loaded, cannot replicate KV operation");
					elog(WARNING, "pgraft: %s", cmd->error_message);
				}
				if (payload != NULL)
					pfree(payload);

				/*
				 * COMPLETED was recorded when raft took the entry, which may
				 * have been applied since.
				 */
				if (cmd->status != COMMAND_STATUS_COMPLETED)
					pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			}
			break;
			
		case COMMAND_SHUTDOWN:
			elog(LOG, "pgraft: shutdown command received");
			state->status = WORKER_STATUS_STOPPED;
			cmd->status = COMMAND_STATUS_COMPLETED;
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;
			
		default:
			elog(WARNING, "pgraft: unknown command type %d", cmd->type);
			cmd->status = COMMAND_STATUS_FAILED;
			snprintf(cmd->error_message, sizeof(cmd->error_message), 
					"Unknown command type %d", cmd->type);
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
			break;
	}
}

/*
 * Apply committed entries from the apply queue, in order.
 *
 * A replicated state machine must apply every committed entry, and in log
 * order.  The worker used to log an entry that failed to apply and go on to
 * the next one, so a failure local to this node (out of memory, a full disk
 * while saving the key/value store) left it permanently different from the
 * others while it kept applying later entries.
 *
 * Now the entry being applied is held here until it is done with.  An entry
 * the apply code rejects (PGRAFT_APPLY_REJECTED: malformed, unknown operation,
 * an invalid key) is refused identically on every node and counts as done.
 * Any other failure, including an ERROR, keeps the entry, and it is retried
 * after a delay that grows to PGRAFT_APPLY_RETRY_MAX_MS; nothing later is
 * applied meanwhile.  The worker keeps serving its latch in between, so a
 * shutdown request is honoured while it waits.
 */
#define PGRAFT_APPLY_RETRY_MIN_MS	500
#define PGRAFT_APPLY_RETRY_MAX_MS	30000

/*
 * Carry out one slot of the apply ring.  Returns a PGRAFT_APPLY_* code.
 *
 * Snapshots travel through the ring with the entries so that they are
 * ordered with them: a restore is carried out after every entry raft
 * committed before the snapshot reached this node and before any entry
 * after it, and a snapshot is taken with exactly the entries up to its
 * index applied.
 */
static int
pgraft_worker_apply_slot(pgraft_apply_entry_t *slot)
{
	int			rc;

	switch (slot->kind)
	{
		case PGRAFT_APPLY_KIND_SNAPSHOT_RESTORE:

			/*
			 * An image that is not valid is not skipped: carrying on without
			 * the state it holds would leave this node diverged for good.  It
			 * is retried, with a WARNING each time, so the problem is visible.
			 */
			pgraft_go_lease_changing();
			rc = pgraft_kv_restore_snapshot((int64_t) slot->raft_index,
											slot->payload, slot->data_len);
			if (rc != PGRAFT_KV_OK)
				return PGRAFT_APPLY_RETRY;
			pgraft_lease_load();
			pgraft_go_lease_changed();
			pgraft_version_load();
			pgraft_auth_load();
			free(slot->payload);
			slot->payload = NULL;
			pgraft_record_applied_index(slot->raft_index);
			return PGRAFT_APPLY_OK;

		case PGRAFT_APPLY_KIND_SNAPSHOT_TAKE:
			{
				char	   *image;
				size_t		len;

				/*
				 * Failing to take a snapshot only delays log compaction, so
				 * it is not retried here; the Go layer asks again later.
				 */
				image = pgraft_kv_serialize_snapshot((int64_t) slot->raft_index, &len);
				if (image != NULL)
					pgraft_snapshot_offer(slot->raft_index, image, len);
				return PGRAFT_APPLY_OK;
			}

		case PGRAFT_APPLY_KIND_POSITION:
			pgraft_kv_advance_log_position((int64_t) slot->raft_index);
			return PGRAFT_APPLY_OK;

		default:

			/*
			 * An entry the store has already applied must not be applied
			 * again.  That happens to entries a restored snapshot covers, and
			 * to those raft delivers again after a restart to get at a
			 * configuration change among them.  Applying entries in order
			 * means everything at or below the store's applied index is done
			 * with, so there is nothing to save either.
			 */
			if ((int64_t) slot->raft_index <= pgraft_kv_get_last_applied_index())
			{
				elog(DEBUG1, "pgraft: skipping raft entry " UINT64_FORMAT
					 ", already reflected in the key/value store",
					 slot->raft_index);
				rc = PGRAFT_APPLY_SKIPPED;
			}
			else
				rc = pgraft_apply_entry_to_postgres(slot->raft_index, slot->raft_term,
													slot->payload ? slot->payload : slot->data,
													slot->data_len);

			/* A large entry came by pointer; it is kept for a retry. */
			if (rc != PGRAFT_APPLY_RETRY && slot->payload != NULL)
			{
				free(slot->payload);
				slot->payload = NULL;
			}
			return rc;
	}
}

static void
pgraft_worker_apply_committed(void)
{
	static pgraft_apply_entry_t pending;
	static bool have_pending = false;
	static TimestampTz retry_at = 0;
	static int	retry_delay_ms = 0;
	static int	attempts = 0;
	static MemoryContext apply_ctx = NULL;
	MemoryContext loop_ctx = CurrentMemoryContext;
	pgraft_worker_state_t *state = pgraft_worker_get_state();

	/* Per-attempt memory, reset after every attempt, failed or not. */
	if (apply_ctx == NULL)
		apply_ctx = AllocSetContextCreate(TopMemoryContext,
										  "pgraft apply",
										  ALLOCSET_DEFAULT_SIZES);

	for (;;)
	{
		volatile int rc = PGRAFT_APPLY_RETRY;
		volatile bool out_of_memory = false;

		if (!have_pending)
		{
			if (!pgraft_dequeue_apply_entry(&pending))
				return;
			have_pending = true;
			attempts = 0;
			retry_delay_ms = 0;
			retry_at = 0;
		}

		if (retry_at != 0 && GetCurrentTimestamp() < retry_at)
			return;				/* not yet time to try again */

		attempts++;
		MemoryContextSwitchTo(apply_ctx);
		PG_TRY();
		{
			rc = pgraft_worker_apply_slot(&pending);
		}
		PG_CATCH();
		{
			MemoryContextSwitchTo(loop_ctx);
			out_of_memory = ERRCODE_TO_CATEGORY(geterrcode()) == ERRCODE_INSUFFICIENT_RESOURCES;
			EmitErrorReport();
			FlushErrorState();
			LWLockReleaseAll();
			rc = PGRAFT_APPLY_RETRY;
		}
		PG_END_TRY();
		MemoryContextSwitchTo(loop_ctx);
		MemoryContextReset(apply_ctx);

		/* The history must not keep an entry from being applied. */
		if (out_of_memory)
			pgraft_kv_shed_history();

		if (rc != PGRAFT_APPLY_RETRY)
		{
			if (rc == PGRAFT_APPLY_REJECTED)
				pg_atomic_fetch_add_u64(&state->apply_rejected_total, 1);
			else if (rc == PGRAFT_APPLY_OK &&
					 pending.kind == PGRAFT_APPLY_KIND_ENTRY)
				pgraft_stats_count_applied(pending.enqueued_at);
			pg_atomic_write_u64(&state->apply_retry_index, 0);
			pg_atomic_write_u64(&state->apply_retry_attempts, 0);
			if (attempts > 1)
				elog(LOG, "pgraft: raft entry " UINT64_FORMAT " %s after %d attempts",
					 pending.raft_index,
					 rc == PGRAFT_APPLY_REJECTED ? "rejected" : "applied",
					 attempts);
			have_pending = false;
			continue;
		}

		retry_delay_ms = (retry_delay_ms == 0) ? PGRAFT_APPLY_RETRY_MIN_MS :
			Min(retry_delay_ms * 2, PGRAFT_APPLY_RETRY_MAX_MS);
		retry_at = TimestampTzPlusMilliseconds(GetCurrentTimestamp(), retry_delay_ms);
		pg_atomic_write_u64(&state->apply_retry_index, pending.raft_index);
		pg_atomic_write_u64(&state->apply_retry_attempts, (uint64) attempts);
		ereport(WARNING,
				(errmsg("pgraft: could not apply raft entry " UINT64_FORMAT ", retrying in %d ms",
						pending.raft_index, retry_delay_ms),
				 errdetail("No later entry is applied until this one is (attempt %d).",
						   attempts)));
		return;
	}
}

/*
 * Compact the history of the key/value store when it has outgrown its
 * settings.
 *
 * Only the leader does, by proposing a raft entry that names the revision, so
 * that every node drops the same events at the same point of the log and a
 * watcher finds the same history wherever it goes.  The settings that count
 * are therefore the leader's.
 *
 * The history grows only with writes, so it is looked at once per revision,
 * and after a reload.  That also covers a proposal that fails: if it is lost
 * the next write brings another.
 */
static int64_t history_checked_at = 0;

static void
pgraft_worker_compact_history(void)
{
	int64_t		revision = pgraft_kv_peek_revision();
	int64_t		target;
	char	   *payload;
	size_t		len = 0;
	int			result;

	/* Nothing may come before the entry with the cluster ID. */
	if (revision == history_checked_at || !pgraft_go_is_loaded() ||
		pgraft_kv_get_cluster_id() == 0 || !pgraft_core_is_leader())
		return;
	history_checked_at = revision;

	target = pgraft_kv_compaction_target();
	if (target == 0)
		return;

	payload = pgraft_json_create_kv_compaction(target, "", &len);
	if (payload == NULL)
		return;
	result = pgraft_go_append_start(payload, (int) len);
	if (result == 0)
		result = pgraft_worker_append_wait();
	if (result != 0)
		elog(LOG, "pgraft: the compaction of the key/value history to revision " INT64_FORMAT " was not confirmed (result=%d); it is tried again after the next write",
			 target, result);
	pfree(payload);
}

/*
 * Report the entries the Go producer had to discard and move them into the
 * running totals shown by pgraft.get_apply_queue_stats().
 *
 * pgraft_apply_queue_report_drops() reset the producer's counters after
 * logging them, so the counts were lost to anything but the server log.
 * Each counter is decremented by what was read (the producer only ever
 * increments it, so nothing it adds meanwhile is lost) and only then added
 * to the total, so a concurrent reader never sees the sum go down.
 */
static void
pgraft_worker_report_drops(pgraft_worker_state_t *state)
{
	uint64		full;
	uint64		size;

	full = pg_atomic_read_u64(&state->apply_dropped_full);
	if (full > 0)
	{
		pg_atomic_fetch_sub_u64(&state->apply_dropped_full, (int64) full);
		pg_atomic_fetch_add_u64(&state->apply_dropped_full_total, (int64) full);
		elog(WARNING, "pgraft: apply queue full, dropped " UINT64_FORMAT
			 " committed entries (queue capacity %d)", full, MAX_APPLY_ENTRIES);
	}

	size = pg_atomic_read_u64(&state->apply_dropped_size);
	if (size > 0)
	{
		pg_atomic_fetch_sub_u64(&state->apply_dropped_size, (int64) size);
		pg_atomic_fetch_add_u64(&state->apply_dropped_size_total, (int64) size);
		elog(WARNING, "pgraft: dropped " UINT64_FORMAT
			 " committed entries whose payload exceeded %zu bytes",
			 size, sizeof(state->apply_queue[0].data) - 1);
	}
}

/*
 * Wait events.  PostgreSQL 17 lets an extension register named events,
 * which pg_stat_activity then shows instead of the generic "Extension".
 * The id is looked up once per process.
 */
uint32
pgraft_wait_event_worker_main(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftWorkerMain");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

uint32
pgraft_wait_event_kv_apply(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftKvApply");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

uint32
pgraft_wait_event_kv_watch(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftKvWatch");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

uint32
pgraft_wait_event_membership_change(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftMembershipChange");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

uint32
pgraft_wait_event_leadership_transfer(void)
{
#if PG_VERSION_NUM >= 170000
	static uint32 wait_event = 0;

	if (wait_event == 0)
		wait_event = WaitEventExtensionNew("PgraftLeadershipTransfer");
	return wait_event;
#else
	return PG_WAIT_EXTENSION;
#endif
}

/*
 * The settings the running raft node was last given.  They can be changed
 * with a reload, and differ from the GUC variables while a reload has asked
 * for timing settings that do not go together.
 */
static int	raft_tick_interval;
static int	raft_election_timeout;
static int	raft_heartbeat_interval;
static int	raft_snapshot_count;

/*
 * Remember the settings raft was started with.
 */
static void
pgraft_worker_remember_settings(void)
{
	raft_tick_interval = pgraft_guc_tick_interval;
	raft_election_timeout = pgraft_guc_election_timeout;
	raft_heartbeat_interval = pgraft_guc_heartbeat_interval;
	raft_snapshot_count = pgraft_guc_snapshot_count;
}

/*
 * Say that a reload changed a setting of the running raft node.
 */
static void
pgraft_log_applied_setting(const char *name, int *in_force, int new_value)
{
	if (*in_force == new_value)
		return;

	ereport(LOG,
			(errmsg("pgraft: \"%s\" changed from %d to %d",
					name, *in_force, new_value)));
	*in_force = new_value;
}

/*
 * After a reload, give the running raft node the settings that changed.
 *
 * The timing settings are checked together first.  If they do not go
 * together none of them is changed, and raft carries on with the values it
 * has; the next reload is checked afresh.
 */
static void
pgraft_worker_apply_settings(void)
{
	int			tick_interval = pgraft_guc_tick_interval;
	int			election_timeout = pgraft_guc_election_timeout;
	int			heartbeat_interval = pgraft_guc_heartbeat_interval;
	int			snapshot_count = pgraft_guc_snapshot_count;
	bool		timing_changed;
	char	   *reason;

	timing_changed = tick_interval != raft_tick_interval ||
		election_timeout != raft_election_timeout ||
		heartbeat_interval != raft_heartbeat_interval;

	if (timing_changed)
	{
		reason = pgraft_check_timing(tick_interval, election_timeout,
									 heartbeat_interval);
		if (reason != NULL)
		{
			ereport(WARNING,
					(errmsg("pgraft: the new timing settings were not applied"),
					 errdetail("%s", reason),
					 errhint("\"pgraft.election_timeout\" = %d, \"pgraft.heartbeat_interval\" = %d and \"pgraft.tick_interval\" = %d remain in force. Correct the settings and reload again.",
							 raft_election_timeout, raft_heartbeat_interval,
							 raft_tick_interval)));
			pfree(reason);

			tick_interval = raft_tick_interval;
			election_timeout = raft_election_timeout;
			heartbeat_interval = raft_heartbeat_interval;
			timing_changed = false;
		}
	}

	if (!timing_changed && snapshot_count == raft_snapshot_count)
		return;

	if (pgraft_go_apply_settings(tick_interval, election_timeout,
								 heartbeat_interval, snapshot_count) != 0)
	{
		ereport(WARNING,
				(errmsg("pgraft: the changed settings could not be applied to the running raft node"),
				 errhint("Reload again once raft is running.")));
		return;
	}

	pgraft_log_applied_setting("pgraft.tick_interval",
							   &raft_tick_interval, tick_interval);
	pgraft_log_applied_setting("pgraft.election_timeout",
							   &raft_election_timeout, election_timeout);
	pgraft_log_applied_setting("pgraft.heartbeat_interval",
							   &raft_heartbeat_interval, heartbeat_interval);
	pgraft_log_applied_setting("pgraft.snapshot_count",
							   &raft_snapshot_count, snapshot_count);
}

/*
 * Warn that pgraft.force_new_cluster is on.  The recovery it asks for is
 * carried out once, when raft starts; leaving the setting on afterwards is a
 * mistake waiting to happen, so keep saying so until it is turned off.
 */
static void
pgraft_warn_force_new_cluster(void)
{
	if (!pgraft_guc_force_new_cluster)
		return;

	ereport(WARNING,
			(errmsg("pgraft: \"pgraft.force_new_cluster\" is on"),
			 errdetail("It makes this node the only member of the cluster, dropping every other member, and is meant only for a cluster that has lost a majority of its members for good."),
			 errhint("Turn it off and restart the server once the cluster has been recovered.")));
}

/*
 * Save the key/value store as the worker exits, so that a restart resumes
 * from where it stopped instead of replaying the raft log from the last
 * periodic save.
 */
static void
pgraft_worker_save_kv(int code, Datum arg)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	(void) code;
	(void) arg;

	/* An ERROR that ends the worker can leave a lock held; do not wait on it. */
	if (store == NULL || LWLockHeldByMe(store->lock) ||
		LWLockHeldByMe(store->persist_lock))
		return;

	(void) pgraft_kv_checkpoint(true);
}

/*
 * Carry out the next command that a session has queued.  Returns false if
 * there is none.
 */
static bool
pgraft_worker_run_command(pgraft_worker_state_t *state)
{
	MemoryContext cmd_ctx = CurrentMemoryContext;
	pgraft_command_t next;
	pgraft_command_t *cmd = &next;

	if (!pgraft_dequeue_command(cmd))
		return false;

	elog(PGRAFT_IS_KV_COMMAND_TYPE(cmd->type) ? DEBUG1 : LOG,
		 "pgraft: worker processing command %d for node %d", cmd->type, cmd->node_id);

	pgraft_add_command_to_status(cmd);
	cmd->status = COMMAND_STATUS_PROCESSING;

	/*
	 * An ERROR raised while handling one command must not take the
	 * worker down: that stopped raft on this node until the postmaster
	 * restarted the worker, and a command that errors every time (a
	 * full log, for instance) then crashed it again on every attempt.
	 * Report the error, mark the command FAILED and carry on.
	 */
	PG_TRY();
	{
		pgraft_worker_process_command(cmd, state);
	}
	PG_CATCH();
	{
		ErrorData  *edata;

		MemoryContextSwitchTo(cmd_ctx);
		edata = CopyErrorData();
		FlushErrorState();
		LWLockReleaseAll();

		ereport(WARNING,
				(errmsg("pgraft: command %d failed: %s", cmd->type, edata->message)));

		/* An entry that raft has been handed may still be committed. */
		if (cmd->status != COMMAND_STATUS_COMPLETED)
		{
			cmd->status = COMMAND_STATUS_FAILED;
			strlcpy(cmd->error_message, edata->message, sizeof(cmd->error_message));
			pgraft_update_command_status(cmd->timestamp, cmd->status, cmd->error_message);
		}
		FreeErrorData(edata);
	}
	PG_END_TRY();

	return true;
}

/*
 * Wait for PGRAFT_WORKER_NAP_MS, and meanwhile carry out the commands of
 * sessions and the requests from the client port as they arrive.
 *
 * They are served in here, and not by returning, so that the cadence of the
 * main loop, which counts its rounds, does not depend on how many there are.
 * One command is taken at a time, and committed entries are applied and
 * requests served before the next, so neither kind of client holds up the
 * other.  Entries are applied first, because a request may be waiting for one.
 *
 * The descriptor and the latch are reset before looking for work, so that
 * what comes too late for this round starts the next one.
 */
static void
pgraft_worker_nap(pgraft_worker_state_t *state)
{
	pgsocket	wake_fd = pgraft_client_wake_fd();
	TimestampTz end = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
												  PGRAFT_WORKER_NAP_MS);
	int			events = WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH;

	if (wake_fd != PGINVALID_SOCKET)
		events |= WL_SOCKET_READABLE;

	for (;;)
	{
		bool		ran_command;
		long		timeout;
		int			rc;

		ran_command = pgraft_worker_run_command(state);

		/* With a command waiting, only look whether anything else is. */
		timeout = TimestampDifferenceMilliseconds(GetCurrentTimestamp(), end);
		rc = WaitLatchOrSocket(MyLatch, events, wake_fd,
							   ran_command ? 0 : timeout,
							   pgraft_wait_event_worker_main());
		if (rc & WL_LATCH_SET)
			ResetLatch(MyLatch);

		/*
		 * Only one event is reported, and a set latch hides the descriptor.
		 * With sessions setting the latch all the time, requests of the
		 * client port would never be served, so look for them every time.
		 */
		if (wake_fd != PGINVALID_SOCKET)
			pgraft_go_client_wake(false);
		pgraft_worker_apply_committed();
		if (wake_fd != PGINVALID_SOCKET)
			pgraft_client_serve();

		/* A signal is for the main loop, and so is a command to stop. */
		if (InterruptPending || ConfigReloadPending ||
			state->status == WORKER_STATUS_STOPPED)
			break;
		if (timeout <= 0 || (!ran_command && (rc & WL_TIMEOUT)))
			break;
	}
}

/* Term in which this node, as the leader, last announced the cluster ID */
static int64_t cluster_id_announced_term = 0;

/* A member without the cluster ID has asked for it: announce it again. */
void
pgraft_cluster_id_requested(void)
{
	if (pgraft_kv_get_cluster_id() != 0)
		cluster_id_announced_term = 0;
}

/*
 * See to it that every member knows the cluster ID; see
 * pgraft_kv_get_cluster_id().
 *
 * The leader announces the ID once in every term it leads, and makes one up
 * if the cluster has none.  It first waits until it has applied everything
 * committed under earlier leaders, or it could make up a second ID when the
 * first is on its way.
 *
 * If the store has applied anything when the ID is made up, it comes from 2.x,
 * and the entry has every node settle its revisions, also if no key is left.
 * The leader has applied the whole log by then, so it knows.  In a new cluster
 * the applied index is still 0: no write is made before the ID, and the
 * entries that raft itself makes move only the log position.
 *
 * A member that has no ID although the leader has announced it asks for it,
 * with an entry that has no ID.
 *
 * This never waits for raft.  A proposal can take seconds when the leader is
 * lost, and the worker has to publish this node's state all along, so the
 * outcome is looked up in a later call.
 */
static void
pgraft_worker_cluster_id(void)
{
	static TimestampTz ask_at = 0;
	static bool in_progress = false;
	static int64_t proposed_term = 0;	/* 0 if the entry was a question */
	static uint64 new_id = 0;
	uint64		id;
	int64_t		term;
	bool		settle = false;
	char		entry[128];

	if (in_progress)
	{
		int			result = pgraft_go_announce_poll();

		if (result == PGRAFT_GO_APPEND_PENDING)
			return;
		in_progress = false;
		if (result == 0 && proposed_term != 0)
			cluster_id_announced_term = proposed_term;
	}

	id = (uint64) pgraft_kv_get_cluster_id();
	term = pgraft_go_settled_term();
	if (term > 0)
	{
		if (term == cluster_id_announced_term)
			return;

		if (id == 0)
		{
			/*
			 * Keep the number for further attempts: one whose outcome is not
			 * known may still be committed.
			 */
			if (new_id == 0)
			{
				if (!pg_strong_random(&new_id, sizeof(new_id)))
				{
					new_id = 0;
					return;		/* tried again later */
				}
				new_id &= PG_INT64_MAX; /* it is a bigint in SQL */
				if (new_id == 0)
					return;
			}
			id = new_id;
			settle = pgraft_kv_get_last_applied_index() > 0;
		}

		snprintf(entry, sizeof(entry),
				 "{\"type\": \"cluster_id\", \"cluster_id\": \"" UINT64_FORMAT "\"%s}",
				 id, settle ? ", \"settle\": 1" : "");
		proposed_term = term;
		in_progress = (pgraft_go_announce_start(entry, (int) strlen(entry)) == 0);
		return;
	}

	/* Without a leader there is nobody to ask. */
	if (id != 0 || pgraft_core_get_leader_id() <= 0 || pgraft_core_is_leader())
	{
		ask_at = 0;
		return;
	}

	/* A new member gets the ID with the log, so do not ask at once. */
	if (ask_at == 0 || GetCurrentTimestamp() >= ask_at)
	{
		if (ask_at != 0)
		{
			strlcpy(entry, "{\"type\": \"cluster_id\"}", sizeof(entry));
			proposed_term = 0;
			in_progress = (pgraft_go_announce_start(entry, (int) strlen(entry)) == 0);
		}
		ask_at = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
											 PGRAFT_CLUSTER_ID_ASK_MS);
	}
}

/*
 * Background worker main function
 * This function must be exported for PostgreSQL background workers
 */
PGDLLEXPORT void
pgraft_main(Datum main_arg)
{
	pgraft_worker_state_t *state;
	int			sleep_count;
	int			tick_result;
	int			last_tick_result;

	sleep_count = 0;
	last_tick_result = 0;
	
	elog(LOG, "pgraft: background worker main function started");

	/*
	 * Accept signals before doing anything slow.  Everything below - the
	 * startup delays, loading the Go library, initializing Raft - used to run
	 * with signals still blocked, so a shutdown request during those several
	 * seconds was ignored and the postmaster had to wait us out.
	 */
	pqsignal(SIGTERM, die);
	pqsignal(SIGHUP, SignalHandlerForConfigReload);
	BackgroundWorkerUnblockSignals();

	/*
	 * Publish the apply queue before the Go library can start producing into
	 * it.  The Go raft goroutine reaches pgraft_enqueue_apply_entry() directly
	 * and cannot safely resolve shared memory itself, so the pointer has to be
	 * in place first.
	 */
	state = pgraft_worker_get_state();

	/* Withdraw what this worker published if it exits for any reason. */
	on_shmem_exit(pgraft_worker_on_exit, (Datum) 0);
	pgraft_set_worker_latch(MyLatch);
	pgraft_apply_queue_attach(state);

	/*
	 * Read the saved key/value store before raft starts: raft asks how far
	 * the store has been applied from a thread that cannot read it.  On the
	 * way out the store is saved once more, which must happen while dynamic
	 * shared memory is still attached, so before the shmem-exit callbacks.
	 */
	/*
	 * Raft state must not be kept where a base backup would copy it to
	 * another node.  Refuse before anything is read from or written to the
	 * directory.
	 */
	(void) pgraft_check_data_dir(ERROR);

	pgraft_kv_startup();
	/* Everything the saved store holds has been applied. */
	pgraft_record_applied_index((uint64) pgraft_kv_get_last_applied_index());
	before_shmem_exit(pgraft_worker_save_kv, (Datum) 0);

	pgraft_warn_force_new_cluster();

	/*
	 * No delay is needed before starting raft: the worker is registered with
	 * BgWorkerStart_ConsistentState, so the postmaster starts it only once
	 * the server has reached a consistent state, on a primary and on a hot
	 * standby alike.  Fixed sleeps here only held up startup and shutdown.
	 */
	elog(LOG, "pgraft: starting raft on a %s",
		 RecoveryInProgress() ? "standby" : "primary");
	
	/* Load Go library in the background worker process */
	if (!pgraft_go_is_loaded())
	{
		elog(LOG, "pgraft: background worker loading Go library");
		if (pgraft_go_load_library() != 0)
		{
			elog(ERROR, "pgraft: background worker failed to load Go library");
			return;
		}
		elog(LOG, "pgraft: background worker Go library loaded successfully");
	}
	else
	{
		elog(LOG, "pgraft: background worker Go library already loaded");
	}
	
	/* The client port, which is configured next, asks who its clients are. */
	pgraft_auth_load();

	/* Initialize Raft in the background worker (not in client backend) */
	elog(LOG, "pgraft: background worker initializing raft consensus");
	if (pgraft_init_from_gucs() != 0)
	{
		elog(ERROR, "pgraft: background worker failed to initialize raft");
		return;
	}
	elog(LOG, "pgraft: background worker raft initialization successful");
	pgraft_worker_remember_settings();

	/* Go no further on a store that needs a later release. */
	pgraft_version_load();

	/* Give the Go layer the leases of the saved store, before raft runs. */
	pgraft_lease_requests_attach();
	pgraft_lease_load();
	
	/* Start the Go Raft goroutines */
	elog(LOG, "pgraft: background worker starting Go Raft goroutines");
	if (pgraft_go_start() != 0)
	{
		elog(ERROR, "pgraft: background worker failed to start Go Raft goroutines");
		return;
	}
	elog(LOG, "pgraft: background worker Go Raft goroutines started successfully");
	
	/* Start the background ticker and processing loops */
	elog(LOG, "pgraft: background worker starting Raft ticker and processing loops");
	if (pgraft_go_start_background() != 0)
	{
		elog(ERROR, "pgraft: background worker failed to start ticker");
		return;
	}
	elog(LOG, "pgraft: background worker Raft ticker started successfully");
	
	/* Establish initial connections to all cluster peers */
	elog(LOG, "pgraft: background worker connecting to cluster peers");
	if (pgraft_go_connect_to_peers() != 0)
	{
		elog(WARNING, "pgraft: background worker failed to connect to some peers");
	}
	elog(LOG, "pgraft: background worker peer connections initiated");
	
	/*
	 * Populate worker state with node information from GUC settings.  The
	 * address is filled in for real by pgraft_update_shared_memory_from_go();
	 * pgraft.name is this member's name, not its address, so do not put it
	 * here.
	 */
	state->node_id = 0; /* Will be set by pgraft_update_shared_memory_from_go */
	state->port = 0; /* Will be populated from configuration */
	state->status = WORKER_STATUS_RUNNING;
	elog(LOG, "pgraft: worker status set to RUNNING");
	elog(LOG, "pgraft: background worker started and running");

	while (state->status != WORKER_STATUS_STOPPED)
	{
		CHECK_FOR_INTERRUPTS();

		/* Open the client port, now that raft is up. */
		pgraft_client_start();

		if (ConfigReloadPending)
		{
			ConfigReloadPending = false;
			ProcessConfigFile(PGC_SIGHUP);
			pgraft_worker_apply_settings();
			history_checked_at = 0;
		}

		if (pgraft_go_is_loaded())
		{
			tick_result = pgraft_go_tick();
			if (tick_result != 0 && tick_result != last_tick_result)
				elog(LOG, "pgraft: raft tick returning %d", tick_result);
			last_tick_result = tick_result;
		}
		
		/* Update shared memory with current Go library state every 5 iterations */
		/* Only update if Go library is loaded */
		if (sleep_count % 5 == 0 && pgraft_go_is_loaded())
		{
			pgraft_update_shared_memory_from_go();
			pgraft_stats_collect();
		}

		/* Writes wait until the cluster has its ID, so see to that at once. */
		if ((sleep_count % 5 == 0 || pgraft_kv_get_cluster_id() == 0) &&
			pgraft_go_is_loaded())
			pgraft_worker_cluster_id();

		/* Before that, the raft log may take only entries of 2.x. */
		if (pgraft_kv_get_cluster_id() != 0)
			pgraft_go_raise_cluster_version();

		if (sleep_count % 10 == 0 && pgraft_go_is_loaded())
		{
			(void) pgraft_go_trigger_heartbeat();
		}
		
		/*
		 * Apply committed Raft entries that the Go layer has replicated to
		 * this node.  applyEntry() in the Go library enqueues every committed
		 * EntryNormal via pgraft_enqueue_for_apply_from_go(); here we drain
		 * that queue and apply the entries, strictly in order.
		 *
		 * NOTE: this worker holds BGWORKER_SHMEM_ACCESS only (no database
		 * connection), so only shared-memory key/value operations are applied
		 * here.  SQL/DDL replication would additionally require
		 * BackgroundWorkerInitializeConnection() and a transaction.
		 */
		pgraft_worker_apply_committed();
		pgraft_worker_compact_history();

		/*
		 * Save the key/value store if it has changed and its last save is not
		 * too recent.  Failure is not fatal: the raft log still holds what
		 * the file lacks, and the save is tried again later.
		 */
		(void) pgraft_kv_checkpoint(false);

		/*
		 * Sleep on the latch rather than pg_usleep() so a shutdown request or
		 * a newly queued command wakes us immediately instead of after the
		 * remainder of a fixed delay.  Commands are carried out in there.
		 */
		pgraft_worker_nap(state);

		sleep_count++;

		/*
		 * Report producer-side apply-queue drops and a liveness line roughly
		 * once a minute.  This loop runs ten times a second, so the old
		 * unconditional elog(LOG) calls on every iteration (and every fifth)
		 * produced hundreds of log lines a minute forever.
		 */
		if (sleep_count >= PGRAFT_WORKER_REPORT_TICKS)
		{
			sleep_count = 0;
			pgraft_worker_report_drops(state);
			pgraft_warn_force_new_cluster();
			elog(DEBUG1, "pgraft: background worker running (applied through " UINT64_FORMAT ")",
				 pgraft_get_applied_index());
		}
	}

	state->status = WORKER_STATUS_STOPPED;
	elog(LOG, "pgraft: background worker stopped");

	/*
	 * Exit cleanly (status 0) in response to an explicit shutdown command.
	 * A background worker that exits with status 0 is de-registered and NOT
	 * restarted by the postmaster, so the shutdown is durable.  (bgw_restart_time
	 * remains a finite interval so that an actual *crash* is still recovered.)
	 */
	proc_exit(0);
}

/*
 * Allocate and initialize the background worker state in shared memory.
 *
 * Called from pgraft_shmem_startup_hook() with AddinShmemInitLock held.  This
 * used to be a no-op stub, which meant the (multi-megabyte) worker state -
 * including the command and apply queues - was never created at startup and
 * instead got built lazily by whichever process happened to touch it first,
 * with no lock and no ordering guarantees.
 */
void
pgraft_worker_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	g_worker_state = (pgraft_worker_state_t *) ShmemInitStruct("pgraft_worker_state",
															   sizeof(pgraft_worker_state_t),
															   &found);
	if (!found)
	{
		memset(g_worker_state, 0, sizeof(pgraft_worker_state_t));

		g_worker_state->node_id = 0;
		g_worker_state->port = 0;
		strlcpy(g_worker_state->address, "127.0.0.1", sizeof(g_worker_state->address));
		g_worker_state->status = WORKER_STATUS_STOPPED;

		/* Command/status queue spinlock and command id source */
		SpinLockInit(&g_worker_state->mutex);
		g_worker_state->next_command_id = 1;

		g_worker_state->command_head = 0;
		g_worker_state->command_tail = 0;
		g_worker_state->command_count = 0;
		g_worker_state->status_head = 0;
		g_worker_state->status_tail = 0;
		g_worker_state->status_count = 0;

		/* Lock-free apply ring (see pgraft_core.h) */
		pg_atomic_init_u64(&g_worker_state->apply_write, 0);
		pg_atomic_init_u64(&g_worker_state->apply_read, 0);
		pg_atomic_init_u64(&g_worker_state->apply_dropped_full, 0);
		pg_atomic_init_u64(&g_worker_state->apply_dropped_size, 0);
		pg_atomic_init_u64(&g_worker_state->apply_dropped_detached, 0);
		pg_atomic_init_u64(&g_worker_state->last_applied_index, 0);
		pg_atomic_init_u64(&g_worker_state->apply_dropped_full_total, 0);
		pg_atomic_init_u64(&g_worker_state->apply_dropped_size_total, 0);
		pg_atomic_init_u64(&g_worker_state->apply_rejected_total, 0);
		pg_atomic_init_u64(&g_worker_state->apply_retry_index, 0);
		pg_atomic_init_u64(&g_worker_state->apply_retry_attempts, 0);

		elog(LOG, "pgraft: worker state shared memory initialized");
	}
	else
		elog(LOG, "pgraft: worker state shared memory already exists");
}

/*
 * Get worker state from shared memory.
 *
 * Pure attach: the segment is created once, in the shmem startup hook.  If the
 * pointer is unset the extension was not loaded via shared_preload_libraries,
 * in which case there is no shared memory to attach to and nothing we can
 * usefully allocate here.
 */
pgraft_worker_state_t *
pgraft_worker_get_state(void)
{
	if (g_worker_state == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft shared memory is not initialized"),
				 errhint("pgraft must be listed in shared_preload_libraries.")));

	return g_worker_state;
}

/*
 * Write cluster state to persistence file with nodes list
 * This allows replicas and other processes to read the state without accessing Go library
 */
static void
pgraft_write_state_to_file_with_nodes(int64_t leader_id, int64_t term, int64_t node_id, const char *nodes_json)
{
	char filepath[MAXPGPATH];
	char temppath[MAXPGPATH];
	FILE *fp;
	const char *data_dir;
	
	/* Get pgraft data directory from GUC */
	data_dir = pgraft_data_dir();
	if (!data_dir)
		return;
	
	/* Construct file path */
	snprintf(filepath, sizeof(filepath), "%s/cluster_state.json", data_dir);
	snprintf(temppath, sizeof(temppath), "%s/cluster_state.json.tmp", data_dir);
	
	/* Write to temporary file first (atomic update) */
	fp = fopen(temppath, "w");
	if (!fp)
	{
		elog(DEBUG1, "pgraft: Could not open state file for writing: %s", temppath);
		return;
	}
	
	fprintf(fp, "{\n");
	fprintf(fp, "  \"leader_id\": %lld,\n", (long long)leader_id);
	fprintf(fp, "  \"term\": %lld,\n", (long long) term);
	fprintf(fp, "  \"node_id\": %lld,\n", (long long)node_id);
	fprintf(fp, "  \"nodes\": %s,\n", nodes_json);
	fprintf(fp, "  \"updated_at\": %ld\n", (long)time(NULL));
	fprintf(fp, "}\n");
	
	fclose(fp);
	
	/* Atomic rename */
	if (rename(temppath, filepath) != 0)
	{
		elog(DEBUG1, "pgraft: Could not rename state file: %s -> %s", temppath, filepath);
		unlink(temppath);
	}
}

/*
 * Write cluster state to persistence file (without nodes list)
 * This allows replicas and other processes to read the state without accessing Go library
 */
static void
pgraft_write_state_to_file(int64_t leader_id, int64_t term, int64_t node_id)
{
	char filepath[MAXPGPATH];
	char temppath[MAXPGPATH];
	FILE *fp;
	const char *data_dir;
	
	/* Get pgraft data directory from GUC */
	data_dir = pgraft_data_dir();
	if (!data_dir)
		return;
	
	/* Construct file path */
	snprintf(filepath, sizeof(filepath), "%s/cluster_state.json", data_dir);
	snprintf(temppath, sizeof(temppath), "%s/cluster_state.json.tmp", data_dir);
	
	/* Write to temporary file first (atomic update) */
	fp = fopen(temppath, "w");
	if (!fp)
	{
		elog(DEBUG1, "pgraft: Could not open state file for writing: %s", temppath);
		return;
	}
	
	fprintf(fp, "{\n");
	fprintf(fp, "  \"leader_id\": %lld,\n", (long long)leader_id);
	fprintf(fp, "  \"term\": %lld,\n", (long long) term);
	fprintf(fp, "  \"node_id\": %lld,\n", (long long)node_id);
	fprintf(fp, "  \"updated_at\": %ld\n", (long)time(NULL));
	fprintf(fp, "}\n");
	
	fclose(fp);
	
	/* Atomic rename */
	if (rename(temppath, filepath) != 0)
	{
		elog(DEBUG1, "pgraft: Could not rename state file: %s -> %s", temppath, filepath);
		unlink(temppath);
	}
}

/*
 * Read the whole cluster_state.json file written by the worker.
 *
 * Returns a palloc'd, NUL-terminated copy of its contents, or NULL if the
 * file cannot be read.  The file has no fixed size (the nodes array grows
 * with the membership and host name lengths), so it is read in full rather
 * than line by line into a fixed buffer.
 */
char *
pgraft_read_state_file(void)
{
	char		filepath[MAXPGPATH];
	const char *data_dir;
	FILE	   *fp;
	StringInfoData buf;
	char		chunk[4096];
	size_t		n;

	data_dir = pgraft_data_dir();
	if (!data_dir)
		return NULL;			/* the worker has not started raft */

	snprintf(filepath, sizeof(filepath), "%s/cluster_state.json", data_dir);

	fp = AllocateFile(filepath, "r");
	if (fp == NULL)
		return NULL;			/* not written yet */

	initStringInfo(&buf);
	while ((n = fread(chunk, 1, sizeof(chunk), fp)) > 0)
		appendBinaryStringInfo(&buf, chunk, (int) n);

	if (ferror(fp))
	{
		FreeFile(fp);
		pfree(buf.data);
		return NULL;
	}
	FreeFile(fp);

	return buf.data;
}

/*
 * Read cluster state from persistence file
 *
 * Returns 0 on success, -1 if the file is missing, unparsable or stale.
 *
 * The worker rewrites the file every half second while it runs, so a file
 * whose updated_at is more than a few election timeouts old was left behind
 * by a worker that is no longer running, and the leader it names cannot be
 * trusted.  Ignoring it makes callers report "no leader" instead of a leader
 * that may have been gone for hours.
 */
int
pgraft_read_state_from_file(int64_t *leader_id, int64_t *term, int64_t *node_id)
{
	char	   *content;
	int64_t		file_leader = 0;
	int64_t		file_term = 0;
	int64_t		file_node = 0;
	int64_t		updated_at = 0;
	int64_t		max_age;
	int64_t		age;
	int			rc;

	content = pgraft_read_state_file();
	if (content == NULL)
		return -1;

	rc = pgraft_json_parse_state_file(content, &file_leader, &file_term,
									  &file_node, &updated_at, NULL);
	pfree(content);
	if (rc != 0)
		return -1;

	/* Five election timeouts, but never less than five seconds. */
	max_age = Max((int64_t) 5, ((int64_t) pgraft_guc_election_timeout * 5 + 999) / 1000);
	age = (int64_t) time(NULL) - updated_at;
	if (age > max_age)
	{
		elog(DEBUG1, "pgraft: ignoring cluster state file last updated %lld seconds ago",
			 (long long) age);
		return -1;
	}

	*leader_id = file_leader;
	*term = file_term;
	*node_id = file_node;
	return 0;
}

/*
 * Update shared memory with current state from Go library
 */
void
pgraft_update_shared_memory_from_go(void)
{
	pgraft_cluster_t *shm_cluster;
	pgraft_go_get_leader_func get_leader_func;
	pgraft_go_get_term_func get_term_func;
	pgraft_go_get_node_id_func get_node_id_func;
	pgraft_worker_state_t *worker_state;
	int64_t current_leader;
	int64_t current_term;
	int64_t go_node_id;
	char *nodes_json_for_file;

	if (!pgraft_go_is_loaded())
		return;
	
	get_leader_func = pgraft_go_get_get_leader_func();
	get_term_func = pgraft_go_get_get_term_func();
	get_node_id_func = pgraft_go_get_get_node_id_func();
	
	if (!get_leader_func || !get_term_func || !get_node_id_func)
		return;
	
	/* Get shared memory */
	shm_cluster = pgraft_core_get_shared_memory();
	if (!shm_cluster) {
		return;
	}
	
	/* Get current state from Go library */
	current_leader = get_leader_func();
	current_term = get_term_func();
	
	/* Get worker state to populate node_id */
	worker_state = pgraft_worker_get_state();
	
	/* Get node_id from Go layer (auto-generated from name hash) */
	go_node_id = get_node_id_func();
	
	/* Get nodes list from Go library using json-c */
	/* Also save it for writing to persistence file */
	nodes_json_for_file = NULL;
	{
		pgraft_go_get_nodes_func get_nodes_func = pgraft_go_get_get_nodes_func();
		if (get_nodes_func)
		{
			char *nodes_json = get_nodes_func();
			elog(DEBUG2, "pgraft: nodes JSON from Go: %s", nodes_json ? nodes_json : "(null)");
			if (nodes_json && strcmp(nodes_json, "[]") != 0)
			{
				/* NOTE: nodes_json is freed unconditionally below (see the
				 * matching pgraft_go_free_string after this block). */
				/* Parse JSON using separate module */
				int			node_count;
				int32_t		node_ids[PGRAFT_MAX_NODES];
				int32_t		node_ports[PGRAFT_MAX_NODES];
				char	   *addresses[PGRAFT_MAX_NODES];
				char		address_buf[PGRAFT_MAX_NODES][256];
				int			i;

				/* Keep a copy for persistence file */
				nodes_json_for_file = pstrdup(nodes_json);

				/* Initialize */
				for (i = 0; i < PGRAFT_MAX_NODES; i++) {
					addresses[i] = address_buf[i];
					address_buf[i][0] = '\0';
					node_ids[i] = 0;
					node_ports[i] = 0;
				}

				node_count = pgraft_parse_nodes_json(nodes_json, node_ids, addresses,
													 node_ports, PGRAFT_MAX_NODES);
				
				if (node_count > 0)
				{
					bool		learners[PGRAFT_MAX_NODES];
					int64_t		matches[PGRAFT_MAX_NODES];
					int			progress_count;

					elog(DEBUG2, "pgraft: parsed %d nodes from Go layer", node_count);
					pgraft_core_update_nodes(node_count, node_ids, addresses, node_ports);

					/* The same list also carries each member's role. */
					progress_count = pgraft_parse_nodes_progress_json(nodes_json, node_ids,
																	  learners, matches,
																	  PGRAFT_MAX_NODES);
					if (progress_count > 0)
						pgraft_core_update_node_progress(progress_count, node_ids,
														 learners, matches);
				}
				else if (node_count == -1)
				{
					elog(DEBUG1, "pgraft: could not parse node list from Go layer");
				}
				else
				{
					elog(DEBUG2, "pgraft: Go layer reported no valid nodes");
				}
			}

			/* Free the Go-allocated string in ALL cases (including the common
			 * "[]" steady-state path), otherwise the worker leaks one string
			 * every iteration. */
			if (nodes_json)
				pgraft_go_free_string(nodes_json);
		}
	}
	
	/* Update shared memory with current Go state */
	SpinLockAcquire(&shm_cluster->mutex);
	shm_cluster->leader_id = current_leader;
	shm_cluster->current_term = current_term;
	shm_cluster->initialized = true;  /* Mark as initialized */
	
	/* Update node_id from Go layer */
	if (go_node_id > 0) {
		shm_cluster->node_id = go_node_id;
		/* Also update worker state for consistency */
		if (worker_state) {
			worker_state->node_id = go_node_id;
		}
	}
	
	/* Update state based on leader status */
	if (current_leader > 0) {
		/* Check if current node is the leader */
		if (worker_state && current_leader == (int64_t)worker_state->node_id) {
			strncpy(shm_cluster->state, "leader", sizeof(shm_cluster->state) - 1);
			shm_cluster->state[sizeof(shm_cluster->state) - 1] = '\0';
		} else {
			strncpy(shm_cluster->state, "follower", sizeof(shm_cluster->state) - 1);
			shm_cluster->state[sizeof(shm_cluster->state) - 1] = '\0';
		}
	} else {
		strncpy(shm_cluster->state, "follower", sizeof(shm_cluster->state) - 1);
		shm_cluster->state[sizeof(shm_cluster->state) - 1] = '\0';
	}
	
	SpinLockRelease(&shm_cluster->mutex);
	
	elog(DEBUG1, "pgraft: Updated shared memory from Go library - leader=%lld, term=%lld, state=%s",
		 (long long)current_leader, (long long) current_term, shm_cluster->state);
	
	/* Write state to persistence file for processes that can't access shared memory */
	if (nodes_json_for_file)
	{
		pgraft_write_state_to_file_with_nodes(current_leader, current_term, go_node_id, nodes_json_for_file);
		pfree(nodes_json_for_file);
	}
	else
	{
		pgraft_write_state_to_file(current_leader, current_term, go_node_id);
	}
}

/*
 * Add a node to the cluster through a raft configuration change, as a voter
 * or as a learner.  The Go library proposes the change and waits until it
 * has been applied, and adding a node that already is a member with that
 * role succeeds, so a caller may simply retry.  The local membership table is
 * updated only once the change is in effect.  Returns 0, or the Go library's
 * negative result.
 */
static int
pgraft_add_node_system(int node_id, const char *address, int port, bool learner)
{
	pgraft_go_add_peer_func add_peer_func = NULL;
	int			rc;

	if (pgraft_go_is_loaded())
		add_peer_func = learner ? pgraft_go_get_add_learner_func() :
			pgraft_go_get_add_peer_func();
	if (add_peer_func == NULL)
	{
		elog(WARNING, "pgraft: cannot add node %d: raft is not running", node_id);
		return -1;
	}

	rc = add_peer_func(node_id, (char *) address, port);
	if (rc != 0)
	{
		elog(WARNING, "pgraft: failed to add node %d at %s:%d", node_id, address, port);
		return rc;
	}

	if (pgraft_core_add_node(node_id, address, port, learner) != 0)
		elog(WARNING, "pgraft: node %d was added but could not be recorded locally", node_id);

	elog(LOG, "pgraft: node %d added to the cluster%s", node_id,
		 learner ? " as a learner" : "");
	return 0;
}

/*
 * Turn a learner into a voter.  The Go library refuses while the learner
 * has not caught up, and treats promoting a voter as success.  Returns 0, or
 * the Go library's negative result.
 */
static int
pgraft_promote_learner_system(int node_id)
{
	pgraft_go_promote_learner_func promote_func;
	int			rc;

	if (!pgraft_go_is_loaded() ||
		(promote_func = pgraft_go_get_promote_learner_func()) == NULL)
	{
		elog(WARNING, "pgraft: cannot promote node %d: raft is not running", node_id);
		return -1;
	}

	rc = promote_func(node_id);
	if (rc != 0)
	{
		elog(WARNING, "pgraft: failed to promote node %d", node_id);
		return rc;
	}

	pgraft_core_set_voter(node_id);
	elog(LOG, "pgraft: node %d promoted to a voter", node_id);
	return 0;
}

/*
 * Remove a node from the cluster through a raft configuration change.  As
 * with adding, the Go library waits for the change to be applied and treats
 * removing a node that is not a member as success.  Returns 0, or the Go
 * library's negative result.
 */
static int
pgraft_remove_node_system(int node_id)
{
	pgraft_go_remove_peer_func remove_peer_func;
	int			rc;

	if (!pgraft_go_is_loaded() ||
		(remove_peer_func = pgraft_go_get_remove_peer_func()) == NULL)
	{
		elog(WARNING, "pgraft: cannot remove node %d: raft is not running", node_id);
		return -1;
	}

	rc = remove_peer_func(node_id);
	if (rc != 0)
	{
		elog(WARNING, "pgraft: failed to remove node %d", node_id);
		return rc;
	}

	if (pgraft_core_remove_node(node_id) != 0)
		elog(DEBUG1, "pgraft: node %d was not in the local membership table", node_id);

	elog(LOG, "pgraft: node %d removed from the cluster", node_id);
	return 0;
}

/*
 * Hand leadership to node_id, or to the most up to date follower when
 * node_id is 0.  The Go library checks the target, asks raft to transfer and
 * waits for the outcome.  Returns the new leader's ID, or -1 with the reason
 * in *reason.
 */
static int
pgraft_transfer_leadership_system(int node_id, char *reason, size_t reason_size)
{
	pgraft_go_transfer_leadership_func transfer_func;
	int			result;

	if (!pgraft_go_is_loaded() ||
		(transfer_func = pgraft_go_get_transfer_leadership_func()) == NULL)
	{
		snprintf(reason, reason_size,
				 "cannot transfer leadership: raft is not running");
		elog(WARNING, "pgraft: %s", reason);
		return -1;
	}

	result = transfer_func(node_id);
	if (result > 0)
	{
		/* Let sessions on this node see the new leader at once. */
		pgraft_update_shared_memory_from_go();
		elog(LOG, "pgraft: leadership transferred to node %d", result);
		return result;
	}

	switch (result)
	{
		case PGRAFT_GO_NOT_RUNNING:
		case PGRAFT_GO_STOPPED:
			snprintf(reason, reason_size,
					 "cannot transfer leadership: raft is not running");
			break;
		case PGRAFT_GO_TRANSFER_NOT_LEADER:
			snprintf(reason, reason_size,
					 "cannot transfer leadership: this node is no longer the leader");
			break;
		case PGRAFT_GO_TRANSFER_NOT_VOTER:
			snprintf(reason, reason_size,
					 "cannot transfer leadership: node %d is not a voting member",
					 node_id);
			break;
		case PGRAFT_GO_TRANSFER_UNREACHABLE:
			snprintf(reason, reason_size,
					 "cannot transfer leadership: node %d is not reachable",
					 node_id);
			break;
		case PGRAFT_GO_TRANSFER_NO_TARGET:
			snprintf(reason, reason_size,
					 "cannot transfer leadership: no voting follower is reachable");
			break;
		default:
			if (node_id > 0)
				snprintf(reason, reason_size,
						 "leadership was not transferred: node %d did not take over",
						 node_id);
			else
				snprintf(reason, reason_size,
						 "leadership was not transferred: the chosen follower did not take over");
			break;
	}
	elog(WARNING, "pgraft: %s", reason);
	return -1;
}

/*
 * SQL function wrapper for pgraft_kv_put_local
 */
PG_FUNCTION_INFO_V1(pgraft_kv_put_local_func);
Datum
pgraft_kv_put_local_func(PG_FUNCTION_ARGS)
{
	text	   *key_text;
	text	   *value_text;
	char	   *key;
	char	   *value;
	int			result;
	
	/* Declared STRICT; guard anyway in case of an older declaration. */
	if (PG_ARGISNULL(0) || PG_ARGISNULL(1))
		PG_RETURN_NULL();
	
	/* A local write would make this node diverge from the cluster. */
	pgraft_kv_check_local_write_allowed("pgraft.kv_put_local()");
	
	key_text = PG_GETARG_TEXT_PP(0);
	value_text = PG_GETARG_TEXT_PP(1);
	key = text_to_cstring(key_text);
	value = text_to_cstring(value_text);
	
	/* Local, unreplicated write: no Raft index to record. */
	result = pgraft_kv_put_local(key, value, 0);
	
	PG_RETURN_BOOL(result == 0);
}

/*
 * SQL function wrapper for pgraft_kv_delete_local
 */
PG_FUNCTION_INFO_V1(pgraft_kv_delete_local_func);
Datum
pgraft_kv_delete_local_func(PG_FUNCTION_ARGS)
{
	text	   *key_text;
	char	   *key;
	int			result;
	
	/* Declared STRICT; guard anyway in case of an older declaration. */
	if (PG_ARGISNULL(0))
		PG_RETURN_NULL();
	
	/* A local write would make this node diverge from the cluster. */
	pgraft_kv_check_local_write_allowed("pgraft.kv_delete_local()");
	
	key_text = PG_GETARG_TEXT_PP(0);
	key = text_to_cstring(key_text);
	
	/* Local, unreplicated write: no Raft index to record. */
	result = pgraft_kv_delete_local(key, 0);
	
	PG_RETURN_BOOL(result == 0);
}

/*
 * Get last applied index
 */
PG_FUNCTION_INFO_V1(pgraft_get_applied_index_func);
Datum
pgraft_get_applied_index_func(PG_FUNCTION_ARGS)
{
	uint64		last_applied;
	
	last_applied = pgraft_get_applied_index();
	
	PG_RETURN_INT64((int64) last_applied);
}

/*
 * Extension cleanup
 */
void
_PG_fini(void)
{
	elog(INFO, "pgraft: extension cleanup completed");
}

