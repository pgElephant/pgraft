#ifndef PGRAFT_KV_H
#define PGRAFT_KV_H

#include "postgres.h"
#include "storage/shmem.h"
#include "port/atomics.h"
#include "storage/lwlock.h"
#include "utils/dsa.h"

/* PostgreSQL 15 has no name for an invalid area handle. */
#ifndef DSA_HANDLE_INVALID
#define DSA_HANDLE_INVALID ((dsa_handle) DSM_HANDLE_INVALID)
#endif

/* Key/Value operation types */
typedef enum pgraft_kv_op_type
{
	PGRAFT_KV_PUT = 1,
	PGRAFT_KV_DELETE = 2,
	PGRAFT_KV_GET = 3,
	PGRAFT_KV_TXN = 4
} pgraft_kv_op_type_t;

/* Longest key, in bytes.  Values are bounded by pgraft.max_request_bytes. */
#define PGRAFT_KV_MAX_KEY_LEN	255

/*
 * One key and its value, in a single allocation in the store's dynamic
 * shared memory area.  data holds the key, a NUL, the value and a NUL.  The
 * lengths are authoritative and the store compares keys by length, so both
 * may hold any bytes; the terminators are a convenience for callers that
 * handle text, which is all the SQL functions and the raft entries carry.
 *
 * log_index is the raft index of the entry that last wrote the key, the same
 * on every node.
 *
 * The revisions have the meaning etcd gives them.  The store has a revision,
 * which starts at 1 and grows by one with every write that changes the
 * store; a transaction that changes several keys is one write.
 * create_revision is the store revision of the write that created the key,
 * mod_revision that of the write that last changed it, and version counts
 * the writes to the key since it was created, starting at 1.  A key that is
 * deleted and written again starts over.  Every node applies the same
 * entries in the same order, so all three are the same on every node.
 *
 * lease_id is reserved for expiring keys and is 0.
 */
typedef struct pgraft_kv_entry
{
	int64_t		version;		/* Writes to this key since it was created */
	int64_t		created_at;		/* Creation timestamp */
	int64_t		updated_at;		/* Last update timestamp */
	int64_t		log_index;		/* Raft index that last wrote this key */
	int64_t		create_revision;	/* Store revision that created the key */
	int64_t		mod_revision;	/* Store revision that last changed it */
	int64_t		lease_id;		/* Reserved; 0 */
	uint32		key_len;
	uint32		value_len;
	char		data[FLEXIBLE_ARRAY_MEMBER];
} pgraft_kv_entry_t;

#define PGRAFT_KV_ENTRY_KEY(e)		((e)->data)
#define PGRAFT_KV_ENTRY_VALUE(e)	((e)->data + (e)->key_len + 1)

/* Revision of a store that has never been written to, as in etcd */
#define PGRAFT_KV_FIRST_REVISION	1

/*
 * The outcome of a transaction, kept for the backend that waits for it.
 *
 * Every node works out the same outcome when it applies the entry, but only
 * the node the transaction was sent to has a backend waiting.  The worker
 * leaves the outcome here before it marks the command applied, and the
 * backend takes it.  The slots are used in turn, so an outcome nobody takes
 * (its backend was cancelled or timed out) is dropped when its slot comes up
 * again.
 */
#define PGRAFT_KV_RESULT_SLOTS		128
#define PGRAFT_KV_CLIENT_ID_LEN		64

typedef struct pgraft_kv_result_slot
{
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN]; /* empty: not in use */
	bool		succeeded;		/* the compares held */
	int64_t		revision;		/* store revision after the transaction */
	dsa_pointer response;		/* response document, or invalid */
	size_t		response_len;
} pgraft_kv_result_slot_t;

/*
 * Key/Value store state.
 *
 * This fixed part lives in the main shared memory segment.  The entries live
 * in a dynamic shared memory area, which the first process to use the store
 * creates and which grows and shrinks with the store's contents.  "index" is
 * an array, in that area, of pointers to the entries in key order (bytewise),
 * so a key is found by binary search and a range is read by walking it.
 */
typedef struct pgraft_kv_store
{
	dsa_handle	area;				/* DSA_HANDLE_INVALID until created */
	int			area_tranche;		/* LWLock tranche of the area */
	bool		loaded;				/* kv_store.dat has been read */

	dsa_pointer index;				/* dsa_pointer[index_capacity] */
	int64_t		index_capacity;
	int64_t		num_entries;		/* Entries in use in index */
	int64_t		total_bytes;		/* Size of the entries in an image */

	int64_t		total_operations;	/* Total number of operations performed */
	int64_t		last_applied_index;	/* Last Raft log index applied to store */
	int64_t		revision;			/* Store revision; see pgraft_kv_entry */

	/* Statistics */
	int64_t		puts;				/* Number of PUT operations */
	int64_t		deletes;			/* Number of DELETE operations */
	pg_atomic_uint64 gets;			/* Number of GET operations */

	/*
	 * Protects everything above but gets.  Readers take it shared for the
	 * whole of a read, however many keys it covers, so what they return is
	 * the store as it stood between two writes.
	 */
	LWLock	   *lock;

	/* Serializes writers of the on-disk copy (see pgraft_kv_save_to_disk) */
	LWLock	   *persist_lock;

	/* Outcomes of transactions; protected by result_lock */
	LWLock	   *result_lock;
	int			next_result;
	pgraft_kv_result_slot_t results[PGRAFT_KV_RESULT_SLOTS];

	/*
	 * Copy of last_applied_index that can be read without a lock, so that it
	 * is safe to read from any thread (the Go layer reads it).
	 */
	pg_atomic_uint64 last_applied_atomic;

	/*
	 * changes counts modifications of the store, saved_changes is its value
	 * in the copy on disk; the store needs saving when they differ.
	 */
	pg_atomic_uint64 changes;
	pg_atomic_uint64 saved_changes;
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
	int64_t		total_bytes;
} pgraft_kv_counters_t;

/* A copy of one entry, as returned by pgraft_kv_scan() */
typedef struct pgraft_kv_item
{
	char	   *key;			/* NUL-terminated copy */
	char	   *value;			/* likewise; NULL in a keys-only scan */
	uint32		key_len;
	uint32		value_len;
	int64_t		version;
	int64_t		log_index;
	int64_t		create_revision;
	int64_t		mod_revision;
	int64_t		lease_id;
} pgraft_kv_item_t;

/*
 * A transaction, with the shape of etcd's Txn: if every compare holds the
 * operations in "success" are applied, otherwise those in "failure".  It is
 * one raft entry and is applied under one hold of the store lock, so every
 * node takes the same branch at the same point of the log, no other write
 * falls between its operations, and it produces at most one store revision.
 *
 * A compare looks at one key.  A key that does not exist has version,
 * create_revision and mod_revision 0, which is how "the key must not exist"
 * is written, and no compare of its value holds.  Values compare bytewise.
 */
typedef enum pgraft_kv_cmp_target
{
	PGRAFT_KV_TARGET_VALUE = 1,
	PGRAFT_KV_TARGET_VERSION = 2,
	PGRAFT_KV_TARGET_CREATE = 3,
	PGRAFT_KV_TARGET_MOD = 4
} pgraft_kv_cmp_target_t;

typedef enum pgraft_kv_cmp_op
{
	PGRAFT_KV_CMP_EQUAL = 1,
	PGRAFT_KV_CMP_NOT_EQUAL = 2,
	PGRAFT_KV_CMP_LESS = 3,		/* the key's is less than the given one */
	PGRAFT_KV_CMP_GREATER = 4
} pgraft_kv_cmp_op_t;

typedef struct pgraft_kv_compare
{
	char	   *key;
	int			target;			/* pgraft_kv_cmp_target_t */
	int			op;				/* pgraft_kv_cmp_op_t */
	char	   *value;			/* for PGRAFT_KV_TARGET_VALUE */
	int64_t		number;			/* for the other targets */
} pgraft_kv_compare_t;

/* PGRAFT_KV_PUT, PGRAFT_KV_DELETE or PGRAFT_KV_GET (a read of one key) */
typedef struct pgraft_kv_txn_op
{
	int			type;
	char	   *key;
	char	   *value;			/* PGRAFT_KV_PUT only */
} pgraft_kv_txn_op_t;

typedef struct pgraft_kv_txn
{
	int			ncompares;
	pgraft_kv_compare_t *compares;
	int			nsuccess;
	pgraft_kv_txn_op_t *success;
	int			nfailure;
	pgraft_kv_txn_op_t *failure;
} pgraft_kv_txn_t;

/* Most compares, and most operations in a branch, of one transaction */
#define PGRAFT_KV_TXN_MAX_OPS	128

/* What one operation of the branch taken did */
typedef struct pgraft_kv_txn_response
{
	int			type;			/* as in pgraft_kv_txn_op_t */
	int64_t		count;			/* keys deleted, or keys read */
	pgraft_kv_item_t item;		/* PGRAFT_KV_GET with count 1: the key */
} pgraft_kv_txn_response_t;

typedef struct pgraft_kv_txn_result
{
	bool		succeeded;		/* every compare held */
	int64_t		revision;		/* store revision after the transaction */
	int			nresponses;		/* one per operation of the branch taken */
	pgraft_kv_txn_response_t *responses;
	bool		incomplete;		/* responses could not be copied out */
} pgraft_kv_txn_result_t;

/*
 * Results of the key/value write functions.  REJECTED is deterministic (the
 * same input is refused on every node).  NO_MEMORY and PERSIST_FAILED are
 * local to this node: the change could not be made for lack of shared memory,
 * or was made but could not be saved to disk.
 */
#define PGRAFT_KV_OK				0
#define PGRAFT_KV_NOT_FOUND			1
#define PGRAFT_KV_REJECTED			(-2)
#define PGRAFT_KV_PERSIST_FAILED	(-3)
#define PGRAFT_KV_NO_MEMORY			(-4)

/* Key/Value store functions */
void		pgraft_kv_init_shared_memory(void);
pgraft_kv_store_t *pgraft_kv_get_store(void);

/*
 * Attach this process to the store, creating its memory area and reading
 * kv_store.dat if no process has done so yet.  The other functions do this
 * themselves; the background worker calls it before raft starts, because raft
 * asks for the applied index from a thread that can do neither.
 */
void		pgraft_kv_startup(void);

/*
 * Key/Value operations.  A log_index of 0 is a local, unreplicated change,
 * which is saved to disk before the function returns; replicated changes are
 * saved by pgraft_kv_checkpoint().
 */
int			pgraft_kv_put(const char *key, const char *value, int64_t log_index);
char	   *pgraft_kv_get(const char *key, int64_t *version);
int			pgraft_kv_delete(const char *key, int64_t log_index);
bool		pgraft_kv_exists(const char *key);

/*
 * Read one key with its revisions, and the store revision the read saw, out
 * of one state of the store.  Either output may be NULL.  Returns whether the
 * key exists; what *item points to is palloc'd.
 */
bool		pgraft_kv_get_entry(const char *key, pgraft_kv_item_t *item,
								int64_t *revision);

/* The store revision as it stands */
int64_t		pgraft_kv_get_revision(void);

/*
 * Copy the entries with start_key <= key < end_key, in key order, out of one
 * state of the store.  A NULL start_key or end_key leaves that end open, and
 * a limit of 0 means no limit.  Returns the number of items; *items and what
 * it points to are palloc'd.
 */
int64_t		pgraft_kv_scan(const char *start_key, const char *end_key,
						   int64_t limit, bool keys_only,
						   pgraft_kv_item_t **items);

/* Key/Value persistence */
int			pgraft_kv_save_to_disk(const char *path);
int			pgraft_kv_save_to_disk_default(void);

/*
 * Save the store if it has changed since it was last saved.  Unless force is
 * set, does nothing when the last save was too recent.  Returns PGRAFT_KV_OK
 * or PGRAFT_KV_PERSIST_FAILED.
 */
int			pgraft_kv_checkpoint(bool force);

/* Key/Value statistics and monitoring */
int			pgraft_kv_get_stats(pgraft_kv_counters_t *stats);
char	   *pgraft_kv_list_keys(void);

/* Key/Value cleanup and maintenance */
void		pgraft_kv_reset(void);
void		pgraft_kv_check_local_write_allowed(const char *funcname);

/*
 * Queue a replicated operation for the background worker.  The raft entry is
 * built here and handed over in the store's memory area, so its size is
 * limited by pgraft.max_request_bytes and not by the command queue.  Raises
 * an ERROR if this node is not the leader, the entry is too large, the store
 * is at pgraft.quota_backend_bytes or the queue is full.
 */
int			pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, const char *client_id);

/*
 * Transactions.
 *
 * pgraft_kv_txn_validate() applies the rules a transaction must meet to be
 * proposed and returns NULL, or a palloc'd description of the first one it
 * breaks.
 *
 * pgraft_kv_queue_txn() queues a transaction for the background worker like
 * pgraft_kv_queue_operation(), raising the same errors.
 *
 * pgraft_kv_txn_apply() applies a committed transaction and fills *result,
 * whose contents are palloc'd.  Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED for
 * a transaction every node refuses alike, or PGRAFT_KV_NO_MEMORY, in which
 * case nothing was changed.
 */
char	   *pgraft_kv_txn_validate(const pgraft_kv_txn_t *txn);
int			pgraft_kv_queue_txn(const pgraft_kv_txn_t *txn, const char *client_id);
int			pgraft_kv_txn_apply(const pgraft_kv_txn_t *txn, int64_t log_index,
								pgraft_kv_txn_result_t *result);

/*
 * Leave the outcome of the transaction queued under client_id for the
 * backend waiting for it, and take it.  response is the response document or
 * NULL.  Taking returns false if there is no outcome under client_id; it
 * sets *response to a palloc'd copy, or to NULL if there is none.
 */
void		pgraft_kv_post_result(const char *client_id, bool succeeded,
								  int64_t revision, const char *response);
bool		pgraft_kv_take_result(const char *client_id, bool *succeeded,
								  int64_t *revision, char **response);

/*
 * Take the raft entry queued with a command out of the store's memory area.
 * Returns a palloc'd, NUL-terminated copy and frees the original, or NULL if
 * the command carries none.
 */
char	   *pgraft_kv_take_payload(dsa_pointer payload, size_t len);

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
 * Advance the applied index past an entry that was rejected rather than
 * applied.  Returns PGRAFT_KV_OK.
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
 * image that is not valid, PGRAFT_KV_NO_MEMORY or PGRAFT_KV_PERSIST_FAILED.
 */
char	   *pgraft_kv_serialize_snapshot(int64_t log_index, size_t *len);
int			pgraft_kv_restore_snapshot(int64_t log_index, const char *image, size_t len);

#endif