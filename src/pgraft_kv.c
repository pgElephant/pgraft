/*-------------------------------------------------------------------------
 *
 * pgraft_kv.c
 *      Key/Value storage engine for pgraft with etcd-like interface
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include <sys/stat.h>
#include <unistd.h>
#include <string.h>
#include <stdio.h>

#include "fmgr.h"
#include "miscadmin.h"
#include "storage/ipc.h"
#include "../include/pgraft_go.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/elog.h"
#include "utils/timestamp.h"
#include "port/pg_crc32c.h"

#include "../include/pgraft_kv.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_json.h"


#include <fcntl.h>
#include <errno.h>

#include "common/file_perm.h"
#include "storage/fd.h"
#include "utils/dsa.h"
#include "utils/memutils.h"
#include "../include/pgraft_guc.h"

/* Global shared memory pointer */
static pgraft_kv_store_t *g_kv_store = NULL;

/* This process's mapping of the store's memory area; see pgraft_kv_attach() */
static dsa_area *kv_area = NULL;

/*
 * Persistence.
 *
 * The store is saved as kv_store.dat in pgraft.data_dir, next to raft's own
 * state for this member, so that every instance has its own copy and it
 * survives a reboot.  It used to live at a fixed path in /tmp, shared by every
 * instance on the host, cleared on reboot, and open to symlink attacks.  The
 * old file is never read: its contents may belong to another instance.
 *
 * The file holds a header, the entries in key order and a CRC.  It is
 * written to a temporary file, fsync'd and renamed into place with
 * durable_rename(), and writers are serialized by the store's persistence
 * lock so that an older image can never overwrite a newer one.
 *
 * The file is a checkpoint, not a log: it is rewritten as a whole, so it is
 * not written for every replicated change.  The background worker saves the
 * store when it has changed, no more often than PGRAFT_KV_SAVE_MIN_MS and
 * no more than a fraction of the time (PGRAFT_KV_SAVE_FACTOR times as long as
 * the last save took), and when it exits.  What the file lacks after a crash
 * is in the raft log: the file records the raft index it reflects, raft
 * redelivers every committed entry after that index, and a log that has been
 * compacted further comes with a snapshot that holds the store.
 */
#define PGRAFT_KV_FILE_NAME			"kv_store.dat"
#define PGRAFT_KV_LEGACY_FILE		"/tmp/pgraft_kv_store.dat"
#define PGRAFT_KV_FILE_MAGIC		0x4B565247	/* "GRVK" */
#define PGRAFT_KV_FILE_VERSION		2

#define PGRAFT_KV_SAVE_MIN_MS		1000
#define PGRAFT_KV_SAVE_FACTOR		20
#define PGRAFT_KV_SAVE_RETRY_MS		5000

/* Smallest index array, in entries */
#define PGRAFT_KV_INDEX_MIN			1024

/*
 * Image header.  revision and the reserved fields are zero for now.  They
 * leave room for store-wide state (a revision counter, the next lease ID,
 * the sizes of sections that follow the entries, such as leases or a history
 * of changes) without a new layout: an image written today reads as one with
 * revision 0 and no such sections.
 */
typedef struct pgraft_kv_file_header
{
	uint32		magic;
	uint32		version;
	uint32		header_size;
	uint32		entry_header_size;
	int64		num_entries;
	int64		total_bytes;
	int64		total_operations;
	int64		last_applied_index;
	int64		puts;
	int64		deletes;
	int64		gets;
	int64		revision;
	int64		reserved[7];
} pgraft_kv_file_header;

/* Precedes each entry's key and value bytes, which carry no terminators */
typedef struct pgraft_kv_file_entry
{
	int64		version;
	int64		created_at;
	int64		updated_at;
	int64		log_index;
	int64		create_revision;
	int64		mod_revision;
	int64		lease_id;
	uint32		key_len;
	uint32		value_len;
} pgraft_kv_file_entry;

/*
 * What an entry adds to the store's size, total_bytes: its key, its value
 * and its header in an image.  Counting the header makes total_bytes the size
 * of the store on disk and in a snapshot, less the image's own header and
 * CRC, so that pgraft.quota_backend_bytes bounds both.
 */
#define PGRAFT_KV_ENTRY_BYTES(key_len, value_len) \
	((int64_t) sizeof(pgraft_kv_file_entry) + (int64_t) (key_len) + (int64_t) (value_len))

/*
 * A snapshot travels in one raft message, which cannot exceed 2 GB, so the
 * store is kept below that whatever pgraft.quota_backend_bytes says.
 */
#define PGRAFT_KV_STORE_BYTES_MAX	(INT64CONST(0x7FFFFFFF) - 64 * 1024 * 1024)

static int	pgraft_kv_load_from_disk(pgraft_kv_store_t *store, const char *path);

/* Path of the persisted store; computed once per process. */
static const char *
pgraft_kv_persist_path(void)
{
	static char path[MAXPGPATH] = "";

	if (path[0] == '\0')
	{
		/* Raises an ERROR unless the directory may be used. */
		(void) pgraft_check_data_dir(ERROR);

		snprintf(path, sizeof(path), "%s/%s", pgraft_guc_data_dir,
				 PGRAFT_KV_FILE_NAME);
	}
	return path;
}

/*
 * Initialize shared memory for key/value store
 *
 * Only the fixed part is set up here.  The postmaster cannot create dynamic
 * shared memory, so the area that holds the entries is created, and the
 * saved store read into it, by the first process that uses the store.
 */
void
pgraft_kv_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	g_kv_store = (pgraft_kv_store_t *) ShmemInitStruct("pgraft_kv_store",
														sizeof(pgraft_kv_store_t),
														&found);

	if (!found)
	{
		memset(g_kv_store, 0, sizeof(pgraft_kv_store_t));

		/* Locks (see pgraft_kv.h) */
		g_kv_store->lock = &(GetNamedLWLockTranche("pgraft_kv"))[0].lock;
		g_kv_store->persist_lock = &(GetNamedLWLockTranche("pgraft_kv"))[1].lock;
#if PG_VERSION_NUM >= 190000
		g_kv_store->area_tranche = LWLockNewTrancheId("pgraft_kv_area");
#else
		g_kv_store->area_tranche = LWLockNewTrancheId();
#endif
		g_kv_store->area = DSA_HANDLE_INVALID;
		g_kv_store->index = InvalidDsaPointer;
		pg_atomic_init_u64(&g_kv_store->gets, 0);
		pg_atomic_init_u64(&g_kv_store->last_applied_atomic, 0);
		pg_atomic_init_u64(&g_kv_store->changes, 0);
		pg_atomic_init_u64(&g_kv_store->saved_changes, 0);

		elog(DEBUG1, "pgraft: key/value store initialized");
	}
}

/*
 * Get key/value store shared memory
 */
pgraft_kv_store_t *
pgraft_kv_get_store(void)
{
	return g_kv_store;
}

/*
 * Map the store's memory area into this process, creating it if this is the
 * first process to ask, and make sure the saved store has been read.
 *
 * The area is pinned so that it outlives the process that created it, and
 * the mapping is pinned so that it lasts for the life of this process rather
 * than of the current transaction.  Raises an ERROR on failure.
 */
static dsa_area *
pgraft_kv_attach(void)
{
	pgraft_kv_store_t *store = g_kv_store;

	if (store == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft: the key/value store is not available"),
				 errhint("pgraft must be loaded with shared_preload_libraries.")));

	/* The store's file lives in pgraft.data_dir; do this before any lock. */
	(void) pgraft_check_data_dir(ERROR);

	if (kv_area == NULL)
	{
		MemoryContext oldcxt;
		dsa_area   *area;

#if PG_VERSION_NUM < 190000
		LWLockRegisterTranche(store->area_tranche, "pgraft_kv_area");
#endif

		/* The area's control data must not go away with a transaction. */
		oldcxt = MemoryContextSwitchTo(TopMemoryContext);
		LWLockAcquire(store->lock, LW_EXCLUSIVE);
		if (store->area == DSA_HANDLE_INVALID)
		{
			area = dsa_create(store->area_tranche);
			dsa_pin(area);
			store->area = dsa_get_handle(area);
		}
		else
			area = dsa_attach(store->area);
		dsa_pin_mapping(area);
		LWLockRelease(store->lock);
		MemoryContextSwitchTo(oldcxt);

		kv_area = area;
	}

	if (!store->loaded)
	{
		int			rc = PGRAFT_KV_OK;

		LWLockAcquire(store->lock, LW_EXCLUSIVE);
		if (!store->loaded)
		{
			rc = pgraft_kv_load_from_disk(store, pgraft_kv_persist_path());

			/* A file that is missing or not valid is not tried again. */
			if (rc != PGRAFT_KV_NO_MEMORY)
				store->loaded = true;
		}
		LWLockRelease(store->lock);

		if (rc == PGRAFT_KV_NO_MEMORY)
			ereport(ERROR,
					(errcode(ERRCODE_OUT_OF_MEMORY),
					 errmsg("pgraft: out of shared memory reading the key/value store from \"%s\"",
							pgraft_kv_persist_path())));
	}

	return kv_area;
}

void
pgraft_kv_startup(void)
{
	(void) pgraft_kv_attach();
}

/* The index array.  Caller holds the store lock and has attached. */
static inline dsa_pointer *
pgraft_kv_index(pgraft_kv_store_t *store)
{
	if (store->index == InvalidDsaPointer)
		return NULL;
	return (dsa_pointer *) dsa_get_address(kv_area, store->index);
}

static inline pgraft_kv_entry_t *
pgraft_kv_entry_at(dsa_pointer dp)
{
	return (pgraft_kv_entry_t *) dsa_get_address(kv_area, dp);
}

/*
 * Find the position of the first entry whose key is not less than key, which
 * is where key is or where it belongs.  Keys are ordered bytewise, a prefix
 * before the keys it starts.  Caller holds the store lock.
 */
static int64_t
pgraft_kv_search(pgraft_kv_store_t *store, const char *key, size_t key_len,
				 bool *found)
{
	dsa_pointer *index = pgraft_kv_index(store);
	int64_t		lo = 0;
	int64_t		hi = store->num_entries;

	*found = false;
	while (lo < hi)
	{
		int64_t		mid = lo + (hi - lo) / 2;
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[mid]);
		int			cmp;

		/* By length, not as strings: a key may hold any bytes. */
		cmp = memcmp(PGRAFT_KV_ENTRY_KEY(entry), key,
					 Min((size_t) entry->key_len, key_len));
		if (cmp == 0 && (size_t) entry->key_len != key_len)
			cmp = ((size_t) entry->key_len < key_len) ? -1 : 1;

		if (cmp == 0)
		{
			*found = true;
			return mid;
		}
		if (cmp < 0)
			lo = mid + 1;
		else
			hi = mid;
	}
	return lo;
}

/*
 * Allocate an entry holding key and value, with its other fields zero.
 * Returns InvalidDsaPointer if shared memory runs out.
 */
static dsa_pointer
pgraft_kv_new_entry(const char *key, size_t key_len,
					const char *value, size_t value_len)
{
	dsa_pointer dp;
	pgraft_kv_entry_t *entry;

	dp = dsa_allocate_extended(kv_area,
							   offsetof(pgraft_kv_entry_t, data) + key_len + 1 + value_len + 1,
							   DSA_ALLOC_NO_OOM | DSA_ALLOC_HUGE);
	if (dp == InvalidDsaPointer)
		return dp;

	entry = pgraft_kv_entry_at(dp);
	memset(entry, 0, offsetof(pgraft_kv_entry_t, data));
	entry->key_len = (uint32) key_len;
	entry->value_len = (uint32) value_len;
	memcpy(PGRAFT_KV_ENTRY_KEY(entry), key, key_len);
	PGRAFT_KV_ENTRY_KEY(entry)[key_len] = '\0';
	memcpy(PGRAFT_KV_ENTRY_VALUE(entry), value, value_len);
	PGRAFT_KV_ENTRY_VALUE(entry)[value_len] = '\0';

	return dp;
}

/* Allocate an index array for at least nentries.  Invalid if out of memory. */
static dsa_pointer
pgraft_kv_new_index(int64_t nentries, int64_t *capacity)
{
	int64_t		cap = PGRAFT_KV_INDEX_MIN;

	while (cap < nentries)
		cap *= 2;
	*capacity = cap;
	return dsa_allocate_extended(kv_area, (size_t) cap * sizeof(dsa_pointer),
								 DSA_ALLOC_NO_OOM | DSA_ALLOC_HUGE);
}

/*
 * Give the index array room for nentries, or give memory back if it has
 * become much larger than that.  Returns false if it had to grow and could
 * not.  Caller holds the store lock exclusively.
 */
static bool
pgraft_kv_resize_index(pgraft_kv_store_t *store, int64_t nentries)
{
	dsa_pointer newdp;
	int64_t		newcap;
	bool		grow = nentries > store->index_capacity;

	if (!grow && (store->index_capacity <= PGRAFT_KV_INDEX_MIN ||
				  nentries > store->index_capacity / 4))
		return true;

	newdp = pgraft_kv_new_index(grow ? nentries : nentries * 2, &newcap);
	if (newdp == InvalidDsaPointer)
		return !grow;

	if (store->index != InvalidDsaPointer)
	{
		memcpy(dsa_get_address(kv_area, newdp), pgraft_kv_index(store),
			   (size_t) store->num_entries * sizeof(dsa_pointer));
		dsa_free(kv_area, store->index);
	}
	store->index = newdp;
	store->index_capacity = newcap;
	return true;
}

/* Free an index array and the entries it points to. */
static void
pgraft_kv_free_contents(dsa_pointer index_dp, int64_t nentries)
{
	dsa_pointer *index;
	int64_t		i;

	if (index_dp == InvalidDsaPointer)
		return;
	index = (dsa_pointer *) dsa_get_address(kv_area, index_dp);
	for (i = 0; i < nentries; i++)
		dsa_free(kv_area, index[i]);
	dsa_free(kv_area, index_dp);
}

/*
 * Advance last_applied_index (only ever forward) and its lock-free copy, and
 * note that the store differs from the copy on disk.  Caller holds the store
 * lock exclusively.
 */
static void
pgraft_kv_advance_applied_locked(pgraft_kv_store_t *store, int64_t log_index)
{
	if ((uint64) log_index > (uint64) store->last_applied_index)
		store->last_applied_index = log_index;
	pg_atomic_write_u64(&store->last_applied_atomic,
						(uint64) store->last_applied_index);
	pg_atomic_fetch_add_u64(&store->changes, 1);
}

/*
 * Highest Raft index reflected in the store.
 */
int64_t
pgraft_kv_get_last_applied_index(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store)
		return 0;

	/* Lock-free: may be called from a thread that cannot take an LWLock. */
	return (int64_t) pg_atomic_read_u64(&store->last_applied_atomic);
}

/* Save the store to its usual location in pgraft.data_dir. */
int
pgraft_kv_save_to_disk_default(void)
{
	return pgraft_kv_save_to_disk(pgraft_kv_persist_path());
}

/*
 * Advance the applied index past an entry that was rejected.
 */
int
pgraft_kv_advance_applied_index(int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store)
		return PGRAFT_KV_PERSIST_FAILED;

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	pgraft_kv_advance_applied_locked(store, log_index);
	LWLockRelease(store->lock);

	return PGRAFT_KV_OK;
}

/*
 * PUT operation - store or update a key/value pair
 *
 * Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED for a key that is empty or too
 * long (the same on every node), PGRAFT_KV_NO_MEMORY if this node has no
 * shared memory left for it, in which case nothing was changed, or, for a
 * local change, PGRAFT_KV_PERSIST_FAILED.
 *
 * The value's size is not checked here.  It is limited where the entry is
 * proposed, by the leader; a committed entry is applied whatever this node's
 * own settings say, or the nodes would end up with different stores.
 */
int
pgraft_kv_put(const char *key, const char *value, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_entry_t *entry;
	dsa_pointer *index;
	dsa_pointer newdp;
	size_t		key_len;
	size_t		value_len;
	int64_t		pos;
	bool		found;
	int64_t		timestamp = GetCurrentTimestamp();

	/*
	 * Invalid input is reported through the return value, not ERROR: this
	 * runs in the background worker's apply loop, which must be able to tell
	 * an entry that can never be applied from one that failed for a local,
	 * transient reason.
	 */
	if (!store || !key || !value)
	{
		elog(WARNING, "pgraft_kv: invalid parameters for PUT operation");
		return PGRAFT_KV_REJECTED;
	}

	key_len = strlen(key);
	value_len = strlen(value);
	if (key_len == 0 || key_len > PGRAFT_KV_MAX_KEY_LEN)
	{
		elog(WARNING, "pgraft_kv: key must be 1 to %d bytes long (got %zu)",
			 PGRAFT_KV_MAX_KEY_LEN, key_len);
		return PGRAFT_KV_REJECTED;
	}

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	/* Allocate before changing anything, so a failure changes nothing. */
	newdp = pgraft_kv_new_entry(key, key_len, value, value_len);
	pos = pgraft_kv_search(store, key, strlen(key), &found);
	if (newdp != InvalidDsaPointer && !found &&
		!pgraft_kv_resize_index(store, store->num_entries + 1))
	{
		dsa_free(kv_area, newdp);
		newdp = InvalidDsaPointer;
	}
	if (newdp == InvalidDsaPointer)
	{
		LWLockRelease(store->lock);
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory storing key \"%s\" (%zu byte value)",
						key, value_len)));
		return PGRAFT_KV_NO_MEMORY;
	}

	entry = pgraft_kv_entry_at(newdp);
	entry->updated_at = timestamp;
	entry->log_index = log_index;
	index = pgraft_kv_index(store);

	if (found)
	{
		/* Replace the entry; the old one's memory is free at once. */
		pgraft_kv_entry_t *old = pgraft_kv_entry_at(index[pos]);

		entry->version = old->version + 1;
		entry->created_at = old->created_at;
		store->total_bytes += (int64_t) value_len - (int64_t) old->value_len;
		dsa_free(kv_area, index[pos]);
		index[pos] = newdp;
	}
	else
	{
		entry->version = 1;
		entry->created_at = timestamp;
		memmove(&index[pos + 1], &index[pos],
				(size_t) (store->num_entries - pos) * sizeof(dsa_pointer));
		index[pos] = newdp;
		store->num_entries++;
		store->total_bytes += PGRAFT_KV_ENTRY_BYTES(key_len, value_len);
	}

	store->puts++;
	store->total_operations++;

	/*
	 * Only ever advance.  This value is saved with the store and is what we
	 * recover the state machine's position from after a restart, so a local
	 * (unreplicated) operation passing log_index = 0 must not erase it.
	 */
	pgraft_kv_advance_applied_locked(store, log_index);

	LWLockRelease(store->lock);

	elog(DEBUG1, "pgraft_kv: %s key '%s'", found ? "updated" : "created", key);

	/* A local change has no raft log behind it, so save it now. */
	if (log_index == 0 && pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;

	return PGRAFT_KV_OK;
}

/*
 * GET operation - retrieve value for a key
 *
 * Returns a palloc'd copy of the value, or NULL if the key does not exist.
 */
char *
pgraft_kv_get(const char *key, int64_t *version)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	char	   *value = NULL;
	int64_t		pos;
	bool		found;

	if (!store || !key)
		return NULL;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);

	pos = pgraft_kv_search(store, key, strlen(key), &found);
	if (found)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(pgraft_kv_index(store)[pos]);

		value = palloc_extended((Size) entry->value_len + 1, MCXT_ALLOC_HUGE);
		memcpy(value, PGRAFT_KV_ENTRY_VALUE(entry), (size_t) entry->value_len + 1);
		if (version)
			*version = entry->version;
	}

	LWLockRelease(store->lock);

	if (found)
		pg_atomic_fetch_add_u64(&store->gets, 1);
	else
		elog(DEBUG1, "pgraft_kv: Key '%s' not found", key);

	return value;
}

/*
 * DELETE operation - remove a key
 *
 * Returns PGRAFT_KV_OK if the key was removed, PGRAFT_KV_NOT_FOUND if it did
 * not exist (not an error when applying a replicated delete: the result is
 * the same on every node), PGRAFT_KV_REJECTED on invalid input and, for a
 * local change, PGRAFT_KV_PERSIST_FAILED if it could not be saved.
 *
 * The entry's memory is freed at once.
 */
int
pgraft_kv_delete(const char *key, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		pos;
	bool		found;

	if (!store || !key)
	{
		elog(WARNING, "pgraft_kv: invalid parameters for DELETE operation");
		return PGRAFT_KV_REJECTED;
	}

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	pos = pgraft_kv_search(store, key, strlen(key), &found);
	if (found)
	{
		dsa_pointer *index = pgraft_kv_index(store);
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[pos]);

		store->total_bytes -= PGRAFT_KV_ENTRY_BYTES(entry->key_len, entry->value_len);
		dsa_free(kv_area, index[pos]);
		memmove(&index[pos], &index[pos + 1],
				(size_t) (store->num_entries - pos - 1) * sizeof(dsa_pointer));
		store->num_entries--;
		store->deletes++;
		store->total_operations++;

		/* Shrinking is optional, so its failure does not matter. */
		(void) pgraft_kv_resize_index(store, store->num_entries);
	}

	/*
	 * Advance only; see the matching comment in pgraft_kv_put().  A
	 * replicated delete of a missing key has still been applied.
	 */
	if (found || log_index > 0)
		pgraft_kv_advance_applied_locked(store, log_index);

	LWLockRelease(store->lock);

	if (!found)
	{
		elog(DEBUG1, "pgraft_kv: key '%s' not found for deletion", key);
		return PGRAFT_KV_NOT_FOUND;
	}

	/* A local change has no raft log behind it, so save it now. */
	if (log_index == 0 && pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;

	elog(DEBUG1, "pgraft_kv: Deleted key '%s'", key);

	return PGRAFT_KV_OK;
}

/*
 * Check if key exists
 */
bool
pgraft_kv_exists(const char *key)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	bool		found;

	if (!store || !key)
		return false;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	(void) pgraft_kv_search(store, key, strlen(key), &found);
	LWLockRelease(store->lock);

	return found;
}

/*
 * Copy a range of entries, in key order, out of one state of the store.
 *
 * The store lock is held shared from the first entry to the last, so no
 * write falls between two of the entries returned.
 */
int64_t
pgraft_kv_scan(const char *start_key, const char *end_key, int64_t limit,
			   bool keys_only, pgraft_kv_item_t **items)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_item_t *result;
	dsa_pointer *index;
	int64_t		first;
	int64_t		last;
	int64_t		n;
	int64_t		i;
	bool		found;

	*items = NULL;
	if (!store)
		return 0;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);

	first = start_key ? pgraft_kv_search(store, start_key, strlen(start_key), &found) : 0;
	last = end_key ? pgraft_kv_search(store, end_key, strlen(end_key), &found) : store->num_entries;
	n = (last > first) ? last - first : 0;
	if (limit > 0 && n > limit)
		n = limit;

	result = palloc_extended((Size) Max(n, 1) * sizeof(pgraft_kv_item_t),
							 MCXT_ALLOC_HUGE);
	index = pgraft_kv_index(store);
	for (i = 0; i < n; i++)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[first + i]);

		result[i].key = palloc((Size) entry->key_len + 1);
		memcpy(result[i].key, PGRAFT_KV_ENTRY_KEY(entry), (size_t) entry->key_len + 1);
		result[i].value = NULL;
		if (!keys_only)
		{
			result[i].value = palloc_extended((Size) entry->value_len + 1,
											  MCXT_ALLOC_HUGE);
			memcpy(result[i].value, PGRAFT_KV_ENTRY_VALUE(entry),
				   (size_t) entry->value_len + 1);
		}
		result[i].version = entry->version;
		result[i].key_len = entry->key_len;
		result[i].value_len = entry->value_len;
		result[i].log_index = entry->log_index;
		result[i].create_revision = entry->create_revision;
		result[i].mod_revision = entry->mod_revision;
		result[i].lease_id = entry->lease_id;
	}

	LWLockRelease(store->lock);

	*items = result;
	return n;
}

/*
 * Get statistics
 */
int
pgraft_kv_get_stats(pgraft_kv_counters_t *stats)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store || !stats)
		return -1;

	/* The counters of a store that has not been read yet mean nothing. */
	(void) pgraft_kv_attach();

	memset(stats, 0, sizeof(*stats));

	LWLockAcquire(store->lock, LW_SHARED);
	stats->num_entries = (int32_t) store->num_entries;
	stats->active_entries = (int32_t) store->num_entries;
	stats->deleted_entries = 0; /* deletes leave nothing behind */
	stats->gets = (int64_t) pg_atomic_read_u64(&store->gets);
	stats->total_operations = store->total_operations + stats->gets;
	stats->last_applied_index = store->last_applied_index;
	stats->puts = store->puts;
	stats->deletes = store->deletes;
	stats->total_bytes = store->total_bytes;
	LWLockRelease(store->lock);

	return 0;
}

/*
 * Build an image of the store: a header, the entries in key order and a CRC
 * of both.  It is taken under the store lock, so it is consistent.  If
 * applied_index is not negative it is recorded as the image's applied index
 * instead of the store's own.  *changes, if not NULL, receives the store's
 * change counter as of the image.
 *
 * The image is malloc'd: it may be handed to the Go layer, and it may be
 * larger than palloc allows.  Returns NULL if memory runs out.
 */
static char *
pgraft_kv_build_image(pgraft_kv_store_t *store, int64_t applied_index,
					  size_t *len, uint64 *changes)
{
	pgraft_kv_file_header hdr;
	dsa_pointer *index;
	char	   *buf;
	char	   *p;
	size_t		body_len;
	int64_t		i;
	pg_crc32c	crc;

	memset(&hdr, 0, sizeof(hdr));
	hdr.magic = PGRAFT_KV_FILE_MAGIC;
	hdr.version = PGRAFT_KV_FILE_VERSION;
	hdr.header_size = sizeof(pgraft_kv_file_header);
	hdr.entry_header_size = sizeof(pgraft_kv_file_entry);

	LWLockAcquire(store->lock, LW_SHARED);

	body_len = sizeof(hdr) + (size_t) store->total_bytes;
	buf = malloc(body_len + sizeof(crc));
	if (buf == NULL)
	{
		LWLockRelease(store->lock);
		return NULL;
	}

	p = buf + sizeof(hdr);
	index = pgraft_kv_index(store);
	for (i = 0; i < store->num_entries; i++)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[i]);
		pgraft_kv_file_entry fe;

		fe.version = entry->version;
		fe.created_at = entry->created_at;
		fe.updated_at = entry->updated_at;
		fe.log_index = entry->log_index;
		fe.create_revision = entry->create_revision;
		fe.mod_revision = entry->mod_revision;
		fe.lease_id = entry->lease_id;
		fe.key_len = entry->key_len;
		fe.value_len = entry->value_len;
		memcpy(p, &fe, sizeof(fe));
		p += sizeof(fe);
		memcpy(p, PGRAFT_KV_ENTRY_KEY(entry), entry->key_len);
		p += entry->key_len;
		memcpy(p, PGRAFT_KV_ENTRY_VALUE(entry), entry->value_len);
		p += entry->value_len;
	}
	Assert((size_t) (p - buf) == body_len);

	hdr.num_entries = store->num_entries;
	hdr.total_bytes = store->total_bytes;
	hdr.total_operations = store->total_operations;
	hdr.last_applied_index = store->last_applied_index;
	hdr.puts = store->puts;
	hdr.deletes = store->deletes;
	hdr.gets = (int64) pg_atomic_read_u64(&store->gets);
	if (changes)
		*changes = pg_atomic_read_u64(&store->changes);

	LWLockRelease(store->lock);

	if (applied_index >= 0)
		hdr.last_applied_index = applied_index;
	memcpy(buf, &hdr, sizeof(hdr));

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, buf, body_len);
	FIN_CRC32C(crc);
	memcpy(buf + body_len, &crc, sizeof(crc));

	*len = body_len + sizeof(crc);
	return buf;
}

/*
 * Check an image of the store from end to end and return its header in *hdr.
 * On failure, a WARNING naming "what" is emitted and false returned.
 *
 * Everything the image says is checked before any of it is used: the
 * lengths that drive the walk over it, that keys are valid and in order, and
 * that the totals in the header are those of the entries.
 */
static bool
pgraft_kv_parse_image(const char *image, size_t len, const char *what,
					  pgraft_kv_file_header *hdr)
{
	const char *p;
	const char *end;
	const char *prev_key = NULL;
	uint32		prev_len = 0;
	int64		nbytes = 0;
	int64		i;
	pg_crc32c	crc;
	pg_crc32c	image_crc;

	if (len < sizeof(*hdr) + sizeof(crc))
	{
		elog(WARNING, "pgraft_kv: %s is truncated", what);
		return false;
	}
	memcpy(hdr, image, sizeof(*hdr));

	if (hdr->magic != PGRAFT_KV_FILE_MAGIC ||
		hdr->version != PGRAFT_KV_FILE_VERSION ||
		hdr->header_size != sizeof(pgraft_kv_file_header) ||
		hdr->entry_header_size != sizeof(pgraft_kv_file_entry) ||
		hdr->num_entries < 0 || hdr->total_bytes < 0)
	{
		elog(WARNING, "pgraft_kv: %s is not a valid key/value store image", what);
		return false;
	}

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, image, len - sizeof(crc));
	FIN_CRC32C(crc);
	memcpy(&image_crc, image + len - sizeof(crc), sizeof(image_crc));
	if (!EQ_CRC32C(crc, image_crc))
	{
		elog(WARNING, "pgraft_kv: checksum mismatch in %s", what);
		return false;
	}

	p = image + sizeof(*hdr);
	end = image + len - sizeof(crc);
	for (i = 0; i < hdr->num_entries; i++)
	{
		pgraft_kv_file_entry fe;
		const char *key;

		if ((size_t) (end - p) < sizeof(fe))
			goto corrupt;
		memcpy(&fe, p, sizeof(fe));
		p += sizeof(fe);

		if (fe.key_len == 0 || fe.key_len > PGRAFT_KV_MAX_KEY_LEN ||
			(size_t) (end - p) < (size_t) fe.key_len + (size_t) fe.value_len)
			goto corrupt;
		key = p;
		p += fe.key_len;

		/* Keys ascend. */
		if (prev_key != NULL)
		{
			int			cmp = memcmp(prev_key, key, Min(prev_len, fe.key_len));

			if (cmp > 0 || (cmp == 0 && prev_len >= fe.key_len))
				goto corrupt;
		}
		prev_key = key;
		prev_len = fe.key_len;

		p += fe.value_len;
		nbytes += PGRAFT_KV_ENTRY_BYTES(fe.key_len, fe.value_len);
	}
	if (p != end || nbytes != hdr->total_bytes)
		goto corrupt;

	return true;

corrupt:
	elog(WARNING, "pgraft_kv: %s is not consistent (at entry " INT64_FORMAT " of " INT64_FORMAT ")",
		 what, i, (int64) hdr->num_entries);
	return false;
}

/*
 * Build, in the store's memory area, the entries and index array a parsed
 * image describes, without touching the store.  Returns PGRAFT_KV_OK, with
 * the index array in *index_dp and its size in *capacity, or
 * PGRAFT_KV_NO_MEMORY, with nothing left allocated.
 */
static int
pgraft_kv_build_from_image(const char *image, const pgraft_kv_file_header *hdr,
						   dsa_pointer *index_dp, int64_t *capacity)
{
	dsa_pointer *index;
	const char *p = image + sizeof(*hdr);
	int64		i;

	*index_dp = pgraft_kv_new_index(hdr->num_entries, capacity);
	if (*index_dp == InvalidDsaPointer)
		return PGRAFT_KV_NO_MEMORY;
	index = (dsa_pointer *) dsa_get_address(kv_area, *index_dp);

	for (i = 0; i < hdr->num_entries; i++)
	{
		pgraft_kv_file_entry fe;
		pgraft_kv_entry_t *entry;

		memcpy(&fe, p, sizeof(fe));
		p += sizeof(fe);

		index[i] = pgraft_kv_new_entry(p, fe.key_len, p + fe.key_len, fe.value_len);
		if (index[i] == InvalidDsaPointer)
		{
			pgraft_kv_free_contents(*index_dp, i);
			*index_dp = InvalidDsaPointer;
			return PGRAFT_KV_NO_MEMORY;
		}
		p += (size_t) fe.key_len + (size_t) fe.value_len;

		entry = pgraft_kv_entry_at(index[i]);
		entry->version = fe.version;
		entry->created_at = fe.created_at;
		entry->updated_at = fe.updated_at;
		entry->log_index = fe.log_index;
		entry->create_revision = fe.create_revision;
		entry->mod_revision = fe.mod_revision;
		entry->lease_id = fe.lease_id;
	}

	return PGRAFT_KV_OK;
}

/*
 * Replace the contents of the store with those built from an image, and
 * free the old ones.  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_install_locked(pgraft_kv_store_t *store,
						 const pgraft_kv_file_header *hdr,
						 dsa_pointer index_dp, int64_t capacity)
{
	dsa_pointer old_index = store->index;
	int64_t		old_entries = store->num_entries;

	store->index = index_dp;
	store->index_capacity = capacity;
	store->num_entries = hdr->num_entries;
	store->total_bytes = hdr->total_bytes;
	store->total_operations = hdr->total_operations;
	store->last_applied_index = hdr->last_applied_index;
	store->puts = hdr->puts;
	store->deletes = hdr->deletes;
	pg_atomic_write_u64(&store->gets, (uint64) hdr->gets);
	pg_atomic_write_u64(&store->last_applied_atomic,
						(uint64) hdr->last_applied_index);
	pg_atomic_fetch_add_u64(&store->changes, 1);

	pgraft_kv_free_contents(old_index, old_entries);
}

/*
 * Save key/value store to disk for persistence
 *
 * Returns 0 on success, -1 (after a WARNING) on failure.
 */
int
pgraft_kv_save_to_disk(const char *path)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	char	   *image;
	size_t		image_len = 0;
	size_t		written = 0;
	uint64		changes = 0;
	char		tmppath[MAXPGPATH];
	char		dirpath[MAXPGPATH];
	int			fd;
	int			result = -1;

	if (!store || !path)
		return -1;

	/* Never write a store that has not read its file over that file. */
	(void) pgraft_kv_attach();

	snprintf(tmppath, sizeof(tmppath), "%s.tmp", path);

	/*
	 * Serialize writers for the whole image-and-write sequence; otherwise
	 * two writers could take their images in one order and rename them in
	 * the other, leaving the older state on disk.  The image is taken under
	 * the store lock, which is released before any file I/O.
	 */
	LWLockAcquire(store->persist_lock, LW_EXCLUSIVE);

	image = pgraft_kv_build_image(store, -1, &image_len, &changes);
	if (image == NULL)
	{
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of memory saving the key/value store")));
		goto done;
	}

	/* Create pgraft.data_dir if raft has not done so yet. */
	strlcpy(dirpath, path, sizeof(dirpath));
	get_parent_directory(dirpath);
	if (dirpath[0] != '\0')
		(void) pg_mkdir_p(dirpath, pg_dir_create_mode);

	fd = OpenTransientFile(tmppath, O_WRONLY | O_CREAT | O_TRUNC | PG_BINARY);
	if (fd < 0)
	{
		ereport(WARNING,
				(errcode_for_file_access(),
				 errmsg("pgraft_kv: could not create file \"%s\": %m", tmppath)));
		goto done;
	}

	/* A large image may take more than one write(). */
	while (written < image_len)
	{
		ssize_t		rc;

		errno = 0;
		rc = write(fd, image + written, Min(image_len - written, (size_t) 1 << 30));
		if (rc <= 0)
		{
			if (rc < 0 && errno == EINTR)
				continue;
			if (errno == 0)
				errno = ENOSPC;
			ereport(WARNING,
					(errcode_for_file_access(),
					 errmsg("pgraft_kv: could not write file \"%s\": %m", tmppath)));
			CloseTransientFile(fd);
			(void) unlink(tmppath);
			goto done;
		}
		written += (size_t) rc;
	}

	if (pg_fsync(fd) != 0)
	{
		ereport(WARNING,
				(errcode_for_file_access(),
				 errmsg("pgraft_kv: could not fsync file \"%s\": %m", tmppath)));
		CloseTransientFile(fd);
		(void) unlink(tmppath);
		goto done;
	}

	if (CloseTransientFile(fd) != 0)
	{
		ereport(WARNING,
				(errcode_for_file_access(),
				 errmsg("pgraft_kv: could not close file \"%s\": %m", tmppath)));
		(void) unlink(tmppath);
		goto done;
	}

	/* rename() into place, then fsync the file and its directory */
	if (durable_rename(tmppath, path, WARNING) != 0)
	{
		(void) unlink(tmppath);
		goto done;
	}

	pg_atomic_write_u64(&store->saved_changes, changes);
	result = 0;

done:
	LWLockRelease(store->persist_lock);
	if (image != NULL)
		free(image);

	if (result == 0)
		elog(DEBUG1, "pgraft_kv: saved store to disk (%zu bytes)", image_len);
	return result;
}

/*
 * Save the store if it differs from the copy on disk.
 *
 * Saving rewrites the whole file, so unless force is set this waits at least
 * PGRAFT_KV_SAVE_MIN_MS between saves, and PGRAFT_KV_SAVE_FACTOR times as
 * long as the last one took, which keeps a large store from being written
 * continuously.  The schedule is this process's own; the background worker
 * is the one that calls this regularly.
 */
int
pgraft_kv_checkpoint(bool force)
{
	static TimestampTz next_save = 0;
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	TimestampTz start;
	TimestampTz finish;
	long		delay_ms;
	int			rc;

	if (!store || !store->loaded)
		return PGRAFT_KV_OK;
	if (pg_atomic_read_u64(&store->changes) ==
		pg_atomic_read_u64(&store->saved_changes))
		return PGRAFT_KV_OK;

	start = GetCurrentTimestamp();
	if (!force && start < next_save)
		return PGRAFT_KV_OK;

	rc = pgraft_kv_save_to_disk(pgraft_kv_persist_path());

	finish = GetCurrentTimestamp();
	delay_ms = (long) ((finish - start) / 1000) * PGRAFT_KV_SAVE_FACTOR;
	delay_ms = Max(delay_ms, (rc == 0) ? PGRAFT_KV_SAVE_MIN_MS : PGRAFT_KV_SAVE_RETRY_MS);
	next_save = TimestampTzPlusMilliseconds(finish, delay_ms);

	return (rc == 0) ? PGRAFT_KV_OK : PGRAFT_KV_PERSIST_FAILED;
}

/*
 * Load key/value store from disk
 *
 * Called once, by the first process to attach, with the store lock held
 * exclusively.  Returns PGRAFT_KV_OK if a valid file was loaded,
 * PGRAFT_KV_NOT_FOUND if there is none, PGRAFT_KV_REJECTED for a file that is
 * not valid (it is ignored, and raft restores the store from its log and
 * snapshot) and PGRAFT_KV_NO_MEMORY.
 */
static int
pgraft_kv_load_from_disk(pgraft_kv_store_t *store, const char *path)
{
	pgraft_kv_file_header hdr;
	dsa_pointer index_dp;
	int64_t		capacity;
	char	   *image;
	char		what[MAXPGPATH + 2];
	size_t		nread = 0;
	int			fd;
	int			rc;
	struct stat st;

	fd = OpenTransientFile(path, O_RDONLY | PG_BINARY);
	if (fd < 0)
	{
		if (errno != ENOENT)
		{
			ereport(WARNING,
					(errcode_for_file_access(),
					 errmsg("pgraft_kv: could not open file \"%s\": %m", path)));
			return PGRAFT_KV_REJECTED;
		}
		if (lstat(PGRAFT_KV_LEGACY_FILE, &st) == 0)
			ereport(LOG,
					(errmsg("pgraft: ignoring legacy key/value file \"%s\"",
							PGRAFT_KV_LEGACY_FILE),
					 errdetail("The key/value store is now kept in \"%s\". The old file is shared by every instance on the host and is not read.",
							   path)));
		return PGRAFT_KV_NOT_FOUND;
	}

	if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode))
	{
		CloseTransientFile(fd);
		elog(WARNING, "pgraft_kv: \"%s\" is not a valid key/value store file, ignoring it", path);
		return PGRAFT_KV_REJECTED;
	}

	image = malloc((size_t) st.st_size + 1);
	if (image == NULL)
	{
		CloseTransientFile(fd);
		return PGRAFT_KV_NO_MEMORY;
	}
	while (nread < (size_t) st.st_size)
	{
		ssize_t		n = read(fd, image + nread,
							 Min((size_t) st.st_size - nread, (size_t) 1 << 30));

		if (n < 0 && errno == EINTR)
			continue;
		if (n <= 0)
			break;
		nread += (size_t) n;
	}
	CloseTransientFile(fd);
	if (nread != (size_t) st.st_size)
	{
		free(image);
		elog(WARNING, "pgraft_kv: could not read \"%s\", ignoring it", path);
		return PGRAFT_KV_REJECTED;
	}

	snprintf(what, sizeof(what), "\"%s\"", path);
	if (!pgraft_kv_parse_image(image, nread, what, &hdr))
	{
		free(image);
		return PGRAFT_KV_REJECTED;
	}

	rc = pgraft_kv_build_from_image(image, &hdr, &index_dp, &capacity);
	free(image);
	if (rc != PGRAFT_KV_OK)
		return rc;

	pgraft_kv_install_locked(store, &hdr, index_dp, capacity);

	/* What was just read is what is on disk. */
	pg_atomic_write_u64(&store->saved_changes,
						pg_atomic_read_u64(&store->changes));

	elog(LOG, "pgraft_kv: loaded store from \"%s\" (" INT64_FORMAT " entries, " INT64_FORMAT " bytes, applied index " INT64_FORMAT ")",
		 path, (int64) hdr.num_entries, (int64) hdr.total_bytes,
		 (int64) hdr.last_applied_index);
	return PGRAFT_KV_OK;
}

/*
 * Serialize the store for a raft snapshot at log_index.
 *
 * Called by the background worker when it reaches the snapshot request that
 * the Go layer placed in the apply ring right after entry log_index, so every
 * entry up to log_index has been applied and none after it.  The store lock
 * is held while the image is taken, so it is consistent even with readers
 * running; the worker is the only writer.
 *
 * The buffer is malloc'd, not palloc'd: it is handed to the Go layer, which
 * frees it.
 */
char *
pgraft_kv_serialize_snapshot(int64_t log_index, size_t *len)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	char	   *image;

	if (!store || !len || log_index < 0)
		return NULL;

	(void) pgraft_kv_attach();

	image = pgraft_kv_build_image(store, log_index, len, NULL);
	if (image == NULL)
		elog(WARNING, "pgraft_kv: out of memory serializing a snapshot at index " INT64_FORMAT,
			 log_index);
	return image;
}

/*
 * Replace the store with the image of a raft snapshot taken at log_index.
 *
 * This is how a node that has fallen behind the leader's compacted log, or
 * whose kv_store.dat is missing or older than the log reaches, gets the state
 * the compacted entries produced.  The store is replaced as a whole, its
 * applied index becomes exactly log_index, and it is saved to disk before
 * returning.  The new contents are built next to the old ones and swapped in
 * under the lock, so a reader sees one or the other, and a failure part way
 * leaves the old ones in place.
 *
 * A store that has already applied beyond log_index is left alone: it holds
 * a later state that already includes the snapshot's.  One at exactly
 * log_index is saved again, in case an earlier attempt replaced it in memory
 * but failed to persist it.
 */
int
pgraft_kv_restore_snapshot(int64_t log_index, const char *image, size_t len)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_file_header hdr;
	dsa_pointer index_dp;
	int64_t		capacity;
	char		what[64];
	int64_t		current;

	if (!store || !image)
		return PGRAFT_KV_REJECTED;

	(void) pgraft_kv_attach();

	snprintf(what, sizeof(what), "raft snapshot at index " INT64_FORMAT, log_index);
	if (!pgraft_kv_parse_image(image, len, what, &hdr))
		return PGRAFT_KV_REJECTED;

	if (hdr.last_applied_index != log_index)
	{
		elog(WARNING, "pgraft_kv: %s records applied index " INT64_FORMAT,
			 what, (int64) hdr.last_applied_index);
		return PGRAFT_KV_REJECTED;
	}

	if (pgraft_kv_build_from_image(image, &hdr, &index_dp, &capacity) != PGRAFT_KV_OK)
	{
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory restoring %s (" INT64_FORMAT " entries, " INT64_FORMAT " bytes)",
						what, (int64) hdr.num_entries, (int64) hdr.total_bytes)));
		return PGRAFT_KV_NO_MEMORY;
	}

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	current = store->last_applied_index;
	if (current < log_index)
		pgraft_kv_install_locked(store, &hdr, index_dp, capacity);
	LWLockRelease(store->lock);

	if (current >= log_index)
		pgraft_kv_free_contents(index_dp, hdr.num_entries);

	if (current > log_index)
	{
		elog(LOG, "pgraft_kv: not restoring %s: the store has already applied up to index " INT64_FORMAT,
			 what, current);
		return PGRAFT_KV_OK;
	}

	if (pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;

	if (current < log_index)
		elog(LOG, "pgraft_kv: restored the store from %s (" INT64_FORMAT " entries, " INT64_FORMAT " bytes, previously at index " INT64_FORMAT ")",
			 what, (int64) hdr.num_entries, (int64) hdr.total_bytes, current);
	return PGRAFT_KV_OK;
}

/*
 * List all keys, in key order, as a JSON array (palloc'd)
 */
char *
pgraft_kv_list_keys(void)
{
	pgraft_kv_item_t *items;
	int64_t		nitems;
	char	   *keys_json;

	nitems = pgraft_kv_scan(NULL, NULL, 0, true, &items);
	keys_json = pgraft_json_create_key_list(items, nitems);

	if (keys_json == NULL)
		ereport(ERROR,
				(errmsg("pgraft_kv: failed to create JSON key list")));

	return keys_json;
}

/*
 * Raise an error if raft is running on this node.
 *
 * Operations that change only this node's copy of the store, bypassing the
 * raft log, would make it diverge from the rest of the cluster; while raft is
 * running every change must go through it.
 */
void
pgraft_kv_check_local_write_allowed(const char *funcname)
{
	if (pgraft_worker_get_state()->status == WORKER_STATUS_RUNNING)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("%s changes only this node's key/value store and cannot be used while raft is running",
						funcname),
				 errhint("Use pgraft.kv_put() and pgraft.kv_delete(), which replicate through raft.")));
}

/*
 * Reset the store
 *
 * Clears this node's copy and its applied index, so that raft re-applies the
 * retained log when the worker next starts.  Local only; callers must check
 * pgraft_kv_check_local_write_allowed() first.
 */
void
pgraft_kv_reset(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	dsa_pointer old_index;
	int64_t		old_entries;

	if (!store)
		return;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	old_index = store->index;
	old_entries = store->num_entries;
	store->index = InvalidDsaPointer;
	store->index_capacity = 0;
	store->num_entries = 0;
	store->total_bytes = 0;
	store->total_operations = 0;
	store->last_applied_index = 0;
	store->puts = 0;
	store->deletes = 0;
	pg_atomic_write_u64(&store->gets, 0);
	pg_atomic_write_u64(&store->last_applied_atomic, 0);
	pg_atomic_fetch_add_u64(&store->changes, 1);
	pgraft_kv_free_contents(old_index, old_entries);

	LWLockRelease(store->lock);

	/* Persist the now empty store */
	pgraft_kv_save_to_disk(pgraft_kv_persist_path());

	elog(LOG, "pgraft_kv: store reset");
}

/*
 * By how much a put of key would grow the store's total_bytes.  Negative if
 * it replaces a longer value.
 */
static int64_t
pgraft_kv_put_growth(pgraft_kv_store_t *store, const char *key, size_t value_len)
{
	int64_t		growth;
	int64_t		pos;
	bool		found;

	LWLockAcquire(store->lock, LW_SHARED);
	pos = pgraft_kv_search(store, key, strlen(key), &found);
	if (found)
		growth = (int64_t) value_len -
			(int64_t) pgraft_kv_entry_at(pgraft_kv_index(store)[pos])->value_len;
	else
		growth = PGRAFT_KV_ENTRY_BYTES(strlen(key), value_len);
	LWLockRelease(store->lock);

	return growth;
}

/*
 * Queue KV operation for background worker to process through Raft
 *
 * The limits on what the store accepts are applied here, on the leader,
 * before the entry is proposed.  Once an entry is committed every node
 * applies it, whatever its own settings are.
 */
int
pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, const char *client_id)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	COMMAND_TYPE cmd_type;
	dsa_area   *area;
	dsa_pointer payload_dp;
	char	   *payload;
	size_t		payload_len = 0;

	/*
	 * Writes are accepted only on the leader.  pgraft_core_is_leader() reads
	 * the shared state under its lock and reports false while no leader is
	 * known; comparing node_id with leader_id directly treated a node whose
	 * raft had not started (both -1) as the leader.
	 */
	if (!pgraft_core_is_leader())
	{
		int64_t		leader_id = pgraft_core_get_leader_id();

		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft_kv: write operations are only allowed on the leader node"),
				 leader_id > 0 ?
				 errdetail("The current leader is node %lld.", (long long) leader_id) :
				 errdetail("No leader is known yet.")));
		return -1;
	}

	/* Convert operation type to command type */
	if (op_type == PGRAFT_KV_PUT) {
		cmd_type = COMMAND_KV_PUT;
	} else if (op_type == PGRAFT_KV_DELETE) {
		cmd_type = COMMAND_KV_DELETE;
	} else {
		elog(ERROR, "pgraft_kv: unsupported operation type: %d", op_type);
		return -1;
	}

	area = pgraft_kv_attach();

	/* The raft entry, as every node will apply it. */
	payload = pgraft_json_create_kv_operation(op_type, key, value, client_id, &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft_kv: failed to build the raft entry for key \"%s\"", key);

	if (payload_len > (size_t) pgraft_guc_max_request_bytes)
		ereport(ERROR,
				(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
				 errmsg("pgraft_kv: the entry for key \"%s\" is %zu bytes, more than pgraft.max_request_bytes (%d)",
						key, payload_len, pgraft_guc_max_request_bytes),
				 errhint("Store a smaller value, or raise pgraft.max_request_bytes on every node.")));

	if (op_type == PGRAFT_KV_PUT)
	{
		int64_t		growth = pgraft_kv_put_growth(store, key, strlen(value));
		int64_t		quota = Min((int64_t) pgraft_guc_quota_backend_bytes,
								PGRAFT_KV_STORE_BYTES_MAX);
		int64_t		total;

		LWLockAcquire(store->lock, LW_SHARED);
		total = store->total_bytes;
		LWLockRelease(store->lock);

		if (growth > 0 && total + growth > quota)
			ereport(ERROR,
					(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
					 errmsg("pgraft_kv: the key/value store is full"),
					 errdetail("It holds " INT64_FORMAT " bytes, and storing key \"%s\" would add " INT64_FORMAT "; the limit is " INT64_FORMAT " (pgraft.quota_backend_bytes).",
							   total, key, growth, quota),
					 errhint("Delete keys that are no longer needed, or raise pgraft.quota_backend_bytes.")));
	}

	/* Hand the entry over in shared memory; the worker frees it. */
	payload_dp = dsa_allocate_extended(area, payload_len + 1, DSA_ALLOC_HUGE);
	memcpy(dsa_get_address(area, payload_dp), payload, payload_len + 1);
	pfree(payload);

	if (!pgraft_queue_kv_command(cmd_type, key, payload_dp, payload_len, client_id))
	{
		dsa_free(area, payload_dp);
		elog(ERROR, "pgraft_kv: failed to queue operation for Raft replication");
		return -1;
	}

	elog(DEBUG1, "pgraft_kv: operation queued for Raft replication (type=%d, key=%s)", op_type, key);
	return 0;
}

/*
 * Take a queued raft entry out of shared memory (see pgraft_kv.h).
 */
char *
pgraft_kv_take_payload(dsa_pointer payload, size_t len)
{
	dsa_area   *area;
	char	   *copy;

	if (payload == InvalidDsaPointer)
		return NULL;

	area = pgraft_kv_attach();
	copy = palloc_extended(len + 1, MCXT_ALLOC_NO_OOM | MCXT_ALLOC_HUGE);
	if (copy != NULL)
	{
		memcpy(copy, dsa_get_address(area, payload), len);
		copy[len] = '\0';
	}
	dsa_free(area, payload);

	return copy;
}

/*
 * Local KV operations (called directly without Raft replication)
 * These are used by the apply callback to apply replicated operations
 */
int
pgraft_kv_put_local(const char *key, const char *value, int64_t raft_index)
{
	return pgraft_kv_put(key, value, raft_index); /* Skip replication flag */
}

int
pgraft_kv_delete_local(const char *key, int64_t raft_index)
{
	return pgraft_kv_delete(key, raft_index); /* Skip replication flag */
}
