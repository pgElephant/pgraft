/*
 * pgraft_apply.h
 * Header for Raft log application to PostgreSQL
 *
 * This module handles applying committed Raft log entries to the local
 * PostgreSQL database on all nodes (leader and followers).
 */

#ifndef PGRAFT_APPLY_H
#define PGRAFT_APPLY_H

#include "postgres.h"
#include "c.h"

/* Operation types for Raft log entries */
typedef enum
{
	PGRAFT_OP_UNKNOWN = 0,
	PGRAFT_OP_INSERT = 1,
	PGRAFT_OP_UPDATE = 2,
	PGRAFT_OP_DELETE = 3,
	PGRAFT_OP_DDL = 4,
	PGRAFT_OP_KV_PUT = 5,		/* Key-value put (etcd-style) */
	PGRAFT_OP_KV_DELETE = 6		/* Key-value delete (etcd-style) */
}			PgRaftOperationType;

/* Raft log entry structure */
typedef struct PgRaftLogEntry
{
	uint64		index;			/* Raft log index */
	uint64		term;			/* Raft term */
	PgRaftOperationType op;		/* Operation type */
	char		database[64];	/* Target database */
	char		schema[64];		/* Target schema */
	char		sql[4096];		/* SQL statement or serialized data */
}			PgRaftLogEntry;

/* Key-value entry (etcd-compatible) */
typedef struct PgRaftKVEntry
{
	char		key[256];
	char		value[4096];
	uint64		version;		/* For MVCC */
}			PgRaftKVEntry;

/* Function declarations */

/*
 * Apply a committed Raft entry to local PostgreSQL
 * Called on BOTH leader and followers
 */
/*
 * Results of applying one committed raft entry.  REJECTED means the entry can
 * never be applied and would be refused identically on every node (malformed
 * payload, unknown operation, an invalid key); it is recorded as applied so
 * that every node moves past it.  RETRY means applying failed for a reason
 * local to this node, and the same entry must be tried again before anything
 * later is applied.
 */
#define PGRAFT_APPLY_OK			0
#define PGRAFT_APPLY_REJECTED	1
#define PGRAFT_APPLY_SKIPPED	2	/* the store already reflects the entry */
#define PGRAFT_APPLY_RETRY		(-1)

extern int	pgraft_apply_entry_to_postgres(uint64 raft_index, uint64 raft_term, const char *data, size_t len);

/*
 * Parse Raft log entry from serialized data
 */
extern PgRaftLogEntry *pgraft_parse_log_entry(const char *data, size_t len);

/*
 * Serialize Raft log entry for transmission
 */
extern char *pgraft_serialize_log_entry(PgRaftLogEntry *entry, size_t *out_len);

/*
 * Record applied index in shared memory (for crash recovery)
 */
extern void pgraft_record_applied_index(uint64 index);

/*
 * Get last applied index from shared memory
 */
extern uint64 pgraft_get_applied_index(void);

/*
 * Initialize application layer
 */
extern void pgraft_apply_init(void);

/*
 * Cleanup application layer
 */
extern void pgraft_apply_shutdown(void);

/*
 * Apply KV operation from JSON data.  raft_term is the term the entry itself
 * was appended to the log in, which every node sees alike.
 */
extern int pgraft_apply_kv_operation(uint64 raft_index, uint64 raft_term, const char *json_data, size_t len);

/*
 * Callback from Go layer to enqueue entry for application
 * This is called by the Go Raft implementation when an entry is committed
 */
extern PGDLLEXPORT int pgraft_enqueue_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, const char *data, unsigned long data_len);

/*
 * Callbacks from the Go layer: queue a committed entry too large for a slot
 * of the apply queue, ask how large an entry a slot carries itself, and ask
 * for the largest entry that may be proposed (pgraft.max_request_bytes).
 */
extern PGDLLEXPORT int pgraft_enqueue_large_for_apply_from_go(unsigned long long raft_index, unsigned long long raft_term, char *data, unsigned long data_len);
extern PGDLLEXPORT unsigned long pgraft_apply_inline_payload_from_go(void);
extern PGDLLEXPORT unsigned long pgraft_apply_max_payload_from_go(void);
extern PGDLLEXPORT int pgraft_log_level_from_go(void);
extern PGDLLEXPORT unsigned long pgraft_log_keep_entries_from_go(void);

/*
 * Callback from the Go layer asking how far the local state machine has been
 * advanced, so raft can be configured with Applied and skip redelivering
 * already-applied history.
 */
extern PGDLLEXPORT unsigned long long pgraft_applied_index_from_go(void);

/*
 * Callbacks from the Go layer for raft snapshots of the state machine: queue
 * the restore of a received or recovered snapshot, ask the worker to
 * serialize the state machine at an index, and collect the result.
 */
extern PGDLLEXPORT int pgraft_enqueue_snapshot_restore_from_go(unsigned long long raft_index, char *data, unsigned long data_len);
extern PGDLLEXPORT int pgraft_enqueue_snapshot_take_from_go(unsigned long long raft_index);

/*
 * Callbacks from the Go layer for consistent reads: note an entry that has
 * nothing to apply to the store in order with the others, and ask how far
 * the store has got through the raft log.
 */
extern PGDLLEXPORT int pgraft_enqueue_position_from_go(unsigned long long raft_index);
extern PGDLLEXPORT unsigned long long pgraft_log_position_from_go(void);
extern PGDLLEXPORT long long pgraft_revision_from_go(void);
extern PGDLLEXPORT char *pgraft_take_snapshot_from_go(unsigned long long *raft_index, unsigned long *data_len);

/*
 * Note: Key-value operations (put/get/delete) are declared in pgraft_kv.h
 */

#endif							/* PGRAFT_APPLY_H */

