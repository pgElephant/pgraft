#ifndef PGRAFT_KV_H
#define PGRAFT_KV_H

#include "postgres.h"
#include "storage/shmem.h"
#include "port/atomics.h"
#include "storage/condition_variable.h"
#include "storage/lwlock.h"
#include "utils/dsa.h"

#include "pgraft_client_go.h"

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
	PGRAFT_KV_TXN = 4			/* in a transaction: a nested one */
} pgraft_kv_op_type_t;

/*
 * Longest key, in bytes.  Values are bounded by pgraft.max_request_bytes, and
 * so is a key together with its value.  At six bytes for each, the most a byte
 * takes in the JSON of a raft entry, a key of this length still leaves most of
 * the default of that setting free.  maxAPIKeyLen in client_message.go is the
 * same.
 */
#define PGRAFT_KV_MAX_KEY_LEN	65536

/*
 * Longest key of builds without PGRAFT_FEATURE_LONG_KEYS.  An image without a
 * longer one, in the store or its history, is the same as they write, and they
 * can read it; they refuse one with a longer key as not valid.
 */
#define PGRAFT_KV_SHORT_KEY_LEN	255

/*
 * One key and its value, in a single allocation in the store's dynamic
 * shared memory area.  data holds the key, a NUL, the value and a NUL.  The
 * lengths are authoritative and the store compares keys by length, so both
 * may hold any bytes; the terminators are a convenience for callers that
 * handle text.  The SQL functions write only text, but clients of the etcd
 * API may write anything; see pgraft_kv_bytes_to_text().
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
 * lease_id is the lease the key is attached to, or 0.  The entries attached
 * to one lease are linked through lease_prev and lease_next, which are not
 * part of an image.
 */
typedef struct pgraft_kv_entry
{
	int64_t		version;		/* Writes to this key since it was created */
	int64_t		created_at;		/* Creation timestamp */
	int64_t		updated_at;		/* Last update timestamp */
	int64_t		log_index;		/* Raft index that last wrote this key */
	int64_t		create_revision;	/* Store revision that created the key */
	int64_t		mod_revision;	/* Store revision that last changed it */
	int64_t		lease_id;		/* Lease the key is attached to, or 0 */
	dsa_pointer lease_prev;		/* Other entries attached to that lease, */
	dsa_pointer lease_next;		/* unless this one is superseded */
	int64_t		event_seq;		/* Its event in the history, or 0 */
	uint32		key_len;
	uint32		value_len;
	bool		superseded;		/* Out of the store; the history keeps it */
	char		data[FLEXIBLE_ARRAY_MEMBER];
} pgraft_kv_entry_t;

#define PGRAFT_KV_ENTRY_KEY(e)		((e)->data)
#define PGRAFT_KV_ENTRY_VALUE(e)	((e)->data + (e)->key_len + 1)

/* What an entry takes in shared memory */
#define PGRAFT_KV_ENTRY_MEMORY(key_len, value_len) \
	(offsetof(pgraft_kv_entry_t, data) + (size_t) (key_len) + 1 + (size_t) (value_len) + 1)

/*
 * A lease, with etcd's meaning: keys attached to it are deleted when it is
 * revoked or when it expires.
 *
 * The store knows which leases exist, how long they were granted for and
 * which keys they hold; all of that is changed only by raft entries and is
 * the same on every node.  How much of a lease is left is known only to the
 * leader, which keeps the time in the Go layer (src/lease.go) and decides
 * when a lease has expired.
 *
 * grant_index is the raft index of the entry that granted the lease.  It
 * tells the lease apart from an earlier one with the same ID.
 *
 * A client of the client port may be limited to the keys with a prefix.  A
 * lease granted for such a client has that prefix here, and only clients whose
 * own prefix is the same or a shorter part of it, and those without a limit,
 * may use the lease.  prefix_len is 0 for any other lease.
 */
typedef struct pgraft_kv_lease
{
	int64_t		lease_id;		/* Positive */
	int64_t		ttl;			/* Seconds it was granted for */
	int64_t		grant_index;	/* Raft index that granted it */
	int64_t		num_keys;		/* Keys attached to it */
	dsa_pointer keys;			/* First of them; see lease_next above */
	dsa_pointer prefix;			/* invalid if prefix_len is 0 */
	uint32		prefix_len;
} pgraft_kv_lease_t;

/* The leases of a store: an array in the store's memory area, in ID order */
typedef struct pgraft_kv_lease_table
{
	dsa_pointer leases;			/* pgraft_kv_lease_t[capacity] */
	int64_t		capacity;
	int64_t		num_leases;
	int64_t		prefix_bytes;	/* what the prefixes add to an image */
} pgraft_kv_lease_table_t;

/* A key by itself: any bytes, followed by a NUL */
typedef struct pgraft_kv_key
{
	char	   *data;
	size_t		len;
} pgraft_kv_key_t;

/* Longest time to live, in seconds, as in etcd */
#define PGRAFT_KV_MAX_LEASE_TTL		INT64CONST(9000000000)

/*
 * Names one lease in an entry that ends leases.  A grant_index of 0 stands
 * for whichever lease has the ID.
 */
typedef struct pgraft_kv_lease_ref
{
	int64_t		lease_id;
	int64_t		grant_index;
} pgraft_kv_lease_ref_t;

/* Revision of a store that has never been written to, as in etcd */
#define PGRAFT_KV_FIRST_REVISION	1

/*
 * The history: one event for each key a write changed, in the order the
 * changes were applied, so in revision order.
 *
 * An event has no copy of the data.  "entry" is the entry a put stored, and
 * is invalid for a delete.  "prev" is the entry the change replaced or
 * deleted, and is invalid if there was none.  An entry that leaves the store
 * is not freed but handed to the event that replaced it, as its prev, and is
 * freed together with that event.  So every entry that is no longer in the
 * store is the prev of exactly one event, and dropping the oldest event frees
 * its prev and nothing else.
 *
 * compact_revision has etcd's meaning: every event of that revision and later
 * ones is kept, and none before it, and the store can be read as it was at
 * any revision from it on.  It is one more than the store revision when no
 * event is kept at all.  The events of one revision are kept or dropped
 * together.
 *
 * The history is part of the store: it is compacted by a raft entry, which
 * the leader proposes when the history outgrows its settings, and it is
 * saved, and carried by snapshots, with the store.  So every node has the
 * same history.  The one exception is a node that runs out of shared memory:
 * it drops its own history rather than fail to apply a write, and its
 * compact_revision then says so.
 */
typedef struct pgraft_kv_event
{
	int64_t		revision;
	dsa_pointer entry;
	dsa_pointer prev;
} pgraft_kv_event_t;

typedef struct pgraft_kv_history
{
	dsa_pointer events;			/* ring of pgraft_kv_event_t[capacity] */
	int64_t		capacity;		/* a power of two, or 0 */
	int64_t		head;			/* position of the oldest event */
	int64_t		num_events;
	int64_t		first_seq;		/* number of the oldest event, from 1 */
	int64_t		bytes;			/* what it adds to an image of the store */
	int64_t		compact_revision;
	bool		lost;			/* no room for an event of this write */
} pgraft_kv_history_t;

/*
 * The client users and roles, in the form of an image; only pgraft_auth.c
 * looks inside.  data is invalid and len 0 while there never were any.
 */
typedef struct pgraft_kv_auth
{
	dsa_pointer data;
	size_t		len;
	int64_t		revision;		/* number of changes made to them */
} pgraft_kv_auth_t;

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
 * Memory that the store keeps for entries that are committed when shared
 * memory runs out: they have to be applied, or this node would stop there.  A
 * write that needs memory is proposed only while there is at least
 * PGRAFT_KV_RESERVE_MIN of it, or as much history to give up.  It is held in
 * pieces, which are easier to get back after deletes than one large one.
 */
#define PGRAFT_KV_RESERVE_CHUNK_SIZE	((size_t) 64 * 1024)
#define PGRAFT_KV_RESERVE_CHUNKS		64
#define PGRAFT_KV_RESERVE_MIN			(PGRAFT_KV_RESERVE_CHUNK_SIZE * PGRAFT_KV_RESERVE_CHUNKS / 2)
#define PGRAFT_KV_RESERVE_RETRY_MS		1000
#define PGRAFT_KV_MEMORY_POLL_MS		20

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
	pgraft_kv_history_t history;	/* Recent changes */

	pgraft_kv_lease_table_t leases;
	pgraft_kv_auth_t auth;

	dsa_pointer reserve[PGRAFT_KV_RESERVE_CHUNKS];
	int			reserve_chunks;		/* how many of them are there */
	int64_t		reserve_retry_at;	/* when to try next to get the rest */
	bool		memory_low;			/* the last attempt failed */
	bool		room_wanted;		/* no large piece for a write */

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
	 * Raft index of the last entry passed that had nothing to apply to the
	 * store; see pgraft_kv_get_log_position().  Written by the background
	 * worker only.
	 */
	pg_atomic_uint64 log_position;

	/*
	 * The cluster ID, or 0 while it is not known; see
	 * pgraft_kv_get_cluster_id().  Written under lock.
	 */
	pg_atomic_uint64 cluster_id;

	/*
	 * The cluster version, or 0 while none has been agreed; see
	 * pgraft_version.h.  Written under lock, and never lowered but by a reset.
	 */
	pg_atomic_uint64 cluster_version;

	/*
	 * changes counts modifications of the store, saved_changes is its value
	 * in the copy on disk; the store needs saving when they differ.
	 */
	pg_atomic_uint64 changes;
	pg_atomic_uint64 saved_changes;

	/*
	 * Copy of revision that can be read without a lock, from any thread, and
	 * what processes waiting for it to change sleep on.
	 */
	pg_atomic_uint64 revision_atomic;
	ConditionVariable revision_cv;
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

/* A copy of one entry, as returned by pgraft_kv_read_range() */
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
 * A range of keys, with etcd's meaning: every key with start <= key < end,
 * compared bytewise.  An empty start is before every key, and a NULL end is
 * after every key.  The bounds are given by length and may hold any bytes,
 * whether or not a key can.  start is never NULL.
 */
typedef struct pgraft_kv_range
{
	const char *start;
	size_t		start_len;
	const char *end;
	size_t		end_len;
} pgraft_kv_range_t;

/* How to read a range; all zero reads everything as it stands now */
typedef struct pgraft_kv_range_options
{
	int64_t		limit;			/* most items to return; 0: no limit */
	bool		keys_only;		/* leave out the values */
	bool		count_only;		/* return no items, only their number */

	/*
	 * Store revision to read at, or 0 for the current one.  A past one can be
	 * read as far back as the history goes.
	 */
	int64_t		revision;

	int64_t		max_bytes;		/* refuse a larger result; 0: no limit */
} pgraft_kv_range_options_t;

/* What a read of a range found, all in one state of the store */
typedef struct pgraft_kv_range_result
{
	int64_t		revision;		/* store revision of that state */
	int64_t		oldest_revision;	/* oldest one that can be read */
	int64_t		count;			/* keys in the range, whatever the limit */
	bool		more;			/* the limit left some of them out */
	int64_t		nitems;
	pgraft_kv_item_t *items;	/* in key order; NULL if there are none */
} pgraft_kv_range_result_t;

/*
 * One change, as returned by pgraft_kv_read_events().  Changes of the same
 * revision were made by one write.
 *
 * For a delete kv has the key and the revision of the delete in mod_revision,
 * as in etcd; its value is NULL and its other numbers are 0.
 */
typedef struct pgraft_kv_event_item
{
	int			type;			/* PGRAFT_KV_PUT or PGRAFT_KV_DELETE */
	int64_t		revision;
	pgraft_kv_item_t kv;
	bool		has_prev;		/* the key existed before */
	int64_t		prev_revision;	/* its mod_revision then, or 0 */
	pgraft_kv_item_t prev;		/* set only if has_prev and want_prev */
} pgraft_kv_event_item_t;

/* How to read events; all zero returns every event with its value */
typedef struct pgraft_kv_event_options
{
	/*
	 * Stop once this many events, or this many bytes of keys and values, have
	 * been collected; 0: no limit.  A revision is never split, so there can be
	 * more of both by what is left of the last revision.
	 */
	int64_t		limit;
	size_t		max_bytes;
	bool		keys_only;		/* leave out the values */
	bool		want_prev;		/* return the previous entry too */

	/*
	 * If the history begins only after the store's revision and the events of
	 * just that revision are asked for, return its puts, in key order and
	 * without the entries they replaced, instead of
	 * PGRAFT_KV_PAST_REVISION.  Its deletes are not known any more.
	 */
	bool		current_puts;
} pgraft_kv_event_options_t;

typedef struct pgraft_kv_event_result
{
	int64_t		store_revision;
	int64_t		oldest_revision;	/* oldest one whose events are kept */

	/*
	 * Every event of the range up to and including this revision has been
	 * returned, now or before: pass it as after_revision the next time.  It
	 * moves on also when no event was in the range.
	 */
	int64_t		revision;
	bool		more;			/* a limit ended the read before the end */
	int64_t		nevents;
	pgraft_kv_event_item_t *events; /* in revision order; NULL if none */
} pgraft_kv_event_result_t;

/* What the history holds, for pgraft.kv_history() */
typedef struct pgraft_kv_history_stats
{
	int64_t		oldest_revision;
	int64_t		revision;
	int64_t		num_events;
	int64_t		bytes;
} pgraft_kv_history_stats_t;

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
	PGRAFT_KV_TARGET_MOD = 4,
	PGRAFT_KV_TARGET_LEASE = 5	/* ID of the key's lease, 0 for none */
} pgraft_kv_cmp_target_t;

typedef enum pgraft_kv_cmp_op
{
	PGRAFT_KV_CMP_EQUAL = 1,
	PGRAFT_KV_CMP_NOT_EQUAL = 2,
	PGRAFT_KV_CMP_LESS = 3,		/* the key's is less than the given one */
	PGRAFT_KV_CMP_GREATER = 4
} pgraft_kv_cmp_op_t;

/* The keys an operation or a compare of a transaction covers */
typedef enum pgraft_kv_span
{
	PGRAFT_KV_SPAN_KEY = 0,		/* key alone */
	PGRAFT_KV_SPAN_RANGE,		/* key <= k < range_end */
	PGRAFT_KV_SPAN_PREFIX,		/* every key that starts with key */
	PGRAFT_KV_SPAN_FROM_KEY		/* key and every key after it */
} pgraft_kv_span_t;

/*
 * Keys and values in a transaction are given by length and may hold any
 * bytes.  They are followed by a NUL that the length does not count.
 *
 * A compare that covers a range holds if it holds for every key in it, and
 * for a range without keys if it holds for a key that does not exist.
 */
typedef struct pgraft_kv_compare
{
	char	   *key;
	size_t		key_len;
	int			target;			/* pgraft_kv_cmp_target_t */
	int			op;				/* pgraft_kv_cmp_op_t */
	char	   *value;			/* for PGRAFT_KV_TARGET_VALUE */
	size_t		value_len;
	int64_t		number;			/* for the other targets */
	int			span;			/* pgraft_kv_span_t; not PREFIX */
	char	   *range_end;		/* PGRAFT_KV_SPAN_RANGE only */
	size_t		range_end_len;
} pgraft_kv_compare_t;

/*
 * PGRAFT_KV_PUT, PGRAFT_KV_DELETE, PGRAFT_KV_GET or PGRAFT_KV_TXN.  A put
 * takes one key.  The raft entry holds the span as it was given, not the end
 * of a prefix, which need not be valid text.
 *
 * A nested transaction has only "txn".  As in etcd, its compares look at the
 * store as it was before the outermost transaction, and its operations are
 * applied in its place among those around it.
 */
typedef struct pgraft_kv_txn_op
{
	int			type;
	char	   *key;
	size_t		key_len;
	char	   *value;			/* PGRAFT_KV_PUT only */
	size_t		value_len;
	int64_t		lease_id;		/* PGRAFT_KV_PUT only; 0 for no lease */
	int			span;			/* pgraft_kv_span_t */
	char	   *range_end;		/* PGRAFT_KV_SPAN_RANGE only */
	size_t		range_end_len;
	bool		want_prev;		/* put, delete: return what was there before */
	struct pgraft_kv_txn *txn;	/* PGRAFT_KV_TXN only */

	/* PGRAFT_KV_GET only, as in pgraft_kv_range_options */
	int64_t		limit;
	bool		keys_only;
	bool		count_only;
} pgraft_kv_txn_op_t;

typedef struct pgraft_kv_txn
{
	int			ncompares;
	pgraft_kv_compare_t *compares;
	int			nsuccess;
	pgraft_kv_txn_op_t *success;
	int			nfailure;
	pgraft_kv_txn_op_t *failure;

	/*
	 * The prefix the client is limited to, or NULL.  Its keys were checked
	 * before; this is for the leases its puts name, also in nested
	 * transactions.  Only the outermost transaction has it.
	 */
	const char *client_prefix;
	size_t		client_prefix_len;
} pgraft_kv_txn_t;

/* Most compares, and most operations in a branch, of one transaction */
#define PGRAFT_KV_TXN_MAX_OPS	128

/*
 * Most bytes that the reads of one transaction may return, together.  They
 * are copied while the store is locked, and several times more on their way
 * out, so this is far less than the 1 GB that a StringInfo can hold.  It is
 * twice the largest pgraft.max_request_bytes, so that a put can always return
 * what it replaced.
 */
#define PGRAFT_KV_TXN_MAX_RESULT	((int64_t) 128 * 1024 * 1024)

/*
 * What one operation of the branch taken did.  range holds what a
 * PGRAFT_KV_GET found, and for a put or a delete with want_prev the entries
 * it replaced or deleted; its revision is not set.
 */
typedef struct pgraft_kv_txn_response
{
	int			type;			/* as in pgraft_kv_txn_op_t */
	int64_t		deleted;		/* PGRAFT_KV_DELETE: keys deleted */
	bool		keys_only;		/* PGRAFT_KV_GET: values were left out */
	pgraft_kv_range_result_t range;

	/* PGRAFT_KV_TXN: which branch was taken, and how many operations it has */
	bool		succeeded;
	int			nested;
} pgraft_kv_txn_response_t;

typedef struct pgraft_kv_txn_result
{
	bool		succeeded;		/* every compare held */
	int64_t		revision;		/* store revision after the transaction */

	/*
	 * One per operation of the branch taken, in order.  The response to a
	 * nested transaction is followed by those of its own operations.
	 */
	int			nresponses;
	pgraft_kv_txn_response_t *responses;
	bool		incomplete;		/* responses could not be copied out */
	bool		too_large;		/* because of PGRAFT_KV_TXN_MAX_RESULT */
	bool		changed;		/* the store is not what it was */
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

/* A read asked for a revision this node does not have */
#define PGRAFT_KV_FUTURE_REVISION	(-5)	/* not reached yet */
#define PGRAFT_KV_PAST_REVISION		(-6)	/* no longer kept */
#define PGRAFT_KV_TOO_LARGE			(-11)	/* more than max_bytes */

/*
 * SQLSTATE for a revision that has been compacted away.  It is pgraft's own,
 * so that a client can tell this error, after which it has to read the
 * current state, from every other one.
 */
#define PGRAFT_ERRCODE_COMPACTED	MAKE_SQLSTATE('P','R','0','0','1')

/*
 * An entry names a lease that does not exist, or grants one that does.  Like
 * REJECTED these are the same on every node, and nothing was changed.
 */
#define PGRAFT_KV_NO_LEASE			(-7)
#define PGRAFT_KV_LEASE_EXISTS		(-8)
#define PGRAFT_KV_DENIED			(-9)	/* a lease the client may not use */
#define PGRAFT_KV_AUTH_REFUSED		(-10)	/* see pgraft_auth.h */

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
int			pgraft_kv_put(const char *key, const char *value, int64_t lease_id,
						  int64_t log_index);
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
 * The same without a lock, so also on a thread that is not PostgreSQL's.  It
 * is 0 until the store has been read (see pgraft_kv_startup()).
 */
int64_t		pgraft_kv_peek_revision(void);

/*
 * Read the events of a range after after_revision, in revision order, out of
 * one state of the store.  after_revision is the last revision the caller has
 * seen, or 0 to start from the first write.  One that the store has not
 * reached yet gives no events and is not an error: the node may lag behind.
 *
 * Returns PGRAFT_KV_OK and fills *result, whose contents are palloc'd, or
 * PGRAFT_KV_PAST_REVISION if events after after_revision have been compacted
 * away, with only store_revision and oldest_revision set.  The history can
 * then be followed from after_revision = oldest_revision - 1.
 *
 * A caller that serves many watchers need not call this for each of them.
 * Compare pgraft_kv_peek_revision() with the revision last served, read the
 * new events once with the range {"", 0, NULL, 0}, and give each watcher
 * those whose key pgraft_kv_range_has_key() finds in its range.  Only a
 * watcher that starts in the past needs a read of its own.
 */
int			pgraft_kv_read_events(const pgraft_kv_range_t *range,
								  int64_t after_revision,
								  const pgraft_kv_event_options_t *options,
								  pgraft_kv_event_result_t *result);
bool		pgraft_kv_range_has_key(const pgraft_kv_range_t *range,
									const char *key, size_t key_len);

/*
 * Like pgraft_kv_read_events(), but if there is no event yet wait for one,
 * for at most timeout_ms milliseconds (0: do not wait, -1: no limit).  Ended
 * by a cancel request.  Returns with no events when the time is over.
 */
int			pgraft_kv_wait_events(const pgraft_kv_range_t *range,
								  int64_t after_revision,
								  const pgraft_kv_event_options_t *options,
								  int timeout_ms,
								  pgraft_kv_event_result_t *result);

/*
 * Compaction of the history.
 *
 * pgraft_kv_queue_compaction() queues a compaction to a revision for the
 * background worker like pgraft_kv_queue_operation().  It raises an ERROR if
 * the revision has been compacted already or has not been reached.
 *
 * pgraft_kv_compaction_target() returns the revision to compact to for the
 * history to be back within its settings, or, while shared memory is low, at
 * half its size.  It returns 0 if there is nothing to do.
 *
 * pgraft_kv_apply_compaction() applies a committed compaction.  Returns
 * PGRAFT_KV_OK, also if there is nothing left to drop, or PGRAFT_KV_REJECTED
 * for a revision the store has not reached, on every node alike.
 *
 * pgraft_kv_make_room() frees shared memory for an entry that could not be
 * applied without: the reserve, and this node's history.
 */
int			pgraft_kv_queue_compaction(int64_t revision, const char *client_id);
int64_t		pgraft_kv_compaction_target(void);
int			pgraft_kv_apply_compaction(int64_t revision, int64_t log_index);
void		pgraft_kv_make_room(void);
void		pgraft_kv_get_history_stats(pgraft_kv_history_stats_t *stats);

/*
 * Set *range to every key that starts with prefix.  The range ends at the
 * prefix's successor: the prefix with its last byte that is not 0xff raised
 * by one and what follows it dropped.  A prefix that is empty or all 0xff has
 * no successor, and its range is open ended.  The end is palloc'd.
 */
void		pgraft_kv_range_prefix(pgraft_kv_range_t *range,
								   const char *prefix, size_t prefix_len);

/*
 * Leave out of *range every key up to and including key, a NUL-terminated
 * string that must outlive the range.
 */
void		pgraft_kv_range_after(pgraft_kv_range_t *range, const char *key);

/*
 * Read a range out of one state of the store.  Returns PGRAFT_KV_OK and fills
 * *result, whose items are palloc'd, or returns PGRAFT_KV_FUTURE_REVISION or
 * PGRAFT_KV_PAST_REVISION with only result->revision, the store's own, and
 * result->oldest_revision set.  PGRAFT_KV_TOO_LARGE says that the result would
 * have more than options->max_bytes.
 */
int			pgraft_kv_read_range(const pgraft_kv_range_t *range,
								 const pgraft_kv_range_options_t *options,
								 pgraft_kv_range_result_t *result);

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
int			pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, int64_t lease_id, const char *client_id);

/*
 * Raise the ERROR for a write on this node unless it is the leader.  Waits, for
 * at most pgraft.write_timeout, for the cluster to have its ID.
 */
void		pgraft_kv_check_leader(void);

/*
 * Fill buf, of PGRAFT_KV_CLIENT_ID_LEN bytes, with a client ID no other call
 * uses, on this node or another.  Every node sees the client ID of every
 * entry, so one that selects an outcome must not match an entry of a backend
 * elsewhere.
 */
void		pgraft_kv_make_client_id(char *buf);

/*
 * Leases.
 *
 * pgraft_kv_lease_grant() and pgraft_kv_lease_revoke() apply committed
 * entries.  Revoking deletes the keys of each lease named, as one revision
 * per lease that has any, and skips a lease that no longer exists; it returns
 * PGRAFT_KV_OK, or PGRAFT_KV_NO_LEASE if none of them did.  Either way it
 * advances the applied index.  A grant takes the prefix the client is limited
 * to, or NULL.
 *
 * pgraft_kv_lease_lookup() copies a lease's description into *lease and, if
 * keys is not NULL, its keys in key order into a palloc'd array of
 * lease->num_keys keys.  If prefix is not NULL it is set to a copy of the
 * lease's prefix, with data NULL for a lease that has none.  Returns whether
 * the lease exists.  The pointers in *lease are of no use to the caller.
 *
 * pgraft_kv_lease_list() returns a palloc'd array of all leases in ID order,
 * or, with a prefix, of those that a client limited to it may use.
 *
 * pgraft_kv_queue_lease() queues a grant (COMMAND_LEASE_GRANT) or a revoke
 * (COMMAND_LEASE_REVOKE) like pgraft_kv_queue_operation(), raising the same
 * errors.
 */
int			pgraft_kv_lease_grant(int64_t lease_id, int64_t ttl,
								  const char *prefix, size_t prefix_len,
								  int64_t log_index);
int			pgraft_kv_lease_revoke(const pgraft_kv_lease_ref_t *refs, int nrefs,
								   int64_t log_index);
bool		pgraft_kv_lease_lookup(int64_t lease_id, pgraft_kv_lease_t *lease,
								   pgraft_kv_key_t **keys, pgraft_kv_key_t *prefix);
pgraft_kv_lease_t *pgraft_kv_lease_list(const char *prefix, size_t prefix_len,
										int64_t *num_leases);
void		pgraft_kv_queue_lease(int cmd_type, int64_t lease_id, int64_t ttl,
								  const char *client_id);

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
 * whose contents are palloc'd.  Unless want_items is set its reads are
 * skipped, and the result is marked incomplete if it has any.  So it is if
 * they return more than PGRAFT_KV_TXN_MAX_RESULT, on this node alone: what the
 * transaction does to the store is not affected.
 * Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED or PGRAFT_KV_NO_LEASE for a
 * transaction every node refuses alike, or PGRAFT_KV_NO_MEMORY, in which case nothing was changed.
 */
char	   *pgraft_kv_txn_validate(const pgraft_kv_txn_t *txn);
int			pgraft_kv_queue_txn(const pgraft_kv_txn_t *txn, const char *client_id);
int			pgraft_kv_txn_apply(const pgraft_kv_txn_t *txn, int64_t log_index,
								bool want_items, pgraft_kv_txn_result_t *result);

/*
 * The client users and roles as the store keeps them, for pgraft_auth.c:
 * their revision, a palloc'd copy or NULL if there never were any, their
 * replacement by a committed change, and the change queued for the worker.
 * Replacing returns PGRAFT_KV_OK, or PGRAFT_KV_NO_MEMORY with nothing changed.
 */
int64_t		pgraft_kv_auth_revision(void);
char	   *pgraft_kv_get_auth(size_t *len);
int			pgraft_kv_set_auth(const char *data, size_t len, int64_t revision,
							   int64_t log_index);
void		pgraft_kv_queue_auth(char *payload, size_t payload_len,
								 const char *client_id);

/*
 * Whether the store has room for a transaction, whichever branches it takes,
 * within pgraft.quota_backend_bytes.  NULL asks about a new lease.
 */
bool		pgraft_kv_txn_has_room(const pgraft_kv_txn_t *txn);

/*
 * Whether there is dynamic shared memory for a transaction, a new lease, or a
 * change of the client users in an entry of len bytes.  Asked on the leader
 * before the entry is proposed.  One that only frees memory always has room.
 */
bool		pgraft_kv_txn_has_memory(const pgraft_kv_txn_t *txn);
bool		pgraft_kv_lease_has_memory(void);
bool		pgraft_kv_auth_has_memory(size_t len);

/* Whether shared memory is low; tries to get what is missing now and then */
bool		pgraft_kv_memory_is_low(void);

/* The store revision and the size of the store, out of one state of it */
void		pgraft_kv_get_size(int64_t *revision, int64_t *total_bytes);

/* Fill in what GET /metrics shows of the store; the counters are not touched */
void		pgraft_kv_get_report(pgraft_client_store_report *report);

/*
 * A palloc'd C string that shows a key or a value to an SQL user: the bytes
 * themselves if they are valid text in the encoding, and otherwise the way
 * bytea is shown, "\x" and hexadecimal digits.
 */
char	   *pgraft_kv_bytes_to_text(const char *data, size_t len, int encoding);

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
 * How far through the raft log the store is, counting every kind of entry.
 *
 * The applied index above moves only with entries for the store, so it stays
 * behind when the log ends in a membership change or in the empty entry of a
 * new leader.  The log position covers those too: when it is N, the store
 * reflects every entry up to N.  The worker advances it past an entry that
 * is not for the store when it reaches that entry in the apply queue, after
 * everything before it.  It is not saved; after a restart it starts from the
 * applied index, and raft delivers what follows again.
 *
 * Reading it is lock-free and safe on any thread.
 */
int64_t		pgraft_kv_get_log_position(void);
void		pgraft_kv_advance_log_position(int64_t log_index);

/*
 * Advance the applied index past an entry that was rejected rather than
 * applied.  Returns PGRAFT_KV_OK.
 */
int			pgraft_kv_advance_applied_index(int64_t log_index);

/*
 * The cluster ID: a positive number, the same on every member, which stays
 * the same when members or the cluster token change.  Returns 0 while this
 * node does not know it.
 *
 * It is a random number.  It must not be computed from the cluster token,
 * which it would let anybody who reads the ID guess offline.  The leader
 * makes it up when the cluster has none and passes it on as a raft entry,
 * and it is part of kv_store.dat and of snapshots.  Every node takes the ID
 * of the last such entry, at log_index, so all of them end up with the same.
 *
 * The first such entry also ends the part of the raft log that 2.x may have
 * written.  No write of this release is proposed before it, so a store
 * without an ID applies puts and deletes with the limits of 2.x, as every
 * node did that applied them before its upgrade, and nothing else (see
 * pgraft_kv_v1.h).  At that entry all nodes therefore have the same keys and
 * values, whether they read them from a store or a snapshot of 2.x, taken at
 * whatever index, or from the log.  Their revisions differ, because 2.x had
 * none and each node has counted only what it replayed.  With settle set,
 * which the leader decides and the entry says, every node sets them anew at
 * that entry, from log_index alone.
 */
int64_t		pgraft_kv_get_cluster_id(void);
int			pgraft_kv_set_cluster_id(int64_t cluster_id, bool settle,
									 int64_t log_index);

/*
 * The cluster version in the store, or 0 while there is none; see
 * pgraft_version.h, which has what most callers need.
 */
int			pgraft_kv_get_cluster_version(void);
int			pgraft_kv_set_cluster_version(int version, int64_t log_index);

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

/*
 * Whether a raft entry, a NUL-terminated JSON document, has a key longer than
 * PGRAFT_KV_SHORT_KEY_LEN while some member of the cluster is not known to
 * take one.  It must then not be proposed.  Only for the background worker.
 */
bool		pgraft_kv_long_key_refused(const char *entry, size_t len);

#define PGRAFT_KV_LONG_KEY_REFUSAL \
	"a key is longer than 255 bytes, and not every member of the cluster is known to support that"

/* A key for a message, palloc'd and shortened if it is long. */
const char *pgraft_kv_key_excerpt(const char *key);

/*
 * Images for pgraft_snapshot.c, which puts them into files.
 *
 * pgraft_kv_export_image() returns a malloc'd image of the store as it stands,
 * or NULL if memory runs out.  Writers wait only while it is copied.
 *
 * pgraft_kv_describe_image() checks an image from end to end and says what is
 * in it.  Returns false, after a WARNING that names "what", if it is not valid.
 *
 * pgraft_kv_set_image_cluster_id() gives a valid image another cluster ID.
 */
typedef struct pgraft_kv_image_info
{
	int64_t		cluster_id;
	int64_t		applied_index;
	int64_t		revision;
	int64_t		compact_revision;	/* oldest revision that can be read */
	int64_t		num_keys;
	int64_t		num_leases;
	int64_t		num_events;
} pgraft_kv_image_info_t;

char	   *pgraft_kv_export_image(size_t *len);
bool		pgraft_kv_describe_image(const char *image, size_t len, const char *what,
									 pgraft_kv_image_info_t *info);
void		pgraft_kv_set_image_cluster_id(char *image, size_t len, int64_t cluster_id);

#endif