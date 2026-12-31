/*
 * PostgreSQL utility functions for pgraft
 * Copyright (c) 2024-2025, pgElephant, Inc.
 */

#include "postgres.h"
#include "fmgr.h"
#include "miscadmin.h"
#include "storage/latch.h"
#include "storage/proclist.h"
#include "utils/builtins.h"
#include "utils/palloc.h"
#include "utils/timestamp.h"
#include "lib/ilist.h"
#include "nodes/pg_list.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_json.h"

#include <time.h>

/*
 * How often a session that waits for room in the command queue looks by
 * itself, in case the one that was woken for it has ended.
 */
#define PGRAFT_QUEUE_ROOM_POLL_MS	250

/*
 * Quote a string as a SQL literal.
 *
 * Thin wrapper around quote_literal_cstr(), which lives here rather than in
 * pgraft_json.c because that file cannot include utils/builtins.h: json-c
 * defines a `json_object` type and fmgrprotos.h declares a json_object()
 * function, and the two collide.
 */
char *
pgraft_quote_literal(const char *rawstr)
{
	return quote_literal_cstr(rawstr);
}

/*
 * Add command to queue (called by SQL functions)
 */
bool
pgraft_queue_command(COMMAND_TYPE type, int node_id, const char *address, int port,
					 const char *cluster_id, const char *client_id)
{
	pgraft_worker_state_t *state;
	pgraft_command_t *cmd;
	Latch	   *worker_latch;
	int			command_count;

	elog(LOG, "pgraft: pgraft_queue_command called with type=%d, node_id=%d, address=%s, port=%d",
		 type, node_id, address ? address : "NULL", port);
	
	state = pgraft_worker_get_state();
	if (state == NULL) {
		elog(ERROR, "pgraft: failed to get worker state in pgraft_queue_command");
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/* Check if queue is full */
	if (state->command_count >= MAX_COMMANDS) {
		SpinLockRelease(&state->mutex);
		return false;
	}

	/* Get pointer to next slot in circular buffer */
	cmd = &state->commands[state->command_tail];

	/* Clear what an earlier command left in the slot */
	memset(cmd, 0, sizeof(*cmd));
	cmd->type = type;
	cmd->node_id = node_id;
	if (address) {
		strncpy(cmd->address, address, sizeof(cmd->address) - 1);
		cmd->address[sizeof(cmd->address) - 1] = '\0';
	} else {
		cmd->address[0] = '\0';
	}
	cmd->port = port;

	if (cluster_id) {
		strncpy(cmd->cluster_id, cluster_id, sizeof(cmd->cluster_id) - 1);
		cmd->cluster_id[sizeof(cmd->cluster_id) - 1] = '\0';
	} else {
		cmd->cluster_id[0] = '\0';
	}

	/* Lets the caller find the outcome; see pgraft_find_command_by_client_id */
	if (client_id) {
		strncpy(cmd->kv_client_id, client_id, sizeof(cmd->kv_client_id) - 1);
		cmd->kv_client_id[sizeof(cmd->kv_client_id) - 1] = '\0';
	} else {
		cmd->kv_client_id[0] = '\0';
	}

	/* Initialize status tracking (unique, collision-free command id) */
	cmd->status = COMMAND_STATUS_PENDING;
	cmd->error_message[0] = '\0';
	cmd->refused = false;
	cmd->timestamp = state->next_command_id++;
	cmd->waiter = MyLatch;
	worker_latch = state->worker_latch;

	/* Update circular buffer pointers */
	state->command_tail = (state->command_tail + 1) % MAX_COMMANDS;
	command_count = ++state->command_count;

	SpinLockRelease(&state->mutex);

	if (worker_latch != NULL)
		SetLatch(worker_latch);

	elog(LOG, "pgraft: command %d queued for node %d at %s:%d (count=%d)",
		 type, node_id, address ? address : "NULL", port, command_count);
	return true;
}

/*
 * Publish the latch that wakes the worker for a queued command, or NULL when
 * the worker ends.
 */
void
pgraft_set_worker_latch(Latch *latch)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();

	SpinLockAcquire(&state->mutex);
	state->worker_latch = latch;
	SpinLockRelease(&state->mutex);
}

/* The spare payload of the command that was dequeued last, if it had one */
static char spare_payload_copy[PGRAFT_SPARE_PAYLOAD_SIZE];

const char *
pgraft_spare_payload(void)
{
	return spare_payload_copy;
}

/* Whether the queue has room, and a spare payload if one is needed */
static bool
pgraft_queue_has_room(pgraft_worker_state_t *state, bool spare_payload)
{
	bool		room;
	int			spare = 0;

	SpinLockAcquire(&state->mutex);
	room = state->command_count < MAX_COMMANDS;
	if (spare_payload)
	{
		while (spare < PGRAFT_SPARE_PAYLOADS && state->spare_used[spare])
			spare++;
	}
	SpinLockRelease(&state->mutex);

	return room && spare < PGRAFT_SPARE_PAYLOADS;
}

/*
 * Wait until the command queue has room, for at most pgraft.write_timeout
 * milliseconds (zero: no limit).  Returns false if there was room at once.
 *
 * A caller has queued nothing yet and holds nothing that an error would leak,
 * so that the wait can be cancelled.  Sessions get their turn in the order in
 * which they came: the worker wakes the first one for each command that it
 * takes, and one that comes while others wait goes behind them.  A session
 * that was woken can end before it uses the room, so the others also look by
 * themselves now and then.  Nothing is reserved, so the caller has to be ready
 * to find the queue full again.
 */
bool
pgraft_wait_for_queue_room(bool spare_payload)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();
	ConditionVariable *cv = &state->queue_room;
	TimestampTz deadline;
	bool		first;

	SpinLockAcquire(&cv->mutex);
	first = proclist_is_empty(&cv->wakeup);
	SpinLockRelease(&cv->mutex);
	if (first && pgraft_queue_has_room(state, spare_payload))
		return false;

	deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
										   pgraft_write_timeout);
	ConditionVariablePrepareToSleep(cv);

	/* Room that was made before this session was in the line woke nobody. */
	SpinLockAcquire(&cv->mutex);
	first = cv->wakeup.head == cv->wakeup.tail;
	SpinLockRelease(&cv->mutex);

	while (!first || !pgraft_queue_has_room(state, spare_payload))
	{
		long		sleep_ms = PGRAFT_QUEUE_ROOM_POLL_MS;

		if (pgraft_write_timeout > 0)
		{
			TimestampTz now = GetCurrentTimestamp();

			if (now >= deadline)
			{
				ConditionVariableCancelSleep();
				ereport(ERROR,
						(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
						 errmsg("pgraft: the command queue is full"),
						 errdetail("There was no room for another command within %d ms (pgraft.write_timeout). The change was not made.",
								   pgraft_write_timeout),
						 errhint("Commands are carried out one after the other. Let fewer sessions write at the same time, or raise pgraft.write_timeout.")));
			}
			sleep_ms = Min(sleep_ms, (long) ((deadline - now + 999) / 1000));
		}

		/* This also ends the wait at a cancel or termination request. */
		(void) ConditionVariableTimedSleep(cv, sleep_ms,
										   pgraft_wait_event_command_queue());
		first = true;
	}
	ConditionVariableCancelSleep();

	return true;
}

/*
 * Remove command from queue (called by worker)
 * Returns true if command was dequeued, false if queue is empty
 */
bool
pgraft_dequeue_command(pgraft_command_t *cmd)
{
	pgraft_worker_state_t *state;
	
	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/* Check if queue is empty */
	if (state->command_count == 0) {
		SpinLockRelease(&state->mutex);
		return false;
	}

	/* Copy command from head of circular buffer */
	*cmd = state->commands[state->command_head];
	if (cmd->kv_spare > 0)
	{
		memcpy(spare_payload_copy, state->spare_payloads[cmd->kv_spare - 1],
			   cmd->kv_payload_len);
		state->spare_used[cmd->kv_spare - 1] = false;
	}

	/* Update circular buffer pointers */
	state->command_head = (state->command_head + 1) % MAX_COMMANDS;
	state->command_count--;

	SpinLockRelease(&state->mutex);

	ConditionVariableSignal(&state->queue_room);

	return true;
}

/*
 * Withdraw the command queued under client_id, whose session stops waiting
 * for it.  Returns false if the worker has taken it already; it may take
 * effect then.  Otherwise the worker skips it when its turn comes.
 */
bool
pgraft_withdraw_command(const char *client_id)
{
	pgraft_worker_state_t *state = pgraft_worker_get_state();
	bool		withdrawn = false;
	int			i;

	if (state == NULL)
		return false;

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->command_count; i++)
	{
		pgraft_command_t *c =
			&state->commands[(state->command_head + i) % MAX_COMMANDS];

		if (strcmp(c->kv_client_id, client_id) == 0)
		{
			c->status = COMMAND_STATUS_FAILED;
			strlcpy(c->error_message,
					"the command was withdrawn, because its session stopped waiting before it was begun",
					sizeof(c->error_message));
			withdrawn = true;
		}
	}
	SpinLockRelease(&state->mutex);

	return withdrawn;
}

/*
 * The same as a callback of PG_ENSURE_ERROR_CLEANUP, for a session that is
 * cancelled or terminated.
 */
void
pgraft_withdraw_command_callback(int code, Datum client_id)
{
	(void) pgraft_withdraw_command(DatumGetCString(client_id));
}

/*
 * Check if command queue is empty
 */
bool
pgraft_queue_is_empty(void)
{
	pgraft_worker_state_t *state;
	bool		empty;

	state = pgraft_worker_get_state();
	if (state == NULL) {
		return true;
	}

	SpinLockAcquire(&state->mutex);
	empty = (state->command_count == 0);
	SpinLockRelease(&state->mutex);

	return empty;
}

/*
 * Add KV command to queue (called by SQL KV functions)
 *
 * The raft entry is at payload, or, if spare_payload is not NULL, there of at
 * most PGRAFT_SPARE_PAYLOAD_SIZE bytes, and is copied.  Returns false if there
 * is no room; see pgraft_wait_for_queue_room().
 */
bool
pgraft_queue_kv_command(COMMAND_TYPE type, const char *key, dsa_pointer payload,
						const char *spare_payload, size_t payload_len,
						const char *client_id)
{
	pgraft_worker_state_t *state;
	pgraft_command_t *cmd;
	Latch	   *worker_latch;
	int			command_count;
	int			spare = 0;

	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	if (spare_payload != NULL)
	{
		while (spare < PGRAFT_SPARE_PAYLOADS && state->spare_used[spare])
			spare++;
	}

	/* Check if queue is full */
	if (state->command_count >= MAX_COMMANDS || spare == PGRAFT_SPARE_PAYLOADS) {
		SpinLockRelease(&state->mutex);
		return false;
	}

	/* Get pointer to next slot in circular buffer */
	cmd = &state->commands[state->command_tail];

	/* Clear what an earlier command left in the slot */
	memset(cmd, 0, sizeof(*cmd));
	cmd->type = type;
	cmd->node_id = 0;  /* Not applicable for KV commands */
	cmd->address[0] = '\0';  /* Not applicable for KV commands */
	cmd->port = 0;  /* Not applicable for KV commands */
	cmd->cluster_id[0] = '\0';  /* Not applicable for KV commands */

	/* Set KV-specific fields */
	if (key) {
		strncpy(cmd->kv_key, key, sizeof(cmd->kv_key) - 1);
		cmd->kv_key[sizeof(cmd->kv_key) - 1] = '\0';
	} else {
		cmd->kv_key[0] = '\0';
	}

	cmd->kv_payload = payload;
	cmd->kv_payload_len = payload_len;
	if (spare_payload != NULL)
	{
		memcpy(state->spare_payloads[spare], spare_payload, payload_len);
		state->spare_used[spare] = true;
		cmd->kv_spare = spare + 1;
	}

	if (client_id) {
		strncpy(cmd->kv_client_id, client_id, sizeof(cmd->kv_client_id) - 1);
		cmd->kv_client_id[sizeof(cmd->kv_client_id) - 1] = '\0';
	} else {
		cmd->kv_client_id[0] = '\0';
	}

	/* Initialize status tracking (unique, collision-free command id) */
	cmd->status = COMMAND_STATUS_PENDING;
	cmd->error_message[0] = '\0';
	cmd->timestamp = state->next_command_id++;
	cmd->waiter = MyLatch;
	worker_latch = state->worker_latch;

	/* Update circular buffer pointers */
	state->command_tail = (state->command_tail + 1) % MAX_COMMANDS;
	command_count = ++state->command_count;

	SpinLockRelease(&state->mutex);

	if (worker_latch != NULL)
		SetLatch(worker_latch);

	elog(DEBUG1, "pgraft: KV command %d queued (key=%s, count=%d)", type, key ? key : "NULL", command_count);
	return true;
}

/*
 * Add command to status tracking buffer
 */
bool
pgraft_add_command_to_status(pgraft_command_t *cmd)
{
	pgraft_worker_state_t *state;
	pgraft_command_t *status_cmd;
	bool		dropped_oldest = false;

	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/* Check if status buffer is full */
	if (state->status_count >= MAX_COMMANDS) {
		/* Remove oldest status entry */
		state->status_head = (state->status_head + 1) % MAX_COMMANDS;
		state->status_count--;
		dropped_oldest = true;
	}

	/* Get pointer to next slot in status circular buffer */
	status_cmd = &state->status_commands[state->status_tail];

	/* Copy command to status buffer */
	*status_cmd = *cmd;

	/* Update circular buffer pointers */
	state->status_tail = (state->status_tail + 1) % MAX_COMMANDS;
	state->status_count++;

	SpinLockRelease(&state->mutex);

	if (dropped_oldest)
		elog(DEBUG1, "pgraft: status buffer is full, removed oldest entry");

	return true;
}

/*
 * Get command status by timestamp
 */
bool
pgraft_get_command_status(int64_t timestamp, pgraft_command_t *status_cmd)
{
	pgraft_worker_state_t *state;
	int i;
	
	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/* Search through status buffer */
	for (i = 0; i < state->status_count; i++) {
		int index = (state->status_head + i) % MAX_COMMANDS;
		if (state->status_commands[index].timestamp == timestamp) {
			*status_cmd = state->status_commands[index];
			SpinLockRelease(&state->mutex);
			return true;
		}
	}

	SpinLockRelease(&state->mutex);

	return false;
}

/*
 * Update command status in status buffer
 */
bool
pgraft_update_command_status(int64_t timestamp, COMMAND_STATUS status, const char *error_message)
{
	pgraft_worker_state_t *state;
	Latch	   *waiter = NULL;
	int i;
	
	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/* Search through status buffer */
	for (i = 0; i < state->status_count; i++) {
		int index = (state->status_head + i) % MAX_COMMANDS;
		if (state->status_commands[index].timestamp == timestamp) {
			state->status_commands[index].status = status;
			if (error_message) {
				strncpy(state->status_commands[index].error_message, error_message,
						sizeof(state->status_commands[index].error_message) - 1);
				state->status_commands[index].error_message[sizeof(state->status_commands[index].error_message) - 1] = '\0';
			}
			if (status == COMMAND_STATUS_APPLIED || status == COMMAND_STATUS_FAILED)
				waiter = state->status_commands[index].waiter;
			SpinLockRelease(&state->mutex);

			/*
			 * If the session has stopped waiting, it or whoever has its latch
			 * now is woken for nothing, which does no harm.
			 */
			if (waiter != NULL)
				SetLatch(waiter);
			return true;
		}
	}

	SpinLockRelease(&state->mutex);

	return false;
}

/*
 * Record the node a command ended up acting on, for a command that was
 * queued without one, so that the caller waiting for it can report it.
 */
bool
pgraft_set_command_node(int64_t timestamp, int node_id)
{
	pgraft_worker_state_t *state;
	int			i;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return false;

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->status_count; i++)
	{
		int			index = (state->status_head + i) % MAX_COMMANDS;

		if (state->status_commands[index].timestamp == timestamp)
		{
			state->status_commands[index].node_id = node_id;
			SpinLockRelease(&state->mutex);
			return true;
		}
	}
	SpinLockRelease(&state->mutex);

	return false;
}

/*
 * Record that a command was refused.  It counts as failed, and the caller
 * waiting for it raises error_message as an error.
 */
bool
pgraft_refuse_command(int64_t timestamp, const char *error_message)
{
	pgraft_worker_state_t *state;
	Latch	   *waiter = NULL;
	bool		found = false;
	int			i;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return false;

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->status_count; i++)
	{
		int			index = (state->status_head + i) % MAX_COMMANDS;
		pgraft_command_t *cmd = &state->status_commands[index];

		if (cmd->timestamp == timestamp)
		{
			cmd->status = COMMAND_STATUS_FAILED;
			cmd->refused = true;
			strlcpy(cmd->error_message, error_message,
					sizeof(cmd->error_message));
			waiter = cmd->waiter;
			found = true;
			break;
		}
	}
	SpinLockRelease(&state->mutex);

	if (waiter != NULL)
		SetLatch(waiter);

	return found;
}

/*
 * Remove completed commands from status buffer
 */
bool
pgraft_remove_completed_commands(void)
{
	pgraft_worker_state_t *state;
	int			removed = 0;
	int			kept = 0;
	int			i;

	state = pgraft_worker_get_state();
	if (state == NULL) {
		return false;
	}

	SpinLockAcquire(&state->mutex);

	/*
	 * Compact in place, keeping the ring's head where it is.
	 *
	 * "kept" is the number of survivors written so far, so the destination
	 * slot for the next survivor is head + kept.  The head must NOT be
	 * advanced afterwards: the survivors were compacted to start at the
	 * existing head, and moving the head past them would hide exactly the
	 * entries we meant to keep (and expose the stale slots behind them).
	 */
	for (i = 0; i < state->status_count; i++) {
		int			index = (state->status_head + i) % MAX_COMMANDS;
		COMMAND_STATUS status = state->status_commands[index].status;

		if (status == COMMAND_STATUS_COMPLETED || status == COMMAND_STATUS_FAILED) {
			removed++;
		} else {
			if (removed > 0) {
				int			new_index = (state->status_head + kept) % MAX_COMMANDS;

				state->status_commands[new_index] = state->status_commands[index];
			}
			kept++;
		}
	}

	state->status_count = kept;

	SpinLockRelease(&state->mutex);

	if (removed > 0) {
		elog(LOG, "pgraft: removed %d completed commands from status buffer", removed);
	}

	return true;
}

/*
 * Enqueue a Raft log entry for application to PostgreSQL.
 *
 * CALLED FROM A GO THREAD.  This is the producer half of the single-producer/
 * single-consumer ring described in pgraft_core.h, and it runs on the Go raft
 * goroutine rather than on a PostgreSQL backend thread.  It therefore must
 * not do any of the following, all of which are unsafe off the main thread:
 *
 *   - call elog()/ereport() at any level (elog(ERROR) siglongjmps into the
 *     main thread's exception stack; even elog(LOG) touches process-global
 *     error state and the log pipe),
 *   - call ShmemInitStruct() or otherwise take an LWLock (they touch MyProc),
 *   - acquire the worker state spinlock (shared with backend producers).
 *
 * So it uses only the pointer published by pgraft_apply_queue_attach() and
 * plain atomics, and it reports failures through counters that the background
 * worker drains from its own context.  Keep it that way.
 */
static pgraft_worker_state_t *volatile apply_queue_state = NULL;

/*
 * Serialized snapshot handed from the worker to the Go layer: a pointer to a
 * malloc'd pgraft_snapshot_handoff, or 0.  Process-local, like the Go layer
 * itself.
 */
typedef struct pgraft_snapshot_handoff
{
	uint64		raft_index;
	size_t		len;
	char	   *data;
} pgraft_snapshot_handoff;

static pg_atomic_uint64 snapshot_handoff;

void
pgraft_apply_queue_attach(pgraft_worker_state_t *state)
{
	uint64		write_pos;

	/*
	 * Discard whatever an earlier worker left in the ring.  Its Go layer is
	 * gone, and so is any snapshot image a slot points to.  Nothing is lost:
	 * the entries were not applied, so the store's applied index is still
	 * below them and raft hands them out again once it starts.  No producer
	 * can be running yet, so the consumer may move apply_read here.
	 */
	write_pos = pg_atomic_read_u64(&state->apply_write);
	if (pg_atomic_read_u64(&state->apply_read) != write_pos)
	{
		elog(LOG, "pgraft: discarding " UINT64_FORMAT " entries left in the apply queue by a previous worker",
			 write_pos - pg_atomic_read_u64(&state->apply_read));
		pg_atomic_write_u64(&state->apply_read, write_pos);
	}

	pg_atomic_init_u64(&snapshot_handoff, 0);

	/*
	 * Publish the queue only once the struct is fully initialized: the
	 * barrier keeps the producer from observing the pointer before the
	 * counters it is about to read.
	 */
	pg_write_barrier();
	apply_queue_state = state;
}

/*
 * Put one slot in the ring.  See pgraft_core.h for the kinds of slot.
 */
static int
pgraft_enqueue_apply_slot(int kind, uint64 raft_index, uint64 raft_term,
						  const char *data, size_t data_len, char *payload)
{
	pgraft_worker_state_t *state = apply_queue_state;
	pgraft_apply_entry_t *entry;
	uint64		write_pos;
	uint64		read_pos;

	/*
	 * No consumer has attached yet.  The entry is not dropped: the caller
	 * keeps it and tries again.
	 */
	if (state == NULL)
		return PGRAFT_ENQUEUE_RETRY;

	/*
	 * An entry copied into the slot must leave room for a NUL terminator.
	 * The data is later treated as a C string (data[0] == '{' checks, json-c
	 * parsing), so it must be terminated.  The Go layer passes larger
	 * entries, like snapshot images, by pointer, so this is not reached.
	 */
	if (kind == PGRAFT_APPLY_KIND_ENTRY && payload == NULL &&
		data_len > PGRAFT_APPLY_INLINE_PAYLOAD)
	{
		pg_atomic_fetch_add_u64(&state->apply_dropped_size, 1);
		return PGRAFT_ENQUEUE_TOO_LARGE;
	}

	/* Producer owns apply_write; it only needs to observe the consumer's
	 * progress in apply_read. */
	write_pos = pg_atomic_read_u64(&state->apply_write);
	read_pos = pg_atomic_read_u64(&state->apply_read);

	/*
	 * Full.  Tell the caller to wait for the worker to drain the ring rather
	 * than discarding a committed entry, which would leave this node's state
	 * permanently behind the rest of the cluster.
	 */
	if (write_pos - read_pos >= (uint64) MAX_APPLY_ENTRIES)
	{
		pg_atomic_fetch_add_u64(&state->apply_full_waits, 1);
		return PGRAFT_ENQUEUE_RETRY;
	}

	entry = &state->apply_queue[write_pos % MAX_APPLY_ENTRIES];
	entry->raft_index = raft_index;
	entry->raft_term = raft_term;
	entry->kind = kind;
	entry->payload = payload;
	entry->data_len = data_len;
	if (kind == PGRAFT_APPLY_KIND_ENTRY && payload == NULL)
	{
		if (data != NULL && data_len > 0)
			memcpy(entry->data, data, data_len);
		/* Always NUL-terminate so downstream C-string use is safe. */
		entry->data[data_len] = '\0';
	}
	else
		entry->data[0] = '\0';
	entry->applied = false;
	/* gettimeofday() underneath: safe on a Go thread */
	entry->enqueued_at = (int64) GetCurrentTimestamp();

	/*
	 * Publish the slot contents before publishing the new write position, so
	 * the consumer can never observe an index it is allowed to read while the
	 * payload is still being written.
	 */
	pg_write_barrier();
	pg_atomic_write_u64(&state->apply_write, write_pos + 1);

	return PGRAFT_ENQUEUE_OK;
}

int
pgraft_enqueue_apply_entry(uint64 raft_index, uint64 raft_term, const char *data, size_t data_len)
{
	return pgraft_enqueue_apply_slot(PGRAFT_APPLY_KIND_ENTRY, raft_index, raft_term,
									 data, data_len, NULL);
}

/*
 * Queue a committed entry too large for a slot.  payload is a malloc'd copy
 * of len bytes followed by a NUL; when this returns PGRAFT_ENQUEUE_OK the
 * consumer owns it, otherwise the caller still does.
 */
int
pgraft_enqueue_large_apply_entry(uint64 raft_index, uint64 raft_term, char *payload, size_t len)
{
	return pgraft_enqueue_apply_slot(PGRAFT_APPLY_KIND_ENTRY, raft_index, raft_term,
									 NULL, len, payload);
}

/*
 * Queue the restore of a snapshot taken at raft_index.  snapshot is a
 * malloc'd image of len bytes; once this returns PGRAFT_ENQUEUE_OK the worker
 * owns it and frees it, otherwise it still belongs to the caller.
 */
int
pgraft_enqueue_snapshot_restore(uint64 raft_index, char *snapshot, size_t len)
{
	return pgraft_enqueue_apply_slot(PGRAFT_APPLY_KIND_SNAPSHOT_RESTORE,
									 raft_index, 0, NULL, len, snapshot);
}

/*
 * Queue a request to serialize the store once entry raft_index, the last
 * entry queued before it, has been applied.
 */
int
pgraft_enqueue_snapshot_take(uint64 raft_index)
{
	return pgraft_enqueue_apply_slot(PGRAFT_APPLY_KIND_SNAPSHOT_TAKE,
									 raft_index, 0, NULL, 0, NULL);
}

/*
 * Queue the note that entry raft_index had nothing to apply to the store.
 */
int
pgraft_enqueue_position(uint64 raft_index)
{
	return pgraft_enqueue_apply_slot(PGRAFT_APPLY_KIND_POSITION,
									 raft_index, 0, NULL, 0, NULL);
}

/*
 * Offer a serialized snapshot to the Go layer.  Worker only.  An earlier
 * image the Go layer has not taken yet is superseded and freed.
 */
void
pgraft_snapshot_offer(uint64 raft_index, char *data, size_t len)
{
	pgraft_snapshot_handoff *h;
	pgraft_snapshot_handoff *old;

	h = malloc(sizeof(*h));
	if (h == NULL)
	{
		free(data);
		elog(WARNING, "pgraft: out of memory offering a snapshot at index " UINT64_FORMAT,
			 raft_index);
		return;
	}
	h->raft_index = raft_index;
	h->len = len;
	h->data = data;

	old = (pgraft_snapshot_handoff *) (uintptr_t)
		pg_atomic_exchange_u64(&snapshot_handoff, (uint64) (uintptr_t) h);
	if (old != NULL)
	{
		free(old->data);
		free(old);
	}
}

/*
 * Take the snapshot the worker offered, if any.  Returns the malloc'd image,
 * which the caller must free, or NULL.  Lock-free and elog-free: called from
 * a Go thread.
 */
char *
pgraft_snapshot_take(uint64 *raft_index, size_t *len)
{
	pgraft_snapshot_handoff *h;
	char	   *data;

	if (apply_queue_state == NULL)
		return NULL;

	h = (pgraft_snapshot_handoff *) (uintptr_t)
		pg_atomic_exchange_u64(&snapshot_handoff, 0);
	if (h == NULL)
		return NULL;

	*raft_index = h->raft_index;
	*len = h->len;
	data = h->data;
	free(h);
	return data;
}

/*
 * Dequeue a Raft log entry for application to PostgreSQL.
 *
 * Consumer half of the ring; called only from the background worker's main
 * thread, which is the sole owner of apply_read.
 */
bool
pgraft_dequeue_apply_entry(pgraft_apply_entry_t *entry)
{
	pgraft_worker_state_t *state;
	uint64		read_pos;
	uint64		write_pos;

	if (entry == NULL)
		return false;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return false;

	read_pos = pg_atomic_read_u64(&state->apply_read);
	write_pos = pg_atomic_read_u64(&state->apply_write);

	if (read_pos == write_pos)
		return false;			/* empty */

	/* Pair with the producer's write barrier: do not read the slot before we
	 * have observed the published write position. */
	pg_read_barrier();

	*entry = state->apply_queue[read_pos % MAX_APPLY_ENTRIES];

	/* Release the slot only after the copy is complete. */
	pg_write_barrier();
	pg_atomic_write_u64(&state->apply_read, read_pos + 1);

	return true;
}

/*
 * Report what the producer of the apply queue has counted.
 *
 * The producer cannot log (see pgraft_enqueue_apply_entry), so the worker
 * does it from here, where elog() is safe.  A full queue only made raft wait
 * and is worth a LOG; an entry that was skipped is missing on this node.
 *
 * The count of skipped entries moves to the total that
 * pgraft.get_apply_queue_stats() shows.  It is decremented by what was read
 * (the producer only ever increments it, so nothing it adds meanwhile is
 * lost) and only then added to the total, so a reader never misses an entry.
 */
void
pgraft_apply_queue_report(void)
{
	pgraft_worker_state_t *state;
	uint64		waits;
	uint64		size;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return;

	waits = pg_atomic_exchange_u64(&state->apply_full_waits, 0);
	if (waits > 0)
		elog(LOG, "pgraft: apply queue was full on " UINT64_FORMAT
			 " attempts (capacity %d); raft waited for it to drain",
			 waits, MAX_APPLY_ENTRIES);

	size = pg_atomic_read_u64(&state->apply_dropped_size);
	if (size > 0)
	{
		pg_atomic_fetch_sub_u64(&state->apply_dropped_size, (int64) size);
		pg_atomic_fetch_add_u64(&state->apply_dropped_size_total, (int64) size);
		elog(WARNING, "pgraft: skipped " UINT64_FORMAT
			 " committed entries whose payload exceeded %zu bytes",
			 size, PGRAFT_APPLY_INLINE_PAYLOAD);
	}
}

/*
 * Check if apply queue is empty
 */
bool
pgraft_apply_queue_is_empty(void)
{
	pgraft_worker_state_t *state;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return true;

	return pg_atomic_read_u64(&state->apply_read) ==
		pg_atomic_read_u64(&state->apply_write);
}

/*
 * Get number of entries in apply queue
 */
int
pgraft_get_apply_queue_count(void)
{
	pgraft_worker_state_t *state;
	uint64		pending;

	state = pgraft_worker_get_state();
	if (state == NULL)
		return 0;

	/* Read write before read so a concurrent dequeue can only make this
	 * estimate smaller, never negative. */
	pending = pg_atomic_read_u64(&state->apply_write) -
		pg_atomic_read_u64(&state->apply_read);

	return (int) Min(pending, (uint64) MAX_APPLY_ENTRIES);
}
