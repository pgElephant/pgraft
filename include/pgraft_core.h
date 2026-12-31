#ifndef PGRAFT_CORE_H
#define PGRAFT_CORE_H

#include "postgres.h"
#include "port/atomics.h"
#include "storage/condition_variable.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/dsa.h"

/* Worker status enum */
typedef enum
{
	WORKER_STATUS_IDLE = 0,
	WORKER_STATUS_INITIALIZING = 1,
	WORKER_STATUS_RUNNING = 2,
	WORKER_STATUS_STOPPING = 3,
	WORKER_STATUS_STOPPED = 4
}			WORKER_STATUS;

/* Command types for worker queue */
typedef enum
{
	COMMAND_INIT = 1,			/* no longer queued; raft starts with the worker */
	COMMAND_ADD_NODE = 2,
	COMMAND_REMOVE_NODE = 3,
	/* 4 to 6 were the log commands of 2.0 */
	COMMAND_SHUTDOWN = 7,
	COMMAND_KV_PUT = 8,
	COMMAND_KV_DELETE = 9,
	COMMAND_TRANSFER_LEADERSHIP = 10,
	COMMAND_KV_TXN = 11,		/* conditional write or transaction */
	COMMAND_LEASE_GRANT = 12,
	COMMAND_LEASE_REVOKE = 13,
	COMMAND_ADD_LEARNER = 20,
	COMMAND_PROMOTE_LEARNER = 21,
	COMMAND_KV_COMPACT = 30,	/* compaction of the store's history */
	COMMAND_AUTH = 40			/* change of the client users and roles */
}			COMMAND_TYPE;

/* Commands that carry a raft entry for the key/value store */
#define PGRAFT_IS_KV_COMMAND_TYPE(type) \
	((type) == COMMAND_KV_PUT || (type) == COMMAND_KV_DELETE || \
	 (type) == COMMAND_KV_TXN || (type) == COMMAND_KV_COMPACT || \
	 (type) == COMMAND_LEASE_GRANT || (type) == COMMAND_LEASE_REVOKE || \
	 (type) == COMMAND_AUTH)

/* Commands that change the membership and carry the member in node_id */
#define PGRAFT_IS_MEMBERSHIP_COMMAND(type) \
	((type) == COMMAND_ADD_NODE || (type) == COMMAND_REMOVE_NODE || \
	 (type) == COMMAND_ADD_LEARNER || (type) == COMMAND_PROMOTE_LEARNER)

/* Command status enum */
typedef enum
{
	COMMAND_STATUS_PENDING = 0,
	COMMAND_STATUS_PROCESSING = 1,
	COMMAND_STATUS_COMPLETED = 2,	/* handed to raft (proposed) */
	COMMAND_STATUS_FAILED = 3,
	COMMAND_STATUS_APPLIED = 4		/* committed and applied on this node */
}			COMMAND_STATUS;

/* Command structure with status tracking */
typedef struct
{
	COMMAND_TYPE type;
	int			node_id;
	char		address[256];
	int			port;
	char		cluster_id[256];
	/* KV operation fields */
	char		kv_key[256];		/* For KV operations */

	/*
	 * The raft entry of a KV operation, in the key/value store's dynamic
	 * shared memory area, so that its size is not fixed here.  The worker
	 * frees it when it takes the command.  If there was no memory for it,
	 * kv_payload is invalid and kv_spare the number, from 1, of the place in
	 * spare_payloads that has it.
	 */
	dsa_pointer kv_payload;
	int			kv_spare;
	size_t		kv_payload_len;
	char		kv_client_id[64];	/* The caller looks the command up by it */
	/* Status tracking */
	COMMAND_STATUS status;
	char		error_message[512]; /* Error message if failed */
	bool		refused;			/* Failed as not allowed: raise an error */
	int64_t		timestamp;			/* Command timestamp */
	struct Latch *waiter;		/* of the session, set when the outcome is known */
}			pgraft_command_t;

/* Command queue configuration */
#define MAX_COMMANDS 100
#define MAX_APPLY_ENTRIES 1000

/*
 * Room for the raft entries of queued deletes and compactions when dynamic
 * shared memory has run out, since they are what frees some.
 */
#define PGRAFT_SPARE_PAYLOADS		8
#define PGRAFT_SPARE_PAYLOAD_SIZE	32768

/*
 * What an apply ring slot asks the worker to do.
 *
 * ENTRY applies a committed raft entry.  One of up to
 * PGRAFT_APPLY_INLINE_PAYLOAD bytes is carried in data[].  A larger one is
 * carried as a pointer to a malloc'd, NUL-terminated copy (payload, data_len
 * bytes), so the size of an entry is not limited by the size of a slot.
 *
 * SNAPSHOT_RESTORE replaces the key/value store with a raft snapshot taken at
 * raft_index.  The slot carries a pointer to a malloc'd copy of the snapshot
 * (payload, data_len bytes).
 *
 * A payload pointer is only meaningful inside the background worker process,
 * which is both the only producer (its Go threads) and the only consumer of
 * the ring; the ring is emptied whenever a worker starts, so a pointer can
 * never outlive the process that allocated it.  The consumer frees it once
 * the slot is done with.
 *
 * SNAPSHOT_TAKE asks the worker to serialize the store as it stands once
 * every entry up to and including raft_index has been applied, which is
 * exactly when the worker reaches this slot.
 *
 * POSITION says that raft_index was an entry with nothing to apply to the
 * store: a membership change, or the empty entry a new leader starts its
 * term with.  It moves the store's log position, which consistent reads wait
 * for, past the entry once everything before it has been applied.
 *
 * Going through the ring keeps all of them in raft log order.
 */
#define PGRAFT_APPLY_KIND_ENTRY				0
#define PGRAFT_APPLY_KIND_SNAPSHOT_RESTORE	1
#define PGRAFT_APPLY_KIND_SNAPSHOT_TAKE		2
#define PGRAFT_APPLY_KIND_POSITION			3

/* Apply entry structure for Raft log application */
typedef struct
{
	uint64		raft_index;			/* Raft log index */
	uint64		raft_term;			/* Term of the entry (ENTRY only) */
	int			kind;				/* PGRAFT_APPLY_KIND_* */
	char	   *payload;			/* malloc'd data too large for data[] */
	char		data[4096];			/* Entry data */
	size_t		data_len;			/* Data length */
	bool		applied;			/* Whether applied to PostgreSQL */
	int64		enqueued_at;		/* when queued, for the apply time statistic */
}			pgraft_apply_entry_t;

/* Background worker state structure */
typedef struct
{
	int			node_id;
	char		address[256];
	int			port;
	WORKER_STATUS status;

	/*
	 * Protects the command and status circular buffers and their
	 * head/tail/count indices below.  Client backends (producers) and the
	 * background worker (consumer) mutate these concurrently, so every
	 * head/tail/count update must be done while holding this spinlock.
	 *
	 * NOTE: this lock deliberately does NOT cover the apply queue further
	 * down; see the comment there.
	 */
	slock_t		mutex;

	/* Monotonic id source used to uniquely identify queued commands
	 * (replaces the old 1-second-granularity time(NULL) key, which collided
	 * for commands queued within the same second). */
	int64_t		next_command_id;

	/* Fixed-size circular buffer for commands */
	pgraft_command_t commands[MAX_COMMANDS];
	int			command_head;		/* Index of next command to process */
	int			command_tail;		/* Index of next slot to write */
	int			command_count;		/* Number of commands in queue */
	bool		spare_used[PGRAFT_SPARE_PAYLOADS];
	char		spare_payloads[PGRAFT_SPARE_PAYLOADS][PGRAFT_SPARE_PAYLOAD_SIZE];
	struct Latch *worker_latch; /* set when a command is queued, or NULL */
	ConditionVariable queue_room;	/* sessions waiting for room, in turn */

	/* Fixed-size circular buffer for command status */
	pgraft_command_t status_commands[MAX_COMMANDS];
	int			status_head;		/* Index of next status to read */
	int			status_tail;		/* Index of next slot to write */
	int			status_count;		/* Number of status entries */

	/*
	 * Single-producer/single-consumer ring of Raft entries awaiting local
	 * application.
	 *
	 * The producer is the Go raft goroutine, which reaches this queue through
	 * pgraft_enqueue_for_apply_from_go().  That thread is NOT a PostgreSQL
	 * backend thread: it must never acquire a PostgreSQL lock, call elog(),
	 * or run ShmemInitStruct().  So this queue is deliberately NOT covered by
	 * "mutex" above.  Instead apply_write/apply_read are monotonically
	 * increasing atomic counters (slot = counter % MAX_APPLY_ENTRIES), written
	 * only by the producer and the consumer respectively, which makes the
	 * whole enqueue path lock-free and elog-free.
	 *
	 * The producer never discards an entry that fits: when the ring is full
	 * it is told to retry, and the Go layer holds back raft (no Advance())
	 * until there is room.  Those waits, and payloads that can never fit,
	 * are counted rather than logged; the background worker reports the
	 * counters from its own (safe) context.
	 */
	pgraft_apply_entry_t apply_queue[MAX_APPLY_ENTRIES];
	pg_atomic_uint64 apply_write;	/* entries ever enqueued (producer only) */
	pg_atomic_uint64 apply_read;	/* entries ever dequeued (consumer only) */
	pg_atomic_uint64 apply_full_waits;	/* attempts on which the producer found
										 * the ring full and had to wait */
	pg_atomic_uint64 apply_dropped_size;	/* refused: payload too large */
	pg_atomic_uint64 apply_dropped_detached;	/* producer found no consumer
												 * and had to wait */
	pg_atomic_uint64 last_applied_index;	/* last Raft index applied here */

	/*
	 * Apply health, written only by the background worker and read without
	 * a lock by pgraft.get_apply_queue_stats().  The producer's
	 * apply_dropped_size is moved into apply_dropped_size_total when the
	 * worker reports it, so the sum of both is every entry skipped since
	 * startup.
	 */
	pg_atomic_uint64 apply_dropped_size_total;
	pg_atomic_uint64 apply_rejected_total;	/* entries rejected on apply */
	pg_atomic_uint64 apply_retry_index; /* entry being retried, or 0 */
	pg_atomic_uint64 apply_retry_attempts;	/* failed attempts on it so far */
}			pgraft_worker_state_t;

/*
 * Maximum cluster members, voters and learners together.  The member list
 * in shared memory has this many slots; PGRAFT_STATS_MAX_PEERS matches it.
 */
#define PGRAFT_MAX_NODES 64

/*
 * Member IDs derived from a member's name are at or above this, which keeps
 * them clear of the small IDs given explicitly or carried over from 2.0.
 */
#define PGRAFT_DERIVED_ID_BASE ((uint32) 1 << 30)

/* Core consensus types */
typedef struct pgraft_node
{
	int32_t		id;
	char		address[256];
	int32_t		port;
	bool		is_leader;
	bool		is_learner;		/* receives the log but does not vote */
	int64_t		match_index;	/* log index held, as tracked by the leader;
								 * -1 when this node is not the leader */
}			pgraft_node_t;

typedef struct pgraft_cluster
{
	bool		initialized;	/* Whether the core system is initialized */
	int32_t		node_id;
	int64_t		current_term;
	int64_t		leader_id;
	char		state[32];		/* "leader", "follower", "candidate" */
	int32_t		num_nodes;
	pgraft_node_t nodes[PGRAFT_MAX_NODES];
	
	/* Performance metrics */
	int64_t		messages_processed;
	int64_t		heartbeats_sent;
	int64_t		elections_triggered;
	
	/* Mutex for thread safety */
	slock_t		mutex;
}			pgraft_cluster_t;

/* Core consensus functions */
int			pgraft_core_init(int32_t node_id, const char *address, int32_t port);
int			pgraft_core_add_node(int32_t node_id, const char *address, int32_t port,
								 bool is_learner);
void		pgraft_core_set_voter(int32_t node_id);
void		pgraft_core_count_activity(int64 messages, int64 heartbeats, int64 elections);
int			pgraft_core_remove_node(int32_t node_id);
int			pgraft_core_get_cluster_state(pgraft_cluster_t *cluster);
int			pgraft_core_update_cluster_state(int64_t leader_id, int64_t current_term, const char *state);
int			pgraft_core_update_nodes(int32_t num_nodes, int32_t *node_ids, char **addresses,
										 int32_t *ports);
int			pgraft_core_update_node_progress(int32_t num_nodes, const int32_t *node_ids,
											 const bool *is_learner,
											 const int64_t *match_index);
bool		pgraft_core_is_leader(void);
int64_t		pgraft_core_get_leader_id(void);
int64_t		pgraft_core_get_current_term(void);
void		pgraft_core_cleanup(void);

/* Shared memory functions */
void		pgraft_core_init_shared_memory(void);
pgraft_cluster_t *pgraft_core_get_shared_memory(void);

/* Background worker functions */
void		pgraft_worker_main(Datum main_arg);
void		pgraft_main(Datum main_arg);
void		pgraft_register_worker(void);
void		pgraft_notify_main(Datum main_arg);
void		pgraft_register_notify_worker(void);

/* Worker control functions */
pgraft_worker_state_t *pgraft_worker_get_state(void);

/* Command queue functions */
bool		pgraft_queue_command(COMMAND_TYPE type, int node_id, const char *address, int port,
								 const char *cluster_id, const char *client_id);
bool		pgraft_queue_kv_command(COMMAND_TYPE type, const char *key, dsa_pointer payload,
									const char *spare_payload, size_t payload_len,
									const char *client_id);
bool		pgraft_wait_for_queue_room(bool spare_payload);
bool		pgraft_dequeue_command(pgraft_command_t *cmd);
bool		pgraft_withdraw_command(const char *client_id);
void		pgraft_withdraw_command_callback(int code, Datum client_id);
const char *pgraft_spare_payload(void);
void		pgraft_set_worker_latch(struct Latch *latch);
bool		pgraft_queue_is_empty(void);

/* Command status functions */
bool		pgraft_add_command_to_status(pgraft_command_t *cmd);
bool		pgraft_get_command_status(int64_t timestamp, pgraft_command_t *status_cmd);
bool		pgraft_update_command_status(int64_t timestamp, COMMAND_STATUS status, const char *error_message);
bool		pgraft_set_command_node(int64_t timestamp, int node_id);
bool		pgraft_refuse_command(int64_t timestamp, const char *error_message);
bool		pgraft_remove_completed_commands(void);

/*
 * Look up the most recent queued or processed command carrying the given
 * client id (pending commands included), and mark processed commands with a
 * client id as applied once their raft entry has been applied locally (or
 * as failed when the entry was rejected).
 * Implemented in pgraft_core.c.
 */
bool		pgraft_find_command_by_client_id(const char *client_id, pgraft_command_t *cmd);
void		pgraft_mark_command_applied(const char *client_id);
void		pgraft_mark_command_rejected(const char *client_id, const char *reason);

/*
 * Wait for a queued command to be applied or to fail, bounded by
 * pgraft.write_timeout and ended by a cancel request.  Functions that wait
 * for a commit must use this rather than a loop of their own.
 * Implemented in pgraft_core.c.
 */
typedef enum
{
	PGRAFT_WAIT_APPLIED,		/* committed and applied on this node */
	PGRAFT_WAIT_FAILED,			/* failed; cmd->error_message says why */
	PGRAFT_WAIT_TIMED_OUT		/* no outcome within pgraft.write_timeout */
} pgraft_wait_result;

pgraft_wait_result pgraft_wait_for_command(const char *client_id,
										   uint32 wait_event_info,
										   pgraft_command_t *cmd);
pgraft_wait_result pgraft_wait_for_change(const char *client_id,
										  uint32 wait_event_info,
										  pgraft_command_t *cmd);

/*
 * Largest payload a slot of the apply ring carries itself: its data buffer
 * less room for the NUL terminator.  The Go layer hands over anything larger
 * with pgraft_enqueue_large_apply_entry().
 */
#define PGRAFT_APPLY_INLINE_PAYLOAD (sizeof(((pgraft_apply_entry_t *) 0)->data) - 1)

/* Results of pgraft_enqueue_apply_entry() */
#define PGRAFT_ENQUEUE_OK		0	/* entry is in the ring */
#define PGRAFT_ENQUEUE_RETRY	1	/* ring full or no consumer yet: try again */
#define PGRAFT_ENQUEUE_TOO_LARGE	(-1)	/* payload can never fit */

/* Apply queue functions (for Raft log replication) */
int			pgraft_enqueue_apply_entry(uint64 raft_index, uint64 raft_term, const char *data, size_t data_len);
int			pgraft_enqueue_large_apply_entry(uint64 raft_index, uint64 raft_term, char *payload, size_t len);
int			pgraft_enqueue_snapshot_restore(uint64 raft_index, char *snapshot, size_t len);
int			pgraft_enqueue_snapshot_take(uint64 raft_index);
int			pgraft_enqueue_position(uint64 raft_index);
bool		pgraft_dequeue_apply_entry(pgraft_apply_entry_t *entry);

/*
 * Hand-off of a serialized snapshot from the worker to the Go layer.  The
 * worker offers a malloc'd image taken at raft_index (replacing, and freeing,
 * any image not yet taken); the Go layer takes it and becomes responsible for
 * freeing it.  Both are lock-free; take is safe on a Go thread.
 */
void		pgraft_snapshot_offer(uint64 raft_index, char *data, size_t len);
char	   *pgraft_snapshot_take(uint64 *raft_index, size_t *len);
bool		pgraft_apply_queue_is_empty(void);
int			pgraft_get_apply_queue_count(void);

/*
 * Publish the worker state to the lock-free producer path.  MUST be called by
 * the background worker (from its own process, on its own thread) before the
 * Go library is started, because pgraft_enqueue_apply_entry() may then be
 * called from a Go thread that cannot safely resolve shared memory itself.
 * Anything a previous worker left in the ring is discarded (see
 * pgraft_apply_queue_attach()).
 */
void		pgraft_apply_queue_attach(pgraft_worker_state_t *state);

/* Drain and report producer-side drop counters (worker context only). */
void		pgraft_apply_queue_report(void);

/*
 * Wait events for the worker's main loop and for a backend waiting for a
 * key/value write to be applied.  On PostgreSQL 17 and later these are
 * custom events ("PgraftWorkerMain", "PgraftKvApply") shown in
 * pg_stat_activity; before that they are plain PG_WAIT_EXTENSION.
 * Implemented in pgraft.c.
 */
uint32		pgraft_wait_event_worker_main(void);
uint32		pgraft_wait_event_kv_apply(void);
uint32		pgraft_wait_event_kv_watch(void);
uint32		pgraft_wait_event_command_queue(void);
uint32		pgraft_wait_event_membership_change(void);
uint32		pgraft_wait_event_leadership_transfer(void);

/* A member has asked for the cluster ID.  Implemented in pgraft.c. */
void		pgraft_cluster_id_requested(void);

/* Update cluster state from Go layer */
void		pgraft_update_shared_memory_from_go(void);

#endif
