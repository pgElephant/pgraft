#ifndef PGRAFT_KV_H
#define PGRAFT_KV_H

#include "postgres.h"
#include "storage/shmem.h"
#include "port/atomics.h"
#include "storage/lwlock.h"

/* Key/Value operation types */
typedef enum pgraft_kv_op_type
{
	PGRAFT_KV_PUT = 1,
	PGRAFT_KV_DELETE = 2,
	PGRAFT_KV_GET = 3
} pgraft_kv_op_type_t;

/* Key/Value entry structure */
typedef struct pgraft_kv_entry
{
	char		key[256];		/* Key (max 255 chars + null terminator) */
	char		value[1024];	/* Value (max 1023 chars + null terminator) */
	int64_t		version;		/* Version number for this key */
	int64_t		created_at;		/* Creation timestamp */
	int64_t		updated_at;		/* Last update timestamp */
	int64_t		log_index;		/* Raft log index that created/modified this entry */
	bool		deleted;		/* True if this entry is deleted */
} pgraft_kv_entry_t;

/* Key/Value store state */
typedef struct pgraft_kv_store
{
	/* Key/Value entries hash table (simple array for now) */
	pgraft_kv_entry_t entries[1000];	/* Support up to 1000 key/value pairs */
	int32_t		num_entries;			/* Current number of active entries */
	int64_t		total_operations;		/* Total number of operations performed */
	int64_t		last_applied_index;		/* Last Raft log index applied to store */
	
	/* Statistics */
	int64_t		puts;				/* Number of PUT operations */
	int64_t		deletes;			/* Number of DELETE operations */
	int64_t		gets;				/* Number of GET operations */
	
	/*
	 * Protects everything above.  An LWLock rather than a spinlock: lookups
	 * scan up to 1000 entries, which is far more than the few instructions a
	 * spinlock may be held for.
	 */
	LWLock	   *lock;

	/* Serializes writers of the on-disk copy (see pgraft_kv_save_to_disk) */
	LWLock	   *persist_lock;

	/*
	 * Copy of last_applied_index that can be read without a lock, so that it
	 * is safe to read from any thread (the Go layer reads it).
	 */
	pg_atomic_uint64 last_applied_atomic;
} pgraft_kv_store_t;

/* Store counters, for the statistics functions */
typedef struct pgraft_kv_counters
{
	int32_t		num_entries;
	int32_t		active_entries;
	int32_t		deleted_entries;
	int64_t		total_operations;
	int64_t		last_applied_index;
	int64_t		puts;
	int64_t		deletes;
	int64_t		gets;
} pgraft_kv_counters_t;

/* Log entry for key/value operations */
typedef struct pgraft_kv_log_entry
{
	pgraft_kv_op_type_t op_type;	/* Operation type (PUT/DELETE) */
	char		key[256];			/* Key */
	char		value[1024];		/* Value (empty for DELETE) */
	int64_t		timestamp;			/* Operation timestamp */
	char		client_id[64];		/* Client identifier */
} pgraft_kv_log_entry_t;

/*
 * Results of the key/value write functions.  REJECTED is deterministic (the
 * same input is refused on every node); PERSIST_FAILED means the change was
 * made in shared memory but could not be saved to disk.
 */
#define PGRAFT_KV_OK				0
#define PGRAFT_KV_NOT_FOUND			1
#define PGRAFT_KV_REJECTED			(-2)
#define PGRAFT_KV_PERSIST_FAILED	(-3)

/* Key/Value store functions */
void		pgraft_kv_init_shared_memory(void);
pgraft_kv_store_t *pgraft_kv_get_store(void);

/* Key/Value operations */
int			pgraft_kv_put(const char *key, const char *value, int64_t log_index);
int			pgraft_kv_get(const char *key, char *value, size_t value_size, int64_t *version);
int			pgraft_kv_delete(const char *key, int64_t log_index);
bool		pgraft_kv_exists(const char *key);

/* Key/Value replication (through Raft) */
int			pgraft_kv_replicate_put(const char *key, const char *value, const char *client_id);
int			pgraft_kv_replicate_delete(const char *key, const char *client_id);

/* Key/Value log application */
int			pgraft_kv_apply_log_entry(const pgraft_kv_log_entry_t *log_entry, int64_t log_index);

/* Key/Value persistence */
int			pgraft_kv_save_to_disk(const char *path);
int			pgraft_kv_load_from_disk(const char *path);
int			pgraft_kv_save_to_disk_default(void);

/* Key/Value statistics and monitoring */
int			pgraft_kv_get_stats(pgraft_kv_counters_t *stats);
char	   *pgraft_kv_list_keys(void);

/* Key/Value cleanup and maintenance */
void		pgraft_kv_compact(void);
void		pgraft_kv_reset(void);
void		pgraft_kv_check_local_write_allowed(const char *funcname);

/* Key/Value replication operations */
int			pgraft_kv_replicate_put(const char *key, const char *value, const char *client_id);
int			pgraft_kv_replicate_delete(const char *key, const char *client_id);
int			pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, const char *client_id);

/* Local KV operations (for apply callback) */
int			pgraft_kv_put_local(const char *key, const char *value, int64_t raft_index);
int			pgraft_kv_delete_local(const char *key, int64_t raft_index);

/*
 * Highest Raft index reflected in the persisted key/value store.  This is the
 * durable record of how far the local state machine has been advanced, and is
 * what the Go layer configures raft's Applied from after a restart.
 */
int64_t		pgraft_kv_get_last_applied_index(void);

/*
 * Advance the persisted applied index past an entry that was rejected rather
 * than applied.  Returns PGRAFT_KV_OK or PGRAFT_KV_PERSIST_FAILED.
 */
int			pgraft_kv_advance_applied_index(int64_t log_index);

/*
 * Raft snapshots of the store.  The image has the same layout as
 * kv_store.dat, with the snapshot's raft index as its applied index.
 *
 * pgraft_kv_serialize_snapshot() returns a malloc'd image of the store as it
 * stands, recorded as the state at log_index; the caller must ensure that
 * every entry up to log_index, and nothing after it, has been applied.
 * Returns NULL (after a WARNING) if memory runs out.
 *
 * pgraft_kv_restore_snapshot() replaces the store with an image taken at
 * log_index and saves it to disk.  It does nothing if the store has already
 * applied past log_index.  Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED for an
 * image that is not valid, or PGRAFT_KV_PERSIST_FAILED.
 */
char	   *pgraft_kv_serialize_snapshot(int64_t log_index, size_t *len);
int			pgraft_kv_restore_snapshot(int64_t log_index, const char *image, size_t len);

#endif