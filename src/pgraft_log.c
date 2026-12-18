/*-------------------------------------------------------------------------
 *
 * pgraft_log.c
 *      Log replication management for pgraft
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"
#include "miscadmin.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/elog.h"
#include "utils/timestamp.h"

#include <string.h>

#include "../include/pgraft_log.h"
#include "../include/pgraft_go.h"

/* Global shared memory pointer */
static pgraft_log_state_t *g_log_state = NULL;

/*
 * Initialize shared memory for log replication
 */
void
pgraft_log_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	elog(INFO, "pgraft: initializing log replication shared memory");
	
	/* Allocate shared memory */
	g_log_state = (pgraft_log_state_t *) ShmemInitStruct("pgraft_log_state",
														 sizeof(pgraft_log_state_t),
														 &found);
	
	if (!found)
	{
		elog(INFO, "pgraft: creating new log replication shared memory");
		
		/* Initialize shared memory */
		memset(g_log_state, 0, sizeof(pgraft_log_state_t));
		
		g_log_state->lock = &(GetNamedLWLockTranche("pgraft_log"))[0].lock;
		
		/* Initialize default values */
		g_log_state->log_start = 0;
		g_log_state->log_size = 0;
		g_log_state->last_index = 0;
		g_log_state->commit_index = 0;
		g_log_state->last_applied = 0;
		g_log_state->entries_replicated = 0;
		g_log_state->entries_committed = 0;
		g_log_state->entries_applied = 0;
		g_log_state->replication_errors = 0;
		
		elog(INFO, "pgraft: log replication shared memory initialized");
	}
	else
	{
		elog(INFO, "pgraft: log replication shared memory already exists");
	}
}

/*
 * Get shared memory pointer
 */
pgraft_log_state_t *
pgraft_log_get_shared_memory(void)
{
	/* Pure attach; allocation happens once in the shmem startup hook. */
	if (g_log_state == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft shared memory is not initialized"),
				 errhint("pgraft must be listed in shared_preload_libraries.")));

	return g_log_state;
}

/* The i'th entry of the ring, counting from the oldest. */
#define LOG_ENTRY(state, i) \
	(&(state)->entries[((state)->log_start + (i)) % PGRAFT_LOG_CAPACITY])

/*
 * Append entry to log
 *
 * Returns 0 on success, -1 (with a WARNING) on invalid input.  This runs in
 * the background worker, so it must not raise ERROR.  The log is bounded:
 * once it holds PGRAFT_LOG_CAPACITY entries, each append discards the oldest
 * entry instead of failing.
 */
int
pgraft_log_append_entry(int64_t term, const char *data, int32_t data_size)
{
	pgraft_log_state_t *state;
	pgraft_log_entry_t *entry;
	int64_t		new_index;
	int64_t		discarded_index = 0;
	TimestampTz now = GetCurrentTimestamp();
	
	state = pgraft_log_get_shared_memory();
	
	/*
	 * entry->data is a 1024-byte buffer and we NUL-terminate at
	 * entry->data[data_size], so the largest payload we can store is 1023
	 * bytes.  Reject anything that would not leave room for the terminator.
	 */
	if (data_size < 0 || data_size >= (int32_t) sizeof(entry->data))
	{
		elog(WARNING, "pgraft: log entry data size %d exceeds maximum %zu",
			 data_size, sizeof(((pgraft_log_entry_t *) 0)->data) - 1);
		return -1;
	}
	
	LWLockAcquire(state->lock, LW_EXCLUSIVE);
	
	if (state->log_size >= PGRAFT_LOG_CAPACITY)
	{
		/* Full: reuse the oldest slot. */
		entry = LOG_ENTRY(state, 0);
		discarded_index = entry->index;
		state->log_start = (state->log_start + 1) % PGRAFT_LOG_CAPACITY;
		state->log_size--;
	}
	
	/* Add new entry */
	entry = LOG_ENTRY(state, state->log_size);
	entry->index = state->last_index + 1;
	entry->term = term;
	entry->timestamp = now;
	entry->data_size = data_size;
	entry->committed = 0;
	entry->applied = 0;
	
	if (data && data_size > 0)
		memcpy(entry->data, data, data_size);
	entry->data[data_size] = '\0';
	
	state->log_size++;
	state->last_index = entry->index;
	new_index = entry->index;
	
	LWLockRelease(state->lock);
	
	if (discarded_index > 0)
		elog(DEBUG1, "pgraft: log full, discarded oldest entry %lld",
			 (long long) discarded_index);
	elog(DEBUG1, "pgraft: Appended entry %lld with term %lld",
		 (long long) new_index, (long long) term);
	return 0;
}

/*
 * Commit log entry
 */
int
pgraft_log_commit_entry(int64_t index)
{
	pgraft_log_state_t *state;
	int			i;
	
	state = pgraft_log_get_shared_memory();
	if (!state)
	{
		elog(ERROR, "pgraft: failed to get shared memory");
		return -1;
	}
	
	LWLockAcquire(state->lock, LW_EXCLUSIVE);
	
	/* Find and commit entry */
	for (i = 0; i < state->log_size; i++)
	{
		if (LOG_ENTRY(state, i)->index == index)
		{
			LOG_ENTRY(state, i)->committed = 1;
			if (index > state->commit_index)
				state->commit_index = index;
			state->entries_committed++;
			LWLockRelease(state->lock);
			elog(DEBUG1, "pgraft: Committed entry %lld", (long long)index);
			return 0;
		}
	}
	
	LWLockRelease(state->lock);
	elog(WARNING, "pgraft: entry %lld not found", (long long)index);
	return -1;
}

/*
 * Apply log entry
 */
int
pgraft_log_apply_entry(int64_t index)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state) {
        elog(ERROR, "pgraft: failed to get shared memory");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_EXCLUSIVE);
    
    /* Find and apply entry */
    for (int i = 0; i < state->log_size; i++) {
        if (LOG_ENTRY(state, i)->index == index) {
            if (!LOG_ENTRY(state, i)->committed) {
                LWLockRelease(state->lock);
			elog(WARNING, "pgraft: cannot apply uncommitted entry %lld", (long long)index);
                return -1;
            }
            
            LOG_ENTRY(state, i)->applied = 1;
            if (index > state->last_applied) {
                state->last_applied = index;
            }
            state->entries_applied++;
            LWLockRelease(state->lock);
			elog(DEBUG1, "pgraft: Applied entry %lld", (long long)index);
            return 0;
        }
    }
    
    LWLockRelease(state->lock);
    elog(WARNING, "pgraft: entry %lld not found", (long long)index);
    return -1;
}

/*
 * Get log entry by index
 */
int
pgraft_log_get_entry(int64_t index, pgraft_log_entry_t* entry)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state || !entry) {
        elog(ERROR, "pgraft: invalid parameters");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_SHARED);
    
    /* Find entry */
    for (int i = 0; i < state->log_size; i++) {
        if (LOG_ENTRY(state, i)->index == index) {
            *entry = *LOG_ENTRY(state, i);
            LWLockRelease(state->lock);
            return 0;
        }
    }
    
    LWLockRelease(state->lock);
    return -1;
}

/*
 * Get last log index
 */
int
pgraft_log_get_last_index(int64_t* last_index)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state || !last_index) {
        elog(ERROR, "pgraft: invalid parameters");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_SHARED);
    *last_index = state->last_index;
    LWLockRelease(state->lock);
    
    return 0;
}

/*
 * Get commit index
 */
int
pgraft_log_get_commit_index(int64_t* commit_index)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state || !commit_index) {
        elog(ERROR, "pgraft: invalid parameters");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_SHARED);
    *commit_index = state->commit_index;
    LWLockRelease(state->lock);
    
    return 0;
}

/*
 * Get last applied index
 */
int
pgraft_log_get_last_applied(int64_t* last_applied)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state || !last_applied) {
        elog(ERROR, "pgraft: invalid parameters");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_SHARED);
    *last_applied = state->last_applied;
    LWLockRelease(state->lock);
    
    return 0;
}

/*
 * Replicate log to node
 */
int
pgraft_log_replicate_to_node(int32_t node_id, int64_t from_index)
{
    pgraft_log_state_t *state;
    int entries_to_replicate = 0;
    int i;
    
    state = pgraft_log_get_shared_memory();
    if (!state) {
        elog(ERROR, "pgraft: failed to get shared memory");
        return -1;
    }
    
    elog(DEBUG1, "pgraft: Replicating to node %d from index %lld", node_id, (long long)from_index);
    
    LWLockAcquire(state->lock, LW_EXCLUSIVE);
    
    /* Find entries to replicate */
    
    for (i = 0; i < state->log_size; i++) {
        if (LOG_ENTRY(state, i)->index >= from_index) {
            entries_to_replicate++;
        }
    }
    
    state->entries_replicated += entries_to_replicate;
    
    LWLockRelease(state->lock);
    
    elog(DEBUG1, "pgraft: Replicated %d entries to node %d", entries_to_replicate, node_id);
    return 0;
}

/*
 * Replicate log from leader
 */
int
pgraft_log_replicate_from_leader(int32_t leader_id, int64_t from_index)
{
    pgraft_go_log_replicate_func log_replicate_func;
    int result;
    
    elog(DEBUG1, "pgraft: Replicating from leader %d from index %lld", leader_id, (long long)from_index);
    
    /* This function is called when a follower needs to catch up with the leader */
    /* The actual replication is handled by the Go Raft layer through network communication */
    /* We just need to ensure the Go layer is aware of the replication request */
    
    /* Check if Go layer is available */
    log_replicate_func = pgraft_go_get_log_replicate_func();
    if (log_replicate_func) {
        /* Call the Go layer to initiate replication */
        result = log_replicate_func((unsigned long long)leader_id, (unsigned long long)from_index);
        if (result == 0) {
            elog(LOG, "pgraft: Successfully initiated log replication from leader %d", leader_id);
            return 0;
        } else {
            elog(WARNING, "pgraft: Failed to initiate log replication from leader %d", leader_id);
            return -1;
        }
    } else {
        elog(WARNING, "pgraft: Go layer log replication function not available");
        return -1;
    }
}

/*
 * Sync log with leader
 */
int
pgraft_log_sync_with_leader(void)
{
    elog(DEBUG1, "pgraft: Syncing log with leader");
    
    /* This would typically involve:
     * 1. Getting the leader's last index
     * 2. Comparing with our last index
     * 3. Replicating missing entries
     * 4. Committing entries that are committed on the leader
     */
    
    return 0;
}

/*
 * Get log statistics
 */
int
pgraft_log_get_statistics(pgraft_log_stats_t* stats)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();

    if (!stats)
        return -1;

    /* Copy just the counters, not the (megabyte-sized) entry array. */
    LWLockAcquire(state->lock, LW_SHARED);
    stats->log_size = state->log_size;
    stats->last_index = state->last_index;
    stats->commit_index = state->commit_index;
    stats->last_applied = state->last_applied;
    stats->entries_replicated = state->entries_replicated;
    stats->entries_committed = state->entries_committed;
    stats->entries_applied = state->entries_applied;
    stats->replication_errors = state->replication_errors;
    LWLockRelease(state->lock);

    return 0;
}

/*
 * Get replication status
 */
int
pgraft_log_get_replication_status(char* status, size_t status_size)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state || !status || status_size == 0) {
        elog(ERROR, "pgraft: invalid parameters");
        return -1;
    }
    
    LWLockAcquire(state->lock, LW_SHARED);
    
    snprintf(status, status_size, 
             "Log Size: %d, Last Index: %lld, Commit Index: %lld, Last Applied: %lld, "
             "Replicated: %lld, Committed: %lld, Applied: %lld, Errors: %lld",
             state->log_size, (long long)state->last_index, (long long)state->commit_index, (long long)state->last_applied,
             (long long)state->entries_replicated, (long long)state->entries_committed, 
             (long long)state->entries_applied, (long long)state->replication_errors);
    
    LWLockRelease(state->lock);
    
    return 0;
}

/*
 * Cleanup old log entries
 *
 * Indexes increase from the oldest entry to the newest, so the entries to
 * remove are always a prefix of the ring.
 */
void
pgraft_log_cleanup_old_entries(int64_t before_index)
{
    pgraft_log_state_t *state;
    int removed = 0;
    
    state = pgraft_log_get_shared_memory();
    
    LWLockAcquire(state->lock, LW_EXCLUSIVE);
    
    while (state->log_size > 0 && LOG_ENTRY(state, 0)->index < before_index) {
        state->log_start = (state->log_start + 1) % PGRAFT_LOG_CAPACITY;
        state->log_size--;
        removed++;
    }
    
    LWLockRelease(state->lock);
    
    if (removed > 0) {
		elog(DEBUG1, "pgraft: removed %d old entries before index %lld", removed, (long long)before_index);
    }
}

/*
 * Reset log
 */
void
pgraft_log_reset(void)
{
    pgraft_log_state_t *state = pgraft_log_get_shared_memory();
    if (!state) {
        return;
    }
    
    LWLockAcquire(state->lock, LW_EXCLUSIVE);
    
    state->log_start = 0;
    state->log_size = 0;
    state->last_index = 0;
    state->commit_index = 0;
    state->last_applied = 0;
    state->entries_replicated = 0;
    state->entries_committed = 0;
    state->entries_applied = 0;
    state->replication_errors = 0;
    
    LWLockRelease(state->lock);
    
    elog(INFO, "pgraft: log reset completed");
}
