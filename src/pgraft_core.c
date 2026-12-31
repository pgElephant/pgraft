/*-------------------------------------------------------------------------
 *
 * pgraft_core.c
 *      Core consensus logic for pgraft
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"
#include "miscadmin.h"
#include "storage/ipc.h"
#include "storage/latch.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/elog.h"
#include "utils/timestamp.h"

#include <string.h>

#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_guc.h"

/*
 * Cluster state in shared memory.  Established once by
 * pgraft_core_init_shared_memory() from the shmem startup hook.
 */
static pgraft_cluster_t *g_cluster = NULL;

/*
 * Initialize core consensus system
 */
int
pgraft_core_init(int32_t node_id, const char *address, int32_t port)
{
	pgraft_cluster_t *cluster;
	
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
	{
		elog(ERROR, "pgraft: core init failed to get shared memory");
		return -1;
	}
	
	SpinLockAcquire(&cluster->mutex);
	if (cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		elog(INFO, "pgraft: core system already initialized");
		return 0;
	}
	
	cluster->node_id = node_id;
	cluster->current_term = 0;
	cluster->leader_id = -1;
	strncpy(cluster->state, "follower", sizeof(cluster->state) - 1);
	cluster->state[sizeof(cluster->state) - 1] = '\0';
	cluster->num_nodes = 1;
	cluster->messages_processed = 0;
	cluster->heartbeats_sent = 0;
	cluster->elections_triggered = 0;
	
	cluster->nodes[0].id = node_id;
	strncpy(cluster->nodes[0].address, address, sizeof(cluster->nodes[0].address) - 1);
	cluster->nodes[0].address[sizeof(cluster->nodes[0].address) - 1] = '\0';
	cluster->nodes[0].port = port;
	cluster->nodes[0].is_leader = false;
	cluster->nodes[0].match_index = -1;
	
	cluster->initialized = true;
	SpinLockRelease(&cluster->mutex);
	
	elog(INFO, "pgraft: core initialized node %d at %s:%d", node_id, address, port);
	elog(INFO, "pgraft: cluster state: term=%lld, leader=%lld, state=%s",
		 (long long) cluster->current_term, (long long)cluster->leader_id, cluster->state);
	
	return 0;
}

/*
 * Add node to cluster.  A node that is listed already keeps its entry: raft
 * accepts a repeated change without acting on it, and the worker may have
 * refreshed the list since the change was applied.
 */
int
pgraft_core_add_node(int32_t node_id, const char *address, int32_t port,
					 bool is_learner)
{
	pgraft_cluster_t *cluster;
	pgraft_node_t *node;
	int32_t		total_nodes;
	int			i;

	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
	{
		elog(ERROR, "pgraft: cannot add node %d - failed to get shared memory", node_id);
		return -1;
	}
	
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		elog(WARNING, "pgraft: cannot add node %d - core system not initialized", node_id);
		return -1;
	}
	
	for (i = 0; i < cluster->num_nodes; i++)
	{
		if (cluster->nodes[i].id == node_id)
		{
			cluster->nodes[i].is_learner = is_learner;
			SpinLockRelease(&cluster->mutex);
			return 0;
		}
	}

	if (cluster->num_nodes >= PGRAFT_MAX_NODES)
	{
		SpinLockRelease(&cluster->mutex);
		elog(WARNING, "pgraft: maximum number of nodes (%d) reached", PGRAFT_MAX_NODES);
		return -1;
	}
	
	node = &cluster->nodes[cluster->num_nodes];
	node->id = node_id;
	strncpy(node->address, address, sizeof(node->address) - 1);
	node->address[sizeof(node->address) - 1] = '\0';
	node->port = port;
	node->is_leader = false;
	node->is_learner = is_learner;
	node->match_index = -1;
	
	total_nodes = ++cluster->num_nodes;

	SpinLockRelease(&cluster->mutex);

	elog(INFO, "pgraft: added node %d at %s:%d", node_id, address, port);
	elog(INFO, "pgraft: total nodes in cluster: %d", total_nodes);
	return 0;
}

/*
 * Record that a learner has become a voter.
 */
void
pgraft_core_set_voter(int32_t node_id)
{
	pgraft_cluster_t *cluster = pgraft_core_get_shared_memory();
	int			i;

	SpinLockAcquire(&cluster->mutex);
	for (i = 0; i < cluster->num_nodes; i++)
	{
		if (cluster->nodes[i].id == node_id)
			cluster->nodes[i].is_learner = false;
	}
	SpinLockRelease(&cluster->mutex);
}

/*
 * Add what the Go layer has counted since the last call to the totals of
 * pgraft.get_cluster_status(), which run from the start of the server.
 */
void
pgraft_core_count_activity(int64 messages, int64 heartbeats, int64 elections)
{
	pgraft_cluster_t *cluster = pgraft_core_get_shared_memory();

	SpinLockAcquire(&cluster->mutex);
	cluster->messages_processed += messages;
	cluster->heartbeats_sent += heartbeats;
	cluster->elections_triggered += elections;
	SpinLockRelease(&cluster->mutex);
}

/*
 * Remove node from cluster
 */
int
pgraft_core_remove_node(int32_t node_id)
{
	pgraft_cluster_t *cluster;
	int			i;
	int			j;
	
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
	{
		elog(ERROR, "pgraft: cannot remove node %d - failed to get shared memory", node_id);
		return -1;
	}
	
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		elog(WARNING, "pgraft: cannot remove node %d - core system not initialized", node_id);
		return -1;
	}
	
	for (i = 0; i < cluster->num_nodes; i++)
	{
		if (cluster->nodes[i].id == node_id)
		{
			for (j = i; j < cluster->num_nodes - 1; j++)
				cluster->nodes[j] = cluster->nodes[j + 1];
			cluster->num_nodes--;
			SpinLockRelease(&cluster->mutex);
			elog(INFO, "pgraft: removed node %d", node_id);
			return 0;
		}
	}
	
	SpinLockRelease(&cluster->mutex);
	elog(WARNING, "pgraft: node %d not found", node_id);
	return -1;
}

/*
 * Get cluster state
 */
int
pgraft_core_get_cluster_state(pgraft_cluster_t *cluster)
{
	pgraft_cluster_t *shm_cluster;
	
	elog(DEBUG2, "pgraft: pgraft_core_get_cluster_state called");
	
	if (!cluster)
	{
		elog(WARNING, "pgraft: cluster parameter is null");
		return -1;
	}
	
	shm_cluster = pgraft_core_get_shared_memory();
	if (!shm_cluster)
		return -1;
	
	SpinLockAcquire(&shm_cluster->mutex);
	if (!shm_cluster->initialized)
	{
		SpinLockRelease(&shm_cluster->mutex);
		elog(DEBUG2, "pgraft: core system not initialized in shared memory.");
		memset(cluster, 0, sizeof(pgraft_cluster_t));
	}
	else
	{
		*cluster = *shm_cluster;
		SpinLockRelease(&shm_cluster->mutex);
		elog(DEBUG2, "pgraft: got cluster state from shared memory: leader=%lld, term=%lld",
			 (long long)cluster->leader_id, (long long) cluster->current_term);
	}
	
	return 0;
}

/*
 * Check if current node is leader
 */
bool
pgraft_core_is_leader(void)
{
	pgraft_cluster_t *cluster;
	bool		is_leader;
	
	/* Get shared memory */
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return false;
	
	/* Check if core system is initialized */
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		return false;
	}
	
	/*
	 * Until the worker has initialized raft and an election has completed,
	 * both IDs hold placeholders (0 or -1) and compare equal.  No leader is
	 * known then, so this node is not it.
	 */
	is_leader = (cluster->leader_id > 0 && cluster->node_id > 0 &&
				 cluster->node_id == cluster->leader_id);
	SpinLockRelease(&cluster->mutex);
	
	return is_leader;
}

/*
 * Update cluster state (called from Go code)
 */
int
pgraft_core_update_cluster_state(int64_t leader_id, int64_t current_term, const char *state)
{
	pgraft_cluster_t *cluster;
	
	/* Get shared memory */
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return -1;
	
	/* Check if core system is initialized */
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		return -1;
	}
	
	/* Update cluster state */
	cluster->leader_id = leader_id;
	cluster->current_term = current_term;
	if (state) {
		strncpy(cluster->state, state, sizeof(cluster->state) - 1);
		cluster->state[sizeof(cluster->state) - 1] = '\0';
	}
	
	SpinLockRelease(&cluster->mutex);
	
	return 0;
}

/*
 * Update nodes array in shared memory
 */
int
pgraft_core_update_nodes(int32_t num_nodes, int32_t *node_ids, char **addresses,
						 int32_t *ports)
{
	pgraft_cluster_t *cluster;
	pgraft_node_t previous[PGRAFT_MAX_NODES];
	int32_t		previous_count;
	int			i;
	int			j;

	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return -1;

	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		return -1;
	}

	/*
	 * Snapshot what we already know before clearing.  This function is called
	 * on every worker iteration from the node list the Go layer reports, which
	 * carries only id and address; rebuilding the array from that alone used
	 * to zero out every node's port and is_leader flag, permanently discarding
	 * the values registered by pgraft_core_add_node().  So carry the fields
	 * the refresh does not supply over from the matching previous entry.
	 */
	previous_count = cluster->num_nodes;
	if (previous_count > PGRAFT_MAX_NODES)
		previous_count = PGRAFT_MAX_NODES;
	memcpy(previous, cluster->nodes, sizeof(previous));

	memset(cluster->nodes, 0, sizeof(cluster->nodes));
	cluster->num_nodes = 0;

	for (i = 0; i < num_nodes && i < PGRAFT_MAX_NODES; i++)
	{
		pgraft_node_t *node = &cluster->nodes[i];

		node->id = node_ids[i];
		strncpy(node->address, addresses[i], sizeof(node->address) - 1);
		node->address[sizeof(node->address) - 1] = '\0';
		node->port = ports ? ports[i] : 0;
		node->is_leader = (cluster->leader_id == (int64_t) node_ids[i]);
		node->match_index = -1;

		/* Recover anything the caller could not tell us. */
		for (j = 0; j < previous_count; j++)
		{
			if (previous[j].id != node_ids[i])
				continue;
			/* Kept until pgraft_core_update_node_progress() replaces them. */
			node->is_learner = previous[j].is_learner;
			node->match_index = previous[j].match_index;
			if (node->port == 0)
				node->port = previous[j].port;
			if (node->address[0] == '\0')
			{
				strncpy(node->address, previous[j].address, sizeof(node->address) - 1);
				node->address[sizeof(node->address) - 1] = '\0';
			}
			break;
		}

		cluster->num_nodes++;
	}

	SpinLockRelease(&cluster->mutex);

	return 0;
}

/*
 * Record each listed member's role and progress in shared memory.  Members
 * that are not in the node array are ignored.
 */
int
pgraft_core_update_node_progress(int32_t num_nodes, const int32_t *node_ids,
								 const bool *is_learner,
								 const int64_t *match_index)
{
	pgraft_cluster_t *cluster;
	int			i;
	int			j;

	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return -1;

	SpinLockAcquire(&cluster->mutex);
	for (i = 0; i < num_nodes; i++)
	{
		for (j = 0; j < cluster->num_nodes && j < PGRAFT_MAX_NODES; j++)
		{
			if (cluster->nodes[j].id != node_ids[i])
				continue;
			cluster->nodes[j].is_learner = is_learner[i];
			cluster->nodes[j].match_index = match_index[i];
			break;
		}
	}
	SpinLockRelease(&cluster->mutex);

	return 0;
}

/*
 * Get current leader ID
 */
int64_t
pgraft_core_get_leader_id(void)
{
	pgraft_cluster_t *cluster;
	int64_t		leader_id;
	
	/* Get shared memory */
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return -1;
	
	/* Check if core system is initialized */
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		return -1;
	}
	
	leader_id = cluster->leader_id;
	SpinLockRelease(&cluster->mutex);
	
	return leader_id;
}

/*
 * Get current term
 */
int64_t
pgraft_core_get_current_term(void)
{
	pgraft_cluster_t *cluster;
	int64_t		term;
	
	/* Get shared memory */
	cluster = pgraft_core_get_shared_memory();
	if (!cluster)
		return 0;
	
	/* Check if core system is initialized */
	SpinLockAcquire(&cluster->mutex);
	if (!cluster->initialized)
	{
		SpinLockRelease(&cluster->mutex);
		return 0;
	}
	
	term = cluster->current_term;
	SpinLockRelease(&cluster->mutex);
	
	return term;
}

/*
 * Cleanup core system
 */
void
pgraft_core_cleanup(void)
{
	pgraft_cluster_t *cluster;
	
	/* Get shared memory */
	cluster = pgraft_core_get_shared_memory();
	if (cluster)
	{
		bool		was_initialized;

		SpinLockAcquire(&cluster->mutex);
		was_initialized = cluster->initialized;
		cluster->initialized = false;
		SpinLockRelease(&cluster->mutex);

		if (was_initialized)
			elog(LOG, "pgraft: core system cleaned up");
	}
}

/*
 * Initialize shared memory
 */
void
pgraft_core_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	elog(INFO, "pgraft: initializing shared memory");

	g_cluster = (pgraft_cluster_t *) ShmemInitStruct("pgraft_cluster",
													 sizeof(pgraft_cluster_t),
													 &found);

	if (!found)
	{
		elog(INFO, "pgraft: creating new shared memory");

		memset(g_cluster, 0, sizeof(pgraft_cluster_t));

		SpinLockInit(&g_cluster->mutex);

		g_cluster->initialized = false;
		g_cluster->node_id = -1;
		g_cluster->current_term = 0;
		g_cluster->leader_id = -1;
		strncpy(g_cluster->state, "stopped", sizeof(g_cluster->state) - 1);
		g_cluster->state[sizeof(g_cluster->state) - 1] = '\0';
		g_cluster->num_nodes = 0;
		g_cluster->messages_processed = 0;
		g_cluster->heartbeats_sent = 0;
		g_cluster->elections_triggered = 0;

		elog(INFO, "pgraft: shared memory initialized");
	}
	else
		elog(INFO, "pgraft: shared memory already exists");
}

/*
 * Get shared memory pointer
 */
pgraft_cluster_t *
pgraft_core_get_shared_memory(void)
{
	/*
	 * Pure attach.  Creating the segment on first touch (as this used to do)
	 * races: a second process can observe found == true and start using
	 * ->mutex before the creator reaches SpinLockInit().  Allocation now
	 * happens exactly once, in the shmem startup hook, under
	 * AddinShmemInitLock.
	 */
	if (g_cluster == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft shared memory is not initialized"),
				 errhint("pgraft must be listed in shared_preload_libraries.")));

	return g_cluster;
}

#define PGRAFT_IS_KV_COMMAND(c)	PGRAFT_IS_KV_COMMAND_TYPE((c)->type)

/* Commands whose kv_client_id is set by the caller and may be looked up */
#define PGRAFT_HAS_CLIENT_ID(c) \
	(PGRAFT_IS_KV_COMMAND(c) || PGRAFT_IS_MEMBERSHIP_COMMAND((c)->type) || \
	 (c)->type == COMMAND_TRANSFER_LEADERSHIP)

/*
 * Find the most recent command whose kv_client_id is client_id, looking at
 * both the pending queue and the status buffer.  Copies it to *cmd and returns
 * true if found.
 */
bool
pgraft_find_command_by_client_id(const char *client_id, pgraft_command_t *cmd)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();
	int			found = -1;
	bool		in_status = false;
	int64_t		best_id = -1;
	int			i;

	if (client_id == NULL || client_id[0] == '\0')
		return false;

	SpinLockAcquire(&state->mutex);

	for (i = 0; i < state->status_count; i++)
	{
		int			idx = (state->status_head + i) % MAX_COMMANDS;
		pgraft_command_t *c = &state->status_commands[idx];

		if (PGRAFT_HAS_CLIENT_ID(c) && c->timestamp > best_id &&
			strcmp(c->kv_client_id, client_id) == 0)
		{
			best_id = c->timestamp;
			found = idx;
			in_status = true;
		}
	}
	for (i = 0; i < state->command_count; i++)
	{
		int			idx = (state->command_head + i) % MAX_COMMANDS;
		pgraft_command_t *c = &state->commands[idx];

		if (PGRAFT_HAS_CLIENT_ID(c) && c->timestamp > best_id &&
			strcmp(c->kv_client_id, client_id) == 0)
		{
			best_id = c->timestamp;
			found = idx;
			in_status = false;
		}
	}
	if (found >= 0)
		*cmd = in_status ? state->status_commands[found] : state->commands[found];

	SpinLockRelease(&state->mutex);

	return found >= 0;
}

/* How often a waiting backend looks at its command's status. */
#define PGRAFT_COMMAND_WAIT_POLL_MS	10

/*
 * Added to any error raised while waiting, a cancel in particular: the
 * command may be carried out all the same, so say where its outcome can be found.
 */
static void
pgraft_command_wait_error_context(void *arg)
{
	errcontext("waiting for pgraft command with client_id \"%s\"; "
			   "it may still take effect, see pgraft.command_status",
			   (const char *) arg);
}

/* The same for a command that is withdrawn then, unless it has been begun */
static void
pgraft_change_wait_error_context(void *arg)
{
	errcontext("waiting for pgraft command with client_id \"%s\"; "
			   "it takes effect only if it has been begun, see pgraft.command_status",
			   (const char *) arg);
}

/*
 * Wait for the command queued under client_id to be applied or to fail,
 * for at most pgraft.write_timeout milliseconds (zero: no limit).  Every
 * function that waits for a commit comes through here, so they all honour
 * the setting and a cancel request the same way.
 *
 * A cancel, a statement timeout or a termination request ends the wait with
 * the usual error.  *cmd receives the command as last seen, if it was found.
 */
static pgraft_wait_result
pgraft_wait_internal(const char *client_id, uint32 wait_event_info,
					 pgraft_command_t *cmd,
					 void (*error_context) (void *arg))
{
	ErrorContextCallback errcallback;
	int			timeout_ms = pgraft_write_timeout;
	TimestampTz deadline = 0;
	pgraft_wait_result result;

	if (timeout_ms > 0)
		deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
											   timeout_ms);

	errcallback.callback = error_context;
	errcallback.arg = unconstify(char *, client_id);
	errcallback.previous = error_context_stack;
	error_context_stack = &errcallback;

	for (;;)
	{
		long		sleep_ms = PGRAFT_COMMAND_WAIT_POLL_MS;

		CHECK_FOR_INTERRUPTS();

		if (pgraft_find_command_by_client_id(client_id, cmd))
		{
			if (cmd->status == COMMAND_STATUS_APPLIED)
			{
				result = PGRAFT_WAIT_APPLIED;
				break;
			}
			if (cmd->status == COMMAND_STATUS_FAILED)
			{
				result = PGRAFT_WAIT_FAILED;
				break;
			}
		}

		if (timeout_ms > 0)
		{
			TimestampTz now = GetCurrentTimestamp();
			long		left_ms;

			if (now >= deadline)
			{
				result = PGRAFT_WAIT_TIMED_OUT;
				break;
			}
			/* Round up, so the last sleep does not turn into a busy loop. */
			left_ms = (long) ((deadline - now + 999) / 1000);
			sleep_ms = Min(sleep_ms, left_ms);
		}

		/*
		 * The worker sets the latch when the outcome is known, and so does a
		 * cancel or termination request.
		 */
		(void) WaitLatch(MyLatch,
						 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
						 sleep_ms,
						 wait_event_info);
		ResetLatch(MyLatch);
	}

	error_context_stack = errcallback.previous;

	return result;
}

/*
 * Wait for a write.  It is not withdrawn if the wait ends early: its outcome
 * is unknown then, as after any lost answer.
 */
pgraft_wait_result
pgraft_wait_for_command(const char *client_id, uint32 wait_event_info,
						pgraft_command_t *cmd)
{
	return pgraft_wait_internal(client_id, wait_event_info, cmd,
								pgraft_command_wait_error_context);
}

/*
 * Wait for a change of the membership.  One that nobody waits for any more
 * must not be made later, when the member may be needed again, so it is
 * withdrawn if the worker has not begun it by then.  After a timeout that is
 * reported as a failure.
 */
pgraft_wait_result
pgraft_wait_for_change(const char *client_id, uint32 wait_event_info,
					   pgraft_command_t *cmd)
{
	pgraft_wait_result result;

	PG_ENSURE_ERROR_CLEANUP(pgraft_withdraw_command_callback, CStringGetDatum(client_id));
	{
		result = pgraft_wait_internal(client_id, wait_event_info, cmd,
									  pgraft_change_wait_error_context);
	}
	PG_END_ENSURE_ERROR_CLEANUP(pgraft_withdraw_command_callback, CStringGetDatum(client_id));

	if (result == PGRAFT_WAIT_TIMED_OUT &&
		pgraft_withdraw_command(client_id) &&
		pgraft_find_command_by_client_id(client_id, cmd))
		result = PGRAFT_WAIT_FAILED;
	return result;
}

/*
 * Record that the raft entry proposed for client_id has been applied here.
 * Called by the background worker after applying a key/value entry; on nodes
 * other than the one that queued the command there is simply no match.
 */
void
pgraft_mark_command_applied(const char *client_id)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();
	Latch	   *waiter = NULL;
	int			i;

	if (client_id == NULL || client_id[0] == '\0')
		return;

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->status_count; i++)
	{
		int			idx = (state->status_head + i) % MAX_COMMANDS;
		pgraft_command_t *c = &state->status_commands[idx];

		if (PGRAFT_IS_KV_COMMAND(c) && c->status != COMMAND_STATUS_FAILED &&
			strcmp(c->kv_client_id, client_id) == 0)
		{
			c->status = COMMAND_STATUS_APPLIED;
			waiter = c->waiter;
		}
	}
	SpinLockRelease(&state->mutex);

	if (waiter != NULL)
		SetLatch(waiter);
}

/*
 * Record that the raft entry proposed for client_id was rejected when it was
 * applied (see PGRAFT_APPLY_REJECTED), so that the waiting backend reports a
 * failure instead of timing out.
 */
void
pgraft_mark_command_rejected(const char *client_id, const char *reason)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();
	int			i;

	if (client_id == NULL || client_id[0] == '\0')
		return;

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->status_count; i++)
	{
		int			idx = (state->status_head + i) % MAX_COMMANDS;
		pgraft_command_t *c = &state->status_commands[idx];

		if (PGRAFT_IS_KV_COMMAND(c) && strcmp(c->kv_client_id, client_id) == 0)
		{
			c->status = COMMAND_STATUS_FAILED;
			strlcpy(c->error_message, reason ? reason : "rejected",
					sizeof(c->error_message));
		}
	}
	SpinLockRelease(&state->mutex);
}
