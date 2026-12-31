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
#include "storage/latch.h"
#include "../include/pgraft_go.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "utils/elog.h"
#include "utils/resowner.h"
#include "utils/timestamp.h"
#include "port/pg_crc32c.h"
#include "mb/pg_wchar.h"

#include "../include/pgraft_auth.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_kv_v1.h"
#include "../include/pgraft_version.h"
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
 * The file holds a header, the entries in key order, the history of recent
 * changes and a CRC.  It is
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

/* How often a write looks for the cluster ID it has to wait for */
#define PGRAFT_KV_ID_POLL_MS		10

/* Smallest index array, in entries */
#define PGRAFT_KV_INDEX_MIN			1024

/* Smallest lease table, in leases */
#define PGRAFT_KV_LEASES_MIN		64

/*
 * Image header.  revision is the store revision.  Three sections can follow the
 * entries: the leases, the history (see pgraft_kv_file_event), and the client
 * users and roles, whose form only pgraft_auth.c knows.  The fields of the
 * first two are zero in an image that has none, also in one written before
 * there were any.  The last one has no field: it is what lies between the
 * history and the checksum, which may be nothing.  A compact_revision of zero
 * stands for "nothing before the next revision", which is what an image
 * without a history knows.  cluster_id is 0 in an image of a node that does
 * not know the cluster ID, and cluster_version while no version has been
 * agreed.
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
	int64		num_leases;
	int64		lease_section_bytes;
	int64		num_events;
	int64		history_section_bytes;
	int64		compact_revision;
	int64		cluster_version;
	int64		cluster_id;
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

/* A lease in the section after the entries, in ID order */
typedef struct pgraft_kv_file_lease
{
	int64		lease_id;
	int64		ttl;
	int64		grant_index;
} pgraft_kv_file_lease;

/*
 * The prefix of a lease that has one, followed by its bytes.  These come after
 * all leases of the section, in ID order.  An image without any has only the
 * leases, like those written before there were prefixes.
 */
typedef struct pgraft_kv_file_lease_prefix
{
	int64		lease_id;
	uint32		len;
	uint32		reserved;
} pgraft_kv_file_lease_prefix;

/*
 * An event of the history section, followed by its key.  Then come the
 * entries it needs that are nowhere else in the image, each as a
 * pgraft_kv_file_entry and the value, without the key: the one a put stored,
 * unless it is still in the store (EVENT_CURRENT), and the one it replaced,
 * if the event that stored that one is no longer kept (EVENT_PREV_HERE).  If
 * it is kept, prev_event is its position in the section, and -1 otherwise.
 */
typedef struct pgraft_kv_file_event
{
	int64		revision;
	int64		prev_event;
	uint32		type;			/* PGRAFT_KV_PUT or PGRAFT_KV_DELETE */
	uint32		flags;
	uint32		key_len;
	uint32		reserved;
} pgraft_kv_file_event;

#define PGRAFT_KV_EVENT_CURRENT		0x01
#define PGRAFT_KV_EVENT_PREV_HERE	0x02

/*
 * What the history adds to an image: for each event itself and its key, and
 * for each entry it keeps that is no longer in the store its header and value.
 */
#define PGRAFT_KV_EVENT_BYTES(key_len) \
	((int64_t) sizeof(pgraft_kv_file_event) + (int64_t) (key_len))
#define PGRAFT_KV_SUPERSEDED_BYTES(value_len) \
	((int64_t) sizeof(pgraft_kv_file_entry) + (int64_t) (value_len))

/* Smallest history ring, in events; a power of two */
#define PGRAFT_KV_HISTORY_MIN		1024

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

/* The store and its history together; a snapshot leaves out what is more. */
#define PGRAFT_KV_IMAGE_BYTES_MAX	(INT64CONST(0x7FFFFFFF) - 32 * 1024 * 1024)

static int	pgraft_kv_load_from_disk(pgraft_kv_store_t *store, const char *path);
static void pgraft_kv_history_init(pgraft_kv_history_t *history, int64_t compact_revision);
static void pgraft_kv_shed_history_locked(pgraft_kv_store_t *store);
static void pgraft_kv_fill_reserve_locked(pgraft_kv_store_t *store);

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
		g_kv_store->result_lock = &(GetNamedLWLockTranche("pgraft_kv"))[2].lock;
		g_kv_store->revision = PGRAFT_KV_FIRST_REVISION;
#if PG_VERSION_NUM >= 190000
		g_kv_store->area_tranche = LWLockNewTrancheId("pgraft_kv_area");
#else
		g_kv_store->area_tranche = LWLockNewTrancheId();
#endif
		g_kv_store->area = DSA_HANDLE_INVALID;
		g_kv_store->index = InvalidDsaPointer;
		pg_atomic_init_u64(&g_kv_store->gets, 0);
		pg_atomic_init_u64(&g_kv_store->last_applied_atomic, 0);
		pg_atomic_init_u64(&g_kv_store->log_position, 0);
		pg_atomic_init_u64(&g_kv_store->cluster_id, 0);
		pg_atomic_init_u64(&g_kv_store->cluster_version, 0);
		pg_atomic_init_u64(&g_kv_store->changes, 0);
		pg_atomic_init_u64(&g_kv_store->saved_changes, 0);
		pg_atomic_init_u64(&g_kv_store->revision_atomic, 0);
		ConditionVariableInit(&g_kv_store->revision_cv);
		pgraft_kv_history_init(&g_kv_store->history, PGRAFT_KV_FIRST_REVISION);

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
			{
				store->loaded = true;
				pg_atomic_write_u64(&store->revision_atomic, (uint64) store->revision);
				pgraft_kv_fill_reserve_locked(store);
			}
		}
		LWLockRelease(store->lock);

		if (rc == PGRAFT_KV_NO_MEMORY)
			ereport(ERROR,
					(errcode(ERRCODE_OUT_OF_MEMORY),
					 errmsg("pgraft: out of shared memory reading the key/value store from \"%s\"",
							pgraft_kv_persist_path()),
					 errhint("Give the server more dynamic shared memory (/dev/shm on Linux).")));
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
pgraft_kv_search_index(const dsa_pointer *index, int64_t nentries,
					   const char *key, size_t key_len, bool *found)
{
	int64_t		lo = 0;
	int64_t		hi = nentries;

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

static int64_t
pgraft_kv_search(pgraft_kv_store_t *store, const char *key, size_t key_len,
				 bool *found)
{
	return pgraft_kv_search_index(pgraft_kv_index(store), store->num_entries,
								  key, key_len, found);
}

/*
 * Allocate from the store's memory area.  Returns InvalidDsaPointer if shared
 * memory runs out.
 *
 * DSA_ALLOC_NO_OOM alone does not do that: when /dev/shm is full,
 * dsm_create() raises an ERROR while dsa.c holds its locks.  They cannot be
 * named from here, so all locks are released, and those of the store, the
 * only others that can be held, are taken again.  The store may be read in
 * between, so callers allocate only while it is consistent.  Any other error
 * is passed on.
 *
 * With dynamic_shared_memory_type = mmap the segment is a file that PostgreSQL
 * fills with zeros.  If the disk becomes full in the middle of a write, that
 * does not set errno, and the ERROR has the code of whatever failed last.
 * PostgreSQL takes 0 for a full disk, so errno is cleared here.
 *
 * The mapping of the area belongs to no resource owner.  Before PostgreSQL 17
 * dsm_create() would leave a segment it could not create with the current
 * one, which then complains; later versions leave the current one changed.
 */
static dsa_pointer
pgraft_kv_alloc(size_t size)
{
	pgraft_kv_store_t *store = g_kv_store;
	LWLock	   *locks[] = {store->persist_lock, store->lock, store->result_lock};
	bool		held[lengthof(locks)];
	bool		exclusive[lengthof(locks)];
	MemoryContext context = CurrentMemoryContext;
	ResourceOwner owner = CurrentResourceOwner;
	uint32		holdoff = InterruptHoldoffCount;
	uint32		cancel_holdoff = QueryCancelHoldoffCount;
	volatile dsa_pointer dp = InvalidDsaPointer;
	int			i;

	for (i = 0; i < lengthof(locks); i++)
	{
		held[i] = LWLockHeldByMe(locks[i]);
		exclusive[i] = LWLockHeldByMeInMode(locks[i], LW_EXCLUSIVE);
	}

	CurrentResourceOwner = NULL;
	errno = 0;
	PG_TRY();
	{
		dp = dsa_allocate_extended(kv_area, size, DSA_ALLOC_NO_OOM | DSA_ALLOC_HUGE);
	}
	PG_CATCH();
	{
		CurrentResourceOwner = owner;
		if (ERRCODE_TO_CATEGORY(geterrcode()) != ERRCODE_INSUFFICIENT_RESOURCES)
			PG_RE_THROW();

		MemoryContextSwitchTo(context);
		FlushErrorState();
		LWLockReleaseAll();
		for (i = 0; i < lengthof(locks); i++)
		{
			if (held[i])
				LWLockAcquire(locks[i], exclusive[i] ? LW_EXCLUSIVE : LW_SHARED);
		}
		/* The ERROR reset these; the locks taken again count in them. */
		InterruptHoldoffCount = holdoff;
		QueryCancelHoldoffCount = cancel_holdoff;
	}
	PG_END_TRY();
	CurrentResourceOwner = owner;

	return dp;
}

/* Free the reserve.  Caller holds the store lock exclusively. */
static void
pgraft_kv_release_reserve_locked(pgraft_kv_store_t *store)
{
	while (store->reserve_chunks > 0)
		dsa_free(kv_area, store->reserve[--store->reserve_chunks]);
}

/*
 * Fill the reserve up as far as shared memory allows, and note whether it is
 * low (see PGRAFT_KV_RESERVE_CHUNKS).  An attempt that fails is not repeated
 * for a moment, as it is not cheap.  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_fill_reserve_locked(pgraft_kv_store_t *store)
{
	bool		was_low = store->memory_low;

	if (store->reserve_chunks == PGRAFT_KV_RESERVE_CHUNKS && !was_low)
		return;
	if (GetCurrentTimestamp() < store->reserve_retry_at)
		return;

	while (store->reserve_chunks < PGRAFT_KV_RESERVE_CHUNKS)
	{
		dsa_pointer dp = pgraft_kv_alloc(PGRAFT_KV_RESERVE_CHUNK_SIZE);

		if (dp == InvalidDsaPointer)
			break;
		/* Another process may have been here while the lock was not held. */
		if (store->reserve_chunks == PGRAFT_KV_RESERVE_CHUNKS)
		{
			dsa_free(kv_area, dp);
			break;
		}
		store->reserve[store->reserve_chunks++] = dp;
	}

	store->memory_low = store->reserve_chunks < PGRAFT_KV_RESERVE_CHUNKS;
	if (store->memory_low)
		store->reserve_retry_at = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
															  PGRAFT_KV_RESERVE_RETRY_MS);
	if (store->memory_low && !was_low)
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: dynamic shared memory is running out"),
				 errdetail("The history of changes is compacted to free some. Writes that need more than is left are refused."),
				 errhint("Delete keys that are no longer needed, or give the server more shared memory (/dev/shm on Linux).")));
	else if (was_low && !store->memory_low)
		elog(LOG, "pgraft_kv: there is enough dynamic shared memory again");
}

/*
 * Free something for a committed entry that finds no memory: the reserve,
 * which is there for this, and then the history.  Returns false if there is
 * neither.  Caller holds the store lock exclusively and is not in the middle
 * of a change.
 */
static bool
pgraft_kv_make_room_locked(pgraft_kv_store_t *store)
{
	if (store->reserve_chunks > 0)
	{
		pgraft_kv_release_reserve_locked(store);
		return true;
	}
	if (store->history.num_events > 0)
	{
		pgraft_kv_shed_history_locked(store);
		return true;
	}
	return false;
}

/*
 * Allocate what a committed entry needs, before it changes the store.  While
 * a new store is built next to the old one the lock is not held, and what the
 * old one has is left alone.
 */
static dsa_pointer
pgraft_kv_alloc_for_store(size_t size)
{
	dsa_pointer dp = pgraft_kv_alloc(size);

	while (dp == InvalidDsaPointer &&
		   LWLockHeldByMeInMode(g_kv_store->lock, LW_EXCLUSIVE) &&
		   pgraft_kv_make_room_locked(g_kv_store))
		dp = pgraft_kv_alloc(size);
	return dp;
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

	dp = pgraft_kv_alloc_for_store(PGRAFT_KV_ENTRY_MEMORY(key_len, value_len));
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

/* The size of an index array for at least nentries. */
static int64_t
pgraft_kv_index_capacity(int64_t nentries)
{
	int64_t		cap = PGRAFT_KV_INDEX_MIN;

	while (cap < nentries)
		cap *= 2;
	return cap;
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

	newcap = pgraft_kv_index_capacity(grow ? nentries : nentries * 2);
	newdp = grow ? pgraft_kv_alloc_for_store((size_t) newcap * sizeof(dsa_pointer)) :
		pgraft_kv_alloc((size_t) newcap * sizeof(dsa_pointer));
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
 * Compare two byte strings the way keys are ordered: bytewise, a prefix
 * before the strings it starts.
 */
static int
pgraft_kv_bytes_cmp(const char *a, size_t alen, const char *b, size_t blen)
{
	int			cmp = memcmp(a, b, Min(alen, blen));

	if (cmp == 0 && alen != blen)
		cmp = (alen < blen) ? -1 : 1;
	return cmp;
}

/* The array of a lease table that is not empty.  Caller has attached. */
static inline pgraft_kv_lease_t *
pgraft_kv_lease_array(const pgraft_kv_lease_table_t *table)
{
	return (pgraft_kv_lease_t *) dsa_get_address(kv_area, table->leases);
}

/*
 * Find the position of the first lease whose ID is not less than lease_id.
 * Caller holds the store lock, or is the only one to know the table.
 */
static int64_t
pgraft_kv_lease_search(const pgraft_kv_lease_table_t *table, int64_t lease_id,
					   bool *found)
{
	int64_t		lo = 0;
	int64_t		hi = table->num_leases;

	*found = false;
	while (lo < hi)
	{
		int64_t		mid = lo + (hi - lo) / 2;
		int64_t		id = pgraft_kv_lease_array(table)[mid].lease_id;

		if (id == lease_id)
		{
			*found = true;
			return mid;
		}
		if (id < lease_id)
			lo = mid + 1;
		else
			hi = mid;
	}
	return lo;
}

/* The lease with the given ID, or NULL. */
static pgraft_kv_lease_t *
pgraft_kv_lease_find(const pgraft_kv_lease_table_t *table, int64_t lease_id)
{
	bool		found;
	int64_t		pos = pgraft_kv_lease_search(table, lease_id, &found);

	return found ? &pgraft_kv_lease_array(table)[pos] : NULL;
}

/*
 * Give a lease table room for num_leases, or give memory back if it has
 * become much larger than that.  Returns false if it had to grow and could
 * not.
 */
static bool
pgraft_kv_lease_resize(pgraft_kv_lease_table_t *table, int64_t num_leases)
{
	int64_t		capacity = PGRAFT_KV_LEASES_MIN;
	bool		grow = num_leases > table->capacity;
	dsa_pointer newdp;

	if (!grow && (table->capacity <= PGRAFT_KV_LEASES_MIN ||
				  num_leases > table->capacity / 4))
		return true;

	while (capacity < (grow ? num_leases : num_leases * 2))
		capacity *= 2;
	newdp = grow ? pgraft_kv_alloc_for_store((size_t) capacity * sizeof(pgraft_kv_lease_t)) :
		pgraft_kv_alloc((size_t) capacity * sizeof(pgraft_kv_lease_t));
	if (newdp == InvalidDsaPointer)
		return !grow;

	if (table->leases != InvalidDsaPointer)
	{
		memcpy(dsa_get_address(kv_area, newdp), pgraft_kv_lease_array(table),
			   (size_t) table->num_leases * sizeof(pgraft_kv_lease_t));
		dsa_free(kv_area, table->leases);
	}
	table->leases = newdp;
	table->capacity = capacity;
	return true;
}

/* Free a lease table and leave it empty. */
static void
pgraft_kv_lease_free(pgraft_kv_lease_table_t *table)
{
	int64_t		i;

	for (i = 0; i < table->num_leases; i++)
	{
		pgraft_kv_lease_t *lease = &pgraft_kv_lease_array(table)[i];

		if (lease->prefix_len > 0)
			dsa_free(kv_area, lease->prefix);
	}
	if (table->leases != InvalidDsaPointer)
		dsa_free(kv_area, table->leases);
	table->leases = InvalidDsaPointer;
	table->prefix_bytes = 0;
	table->capacity = 0;
	table->num_leases = 0;
}

/*
 * Give a lease that has none the prefix of the client it is granted for.
 * Returns false if shared memory runs out.
 */
static bool
pgraft_kv_lease_set_prefix(pgraft_kv_lease_table_t *table, pgraft_kv_lease_t *lease,
						   const char *prefix, size_t len)
{
	dsa_pointer dp = pgraft_kv_alloc_for_store(len);

	if (dp == InvalidDsaPointer)
		return false;
	memcpy(dsa_get_address(kv_area, dp), prefix, len);
	lease->prefix = dp;
	lease->prefix_len = (uint32) len;
	table->prefix_bytes += (int64_t) (sizeof(pgraft_kv_file_lease_prefix) + len);
	return true;
}

/* Whether a client limited to a prefix, or with NULL not limited, may use a lease. */
static bool
pgraft_kv_lease_open_to(const pgraft_kv_lease_t *lease, const char *prefix, size_t len)
{
	return prefix == NULL ||
		(len > 0 && lease->prefix_len >= len &&
		 memcmp(dsa_get_address(kv_area, lease->prefix), prefix, len) == 0);
}

/*
 * Attach the entry at dp to the lease its lease_id names, which exists: that
 * is checked before the store is changed.
 */
static void
pgraft_kv_lease_attach(pgraft_kv_lease_table_t *table, dsa_pointer dp)
{
	pgraft_kv_entry_t *entry = pgraft_kv_entry_at(dp);
	pgraft_kv_lease_t *lease;

	if (entry->lease_id == 0)
		return;

	lease = pgraft_kv_lease_find(table, entry->lease_id);
	Assert(lease != NULL);

	entry->lease_prev = InvalidDsaPointer;
	entry->lease_next = lease->keys;
	if (lease->keys != InvalidDsaPointer)
		pgraft_kv_entry_at(lease->keys)->lease_prev = dp;
	lease->keys = dp;
	lease->num_keys++;
}

/*
 * Whether such a client may attach a key to a lease.  A client with a shorter
 * prefix, or without a limit, may have attached keys it must not touch.
 */
static bool
pgraft_kv_lease_admits(const pgraft_kv_lease_t *lease, const char *prefix, size_t len)
{
	dsa_pointer dp;

	if (prefix == NULL)
		return true;
	if (!pgraft_kv_lease_open_to(lease, prefix, len))
		return false;
	for (dp = lease->keys; dp != InvalidDsaPointer;
		 dp = pgraft_kv_entry_at(dp)->lease_next)
	{
		const pgraft_kv_entry_t *entry = pgraft_kv_entry_at(dp);

		if (entry->key_len < len || memcmp(PGRAFT_KV_ENTRY_KEY(entry), prefix, len) != 0)
			return false;
	}
	return true;
}

/* Detach an entry that is about to be freed from its lease, if it has one. */
static void
pgraft_kv_lease_detach(pgraft_kv_lease_table_t *table, pgraft_kv_entry_t *entry)
{
	pgraft_kv_lease_t *lease;

	if (entry->lease_id == 0)
		return;

	lease = pgraft_kv_lease_find(table, entry->lease_id);
	Assert(lease != NULL);

	if (entry->lease_prev != InvalidDsaPointer)
		pgraft_kv_entry_at(entry->lease_prev)->lease_next = entry->lease_next;
	else
		lease->keys = entry->lease_next;
	if (entry->lease_next != InvalidDsaPointer)
		pgraft_kv_entry_at(entry->lease_next)->lease_prev = entry->lease_prev;
	lease->num_keys--;
}

/*
 * What the store adds to an image: its entries and its leases.  This is what
 * pgraft.quota_backend_bytes bounds.  Caller holds the store lock.
 */
static int64_t
pgraft_kv_size_locked(pgraft_kv_store_t *store)
{
	return store->total_bytes +
		store->leases.num_leases * (int64_t) sizeof(pgraft_kv_file_lease) +
		store->leases.prefix_bytes;
}

/*
 * The history of changes (see pgraft_kv_event in pgraft_kv.h).
 */
static void
pgraft_kv_history_init(pgraft_kv_history_t *history, int64_t compact_revision)
{
	memset(history, 0, sizeof(*history));
	history->events = InvalidDsaPointer;
	history->first_seq = 1;
	history->compact_revision = compact_revision;
}

/* The i-th oldest event.  Caller holds the store lock. */
static inline pgraft_kv_event_t *
pgraft_kv_event_at(const pgraft_kv_history_t *history, int64_t i)
{
	pgraft_kv_event_t *ring = (pgraft_kv_event_t *)
		dsa_get_address(kv_area, history->events);

	return &ring[(history->head + i) & (history->capacity - 1)];
}

/* The entry that has an event's key: a delete has only the previous one. */
static inline pgraft_kv_entry_t *
pgraft_kv_event_key_entry(const pgraft_kv_event_t *event)
{
	return pgraft_kv_entry_at(event->entry != InvalidDsaPointer ?
							  event->entry : event->prev);
}

/* Free the entries only the history has, and the ring. */
static void
pgraft_kv_history_clear(pgraft_kv_history_t *history)
{
	int64_t		i;

	for (i = 0; i < history->num_events; i++)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);

		if (event->prev != InvalidDsaPointer)
			dsa_free(kv_area, event->prev);
	}
	if (history->events != InvalidDsaPointer)
		dsa_free(kv_area, history->events);

	history->events = InvalidDsaPointer;
	history->capacity = 0;
	history->head = 0;
	/* Not reused, so that entries still in the store name no other event. */
	history->first_seq += history->num_events;
	history->num_events = 0;
	history->bytes = 0;
}

/*
 * By how much the history shrinks when event, the oldest one, is dropped: the
 * event itself and the entry it replaced, which nothing else has any more.
 */
static int64_t
pgraft_kv_event_cost(const pgraft_kv_event_t *event)
{
	int64_t		cost = PGRAFT_KV_EVENT_BYTES(pgraft_kv_event_key_entry(event)->key_len);

	if (event->prev != InvalidDsaPointer)
		cost += PGRAFT_KV_SUPERSEDED_BYTES(pgraft_kv_entry_at(event->prev)->value_len);
	return cost;
}

/*
 * Drop every event before revision.  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_compact_history_locked(pgraft_kv_store_t *store, int64_t revision)
{
	pgraft_kv_history_t *history = &store->history;

	while (history->num_events > 0)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, 0);

		if (event->revision >= revision)
			break;
		history->bytes -= pgraft_kv_event_cost(event);
		if (event->prev != InvalidDsaPointer)
			dsa_free(kv_area, event->prev);
		history->head = (history->head + 1) & (history->capacity - 1);
		history->first_seq++;
		history->num_events--;
	}
	history->compact_revision = Max(history->compact_revision, revision);
}

/*
 * Drop the whole history to get its memory back.  This makes it differ from
 * that of the other nodes, which compact_revision shows.  Caller holds the
 * store lock exclusively and is not in the middle of a change.
 */
static void
pgraft_kv_shed_history_locked(pgraft_kv_store_t *store)
{
	if (store->history.num_events == 0)
		return;

	ereport(WARNING,
			(errcode(ERRCODE_OUT_OF_MEMORY),
			 errmsg("pgraft_kv: dropping the history of the key/value store on this node to free shared memory"),
			 errdetail("It held " INT64_FORMAT " changes, from revision " INT64_FORMAT " on. A watch on this node can start only after revision " INT64_FORMAT ".",
					   store->history.num_events,
					   store->history.compact_revision, store->revision)));
	pgraft_kv_history_clear(&store->history);
	store->reserve_retry_at = 0;
	store->history.compact_revision = store->revision + 1;
	pg_atomic_fetch_add_u64(&store->changes, 1);
}

/*
 * Make room for nevents more events, before the first change of a write.
 *
 * This is where the history allocates, so that recording an event cannot
 * fail half way through a write.  If there is no memory the history is
 * dropped, and if that does not help the write goes unrecorded: see
 * pgraft_kv_record_event_locked().  A ring that has become much too large is
 * replaced as well.  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_reserve_events_locked(pgraft_kv_store_t *store, int64_t nevents)
{
	pgraft_kv_history_t *history = &store->history;
	int64_t		needed = history->num_events + nevents;
	int64_t		capacity = PGRAFT_KV_HISTORY_MIN;
	bool		grow = needed > history->capacity;
	dsa_pointer newdp;
	pgraft_kv_event_t *ring;
	int64_t		i;

	if (!grow && (history->capacity <= PGRAFT_KV_HISTORY_MIN ||
				  needed > history->capacity / 8))
		return;

	while (capacity < needed)
		capacity *= 2;
	newdp = pgraft_kv_alloc((size_t) capacity * sizeof(pgraft_kv_event_t));
	if (newdp == InvalidDsaPointer)
	{
		if (grow && history->num_events > 0)
		{
			pgraft_kv_shed_history_locked(store);
			pgraft_kv_reserve_events_locked(store, nevents);
		}
		return;
	}

	ring = (pgraft_kv_event_t *) dsa_get_address(kv_area, newdp);
	for (i = 0; i < history->num_events; i++)
		ring[i] = *pgraft_kv_event_at(history, i);
	if (history->events != InvalidDsaPointer)
		dsa_free(kv_area, history->events);
	history->events = newdp;
	history->capacity = capacity;
	history->head = 0;
}

/*
 * Record a change that is part of the write producing "revision": entry is
 * the one a put stored and prev the one that left the store; either may be
 * invalid, but not both.  The history takes over prev.  Caller holds the
 * store lock exclusively and has reserved room.  Nothing here can fail: if
 * there is no room after all the whole history is dropped, since one with a
 * gap would be wrong, and pgraft_kv_set_revision_locked() notes that it
 * begins after this write.
 */
static void
pgraft_kv_record_event_locked(pgraft_kv_store_t *store, int64_t revision,
							  dsa_pointer entry, dsa_pointer prev)
{
	pgraft_kv_history_t *history = &store->history;
	pgraft_kv_event_t *event;

	if (history->lost || history->num_events >= history->capacity)
	{
		if (!history->lost)
			pgraft_kv_history_clear(history);
		history->lost = true;
		if (prev != InvalidDsaPointer)
			dsa_free(kv_area, prev);
		return;
	}

	event = pgraft_kv_event_at(history, history->num_events);
	event->revision = revision;
	event->entry = entry;
	event->prev = prev;
	if (entry != InvalidDsaPointer)
		pgraft_kv_entry_at(entry)->event_seq = history->first_seq + history->num_events;
	if (prev != InvalidDsaPointer)
		pgraft_kv_entry_at(prev)->superseded = true;
	history->num_events++;
	history->bytes += pgraft_kv_event_cost(event);
}

/*
 * Move the store to the revision of the write just made.  Every write that
 * changed the store ends here.  Caller holds the store lock exclusively, and
 * wakes those who wait on revision_cv once it has released it.
 */
static void
pgraft_kv_set_revision_locked(pgraft_kv_store_t *store, int64_t revision)
{
	store->revision = revision;
	pg_atomic_write_u64(&store->revision_atomic, (uint64) revision);

	if (store->history.lost)
	{
		store->history.lost = false;
		store->history.compact_revision = revision + 1;
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory for the history of the key/value store"),
				 errdetail("A watch on this node can start only after revision " INT64_FORMAT ".",
						   revision)));
	}
}

/*
 * Put the new entry newdp where pos says its key is (found) or belongs, as
 * the write that produces store revision "revision".  The caller holds the
 * store lock exclusively, has made room in the index array and the history,
 * has checked that the entry's lease exists, and sets the store's revision
 * with pgraft_kv_set_revision_locked().  Nothing here can fail.
 *
 * The entry's own lease_id decides which lease the key is attached to from
 * now on.  As in etcd a put without a lease detaches the key.
 */
static void
pgraft_kv_place_entry_locked(pgraft_kv_store_t *store, int64_t pos, bool found,
							 dsa_pointer newdp, int64_t revision,
							 int64_t log_index, int64_t timestamp)
{
	pgraft_kv_entry_t *entry = pgraft_kv_entry_at(newdp);
	dsa_pointer *index = pgraft_kv_index(store);
	dsa_pointer olddp = InvalidDsaPointer;

	entry->updated_at = timestamp;
	entry->log_index = log_index;
	entry->mod_revision = revision;

	if (found)
	{
		/* Replace the entry; the old one goes to the history. */
		pgraft_kv_entry_t *old = pgraft_kv_entry_at(index[pos]);

		entry->version = old->version + 1;
		entry->created_at = old->created_at;
		entry->create_revision = old->create_revision;
		store->total_bytes += (int64_t) entry->value_len - (int64_t) old->value_len;
		pgraft_kv_lease_detach(&store->leases, old);
		olddp = index[pos];
		index[pos] = newdp;
	}
	else
	{
		entry->version = 1;
		entry->created_at = timestamp;
		entry->create_revision = revision;
		memmove(&index[pos + 1], &index[pos],
				(size_t) (store->num_entries - pos) * sizeof(dsa_pointer));
		index[pos] = newdp;
		store->num_entries++;
		store->total_bytes += PGRAFT_KV_ENTRY_BYTES(entry->key_len, entry->value_len);
	}
	pgraft_kv_lease_attach(&store->leases, newdp);

	pgraft_kv_record_event_locked(store, revision, newdp, olddp);

	store->puts++;
	store->total_operations++;
}

/*
 * Remove n entries, the first of them at pos, and hand them to the history.
 * Every delete goes through here.  The caller holds the store lock
 * exclusively, has made room in the history, and afterwards moves the store
 * to the next revision, the one this delete belongs to, with
 * pgraft_kv_set_revision_locked().  Nothing here can fail.
 */
static void
pgraft_kv_remove_entries_locked(pgraft_kv_store_t *store, int64_t pos, int64_t n)
{
	dsa_pointer *index = pgraft_kv_index(store);
	int64_t		i;

	if (n <= 0)
		return;

	for (i = pos; i < pos + n; i++)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[i]);

		store->total_bytes -= PGRAFT_KV_ENTRY_BYTES(entry->key_len, entry->value_len);
		pgraft_kv_lease_detach(&store->leases, entry);
		pgraft_kv_record_event_locked(store, store->revision + 1,
									  InvalidDsaPointer, index[i]);
	}

	/* Close the gap once, not once per entry. */
	memmove(&index[pos], &index[pos + n],
			(size_t) (store->num_entries - pos - n) * sizeof(dsa_pointer));
	store->num_entries -= n;
	store->deletes += n;
	store->total_operations += n;
}

/*
 * Copy an entry into *item.  flags are for palloc_extended(); with
 * MCXT_ALLOC_NO_OOM, returns false if memory runs out.  Caller holds the
 * store lock.
 */
static bool
pgraft_kv_copy_item(const pgraft_kv_entry_t *entry, pgraft_kv_item_t *item,
					bool keys_only, int flags)
{
	item->value = NULL;
	item->key = palloc_extended((Size) entry->key_len + 1, flags);
	if (item->key == NULL)
		return false;
	memcpy(item->key, PGRAFT_KV_ENTRY_KEY(entry), (size_t) entry->key_len + 1);
	if (!keys_only)
	{
		item->value = palloc_extended((Size) entry->value_len + 1,
									  flags | MCXT_ALLOC_HUGE);
		if (item->value == NULL)
			return false;
		memcpy(item->value, PGRAFT_KV_ENTRY_VALUE(entry),
			   (size_t) entry->value_len + 1);
	}
	item->key_len = entry->key_len;
	item->value_len = entry->value_len;
	item->version = entry->version;
	item->log_index = entry->log_index;
	item->create_revision = entry->create_revision;
	item->mod_revision = entry->mod_revision;
	item->lease_id = entry->lease_id;
	return true;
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

/*
 * How far through the raft log the store is, counting every kind of entry.
 */
int64_t
pgraft_kv_get_log_position(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	uint64		applied;
	uint64		position;

	if (!store)
		return 0;

	applied = pg_atomic_read_u64(&store->last_applied_atomic);
	position = pg_atomic_read_u64(&store->log_position);
	return (int64_t) Max(applied, position);
}

/*
 * Move the log position past an entry that is not for the store.  Worker
 * only.  An entry raft delivers again does not move it back.
 */
void
pgraft_kv_advance_log_position(int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (store &&
		(uint64) log_index > pg_atomic_read_u64(&store->log_position))
	{
		/* Whoever sees the new position must see what was applied before. */
		pg_write_barrier();
		pg_atomic_write_u64(&store->log_position, (uint64) log_index);
	}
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

/* The cluster ID, or 0 while this node does not know it. */
int64_t
pgraft_kv_get_cluster_id(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store)
		return 0;

	return (int64_t) pg_atomic_read_u64(&store->cluster_id);
}

/*
 * Give a store that comes from 2.x its revisions: it becomes what one write
 * of all its keys, at log_index, would have made.  The result depends only on
 * the keys and values and on log_index.  Caller holds the store lock
 * exclusively.  Nothing here can fail.
 *
 * Revisions given out so far started at 1 and grew by at most one with each
 * entry before log_index, so the new one is beyond them.  A client that has
 * seen one of them is told that it is compacted.
 */
static void
pgraft_kv_settle_locked(pgraft_kv_store_t *store, int64_t log_index)
{
	pg_crc32c	crc;
	int64_t		i;

	INIT_CRC32C(crc);
	for (i = 0; i < store->num_entries; i++)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(pgraft_kv_index(store)[i]);

		entry->version = 1;
		entry->create_revision = log_index;
		entry->mod_revision = log_index;
		entry->log_index = log_index;
		COMP_CRC32C(crc, entry->data,
					(size_t) entry->key_len + entry->value_len + 2);
	}
	FIN_CRC32C(crc);

	pgraft_kv_history_clear(&store->history);
	pgraft_kv_set_revision_locked(store, log_index);
	store->history.compact_revision = log_index + 1;

	ereport(LOG,
			(errmsg("pgraft: the key/value store of the earlier release has been taken over at revision " INT64_FORMAT ": " INT64_FORMAT " keys, checksum %08X",
					log_index, store->num_entries, crc),
			 errdetail("Every member that applies this raft entry logs the same revision, number of keys and checksum.")));
}

/*
 * Take over the cluster ID that the raft entry at log_index carries, and with
 * settle set, if this is the first one, give the store its revisions.
 * Returns PGRAFT_KV_OK, or PGRAFT_KV_REJECTED for a value that is not an ID.
 */
int
pgraft_kv_set_cluster_id(int64_t cluster_id, bool settle, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store || cluster_id <= 0)
		return PGRAFT_KV_REJECTED;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	if (settle && pg_atomic_read_u64(&store->cluster_id) == 0)
		pgraft_kv_settle_locked(store, log_index);
	pg_atomic_write_u64(&store->cluster_id, (uint64) cluster_id);
	pgraft_kv_advance_applied_locked(store, log_index);
	LWLockRelease(store->lock);
	ConditionVariableBroadcast(&store->revision_cv);

	return PGRAFT_KV_OK;
}

/* The cluster version in the store, or 0 while there is none. */
int
pgraft_kv_get_cluster_version(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store)
		return 0;

	return (int) pg_atomic_read_u64(&store->cluster_version);
}

/*
 * Take over the cluster version that the raft entry at log_index carries.  One
 * that is not higher than the version there is changes nothing.
 */
int
pgraft_kv_set_cluster_version(int version, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	if (!store)
		return PGRAFT_KV_PERSIST_FAILED;

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	if (version > (int) pg_atomic_read_u64(&store->cluster_version))
		pg_atomic_write_u64(&store->cluster_version, (uint64) version);
	pgraft_kv_advance_applied_locked(store, log_index);
	LWLockRelease(store->lock);

	return PGRAFT_KV_OK;
}

/*
 * PUT operation - store or update a key/value pair
 *
 * lease_id is the lease to attach the key to, or 0 for none.
 *
 * Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED for a key that is empty or too
 * long and PGRAFT_KV_NO_LEASE for a lease that does not exist (both the same
 * on every node), PGRAFT_KV_NO_MEMORY if this node has no
 * shared memory left for it, in which case nothing was changed, or, for a
 * local change, PGRAFT_KV_PERSIST_FAILED.
 *
 * The value's size is not checked here.  It is limited where the entry is
 * proposed, by the leader; a committed entry is applied whatever this node's
 * own settings say, or the nodes would end up with different stores.
 */
int
pgraft_kv_put(const char *key, const char *value, int64_t lease_id,
			  int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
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

	if (lease_id != 0 && pgraft_kv_lease_find(&store->leases, lease_id) == NULL)
	{
		LWLockRelease(store->lock);
		return PGRAFT_KV_NO_LEASE;
	}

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
		/* The history must not cost a write: the next attempt has more room. */
		pgraft_kv_shed_history_locked(store);
		LWLockRelease(store->lock);
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory storing key \"%s\" (%zu byte value)",
						pgraft_kv_key_excerpt(key), value_len)));
		return PGRAFT_KV_NO_MEMORY;
	}

	pgraft_kv_entry_at(newdp)->lease_id = lease_id;
	pgraft_kv_reserve_events_locked(store, 1);

	/* Every put changes the store, so every put is a new revision. */
	pgraft_kv_place_entry_locked(store, pos, found, newdp, store->revision + 1,
								 log_index, timestamp);
	pgraft_kv_set_revision_locked(store, store->revision + 1);

	/*
	 * Only ever advance.  This value is saved with the store and is what we
	 * recover the state machine's position from after a restart, so a local
	 * (unreplicated) operation passing log_index = 0 must not erase it.
	 */
	pgraft_kv_advance_applied_locked(store, log_index);

	LWLockRelease(store->lock);
	ConditionVariableBroadcast(&store->revision_cv);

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
 * The entry's memory is freed when the history lets go of it.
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
		/* Deleting a key that is not there changes nothing: no revision. */
		pgraft_kv_reserve_events_locked(store, 1);
		pgraft_kv_remove_entries_locked(store, pos, 1);
		pgraft_kv_set_revision_locked(store, store->revision + 1);
	}

	/*
	 * Advance only; see the matching comment in pgraft_kv_put().  A
	 * replicated delete of a missing key has still been applied.
	 */
	if (found || log_index > 0)
		pgraft_kv_advance_applied_locked(store, log_index);

	/* Shrinking is optional, so its failure does not matter. */
	if (found)
		(void) pgraft_kv_resize_index(store, store->num_entries);

	LWLockRelease(store->lock);

	if (!found)
	{
		elog(DEBUG1, "pgraft_kv: key '%s' not found for deletion", key);
		return PGRAFT_KV_NOT_FOUND;
	}
	ConditionVariableBroadcast(&store->revision_cv);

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
 * Read one key with its revisions, and the store revision the read saw.
 */
bool
pgraft_kv_get_entry(const char *key, pgraft_kv_item_t *item, int64_t *revision)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		pos;
	bool		found = false;

	if (revision)
		*revision = 0;
	if (!store || !key)
		return false;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	pos = pgraft_kv_search(store, key, strlen(key), &found);
	if (found && item)
		(void) pgraft_kv_copy_item(pgraft_kv_entry_at(pgraft_kv_index(store)[pos]),
								   item, false, 0);
	if (revision)
		*revision = store->revision;
	LWLockRelease(store->lock);

	if (found)
		pg_atomic_fetch_add_u64(&store->gets, 1);

	return found;
}

int64_t
pgraft_kv_get_revision(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		revision;

	if (!store)
		return 0;

	/* The revision of a store that has not been read yet means nothing. */
	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	revision = store->revision;
	LWLockRelease(store->lock);

	return revision;
}

/*
 * Set *range to the keys that start with prefix (see pgraft_kv.h).
 */
void
pgraft_kv_range_prefix(pgraft_kv_range_t *range, const char *prefix,
					   size_t prefix_len)
{
	size_t		end_len = prefix_len;
	char	   *end;

	range->start = prefix;
	range->start_len = prefix_len;
	range->end = NULL;
	range->end_len = 0;

	/* 0xff cannot be raised: the successor is that of the bytes before it. */
	while (end_len > 0 && (unsigned char) prefix[end_len - 1] == 0xff)
		end_len--;
	if (end_len == 0)
		return;

	end = palloc(end_len);
	memcpy(end, prefix, end_len);
	end[end_len - 1] = (char) ((unsigned char) end[end_len - 1] + 1);
	range->end = end;
	range->end_len = end_len;
}

/*
 * Make *range start after key (see pgraft_kv.h).
 */
void
pgraft_kv_range_after(pgraft_kv_range_t *range, const char *key)
{
	/* The first string after key is key and a zero byte: its terminator. */
	size_t		len = strlen(key) + 1;

	if (pgraft_kv_bytes_cmp(range->start, range->start_len, key, len) < 0)
	{
		range->start = key;
		range->start_len = len;
	}
}

bool
pgraft_kv_range_has_key(const pgraft_kv_range_t *range, const char *key,
						size_t key_len)
{
	return pgraft_kv_bytes_cmp(range->start, range->start_len, key, key_len) <= 0 &&
		(range->end == NULL ||
		 pgraft_kv_bytes_cmp(key, key_len, range->end, range->end_len) < 0);
}

/*
 * Find the entries of a range: *first is the position of the first one.
 * Returns how many there are, 0 also for a range that ends before it starts.
 * Caller holds the store lock.
 */
static int64_t
pgraft_kv_locate_range_locked(pgraft_kv_store_t *store,
							  const pgraft_kv_range_t *range, int64_t *first)
{
	int64_t		last = store->num_entries;
	bool		found;

	*first = pgraft_kv_search(store, range->start, range->start_len, &found);
	if (range->end != NULL)
		last = pgraft_kv_search(store, range->end, range->end_len, &found);

	return Max(last - *first, 0);
}

/*
 * Take the size of a copy of an entry from *room, if there is a limit.
 * Returns false, with *room negative, if there is not enough of it.
 */
static bool
pgraft_kv_take_room(int64_t *room, const pgraft_kv_entry_t *entry, bool keys_only)
{
	if (room == NULL)
		return true;
	*room -= (int64_t) sizeof(pgraft_kv_item_t) + entry->key_len +
		(keys_only ? 0 : entry->value_len);
	return *room >= 0;
}

/*
 * Fill *result, but for its revision, from the entries of a range.  flags
 * are for palloc_extended(); with MCXT_ALLOC_NO_OOM, returns false if memory
 * runs out.  room is NULL or how many bytes the result may have, and is
 * reduced by what it has; returns false with *room negative if that is not
 * enough.  Caller holds the store lock.
 */
static bool
pgraft_kv_collect_range_locked(pgraft_kv_store_t *store,
							   const pgraft_kv_range_t *range,
							   int64_t limit, bool keys_only, bool count_only,
							   int flags, int64_t *room,
							   pgraft_kv_range_result_t *result)
{
	dsa_pointer *index;
	int64_t		first;
	int64_t		n;

	result->count = pgraft_kv_locate_range_locked(store, range, &first);
	result->more = false;
	result->nitems = 0;
	result->items = NULL;

	n = result->count;
	if (count_only || n == 0)
		return true;
	if (limit > 0 && n > limit)
	{
		n = limit;
		result->more = true;
	}

	/* Find out before copying anything. */
	index = pgraft_kv_index(store);
	if (room != NULL)
	{
		int64_t		i;

		for (i = 0; i < n; i++)
		{
			if (!pgraft_kv_take_room(room, pgraft_kv_entry_at(index[first + i]), keys_only))
				return false;
		}
	}

	result->items = palloc_extended((Size) n * sizeof(pgraft_kv_item_t),
									flags | MCXT_ALLOC_HUGE);
	if (result->items == NULL)
		return false;

	while (result->nitems < n)
	{
		if (!pgraft_kv_copy_item(pgraft_kv_entry_at(index[first + result->nitems]),
								 &result->items[result->nitems], keys_only, flags))
			return false;
		result->nitems++;
	}
	return true;
}

/*
 * The position of the first event after revision, or the number of events if
 * there is none.  Caller holds the store lock.
 */
static int64_t
pgraft_kv_find_event_locked(pgraft_kv_store_t *store, int64_t revision)
{
	int64_t		lo = 0;
	int64_t		hi = store->history.num_events;

	while (lo < hi)
	{
		int64_t		mid = lo + (hi - lo) / 2;

		if (pgraft_kv_event_at(&store->history, mid)->revision <= revision)
			lo = mid + 1;
		else
			hi = mid;
	}
	return lo;
}

/* A key changed after the revision that is read, and what it was before. */
typedef struct pgraft_kv_past_key
{
	const pgraft_kv_entry_t *key;	/* an entry with that key */
	int64_t		event;
	dsa_pointer prev;
} pgraft_kv_past_key;

/* By key, and for one key the oldest event first. */
static int
pgraft_kv_past_key_cmp(const void *a, const void *b)
{
	const pgraft_kv_past_key *ka = (const pgraft_kv_past_key *) a;
	const pgraft_kv_past_key *kb = (const pgraft_kv_past_key *) b;
	int			cmp = pgraft_kv_bytes_cmp(PGRAFT_KV_ENTRY_KEY(ka->key), ka->key->key_len,
										  PGRAFT_KV_ENTRY_KEY(kb->key), kb->key->key_len);

	if (cmp == 0)
		cmp = (ka->event > kb->event) - (ka->event < kb->event);
	return cmp;
}

/*
 * Fill *result from the entries of a range as they were at options->revision,
 * which the history must reach back to.
 *
 * A key that has not changed since is what it is now.  For one that has, the
 * first change after that revision has the entry it replaced, if any.  So
 * the keys of the range as it stands are merged with the changed ones, which
 * costs a pass over the later events and not over the whole history.  room is
 * as for pgraft_kv_collect_range_locked().  Caller holds the store lock.
 */
static bool
pgraft_kv_collect_past_locked(pgraft_kv_store_t *store,
							  const pgraft_kv_range_t *range,
							  const pgraft_kv_range_options_t *options,
							  int64_t *room, pgraft_kv_range_result_t *result)
{
	pgraft_kv_history_t *history = &store->history;
	dsa_pointer *index = pgraft_kv_index(store);
	pgraft_kv_past_key *changed;
	int64_t		nchanged = 0;
	int64_t		nalloc = 0;
	int64_t		pos;
	int64_t		last;
	int64_t		i;

	pos = pgraft_kv_find_event_locked(store, options->revision);
	changed = palloc_extended((Size) Max(history->num_events - pos, 1) * sizeof(pgraft_kv_past_key),
							  MCXT_ALLOC_HUGE);
	for (i = pos; i < history->num_events; i++)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);
		pgraft_kv_entry_t *key = pgraft_kv_event_key_entry(event);

		if (!pgraft_kv_range_has_key(range, PGRAFT_KV_ENTRY_KEY(key), key->key_len))
			continue;
		changed[nchanged].key = key;
		changed[nchanged].event = i;
		changed[nchanged].prev = event->prev;
		nchanged++;
	}
	qsort(changed, (size_t) nchanged, sizeof(pgraft_kv_past_key), pgraft_kv_past_key_cmp);

	last = pgraft_kv_locate_range_locked(store, range, &pos);
	last += pos;
	i = 0;
	while (pos < last || i < nchanged)
	{
		pgraft_kv_entry_t *entry = NULL;
		int			cmp;

		if (pos >= last)
			cmp = 1;
		else if (i >= nchanged)
			cmp = -1;
		else
		{
			entry = pgraft_kv_entry_at(index[pos]);
			cmp = pgraft_kv_bytes_cmp(PGRAFT_KV_ENTRY_KEY(entry), entry->key_len,
									  PGRAFT_KV_ENTRY_KEY(changed[i].key),
									  changed[i].key->key_len);
		}

		if (cmp < 0)
			entry = pgraft_kv_entry_at(index[pos++]);
		else
		{
			const pgraft_kv_entry_t *key = changed[i].key;

			entry = (changed[i].prev != InvalidDsaPointer) ?
				pgraft_kv_entry_at(changed[i].prev) : NULL;
			if (cmp == 0)
				pos++;

			/* Only the first change of a key counts. */
			do
				i++;
			while (i < nchanged &&
				   pgraft_kv_bytes_cmp(PGRAFT_KV_ENTRY_KEY(changed[i].key),
									   changed[i].key->key_len,
									   PGRAFT_KV_ENTRY_KEY(key), key->key_len) == 0);
		}

		/* The key did not exist then. */
		if (entry == NULL)
			continue;

		result->count++;
		if (options->count_only)
			continue;
		if (options->limit > 0 && result->nitems >= options->limit)
		{
			result->more = true;
			continue;
		}
		if (!pgraft_kv_take_room(room, entry, options->keys_only))
			break;
		if (result->nitems >= nalloc)
		{
			nalloc = Max(nalloc * 2, 64);
			if (result->items == NULL)
				result->items = palloc((Size) nalloc * sizeof(pgraft_kv_item_t));
			else
				result->items = repalloc_huge(result->items,
											  (Size) nalloc * sizeof(pgraft_kv_item_t));
		}
		(void) pgraft_kv_copy_item(entry, &result->items[result->nitems],
								   options->keys_only, 0);
		result->nitems++;
	}

	pfree(changed);
	return room == NULL || *room >= 0;
}

/*
 * Read a range of entries, in key order, out of one state of the store.
 *
 * The store lock is held shared from the first entry to the last, so no
 * write falls between two of the entries returned, and the revision is that
 * of the state they were read from.
 */
int
pgraft_kv_read_range(const pgraft_kv_range_t *range,
					 const pgraft_kv_range_options_t *options,
					 pgraft_kv_range_result_t *result)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		left = options->max_bytes;
	int64_t    *room = left > 0 ? &left : NULL;
	int			rc = PGRAFT_KV_OK;

	memset(result, 0, sizeof(*result));

	/* Raises an ERROR if there is no store. */
	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	result->revision = store->revision;
	result->oldest_revision = Min(store->history.compact_revision, store->revision);
	if (options->revision > store->revision)
		rc = PGRAFT_KV_FUTURE_REVISION;
	else if (options->revision > 0 && options->revision < result->oldest_revision)
		rc = PGRAFT_KV_PAST_REVISION;
	else if (options->revision > 0 && options->revision < store->revision)
	{
		if (!pgraft_kv_collect_past_locked(store, range, options, room, result))
			rc = PGRAFT_KV_TOO_LARGE;
		result->revision = options->revision;
	}
	else if (!pgraft_kv_collect_range_locked(store, range, options->limit,
											 options->keys_only,
											 options->count_only, 0, room, result))
		rc = PGRAFT_KV_TOO_LARGE;
	LWLockRelease(store->lock);

	if (rc == PGRAFT_KV_OK)
		pg_atomic_fetch_add_u64(&store->gets, 1);

	return rc;
}

int64_t
pgraft_kv_peek_revision(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	/* Lock-free: may be called from a thread that cannot take an LWLock. */
	return store ? (int64_t) pg_atomic_read_u64(&store->revision_atomic) : 0;
}

/* Append an event to a result, which has room for *nalloc. */
static pgraft_kv_event_item_t *
pgraft_kv_add_event_item(pgraft_kv_event_result_t *result, int64_t *nalloc)
{
	pgraft_kv_event_item_t *item;

	if (result->nevents >= *nalloc)
	{
		*nalloc = Max(*nalloc * 2, 16);
		if (result->events == NULL)
			result->events = palloc((Size) *nalloc * sizeof(pgraft_kv_event_item_t));
		else
			result->events = repalloc_huge(result->events,
										   (Size) *nalloc * sizeof(pgraft_kv_event_item_t));
	}
	item = &result->events[result->nevents++];
	memset(item, 0, sizeof(*item));
	return item;
}

/*
 * Return the puts of the store's own revision, whose events are gone: they
 * are the entries that have it.  Caller holds the store lock.
 */
static void
pgraft_kv_current_puts_locked(pgraft_kv_store_t *store, const pgraft_kv_range_t *range,
							  bool keys_only, pgraft_kv_event_result_t *result)
{
	int64_t		nalloc = 0;
	int64_t		first;
	int64_t		n = pgraft_kv_locate_range_locked(store, range, &first);
	dsa_pointer *index;
	int64_t		i;

	if (n == 0)
		return;
	index = pgraft_kv_index(store);
	for (i = first; i < first + n; i++)
	{
		pgraft_kv_entry_t *entry = pgraft_kv_entry_at(index[i]);
		pgraft_kv_event_item_t *item;

		if (entry->mod_revision != store->revision)
			continue;
		item = pgraft_kv_add_event_item(result, &nalloc);
		item->type = PGRAFT_KV_PUT;
		item->revision = store->revision;
		(void) pgraft_kv_copy_item(entry, &item->kv, keys_only, 0);
	}
}

/*
 * Read the events of a range after a revision (see pgraft_kv.h).
 *
 * The limits are looked at only between revisions, so the events of one
 * write are returned together or not at all.
 */
int
pgraft_kv_read_events(const pgraft_kv_range_t *range, int64_t after_revision,
					  const pgraft_kv_event_options_t *options,
					  pgraft_kv_event_result_t *result)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_history_t *history;
	int64_t		nalloc = 0;
	size_t		nbytes = 0;
	int64_t		i;

	memset(result, 0, sizeof(*result));

	/* Raises an ERROR if there is no store. */
	(void) pgraft_kv_attach();
	history = &store->history;

	LWLockAcquire(store->lock, LW_SHARED);
	result->store_revision = store->revision;
	result->oldest_revision = history->compact_revision;
	if (after_revision < history->compact_revision - 1)
	{
		int			rc = PGRAFT_KV_PAST_REVISION;

		if (options->current_puts && after_revision == store->revision - 1)
		{
			pgraft_kv_current_puts_locked(store, range, options->keys_only, result);
			result->revision = store->revision;
			rc = PGRAFT_KV_OK;
		}
		LWLockRelease(store->lock);
		return rc;
	}

	result->revision = after_revision;
	for (i = pgraft_kv_find_event_locked(store, after_revision);
		 i < history->num_events; i++)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);
		pgraft_kv_entry_t *key = pgraft_kv_event_key_entry(event);
		pgraft_kv_event_item_t *item;

		if (event->revision != result->revision)
		{
			if ((options->limit > 0 && result->nevents >= options->limit) ||
				(options->max_bytes > 0 && nbytes >= options->max_bytes))
			{
				result->more = true;
				break;
			}
			result->revision = event->revision;
		}

		if (!pgraft_kv_range_has_key(range, PGRAFT_KV_ENTRY_KEY(key), key->key_len))
			continue;

		item = pgraft_kv_add_event_item(result, &nalloc);
		item->revision = event->revision;
		if (event->entry != InvalidDsaPointer)
		{
			item->type = PGRAFT_KV_PUT;
			(void) pgraft_kv_copy_item(key, &item->kv, options->keys_only, 0);
			if (item->kv.value != NULL)
				nbytes += key->value_len;
		}
		else
		{
			item->type = PGRAFT_KV_DELETE;
			(void) pgraft_kv_copy_item(key, &item->kv, true, 0);
			item->kv.value_len = 0;
			item->kv.version = 0;
			item->kv.log_index = 0;
			item->kv.create_revision = 0;
			item->kv.mod_revision = event->revision;
			item->kv.lease_id = 0;
		}
		nbytes += key->key_len;

		if (event->prev != InvalidDsaPointer)
		{
			pgraft_kv_entry_t *prev = pgraft_kv_entry_at(event->prev);

			item->has_prev = true;
			item->prev_revision = prev->mod_revision;
			if (options->want_prev)
			{
				(void) pgraft_kv_copy_item(prev, &item->prev, options->keys_only, 0);
				if (item->prev.value != NULL)
					nbytes += prev->value_len;
			}
		}
	}

	/* Everything there is has been looked at. */
	if (!result->more)
		result->revision = Max(after_revision, store->revision);
	LWLockRelease(store->lock);

	return PGRAFT_KV_OK;
}

/*
 * Read the events of a range, waiting for the first (see pgraft_kv.h).
 */
int
pgraft_kv_wait_events(const pgraft_kv_range_t *range, int64_t after_revision,
					  const pgraft_kv_event_options_t *options, int timeout_ms,
					  pgraft_kv_event_result_t *result)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	TimestampTz deadline = 0;
	int64_t		seen = 0;
	int			rc;

	if (store == NULL || timeout_ms == 0)
		return pgraft_kv_read_events(range, after_revision, options, result);

	if (timeout_ms > 0)
		deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(), timeout_ms);

	/* From here on no change can slip in between a look and the sleep. */
	ConditionVariablePrepareToSleep(&store->revision_cv);
	for (;;)
	{
		long		sleep_ms = -1;

		rc = pgraft_kv_read_events(range, after_revision, options, result);
		if (rc != PGRAFT_KV_OK || result->nevents > 0)
			break;

		/* pgraft.kv_reset(): the revisions start over and mean other writes. */
		if (result->store_revision < seen)
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: the key/value store was reset during the watch"),
					 errhint("Read the current state and watch from its revision.")));
		seen = result->store_revision;

		/* Do not look at the same events again. */
		after_revision = result->revision;

		if (timeout_ms > 0)
		{
			TimestampTz now = GetCurrentTimestamp();

			if (now >= deadline)
				break;
			sleep_ms = (long) ((deadline - now + 999) / 1000);
		}

		/* A cancel or termination request ends the sleep with an error. */
		(void) ConditionVariableTimedSleep(&store->revision_cv, sleep_ms,
										   pgraft_wait_event_kv_watch());
	}
	ConditionVariableCancelSleep();

	return rc;
}

/*
 * The revision the history should be compacted to, or 0 (see pgraft_kv.h).
 *
 * The history may exceed pgraft.history_revisions by a tenth before it is
 * compacted, and then goes back to that number; when it exceeds
 * pgraft.history_max_bytes it goes down to nine tenths of it.  So not every
 * write causes a compaction, which is a raft entry of its own.  The store and
 * its history must also fit in a snapshot together.  While shared memory is
 * low the history goes down to less than half its size each time.
 *
 * The latest revision is never compacted, whatever its size.
 */
int64_t
pgraft_kv_compaction_target(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_history_t *history;
	int64_t		keep = pgraft_guc_history_revisions;
	int64_t		max_bytes;
	int64_t		target;
	int64_t		bytes;
	int64_t		i;

	if (!store)
		return 0;
	(void) pgraft_kv_attach();
	history = &store->history;

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	target = history->compact_revision;
	if (store->revision - target + 1 > keep + keep / 10)
		target = store->revision - keep + 1;

	max_bytes = Min((int64_t) pgraft_guc_history_max_bytes,
					Max(PGRAFT_KV_IMAGE_BYTES_MAX - pgraft_kv_size_locked(store), 0));
	bytes = history->bytes;
	if (store->memory_low || store->room_wanted)
		max_bytes = Min(max_bytes, bytes / 2);
	store->room_wanted = false;
	if (bytes > max_bytes)
	{
		for (i = 0; i < history->num_events && bytes > max_bytes / 10 * 9; i++)
		{
			pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);

			bytes -= pgraft_kv_event_cost(event);
			target = Max(target, event->revision + 1);
		}
	}
	target = Min(target, store->revision);
	if (target <= history->compact_revision)
		target = 0;
	LWLockRelease(store->lock);

	return target;
}

/*
 * Apply a committed compaction (see pgraft_kv.h).
 */
int
pgraft_kv_apply_compaction(int64_t revision, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int			rc = PGRAFT_KV_OK;

	if (!store)
		return PGRAFT_KV_REJECTED;
	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	if (revision > store->revision)
		rc = PGRAFT_KV_REJECTED;
	else
	{
		pgraft_kv_compact_history_locked(store, revision);
		store->reserve_retry_at = 0;
		pgraft_kv_advance_applied_locked(store, log_index);
	}
	LWLockRelease(store->lock);

	if (rc == PGRAFT_KV_OK)
		elog(DEBUG1, "pgraft_kv: compacted the history to revision " INT64_FORMAT, revision);
	return rc;
}

/* Free the reserve and drop this node's history, for the next attempt. */
void
pgraft_kv_make_room(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	/* Without a mapping of the area this process has nothing to do with it. */
	if (!store || kv_area == NULL)
		return;

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	while (pgraft_kv_make_room_locked(store))
		;
	LWLockRelease(store->lock);
}

void
pgraft_kv_get_history_stats(pgraft_kv_history_stats_t *stats)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	/* Raises an ERROR if there is no store. */
	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	stats->oldest_revision = store->history.compact_revision;
	stats->revision = store->revision;
	stats->num_events = store->history.num_events;
	stats->bytes = store->history.bytes;
	LWLockRelease(store->lock);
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
	stats->total_bytes = pgraft_kv_size_locked(store);
	LWLockRelease(store->lock);

	return 0;
}

/*
 * Apply a grant of a lease.  Returns PGRAFT_KV_OK, PGRAFT_KV_REJECTED for an
 * ID or time to live out of range, PGRAFT_KV_LEASE_EXISTS, or
 * PGRAFT_KV_NO_MEMORY, in which case nothing was changed.
 */
int
pgraft_kv_lease_grant(int64_t lease_id, int64_t ttl, const char *prefix,
					  size_t prefix_len, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_lease_t *leases;
	pgraft_kv_lease_t lease;
	int64_t		pos;
	bool		found;

	if (!store || lease_id <= 0 || ttl <= 0 || ttl > PGRAFT_KV_MAX_LEASE_TTL ||
		(prefix != NULL && (prefix_len == 0 || prefix_len > PGRAFT_KV_MAX_KEY_LEN)))
		return PGRAFT_KV_REJECTED;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	pos = pgraft_kv_lease_search(&store->leases, lease_id, &found);
	if (found)
	{
		LWLockRelease(store->lock);
		return PGRAFT_KV_LEASE_EXISTS;
	}

	memset(&lease, 0, sizeof(lease));
	lease.lease_id = lease_id;
	lease.ttl = ttl;
	lease.grant_index = log_index;
	lease.keys = InvalidDsaPointer;
	lease.prefix = InvalidDsaPointer;
	if (!pgraft_kv_lease_resize(&store->leases, store->leases.num_leases + 1) ||
		(prefix != NULL &&
		 !pgraft_kv_lease_set_prefix(&store->leases, &lease, prefix, prefix_len)))
	{
		pgraft_kv_shed_history_locked(store);
		LWLockRelease(store->lock);
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory granting a lease")));
		return PGRAFT_KV_NO_MEMORY;
	}

	leases = pgraft_kv_lease_array(&store->leases);
	memmove(&leases[pos + 1], &leases[pos],
			(size_t) (store->leases.num_leases - pos) * sizeof(pgraft_kv_lease_t));
	leases[pos] = lease;
	store->leases.num_leases++;

	/* A lease without keys is not a change of the keys: no revision. */
	pgraft_kv_advance_applied_locked(store, log_index);

	LWLockRelease(store->lock);

	return PGRAFT_KV_OK;
}

/*
 * Delete the keys attached to a lease, in key order and as one revision, and
 * then the lease, which is at position pos.  Caller holds the store lock
 * exclusively.  Nothing here can fail.
 */
static void
pgraft_kv_lease_drop_locked(pgraft_kv_store_t *store, int64_t pos)
{
	pgraft_kv_lease_t *leases = pgraft_kv_lease_array(&store->leases);
	pgraft_kv_lease_t *lease = &leases[pos];

	if (lease->num_keys > 0)
	{
		int64_t		lo = store->num_entries;
		int64_t		hi = 0;
		int64_t		i;
		int64_t		run;
		dsa_pointer dp;

		/* Only the stretch of the index that holds the keys is looked at. */
		for (dp = lease->keys; dp != InvalidDsaPointer;
			 dp = pgraft_kv_entry_at(dp)->lease_next)
		{
			pgraft_kv_entry_t *entry = pgraft_kv_entry_at(dp);
			bool		found;

			i = pgraft_kv_search(store, PGRAFT_KV_ENTRY_KEY(entry),
								 entry->key_len, &found);
			Assert(found);
			lo = Min(lo, i);
			hi = Max(hi, i + 1);
		}

		pgraft_kv_reserve_events_locked(store, lease->num_keys);
		for (i = lo; i < hi; i++)
		{
			dsa_pointer *index = pgraft_kv_index(store);

			for (run = 0; i + run < hi; run++)
			{
				if (pgraft_kv_entry_at(index[i + run])->lease_id != lease->lease_id)
					break;
			}
			pgraft_kv_remove_entries_locked(store, i, run);
			hi -= run;
		}
		Assert(lease->num_keys == 0);
		pgraft_kv_set_revision_locked(store, store->revision + 1);
	}

	if (lease->prefix_len > 0)
	{
		store->leases.prefix_bytes -=
			(int64_t) (sizeof(pgraft_kv_file_lease_prefix) + lease->prefix_len);
		dsa_free(kv_area, lease->prefix);
	}
	memmove(&leases[pos], &leases[pos + 1],
			(size_t) (store->leases.num_leases - pos - 1) * sizeof(pgraft_kv_lease_t));
	store->leases.num_leases--;
}

/*
 * Apply an entry that ends leases, by a revoke or because they have expired
 * (see pgraft_kv.h).  All of it happens under one hold of the store lock.
 */
int
pgraft_kv_lease_revoke(const pgraft_kv_lease_ref_t *refs, int nrefs,
					   int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		revision;
	int			nrevoked = 0;
	int			i;

	if (!store)
		return PGRAFT_KV_REJECTED;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	revision = store->revision;

	for (i = 0; i < nrefs; i++)
	{
		int64_t		pos;
		bool		found;

		pos = pgraft_kv_lease_search(&store->leases, refs[i].lease_id, &found);
		if (!found ||
			(refs[i].grant_index != 0 &&
			 pgraft_kv_lease_array(&store->leases)[pos].grant_index != refs[i].grant_index))
			continue;
		pgraft_kv_lease_drop_locked(store, pos);
		nrevoked++;
	}

	pgraft_kv_advance_applied_locked(store, log_index);
	revision = store->revision - revision;

	/* Shrinking is optional, so its failure does not matter. */
	if (nrevoked > 0)
	{
		(void) pgraft_kv_resize_index(store, store->num_entries);
		(void) pgraft_kv_lease_resize(&store->leases, store->leases.num_leases);
	}

	LWLockRelease(store->lock);
	if (revision > 0)
		ConditionVariableBroadcast(&store->revision_cv);

	return (nrevoked > 0) ? PGRAFT_KV_OK : PGRAFT_KV_NO_LEASE;
}

/* Order keys bytewise, for qsort(). */
static int
pgraft_kv_key_cmp(const void *a, const void *b)
{
	const pgraft_kv_key_t *ka = a;
	const pgraft_kv_key_t *kb = b;

	return pgraft_kv_bytes_cmp(ka->data, ka->len, kb->data, kb->len);
}

/*
 * Describe one lease, with its keys and its prefix if these are not NULL.
 */
bool
pgraft_kv_lease_lookup(int64_t lease_id, pgraft_kv_lease_t *lease,
					   pgraft_kv_key_t **keys, pgraft_kv_key_t *prefix)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_lease_t *found;
	dsa_pointer dp;
	int64_t		n = 0;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	found = pgraft_kv_lease_find(&store->leases, lease_id);
	if (found == NULL)
	{
		LWLockRelease(store->lock);
		return false;
	}
	*lease = *found;
	if (prefix != NULL)
	{
		prefix->data = NULL;
		prefix->len = lease->prefix_len;
		if (lease->prefix_len > 0)
		{
			prefix->data = palloc(lease->prefix_len);
			memcpy(prefix->data, dsa_get_address(kv_area, lease->prefix),
				   lease->prefix_len);
		}
	}
	if (keys != NULL)
	{
		*keys = palloc_extended((Size) Max(lease->num_keys, 1) * sizeof(pgraft_kv_key_t),
								MCXT_ALLOC_HUGE);
		for (dp = lease->keys; dp != InvalidDsaPointer;
			 dp = pgraft_kv_entry_at(dp)->lease_next)
		{
			pgraft_kv_entry_t *entry = pgraft_kv_entry_at(dp);

			(*keys)[n].data = palloc(entry->key_len + 1);
			memcpy((*keys)[n].data, PGRAFT_KV_ENTRY_KEY(entry), entry->key_len + 1);
			(*keys)[n++].len = entry->key_len;
		}
	}
	LWLockRelease(store->lock);

	if (keys != NULL)
		qsort(*keys, (size_t) n, sizeof(pgraft_kv_key_t), pgraft_kv_key_cmp);
	return true;
}

pgraft_kv_lease_t *
pgraft_kv_lease_list(const char *prefix, size_t prefix_len, int64_t *num_leases)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_lease_t *result;
	int64_t		n = 0;
	int64_t		i;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	result = palloc_extended((Size) Max(store->leases.num_leases, 1) * sizeof(pgraft_kv_lease_t),
							 MCXT_ALLOC_HUGE);
	for (i = 0; i < store->leases.num_leases; i++)
	{
		const pgraft_kv_lease_t *lease = &pgraft_kv_lease_array(&store->leases)[i];

		if (pgraft_kv_lease_open_to(lease, prefix, prefix_len))
			result[n++] = *lease;
	}
	LWLockRelease(store->lock);
	*num_leases = n;

	return result;
}

/*
 * The lease section of an image, which follows the entries.
 *
 * pgraft_kv_leases_to_image() writes it at p and its size into *hdr, and
 * returns where it ends.  Caller holds the store lock.
 */
static char *
pgraft_kv_leases_to_image(pgraft_kv_store_t *store, char *p,
						  pgraft_kv_file_header *hdr)
{
	int64_t		i;

	hdr->num_leases = store->leases.num_leases;
	hdr->lease_section_bytes = hdr->num_leases * (int64) sizeof(pgraft_kv_file_lease) +
		store->leases.prefix_bytes;

	for (i = 0; i < hdr->num_leases; i++)
	{
		pgraft_kv_lease_t *lease = &pgraft_kv_lease_array(&store->leases)[i];
		pgraft_kv_file_lease fl;

		fl.lease_id = lease->lease_id;
		fl.ttl = lease->ttl;
		fl.grant_index = lease->grant_index;
		memcpy(p, &fl, sizeof(fl));
		p += sizeof(fl);
	}
	for (i = 0; i < hdr->num_leases; i++)
	{
		pgraft_kv_lease_t *lease = &pgraft_kv_lease_array(&store->leases)[i];
		pgraft_kv_file_lease_prefix fp;

		if (lease->prefix_len == 0)
			continue;
		memset(&fp, 0, sizeof(fp));
		fp.lease_id = lease->lease_id;
		fp.len = lease->prefix_len;
		memcpy(p, &fp, sizeof(fp));
		p += sizeof(fp);
		memcpy(p, dsa_get_address(kv_area, lease->prefix), fp.len);
		p += fp.len;
	}
	return p;
}

/* Whether the lease section at leases has a lease with the given ID. */
static bool
pgraft_kv_image_has_lease(const char *leases, int64 num_leases, int64 lease_id)
{
	int64		lo = 0;
	int64		hi = num_leases;

	while (lo < hi)
	{
		int64		mid = lo + (hi - lo) / 2;
		pgraft_kv_file_lease fl;

		memcpy(&fl, leases + mid * sizeof(fl), sizeof(fl));
		if (fl.lease_id == lease_id)
			return true;
		if (fl.lease_id < lease_id)
			lo = mid + 1;
		else
			hi = mid;
	}
	return false;
}

/*
 * Check the lease section at p, in an image whose entries, from entries up
 * to p, have been checked: the leases are valid and in ID order, and every
 * lease an entry names is among them.  Returns where the section ends, or
 * NULL if it is not consistent.
 */
static const char *
pgraft_kv_check_image_leases(const char *entries, const char *p, const char *end,
							 const pgraft_kv_file_header *hdr)
{
	const char *leases = p;
	const char *section_end;
	const char *e;
	int64		prev_id = 0;
	int64		i;

	if (hdr->num_leases < 0 ||
		hdr->num_leases > (int64) ((size_t) (end - p) / sizeof(pgraft_kv_file_lease)) ||
		hdr->lease_section_bytes < hdr->num_leases * (int64) sizeof(pgraft_kv_file_lease) ||
		hdr->lease_section_bytes > (int64) (end - p))
		return NULL;
	section_end = p + hdr->lease_section_bytes;

	for (i = 0; i < hdr->num_leases; i++)
	{
		pgraft_kv_file_lease fl;

		memcpy(&fl, p, sizeof(fl));
		p += sizeof(fl);
		if (fl.lease_id <= prev_id || fl.ttl <= 0 || fl.ttl > PGRAFT_KV_MAX_LEASE_TTL)
			return NULL;
		prev_id = fl.lease_id;
	}

	prev_id = 0;
	while (p < section_end)
	{
		pgraft_kv_file_lease_prefix fp;

		if ((size_t) (section_end - p) < sizeof(fp))
			return NULL;
		memcpy(&fp, p, sizeof(fp));
		p += sizeof(fp);
		if (fp.lease_id <= prev_id || fp.len == 0 || fp.len > PGRAFT_KV_MAX_KEY_LEN ||
			(size_t) (section_end - p) < fp.len ||
			!pgraft_kv_image_has_lease(leases, hdr->num_leases, fp.lease_id))
			return NULL;
		p += fp.len;
		prev_id = fp.lease_id;
	}

	for (e = entries; e < leases;)
	{
		pgraft_kv_file_entry fe;

		memcpy(&fe, e, sizeof(fe));
		e += sizeof(fe) + (size_t) fe.key_len + (size_t) fe.value_len;
		if (fe.lease_id != 0 &&
			!pgraft_kv_image_has_lease(leases, hdr->num_leases, fe.lease_id))
			return NULL;
	}
	return p;
}

/*
 * Build the lease table a checked image describes and attach the entries,
 * already built in the index array index_dp, to their leases.  Returns
 * PGRAFT_KV_OK or PGRAFT_KV_NO_MEMORY, with nothing left allocated here.
 */
static int
pgraft_kv_build_leases(const char *image, const pgraft_kv_file_header *hdr,
					   dsa_pointer index_dp, pgraft_kv_lease_table_t *table)
{
	const char *p = image + sizeof(*hdr) + hdr->total_bytes;
	const char *end = p + hdr->lease_section_bytes;
	dsa_pointer *index = (dsa_pointer *) dsa_get_address(kv_area, index_dp);
	int64		i;

	table->leases = InvalidDsaPointer;
	table->capacity = 0;
	table->num_leases = 0;
	table->prefix_bytes = 0;
	if (hdr->num_leases == 0)
		return PGRAFT_KV_OK;
	if (!pgraft_kv_lease_resize(table, hdr->num_leases))
		return PGRAFT_KV_NO_MEMORY;

	for (i = 0; i < hdr->num_leases; i++)
	{
		pgraft_kv_lease_t *lease = &pgraft_kv_lease_array(table)[i];
		pgraft_kv_file_lease fl;

		memcpy(&fl, p, sizeof(fl));
		p += sizeof(fl);
		lease->lease_id = fl.lease_id;
		lease->ttl = fl.ttl;
		lease->grant_index = fl.grant_index;
		lease->num_keys = 0;
		lease->keys = InvalidDsaPointer;
		lease->prefix = InvalidDsaPointer;
		lease->prefix_len = 0;
	}
	table->num_leases = hdr->num_leases;

	while (p < end)
	{
		pgraft_kv_file_lease_prefix fp;

		memcpy(&fp, p, sizeof(fp));
		p += sizeof(fp);
		if (!pgraft_kv_lease_set_prefix(table, pgraft_kv_lease_find(table, fp.lease_id),
										p, fp.len))
		{
			pgraft_kv_lease_free(table);
			return PGRAFT_KV_NO_MEMORY;
		}
		p += fp.len;
	}

	for (i = 0; i < hdr->num_entries; i++)
		pgraft_kv_lease_attach(table, index[i]);
	return PGRAFT_KV_OK;
}

/*
 * The history section of an image.
 *
 * pgraft_kv_image_history_bytes() returns its size.  A snapshot that would
 * become too large for a raft message goes without the history, so that the
 * history can never keep a node from catching up.  Caller holds the store
 * lock.
 */
static int64_t
pgraft_kv_image_history_bytes(pgraft_kv_store_t *store, bool snapshot)
{
	if (snapshot &&
		pgraft_kv_size_locked(store) + store->history.bytes > PGRAFT_KV_IMAGE_BYTES_MAX)
	{
		elog(WARNING, "pgraft_kv: leaving the history out of a snapshot: with it the snapshot would be too large");
		return 0;
	}
	return store->history.bytes;
}

/* Write an entry's header and value at p.  Returns the end. */
static char *
pgraft_kv_write_superseded(char *p, const pgraft_kv_entry_t *entry)
{
	pgraft_kv_file_entry fe;

	memset(&fe, 0, sizeof(fe));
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
	memcpy(p, PGRAFT_KV_ENTRY_VALUE(entry), entry->value_len);
	return p + entry->value_len;
}

/*
 * Write the history section, of the size determined before, at p and set its
 * fields in *hdr.  Returns the end.  Caller holds the store lock.
 */
static char *
pgraft_kv_write_history(pgraft_kv_store_t *store, char *p,
						int64_t history_bytes, pgraft_kv_file_header *hdr)
{
	pgraft_kv_history_t *history = &store->history;
	int64_t		i;

	if (history_bytes != history->bytes)
	{
		/* Left out: the image's history begins after the store's revision. */
		hdr->compact_revision = store->revision + 1;
		return p;
	}

	for (i = 0; i < history->num_events; i++)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);
		pgraft_kv_entry_t *key = pgraft_kv_event_key_entry(event);
		pgraft_kv_entry_t *prev = NULL;
		pgraft_kv_file_event fe;

		memset(&fe, 0, sizeof(fe));
		fe.revision = event->revision;
		fe.prev_event = -1;
		fe.key_len = key->key_len;
		if (event->entry != InvalidDsaPointer)
		{
			fe.type = PGRAFT_KV_PUT;
			if (!key->superseded)
				fe.flags |= PGRAFT_KV_EVENT_CURRENT;
		}
		else
			fe.type = PGRAFT_KV_DELETE;
		if (event->prev != InvalidDsaPointer)
		{
			prev = pgraft_kv_entry_at(event->prev);
			if (prev->event_seq >= history->first_seq)
				fe.prev_event = prev->event_seq - history->first_seq;
			else
				fe.flags |= PGRAFT_KV_EVENT_PREV_HERE;
		}

		memcpy(p, &fe, sizeof(fe));
		p += sizeof(fe);
		memcpy(p, PGRAFT_KV_ENTRY_KEY(key), key->key_len);
		p += key->key_len;
		if (fe.type == PGRAFT_KV_PUT && !(fe.flags & PGRAFT_KV_EVENT_CURRENT))
			p = pgraft_kv_write_superseded(p, key);
		if (fe.flags & PGRAFT_KV_EVENT_PREV_HERE)
			p = pgraft_kv_write_superseded(p, prev);
	}

	hdr->num_events = history->num_events;
	hdr->history_section_bytes = history_bytes;
	hdr->compact_revision = history->compact_revision;
	return p;
}

/* An event of an image, with pointers into it */
typedef struct pgraft_kv_image_event
{
	pgraft_kv_file_event fe;
	const char *key;
	const char *stored;			/* entry stored by a put, or NULL */
	const char *prev;			/* entry replaced, or NULL */
} pgraft_kv_image_event;

/* Step over an entry in the history section.  NULL if it is not valid. */
static const char *
pgraft_kv_skip_superseded(const char *p, const char *end, uint32 key_len)
{
	pgraft_kv_file_entry fe;

	if ((size_t) (end - p) < sizeof(fe))
		return NULL;
	memcpy(&fe, p, sizeof(fe));
	p += sizeof(fe);
	if (fe.key_len != key_len || (size_t) (end - p) < (size_t) fe.value_len)
		return NULL;
	return p + fe.value_len;
}

/* Read the event at p.  Returns the end, or NULL if it is not valid. */
static const char *
pgraft_kv_read_image_event(const char *p, const char *end,
						   pgraft_kv_image_event *event)
{
	memset(event, 0, sizeof(*event));
	if ((size_t) (end - p) < sizeof(event->fe))
		return NULL;
	memcpy(&event->fe, p, sizeof(event->fe));
	p += sizeof(event->fe);

	if (event->fe.key_len == 0 || event->fe.key_len > PGRAFT_KV_MAX_KEY_LEN ||
		(size_t) (end - p) < event->fe.key_len)
		return NULL;
	event->key = p;
	p += event->fe.key_len;

	if (event->fe.type == PGRAFT_KV_PUT)
	{
		if (!(event->fe.flags & PGRAFT_KV_EVENT_CURRENT))
		{
			event->stored = p;
			p = pgraft_kv_skip_superseded(p, end, event->fe.key_len);
		}
	}
	else if (event->fe.type != PGRAFT_KV_DELETE ||
			 (event->fe.flags & PGRAFT_KV_EVENT_CURRENT))
		return NULL;

	if (p != NULL && (event->fe.flags & PGRAFT_KV_EVENT_PREV_HERE))
	{
		if (event->fe.prev_event != -1)
			return NULL;
		event->prev = p;
		p = pgraft_kv_skip_superseded(p, end, event->fe.key_len);
	}
	return p;
}

/*
 * Check the history section of an image, which lies from p to end.
 *
 * Revisions must not descend, and every entry in the section must be replaced
 * by exactly one later event of the same key: the store frees it with that
 * one.  Whether an event marked as current has its entry in the store is
 * checked when the history is built.
 */
static bool
pgraft_kv_parse_history(const pgraft_kv_file_header *hdr, const char *p,
						const char *end)
{
	pgraft_kv_image_event *events;
	int64		revision = hdr->compact_revision;
	int64		unclaimed = 0;
	int64		i;
	bool		valid = true;

	if (hdr->num_events < 0 || hdr->history_section_bytes != end - p ||
		hdr->num_events > hdr->history_section_bytes / (int64) sizeof(pgraft_kv_file_event) ||
		hdr->compact_revision < 0 ||
		hdr->compact_revision > Max(hdr->revision, PGRAFT_KV_FIRST_REVISION) + 1)
		return false;
	if (hdr->num_events == 0)
		return p == end;
	if (hdr->compact_revision == 0)
		return false;

	events = malloc((size_t) hdr->num_events * sizeof(pgraft_kv_image_event));
	if (events == NULL)
		return false;

	for (i = 0; i < hdr->num_events && valid; i++)
	{
		pgraft_kv_image_event *event = &events[i];

		p = pgraft_kv_read_image_event(p, end, event);
		if (p == NULL || event->fe.revision < revision ||
			event->fe.revision > hdr->revision)
		{
			valid = false;
			break;
		}
		revision = event->fe.revision;

		if (event->fe.prev_event != -1)
		{
			pgraft_kv_image_event *prev;

			if (event->fe.prev_event < 0 || event->fe.prev_event >= i)
				valid = false;
			else
			{
				prev = &events[event->fe.prev_event];
				if (prev->stored == NULL || prev->fe.key_len != event->fe.key_len ||
					memcmp(prev->key, event->key, event->fe.key_len) != 0)
					valid = false;
				prev->stored = NULL;	/* claimed */
				unclaimed--;
			}
		}
		else if (event->fe.type == PGRAFT_KV_DELETE && event->prev == NULL)
			valid = false;		/* a delete of nothing */

		if (event->stored != NULL)
			unclaimed++;
	}
	free(events);

	return valid && p == end && unclaimed == 0;
}

/*
 * Make an entry in the store's memory area from one in the history section.
 * Returns InvalidDsaPointer if shared memory runs out.
 */
static dsa_pointer
pgraft_kv_load_superseded(const char *key, const char *p)
{
	pgraft_kv_file_entry fe;
	pgraft_kv_entry_t *entry;
	dsa_pointer dp;

	memcpy(&fe, p, sizeof(fe));
	dp = pgraft_kv_new_entry(key, fe.key_len, p + sizeof(fe), fe.value_len);
	if (dp == InvalidDsaPointer)
		return dp;

	entry = pgraft_kv_entry_at(dp);
	entry->version = fe.version;
	entry->created_at = fe.created_at;
	entry->updated_at = fe.updated_at;
	entry->log_index = fe.log_index;
	entry->create_revision = fe.create_revision;
	entry->mod_revision = fe.mod_revision;
	entry->lease_id = fe.lease_id;
	return dp;
}

/*
 * Build the history of a parsed image in *history.  index_dp is the index
 * array built from the same image, whose entries the events refer to.
 *
 * Without the memory for it the history is left empty, beginning after the
 * image's revision: the store itself is worth more than its past.
 */
static void
pgraft_kv_build_history(const char *image, const pgraft_kv_file_header *hdr,
						dsa_pointer index_dp, pgraft_kv_history_t *history)
{
	dsa_pointer *index = (dsa_pointer *) dsa_get_address(kv_area, index_dp);
	int64_t		revision = Max(hdr->revision, PGRAFT_KV_FIRST_REVISION);
	const char *p = image + sizeof(*hdr) + hdr->total_bytes + hdr->lease_section_bytes;
	const char *end = p + hdr->history_section_bytes;
	int64_t		pos;
	int64_t		i;
	bool		found;
	bool		complete = true;

	pgraft_kv_history_init(history, hdr->compact_revision > 0 ?
						   hdr->compact_revision : revision + 1);
	if (hdr->num_events == 0)
		return;

	history->capacity = PGRAFT_KV_HISTORY_MIN;
	while (history->capacity < hdr->num_events)
		history->capacity *= 2;
	history->events = pgraft_kv_alloc((size_t) history->capacity * sizeof(pgraft_kv_event_t));
	if (history->events == InvalidDsaPointer)
		complete = false;

	for (i = 0; i < hdr->num_events && complete; i++)
	{
		pgraft_kv_image_event event;
		dsa_pointer entry = InvalidDsaPointer;
		dsa_pointer prev = InvalidDsaPointer;
		pgraft_kv_event_t *slot;

		p = pgraft_kv_read_image_event(p, end, &event);
		if (event.stored != NULL)
		{
			entry = pgraft_kv_load_superseded(event.key, event.stored);
			if (entry == InvalidDsaPointer)
				complete = false;
		}
		else if (event.fe.type == PGRAFT_KV_PUT)
		{
			pos = pgraft_kv_search_index(index, hdr->num_entries, event.key,
										 event.fe.key_len, &found);
			if (found &&
				pgraft_kv_entry_at(index[pos])->mod_revision == event.fe.revision &&
				pgraft_kv_entry_at(index[pos])->event_seq == 0)
				entry = index[pos];
			else
				complete = false;
		}

		if (event.prev != NULL)
		{
			prev = pgraft_kv_load_superseded(event.key, event.prev);
			if (prev == InvalidDsaPointer)
				complete = false;
		}
		else if (event.fe.prev_event >= 0)
			prev = pgraft_kv_event_at(history, event.fe.prev_event)->entry;

		if (!complete)
		{
			if (event.stored != NULL && entry != InvalidDsaPointer)
				dsa_free(kv_area, entry);
			if (event.prev != NULL && prev != InvalidDsaPointer)
				dsa_free(kv_area, prev);
			break;
		}

		slot = pgraft_kv_event_at(history, i);
		slot->revision = event.fe.revision;
		slot->entry = entry;
		slot->prev = prev;
		if (entry != InvalidDsaPointer)
			pgraft_kv_entry_at(entry)->event_seq = history->first_seq + i;
		if (prev != InvalidDsaPointer)
			pgraft_kv_entry_at(prev)->superseded = true;
		history->num_events++;
		history->bytes += pgraft_kv_event_cost(slot);
	}

	if (complete)
		return;

	/*
	 * Entries that no event has replaced yet are either in the store, whose
	 * entries must not name an event, or were waiting for one.
	 */
	for (i = 0; i < history->num_events; i++)
	{
		pgraft_kv_event_t *event = pgraft_kv_event_at(history, i);
		pgraft_kv_entry_t *entry;

		if (event->entry == InvalidDsaPointer)
			continue;
		entry = pgraft_kv_entry_at(event->entry);
		if (entry->superseded)
			continue;
		pos = pgraft_kv_search_index(index, hdr->num_entries,
									 PGRAFT_KV_ENTRY_KEY(entry), entry->key_len,
									 &found);
		if (found && index[pos] == event->entry)
			entry->event_seq = 0;
		else
			dsa_free(kv_area, event->entry);
	}
	pgraft_kv_history_clear(history);
	pgraft_kv_history_init(history, revision + 1);
	ereport(WARNING,
			(errmsg("pgraft_kv: could not restore the history of the key/value store"),
			 errdetail("A watch on this node can start only after revision " INT64_FORMAT ".",
					   revision)));
}

/*
 * Put a history built from an image in place of the store's, after
 * pgraft_kv_install_locked().  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_install_history_locked(pgraft_kv_store_t *store,
								 const pgraft_kv_history_t *history)
{
	pgraft_kv_history_clear(&store->history);
	store->history = *history;
	pg_atomic_write_u64(&store->revision_atomic, (uint64) store->revision);
}

/*
 * Copy the client users and roles of an image into the store's memory area.
 * Returns PGRAFT_KV_OK or PGRAFT_KV_NO_MEMORY.
 */
static int
pgraft_kv_build_auth(const char *data, size_t len, pgraft_kv_auth_t *auth)
{
	memset(auth, 0, sizeof(*auth));
	auth->data = InvalidDsaPointer;
	if (len == 0)
		return PGRAFT_KV_OK;

	auth->data = pgraft_kv_alloc_for_store(len);
	if (auth->data == InvalidDsaPointer)
		return PGRAFT_KV_NO_MEMORY;
	memcpy(dsa_get_address(kv_area, auth->data), data, len);
	auth->len = len;
	(void) pgraft_auth_check(data, len, &auth->revision);
	return PGRAFT_KV_OK;
}

/* Replace those of the store.  Caller holds the store lock exclusively. */
static void
pgraft_kv_install_auth_locked(pgraft_kv_store_t *store, const pgraft_kv_auth_t *auth)
{
	if (store->auth.len > 0)
		dsa_free(kv_area, store->auth.data);
	store->auth = *auth;
}

int64_t
pgraft_kv_auth_revision(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		revision;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	revision = store->auth.revision;
	LWLockRelease(store->lock);
	return revision;
}

char *
pgraft_kv_get_auth(size_t *len)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	char	   *data = NULL;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	*len = store->auth.len;
	if (*len > 0)
	{
		data = palloc(*len);
		memcpy(data, dsa_get_address(kv_area, store->auth.data), *len);
	}
	LWLockRelease(store->lock);
	return data;
}

int
pgraft_kv_set_auth(const char *data, size_t len, int64_t revision,
				   int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_auth_t auth;

	(void) pgraft_kv_attach();

	if (pgraft_kv_build_auth(data, len, &auth) != PGRAFT_KV_OK)
	{
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory storing the client users and roles")));
		pgraft_kv_make_room();
		return PGRAFT_KV_NO_MEMORY;
	}
	Assert(auth.revision == revision);

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	pgraft_kv_install_auth_locked(store, &auth);
	pgraft_kv_advance_applied_locked(store, log_index);
	LWLockRelease(store->lock);
	return PGRAFT_KV_OK;
}

/*
 * Build an image of the store: a header, the entries in key order, the
 * leases, the history, the client users and roles, and a CRC of it all.  It is
 * taken under the store lock, so it is consistent.  If applied_index is not
 * negative it is recorded as the image's applied index instead of the store's
 * own.  *changes, if not NULL, receives the store's change counter as of the
 * image.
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
	int64_t		history_bytes;
	pg_crc32c	crc;

	memset(&hdr, 0, sizeof(hdr));
	hdr.magic = PGRAFT_KV_FILE_MAGIC;
	hdr.version = PGRAFT_KV_FILE_VERSION;
	hdr.header_size = sizeof(pgraft_kv_file_header);
	hdr.entry_header_size = sizeof(pgraft_kv_file_entry);

	LWLockAcquire(store->lock, LW_SHARED);

	history_bytes = pgraft_kv_image_history_bytes(store, applied_index >= 0);
	body_len = sizeof(hdr) + (size_t) pgraft_kv_size_locked(store) + (size_t) history_bytes +
		store->auth.len;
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
	p = pgraft_kv_leases_to_image(store, p, &hdr);
	p = pgraft_kv_write_history(store, p, history_bytes, &hdr);
	if (store->auth.len > 0)
		memcpy(p, dsa_get_address(kv_area, store->auth.data), store->auth.len);
	p += store->auth.len;
	Assert((size_t) (p - buf) == body_len);

	hdr.num_entries = store->num_entries;
	hdr.total_bytes = store->total_bytes;
	hdr.total_operations = store->total_operations;
	hdr.last_applied_index = store->last_applied_index;
	hdr.revision = store->revision;
	hdr.puts = store->puts;
	hdr.deletes = store->deletes;
	hdr.gets = (int64) pg_atomic_read_u64(&store->gets);
	hdr.cluster_id = (int64) pg_atomic_read_u64(&store->cluster_id);
	hdr.cluster_version = (int64) pg_atomic_read_u64(&store->cluster_version);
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
 * Bring an image into the current layout.  One that is in it already, or in
 * none that is known, is left alone; pgraft_kv_parse_image() checks it.  One
 * from 2.x is checked and built anew, and *image and *len are set to the new
 * one, which is also returned in *converted for the caller to free().
 *
 * The converted store has no history and is at the first revision, with all
 * its keys.  That lasts until the leader's first entry; see
 * pgraft_kv_set_cluster_id().
 */
static int
pgraft_kv_convert_image(const char **image, size_t *len, char **converted,
						const char *what)
{
	pgraft_kv_v1_header old;
	pgraft_kv_v1_entry *entries;
	pgraft_kv_file_header hdr;
	size_t		body_len;
	char	   *buf;
	char	   *p;
	int			n;
	int			i;
	int			rc;
	pg_crc32c	crc;

	*converted = NULL;
	if (!pgraft_kv_v1_is_image(*image, *len, PGRAFT_KV_FILE_MAGIC))
		return PGRAFT_KV_OK;

	rc = pgraft_kv_v1_parse(*image, *len, what, &old, &entries, &n);
	if (rc != PGRAFT_KV_OK)
		return rc;

	memset(&hdr, 0, sizeof(hdr));
	hdr.magic = PGRAFT_KV_FILE_MAGIC;
	hdr.version = PGRAFT_KV_FILE_VERSION;
	hdr.header_size = sizeof(pgraft_kv_file_header);
	hdr.entry_header_size = sizeof(pgraft_kv_file_entry);
	hdr.num_entries = n;
	for (i = 0; i < n; i++)
		hdr.total_bytes += PGRAFT_KV_ENTRY_BYTES(strlen(entries[i].key),
												 strlen(entries[i].value));
	/* 2.x counted reads among the operations. */
	hdr.total_operations = old.total_operations - old.gets;
	hdr.last_applied_index = old.last_applied_index;
	hdr.puts = old.puts;
	hdr.deletes = old.deletes;
	hdr.gets = old.gets;
	hdr.revision = PGRAFT_KV_FIRST_REVISION;

	body_len = sizeof(hdr) + (size_t) hdr.total_bytes;
	buf = malloc(body_len + sizeof(crc));
	if (buf == NULL)
	{
		free(entries);
		return PGRAFT_KV_NO_MEMORY;
	}

	memcpy(buf, &hdr, sizeof(hdr));
	p = buf + sizeof(hdr);
	for (i = 0; i < n; i++)
	{
		pgraft_kv_file_entry fe;

		memset(&fe, 0, sizeof(fe));
		fe.version = entries[i].version;
		fe.created_at = entries[i].created_at;
		fe.updated_at = entries[i].updated_at;
		fe.log_index = entries[i].log_index;
		fe.create_revision = PGRAFT_KV_FIRST_REVISION;
		fe.mod_revision = PGRAFT_KV_FIRST_REVISION;
		fe.key_len = (uint32) strlen(entries[i].key);
		fe.value_len = (uint32) strlen(entries[i].value);
		memcpy(p, &fe, sizeof(fe));
		p += sizeof(fe);
		memcpy(p, entries[i].key, fe.key_len);
		p += fe.key_len;
		memcpy(p, entries[i].value, fe.value_len);
		p += fe.value_len;
	}
	free(entries);

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, buf, body_len);
	FIN_CRC32C(crc);
	memcpy(p, &crc, sizeof(crc));

	elog(LOG, "pgraft_kv: %s was written by pgraft 2.x; converted %d entries",
		 what, n);
	*image = *converted = buf;
	*len = body_len + sizeof(crc);
	return PGRAFT_KV_OK;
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
	int64		auth_revision;
	int64		i = 0;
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
		hdr->num_entries < 0 || hdr->total_bytes < 0 || hdr->revision < 0)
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

	/*
	 * Before looking any further: an image of a later cluster version may
	 * hold what this build does not know, and would lose if it went on.
	 */
	pgraft_version_check(hdr->cluster_version, what);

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
	if (nbytes != hdr->total_bytes)
		goto corrupt;
	p = pgraft_kv_check_image_leases(image + sizeof(*hdr), p, end, hdr);
	if (p == NULL || hdr->history_section_bytes < 0 ||
		hdr->history_section_bytes > (int64) (end - p) ||
		!pgraft_kv_parse_history(hdr, p, p + hdr->history_section_bytes))
		goto corrupt;

	/* What remains is the users and roles. */
	p += hdr->history_section_bytes;
	if (!pgraft_auth_check(p, (size_t) (end - p), &auth_revision))
		goto corrupt;

	return true;

corrupt:
	elog(WARNING, "pgraft_kv: %s is not consistent (at entry " INT64_FORMAT " of " INT64_FORMAT ")",
		 what, i, (int64) hdr->num_entries);
	return false;
}

/*
 * Build, in the store's memory area, the entries and index array a parsed
 * image describes, its leases and its users, without touching the store.
 * Returns PGRAFT_KV_OK, with the index array in *index_dp, its size in
 * *capacity, the leases in *leases and the users in *auth, or
 * PGRAFT_KV_NO_MEMORY, with nothing left allocated.
 */
static int
pgraft_kv_build_from_image(const char *image, size_t len,
						   const pgraft_kv_file_header *hdr,
						   dsa_pointer *index_dp, int64_t *capacity,
						   pgraft_kv_lease_table_t *leases, pgraft_kv_auth_t *auth)
{
	dsa_pointer *index;
	const char *p = image + sizeof(*hdr);
	const char *auth_data = p + hdr->total_bytes + hdr->lease_section_bytes +
		hdr->history_section_bytes;
	size_t		auth_len = (size_t) (image + len - sizeof(pg_crc32c) - auth_data);
	int64		i;

	*capacity = pgraft_kv_index_capacity(hdr->num_entries);
	*index_dp = pgraft_kv_alloc_for_store((size_t) *capacity * sizeof(dsa_pointer));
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

		/*
		 * An image from before the store had revisions has none.  Give its
		 * keys the first one, so that none of them looks absent to a
		 * compare.
		 */
		if (entry->mod_revision < PGRAFT_KV_FIRST_REVISION)
		{
			entry->create_revision = PGRAFT_KV_FIRST_REVISION;
			entry->mod_revision = PGRAFT_KV_FIRST_REVISION;
		}
	}

	if (pgraft_kv_build_leases(image, hdr, *index_dp, leases) != PGRAFT_KV_OK)
	{
		pgraft_kv_free_contents(*index_dp, hdr->num_entries);
		*index_dp = InvalidDsaPointer;
		return PGRAFT_KV_NO_MEMORY;
	}

	if (pgraft_kv_build_auth(auth_data, auth_len, auth) != PGRAFT_KV_OK)
	{
		pgraft_kv_lease_free(leases);
		pgraft_kv_free_contents(*index_dp, hdr->num_entries);
		*index_dp = InvalidDsaPointer;
		return PGRAFT_KV_NO_MEMORY;
	}

	return PGRAFT_KV_OK;
}

/* Free what was built from an image that is not to be used after all. */
static void
pgraft_kv_discard_built(const pgraft_kv_file_header *hdr, dsa_pointer index_dp,
						pgraft_kv_history_t *history,
						pgraft_kv_lease_table_t *leases, pgraft_kv_auth_t *auth)
{
	pgraft_kv_history_clear(history);
	pgraft_kv_free_contents(index_dp, hdr->num_entries);
	pgraft_kv_lease_free(leases);
	if (auth->len > 0)
		dsa_free(kv_area, auth->data);
}

/*
 * Replace the contents of the store with those built from an image, and
 * free the old ones.  Caller holds the store lock exclusively.
 */
static void
pgraft_kv_install_locked(pgraft_kv_store_t *store,
						 const pgraft_kv_file_header *hdr,
						 dsa_pointer index_dp, int64_t capacity,
						 const pgraft_kv_lease_table_t *leases)
{
	dsa_pointer old_index = store->index;
	int64_t		old_entries = store->num_entries;

	pgraft_kv_lease_free(&store->leases);
	store->leases = *leases;

	store->index = index_dp;
	store->index_capacity = capacity;
	store->num_entries = hdr->num_entries;
	store->total_bytes = hdr->total_bytes;
	store->total_operations = hdr->total_operations;
	store->last_applied_index = hdr->last_applied_index;
	store->revision = Max(hdr->revision, PGRAFT_KV_FIRST_REVISION);
	store->puts = hdr->puts;
	store->deletes = hdr->deletes;
	pg_atomic_write_u64(&store->gets, (uint64) hdr->gets);
	if (hdr->cluster_id > 0)
		pg_atomic_write_u64(&store->cluster_id, (uint64) hdr->cluster_id);
	if (hdr->cluster_version > (int64) pg_atomic_read_u64(&store->cluster_version))
		pg_atomic_write_u64(&store->cluster_version, (uint64) hdr->cluster_version);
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
	pgraft_kv_history_t history;
	dsa_pointer index_dp;
	int64_t		capacity;
	pgraft_kv_lease_table_t leases;
	pgraft_kv_auth_t auth;
	char	   *image;
	const char *current;
	char	   *converted;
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
	current = image;
	rc = pgraft_kv_convert_image(&current, &nread, &converted, what);
	if (rc == PGRAFT_KV_OK &&
		!pgraft_kv_parse_image(current, nread, what, &hdr))
		rc = PGRAFT_KV_REJECTED;

	if (rc == PGRAFT_KV_OK)
		rc = pgraft_kv_build_from_image(current, nread, &hdr, &index_dp, &capacity,
										&leases, &auth);
	if (rc == PGRAFT_KV_OK)
		pgraft_kv_build_history(current, &hdr, index_dp, &history);
	free(converted);
	free(image);
	if (rc != PGRAFT_KV_OK)
		return rc;

	/*
	 * The lock was free for a moment if the history did not fit, and another
	 * process may have read the file and gone on from there.
	 */
	if (store->loaded)
	{
		pgraft_kv_discard_built(&hdr, index_dp, &history, &leases, &auth);
		return PGRAFT_KV_OK;
	}

	pgraft_kv_install_locked(store, &hdr, index_dp, capacity, &leases);
	pgraft_kv_install_history_locked(store, &history);
	pgraft_kv_install_auth_locked(store, &auth);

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

char *
pgraft_kv_export_image(size_t *len)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	(void) pgraft_kv_attach();
	return pgraft_kv_build_image(store, -1, len, NULL);
}

bool
pgraft_kv_describe_image(const char *image, size_t len, const char *what,
						 pgraft_kv_image_info_t *info)
{
	pgraft_kv_file_header hdr;

	if (!pgraft_kv_parse_image(image, len, what, &hdr))
		return false;

	info->cluster_id = hdr.cluster_id;
	info->applied_index = hdr.last_applied_index;
	info->revision = hdr.revision;
	info->compact_revision = (hdr.compact_revision > 0) ? hdr.compact_revision : hdr.revision + 1;
	info->num_keys = hdr.num_entries;
	info->num_leases = hdr.num_leases;
	info->num_events = hdr.num_events;
	return true;
}

void
pgraft_kv_set_image_cluster_id(char *image, size_t len, int64_t cluster_id)
{
	int64		id = cluster_id;
	pg_crc32c	crc;

	memcpy(image + offsetof(pgraft_kv_file_header, cluster_id), &id, sizeof(id));
	INIT_CRC32C(crc);
	COMP_CRC32C(crc, image, len - sizeof(crc));
	FIN_CRC32C(crc);
	memcpy(image + len - sizeof(crc), &crc, sizeof(crc));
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
 * leaves the old ones in place.  The history is replaced too: a watcher on
 * this node goes on without a gap if the snapshot's history reaches back to
 * where it is, and is told that the revision is compacted if it does not.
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
	pgraft_kv_history_t history;
	dsa_pointer index_dp;
	int64_t		capacity;
	pgraft_kv_lease_table_t leases;
	pgraft_kv_auth_t auth;
	char		what[64];
	char	   *converted;
	int64_t		current;
	int			rc;

	if (!store || !image)
		return PGRAFT_KV_REJECTED;

	(void) pgraft_kv_attach();

	snprintf(what, sizeof(what), "raft snapshot at index " INT64_FORMAT, log_index);
	rc = pgraft_kv_convert_image(&image, &len, &converted, what);
	if (rc != PGRAFT_KV_OK)
		return rc;
	if (!pgraft_kv_parse_image(image, len, what, &hdr))
	{
		free(converted);
		return PGRAFT_KV_REJECTED;
	}

	if (hdr.last_applied_index != log_index)
	{
		free(converted);
		elog(WARNING, "pgraft_kv: %s records applied index " INT64_FORMAT,
			 what, (int64) hdr.last_applied_index);
		return PGRAFT_KV_REJECTED;
	}

	if (pgraft_kv_build_from_image(image, len, &hdr, &index_dp, &capacity, &leases,
								   &auth) != PGRAFT_KV_OK)
	{
		free(converted);
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory restoring %s (" INT64_FORMAT " entries, " INT64_FORMAT " bytes)",
						what, (int64) hdr.num_entries, (int64) hdr.total_bytes)));
		pgraft_kv_make_room();
		return PGRAFT_KV_NO_MEMORY;
	}
	pgraft_kv_build_history(image, &hdr, index_dp, &history);
	free(converted);

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	current = store->last_applied_index;
	if (current < log_index)
	{
		pgraft_kv_install_locked(store, &hdr, index_dp, capacity, &leases);
		pgraft_kv_install_history_locked(store, &history);
		pgraft_kv_install_auth_locked(store, &auth);
	}
	LWLockRelease(store->lock);

	if (current >= log_index)
	{
		pgraft_kv_discard_built(&hdr, index_dp, &history, &leases, &auth);
	}
	else
		ConditionVariableBroadcast(&store->revision_cv);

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
	pgraft_kv_range_t range = {"", 0, NULL, 0};
	pgraft_kv_range_options_t options;
	pgraft_kv_range_result_t result;
	char	   *keys_json;

	memset(&options, 0, sizeof(options));
	options.keys_only = true;
	(void) pgraft_kv_read_range(&range, &options, &result);
	keys_json = pgraft_json_create_key_list(result.items, result.nitems);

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
 * retained log when the worker next starts.  The history goes too, and builds
 * up again with the log.  Local only; callers must
 * check pgraft_kv_check_local_write_allowed() first.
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

	/*
	 * Back to the start, so that replaying the log gives the same revisions.
	 * That includes the cluster ID, whose first entry can set them; it comes
	 * back with the log or the snapshot.
	 */
	store->revision = PGRAFT_KV_FIRST_REVISION;
	pg_atomic_write_u64(&store->cluster_id, 0);
	pg_atomic_write_u64(&store->cluster_version, 0);
	store->puts = 0;
	store->deletes = 0;
	pg_atomic_write_u64(&store->gets, 0);
	pg_atomic_write_u64(&store->last_applied_atomic, 0);
	pg_atomic_write_u64(&store->log_position, 0);
	pg_atomic_fetch_add_u64(&store->changes, 1);
	pgraft_kv_history_clear(&store->history);
	pgraft_kv_history_init(&store->history, PGRAFT_KV_FIRST_REVISION);
	pg_atomic_write_u64(&store->revision_atomic, (uint64) store->revision);
	pgraft_kv_free_contents(old_index, old_entries);
	pgraft_kv_lease_free(&store->leases);
	{
		pgraft_kv_auth_t none = {InvalidDsaPointer, 0, 0};

		pgraft_kv_install_auth_locked(store, &none);
	}

	LWLockRelease(store->lock);
	ConditionVariableBroadcast(&store->revision_cv);

	/* Persist the now empty store */
	pgraft_kv_save_to_disk(pgraft_kv_persist_path());

	elog(LOG, "pgraft_kv: store reset");
}

/*
 * By how much a put of key would grow the store's total_bytes.  Negative if
 * it replaces a longer value.  Caller holds the store lock.
 */
static int64_t
pgraft_kv_put_growth_locked(pgraft_kv_store_t *store, const char *key,
							size_t key_len, size_t value_len)
{
	int64_t		pos;
	bool		found;

	pos = pgraft_kv_search(store, key, key_len, &found);
	if (found)
		return (int64_t) value_len -
			(int64_t) pgraft_kv_entry_at(pgraft_kv_index(store)[pos])->value_len;
	return PGRAFT_KV_ENTRY_BYTES(key_len, value_len);
}

static int64_t pgraft_kv_txn_growth_locked(pgraft_kv_store_t *store,
										   const pgraft_kv_txn_t *txn);

/* The same for all the puts of one branch of a transaction. */
static int64_t
pgraft_kv_ops_growth_locked(pgraft_kv_store_t *store,
							const pgraft_kv_txn_op_t *ops, int nops)
{
	int64_t		growth = 0;
	int			i;

	for (i = 0; i < nops; i++)
	{
		if (ops[i].type == PGRAFT_KV_PUT)
			growth += pgraft_kv_put_growth_locked(store, ops[i].key,
												  ops[i].key_len,
												  ops[i].value_len);
		else if (ops[i].type == PGRAFT_KV_TXN)
			growth += Max(pgraft_kv_txn_growth_locked(store, ops[i].txn), 0);
	}
	return growth;
}

/* Either branch may be the one taken, so there must be room for both. */
static int64_t
pgraft_kv_txn_growth_locked(pgraft_kv_store_t *store, const pgraft_kv_txn_t *txn)
{
	return Max(pgraft_kv_ops_growth_locked(store, txn->success, txn->nsuccess),
			   pgraft_kv_ops_growth_locked(store, txn->failure, txn->nfailure));
}

/*
 * Raise an error unless this node is the leader.
 *
 * Writes are accepted only on the leader.  pgraft_core_is_leader() reads the
 * shared state under its lock and reports false while no leader is known;
 * comparing node_id with leader_id directly treated a node whose raft had not
 * started (both -1) as the leader.
 */
static void
pgraft_kv_require_leader(void)
{
	if (!pgraft_core_is_leader())
	{
		int64_t		leader_id = pgraft_core_get_leader_id();

		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft_kv: write operations are only allowed on the leader node"),
				 leader_id > 0 ?
				 errdetail("The current leader is node %lld.", (long long) leader_id) :
				 errdetail("No leader is known yet.")));
	}
}

/* Most bytes the store may hold. */
static int64_t
pgraft_kv_quota(void)
{
	return Min((int64_t) pgraft_guc_quota_backend_bytes,
			   PGRAFT_KV_STORE_BYTES_MAX);
}

/*
 * Whether the store has room for a transaction, or with NULL for one more
 * lease (see pgraft_kv.h).
 */
bool
pgraft_kv_txn_has_room(const pgraft_kv_txn_t *txn)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int64_t		growth;
	int64_t		total;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	growth = txn ? pgraft_kv_txn_growth_locked(store, txn) :
		(int64_t) sizeof(pgraft_kv_file_lease);
	total = pgraft_kv_size_locked(store);
	LWLockRelease(store->lock);

	return growth <= 0 || total + growth <= pgraft_kv_quota();
}

/*
 * What the puts of a transaction allocate, in whichever branch: *total is the
 * size of all of them, *largest that of the largest.
 */
static void
pgraft_kv_txn_memory(const pgraft_kv_txn_t *txn, size_t *total, size_t *largest,
					 int *nputs)
{
	int			branch;

	*total = 0;
	*nputs = 0;
	for (branch = 0; branch < 2; branch++)
	{
		const pgraft_kv_txn_op_t *ops = branch == 0 ? txn->success : txn->failure;
		int			nops = branch == 0 ? txn->nsuccess : txn->nfailure;
		size_t		size = 0;
		int			n = 0;
		int			i;

		for (i = 0; i < nops; i++)
		{
			size_t		op_size = 0;
			int			op_puts = 0;

			if (ops[i].type == PGRAFT_KV_PUT)
			{
				op_size = PGRAFT_KV_ENTRY_MEMORY(ops[i].key_len, ops[i].value_len);
				*largest = Max(*largest, op_size);
				op_puts = 1;
			}
			else if (ops[i].type == PGRAFT_KV_TXN)
				pgraft_kv_txn_memory(ops[i].txn, &op_size, largest, &op_puts);
			size += op_size;
			n += op_puts;
		}
		*total = Max(*total, size);
		*nputs = Max(*nputs, n);
	}
}

/*
 * Whether there is shared memory for an entry that allocates total bytes, at
 * most largest in one piece, and adds nputs keys.
 *
 * The reserve has to be there, or enough of the history to give up, because
 * entries proposed before this one may still have to be applied.
 */
static bool
pgraft_kv_has_memory(size_t total, size_t largest, int nputs)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	size_t		reserve;
	size_t		reclaimable;
	dsa_pointer dp;

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	pgraft_kv_fill_reserve_locked(store);
	if (store->num_entries + nputs > store->index_capacity)
	{
		size_t		index_size = (size_t) pgraft_kv_index_capacity(store->num_entries + nputs) *
			sizeof(dsa_pointer);

		total += index_size;
		largest = Max(largest, index_size);
	}
	reserve = (size_t) store->reserve_chunks * PGRAFT_KV_RESERVE_CHUNK_SIZE;
	reclaimable = (size_t) store->history.bytes;
	LWLockRelease(store->lock);

	if (reserve < PGRAFT_KV_RESERVE_MIN && reclaimable < total + PGRAFT_KV_RESERVE_MIN)
		return false;
	if (largest <= PGRAFT_KV_RESERVE_CHUNK_SIZE && total <= PGRAFT_KV_RESERVE_MIN)
		return true;

	/* The reserve is in small pieces, so see whether a large one is free. */
	dp = pgraft_kv_alloc(total);
	if (dp != InvalidDsaPointer)
	{
		dsa_free(kv_area, dp);
		return true;
	}

	/* A compaction may help. */
	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	store->room_wanted = true;
	LWLockRelease(store->lock);
	return false;
}

/* See pgraft_kv.h. */
bool
pgraft_kv_txn_has_memory(const pgraft_kv_txn_t *txn)
{
	size_t		total;
	size_t		largest = 0;
	int			nputs;

	pgraft_kv_txn_memory(txn, &total, &largest, &nputs);
	return nputs == 0 || pgraft_kv_has_memory(total, largest, nputs);
}

/* See pgraft_kv.h. */
bool
pgraft_kv_lease_has_memory(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	size_t		size = sizeof(pgraft_kv_lease_t);

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	if (store->leases.num_leases == store->leases.capacity)
		size *= Max(2 * store->leases.capacity, PGRAFT_KV_LEASES_MIN);
	LWLockRelease(store->lock);
	return pgraft_kv_has_memory(size, size, 0);
}

/* See pgraft_kv.h. */
bool
pgraft_kv_auth_has_memory(size_t len)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	len += store->auth.len;
	LWLockRelease(store->lock);
	return pgraft_kv_has_memory(len, len, 0);
}

/* See pgraft_kv.h. */
bool
pgraft_kv_memory_is_low(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	bool		low;

	if (!store || kv_area == NULL)
		return false;

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	pgraft_kv_fill_reserve_locked(store);
	low = store->memory_low || store->room_wanted;
	LWLockRelease(store->lock);
	return low;
}

/*
 * Wait while the history has something to give up for a write that
 * pgraft_kv_has_memory() has turned down.  The leader compacts it then, a part
 * at a time, until only the latest revision is left.  Returns false if that is
 * so already or takes longer than pgraft.write_timeout.
 */
static bool
pgraft_kv_wait_for_memory(TimestampTz *deadline)
{
	pgraft_kv_history_stats_t stats;

	if (*deadline == 0)
		*deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
												pgraft_write_timeout);
	else if (pgraft_write_timeout > 0 && GetCurrentTimestamp() >= *deadline)
		return false;

	pgraft_kv_get_history_stats(&stats);
	if (stats.oldest_revision >= stats.revision || !pgraft_core_is_leader())
		return false;

	CHECK_FOR_INTERRUPTS();
	(void) WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
					 PGRAFT_KV_MEMORY_POLL_MS, pgraft_wait_event_kv_apply());
	ResetLatch(MyLatch);
	return true;
}

/* Raise the ERROR for a write that there is no shared memory for. */
static void
pgraft_kv_refuse_for_memory(const char *what)
{
	ereport(ERROR,
			(errcode(ERRCODE_OUT_OF_MEMORY),
			 errmsg("pgraft_kv: not enough dynamic shared memory for %s", what),
			 errdetail("The write was not made."),
			 errhint("Delete keys that are no longer needed, or give the server more shared memory (/dev/shm on Linux).")));
}

/*
 * Raise an error unless this node is the leader and the cluster has its ID.
 *
 * The entry with the ID comes before every write; see
 * pgraft_kv_set_cluster_id().  The first leader of a cluster, a new one or
 * one upgraded from 2.x, proposes it as soon as it leads, so wait for it.
 */
void
pgraft_kv_check_leader(void)
{
	TimestampTz deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
													   pgraft_write_timeout);

	pgraft_kv_require_leader();
	while (pgraft_kv_get_cluster_id() == 0)
	{
		if (pgraft_write_timeout > 0 && GetCurrentTimestamp() >= deadline)
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft_kv: the cluster does not accept writes yet"),
					 errdetail("The first entry of the leader, which gives the cluster its ID, has not been committed within %d ms (pgraft.write_timeout). The write was not made.",
							   pgraft_write_timeout),
					 errhint("Check that a majority of the members runs, all of them with the same release of pgraft.")));

		CHECK_FOR_INTERRUPTS();
		(void) WaitLatch(MyLatch,
						 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
						 PGRAFT_KV_ID_POLL_MS, pgraft_wait_event_kv_apply());
		ResetLatch(MyLatch);
		pgraft_kv_require_leader();
	}
}

/*
 * Start a write over SQL: raise an error where pgraft_kv_check_leader() does,
 * and wait for room in the command queue.  That comes before the checks of the
 * store's size and memory, so that they see what was written meanwhile.
 */
static void
pgraft_kv_begin_write(void)
{
	pgraft_kv_check_leader();
	if (pgraft_wait_for_queue_room(false))
		pgraft_kv_check_leader();
}

/*
 * Raise an error if the store has no room for "growth" more bytes.  "what"
 * names the write for the message.
 */
static void
pgraft_kv_check_quota(int64_t total, int64_t growth, const char *what)
{
	int64_t		quota = pgraft_kv_quota();

	if (growth > 0 && total + growth > quota)
		ereport(ERROR,
				(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
				 errmsg("pgraft_kv: the key/value store is full"),
				 errdetail("It holds " INT64_FORMAT " bytes, and %s would add " INT64_FORMAT "; the limit is " INT64_FORMAT " (pgraft.quota_backend_bytes).",
						   total, what, growth, quota),
				 errhint("Delete keys that are no longer needed, or raise pgraft.quota_backend_bytes.")));
}

/*
 * Check a raft entry against pgraft.max_request_bytes and hand it to the
 * background worker in shared memory.  payload is freed.  "what" names the
 * write for the messages, and key is what pgraft.command_status shows.
 *
 * frees_memory says that the write needs no memory in the store.  It is made
 * also when there is none for the payload, which then goes with the command.
 */
static void
pgraft_kv_queue_payload(COMMAND_TYPE cmd_type, const char *key, char *payload,
						size_t payload_len, bool frees_memory,
						const char *client_id, const char *what)
{
	dsa_pointer payload_dp;

	(void) pgraft_kv_attach();

	if (payload_len > (size_t) pgraft_guc_max_request_bytes)
		ereport(ERROR,
				(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
				 errmsg("pgraft_kv: the entry for %s is %zu bytes, more than pgraft.max_request_bytes (%d)",
						what, payload_len, pgraft_guc_max_request_bytes),
				 errhint("Store a smaller value, or raise pgraft.max_request_bytes on every node.")));

	/* Hand the entry over in shared memory; the worker frees it. */
	for (;;)
	{
		payload_dp = pgraft_kv_alloc(payload_len + 1);
		if (payload_dp != InvalidDsaPointer)
			memcpy(dsa_get_address(kv_area, payload_dp), payload, payload_len + 1);
		else if (!frees_memory || payload_len > PGRAFT_SPARE_PAYLOAD_SIZE)
			pgraft_kv_refuse_for_memory(what);

		if (pgraft_queue_kv_command(cmd_type, pgraft_kv_key_excerpt(key),
									payload_dp,
									payload_dp == InvalidDsaPointer ? payload : NULL,
									payload_len, client_id))
			break;

		/* Others were faster, or have all the spare payloads. */
		if (payload_dp != InvalidDsaPointer)
			dsa_free(kv_area, payload_dp);
		(void) pgraft_wait_for_queue_room(payload_dp == InvalidDsaPointer);
		pgraft_kv_check_leader();
	}
	pfree(payload);
}

/*
 * Queue KV operation for background worker to process through Raft
 *
 * The limits on what the store accepts are applied here, on the leader,
 * before the entry is proposed.  Once an entry is committed every node
 * applies it, whatever its own settings are.
 */
int
pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, int64_t lease_id, const char *client_id)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	COMMAND_TYPE cmd_type;
	char	   *payload;
	char	   *what;
	size_t		payload_len = 0;

	pgraft_kv_begin_write();

	/* Convert operation type to command type */
	if (op_type == PGRAFT_KV_PUT) {
		cmd_type = COMMAND_KV_PUT;
	} else if (op_type == PGRAFT_KV_DELETE) {
		cmd_type = COMMAND_KV_DELETE;
	} else {
		elog(ERROR, "pgraft_kv: unsupported operation type: %d", op_type);
		return -1;
	}

	(void) pgraft_kv_attach();
	what = psprintf("key \"%s\"", pgraft_kv_key_excerpt(key));

	/* The raft entry, as every node will apply it. */
	payload = pgraft_json_create_kv_operation(op_type, key, value, lease_id, client_id, &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft_kv: failed to build the raft entry for %s", what);

	if (op_type == PGRAFT_KV_PUT)
	{
		int64_t		growth;
		int64_t		total;

		LWLockAcquire(store->lock, LW_SHARED);
		growth = pgraft_kv_put_growth_locked(store, key, strlen(key), strlen(value));
		total = pgraft_kv_size_locked(store);
		LWLockRelease(store->lock);

		/* The entry's own size is checked first, as it always was. */
		if (payload_len <= (size_t) pgraft_guc_max_request_bytes)
		{
			size_t		size = PGRAFT_KV_ENTRY_MEMORY(strlen(key), strlen(value));
			TimestampTz deadline = 0;

			pgraft_kv_check_quota(total, growth, psprintf("storing %s", what));
			while (!pgraft_kv_has_memory(size, size, 1))
			{
				if (!pgraft_kv_wait_for_memory(&deadline))
					pgraft_kv_refuse_for_memory(what);
			}
		}
	}

	pgraft_kv_queue_payload(cmd_type, key, payload, payload_len,
							op_type == PGRAFT_KV_DELETE, client_id, what);

	elog(DEBUG1, "pgraft_kv: operation queued for Raft replication (type=%d, key=%s)", op_type, key);
	return 0;
}

/*
 * Queue a compaction of the history for the background worker (see
 * pgraft_kv.h).
 */
int
pgraft_kv_queue_compaction(int64_t revision, const char *client_id)
{
	pgraft_kv_history_stats_t stats;
	char	   *payload;
	size_t		payload_len = 0;

	pgraft_kv_begin_write();

	pgraft_kv_get_history_stats(&stats);
	if (revision > stats.revision)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft_kv: cannot compact to revision " INT64_FORMAT ", which is in the future",
						revision),
				 errdetail("The store is at revision " INT64_FORMAT ".", stats.revision)));
	if (revision <= stats.oldest_revision)
		ereport(ERROR,
				(errcode(PGRAFT_ERRCODE_COMPACTED),
				 errmsg("pgraft_kv: the history has already been compacted to revision " INT64_FORMAT,
						stats.oldest_revision)));

	payload = pgraft_json_create_kv_compaction(revision, client_id, &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft_kv: failed to build the raft entry for a compaction");

	pgraft_kv_queue_payload(COMMAND_KV_COMPACT, "", payload, payload_len,
							true, client_id, "the compaction");
	return 0;
}

/*
 * Set *range to the keys that key and span stand for.  Uses the strings given,
 * except for the end of a prefix, which is palloc'd.
 */
static void
pgraft_kv_span_range(int span, const char *key, size_t key_len,
					 const char *range_end, size_t range_end_len,
					 pgraft_kv_range_t *range)
{
	range->start = key;
	range->start_len = key_len;

	switch (span)
	{
		case PGRAFT_KV_SPAN_RANGE:
			range->end = range_end;
			range->end_len = range_end_len;
			break;
		case PGRAFT_KV_SPAN_PREFIX:
			pgraft_kv_range_prefix(range, key, key_len);
			break;
		case PGRAFT_KV_SPAN_FROM_KEY:
			range->end = NULL;
			range->end_len = 0;
			break;
		default:
			/* The first string after key is key and its terminator. */
			range->end = key;
			range->end_len = key_len + 1;
			break;
	}
}

/* Set *range to the keys an operation of a transaction covers. */
static void
pgraft_kv_op_range(const pgraft_kv_txn_op_t *op, pgraft_kv_range_t *range)
{
	pgraft_kv_span_range(op->span, op->key, op->key_len,
						 op->range_end, op->range_end_len, range);
}

/* Whether an operation's key may be empty: only as the start of a range. */
static bool
pgraft_kv_op_allows_empty_key(const pgraft_kv_txn_op_t *op)
{
	return op->span == PGRAFT_KV_SPAN_RANGE || op->span == PGRAFT_KV_SPAN_FROM_KEY;
}

/* What is wrong with the length of a key or of the end of a range, or NULL. */
static char *
pgraft_kv_validate_key_len(size_t key_len)
{
	if (key_len <= PGRAFT_KV_MAX_KEY_LEN)
		return NULL;
	return psprintf("a key is %zu bytes long; the limit is %d",
					key_len, PGRAFT_KV_MAX_KEY_LEN);
}

/* What is wrong with a key of a transaction (palloc'd), or NULL. */
static char *
pgraft_kv_validate_key(const char *key, size_t key_len, bool allow_empty)
{
	if (key_len == 0 && !allow_empty)
		return pstrdup("a key cannot be empty");
	if (key_len > PGRAFT_KV_MAX_KEY_LEN)
		return pgraft_kv_validate_key_len(key_len);
	if (strpbrk(key, "\r\n\t"))
		return psprintf("key \"%s\" contains a newline, tab or carriage return",
						pgraft_kv_key_excerpt(key));
	return NULL;
}

/*
 * What is wrong with one branch of a transaction (palloc'd), or NULL.
 *
 * As in etcd, a branch may not put a key twice, or put a key that it also
 * deletes, alone or in a range, so that a key changes at most once per
 * revision.  Deletes may overlap: the later one finds nothing left to delete.
 */
static char *
pgraft_kv_validate_branch(const pgraft_kv_txn_op_t *ops, int nops,
						  const char *branch)
{
	pgraft_kv_range_t *ranges = palloc(sizeof(pgraft_kv_range_t) * Max(nops, 1));
	int			i;
	int			j;

	for (i = 0; i < nops; i++)
	{
		char	   *err = pgraft_kv_validate_key(ops[i].key, ops[i].key_len,
												 pgraft_kv_op_allows_empty_key(&ops[i]));

		if (err == NULL && ops[i].span == PGRAFT_KV_SPAN_RANGE)
			err = pgraft_kv_validate_key_len(ops[i].range_end_len);
		if (err != NULL)
			return err;
		pgraft_kv_op_range(&ops[i], &ranges[i]);
	}

	for (i = 0; i < nops; i++)
	{
		if (ops[i].type != PGRAFT_KV_PUT)
			continue;
		for (j = 0; j < nops; j++)
		{
			if (j == i || ops[j].type == PGRAFT_KV_GET ||
				!pgraft_kv_range_has_key(&ranges[j], ops[i].key, ops[i].key_len))
				continue;
			if (ops[j].span == PGRAFT_KV_SPAN_KEY)
				return psprintf("key \"%s\" is written more than once in the \"%s\" branch",
								pgraft_kv_key_excerpt(ops[i].key), branch);
			return psprintf("key \"%s\" is put and is in a range deleted in the \"%s\" branch",
							pgraft_kv_key_excerpt(ops[i].key), branch);
		}
	}

	return NULL;
}

/*
 * Check a transaction against the rules for proposing one.
 *
 * These are applied where the transaction is proposed and not where it is
 * applied: a node applies every committed entry.  Keys follow the rules of
 * pgraft.kv_put().
 */
char *
pgraft_kv_txn_validate(const pgraft_kv_txn_t *txn)
{
	char	   *err;
	int			i;

	if (txn->ncompares > PGRAFT_KV_TXN_MAX_OPS ||
		txn->nsuccess > PGRAFT_KV_TXN_MAX_OPS ||
		txn->nfailure > PGRAFT_KV_TXN_MAX_OPS)
		return psprintf("a transaction takes at most %d compares and %d operations in each branch",
						PGRAFT_KV_TXN_MAX_OPS, PGRAFT_KV_TXN_MAX_OPS);

	for (i = 0; i < txn->ncompares; i++)
	{
		err = pgraft_kv_validate_key(txn->compares[i].key,
									 txn->compares[i].key_len, false);
		if (err != NULL)
			return err;
		if (txn->compares[i].target != PGRAFT_KV_TARGET_VALUE &&
			txn->compares[i].number < 0)
			return psprintf("the compare of key \"%s\" is with a negative number",
							pgraft_kv_key_excerpt(txn->compares[i].key));
	}

	err = pgraft_kv_validate_branch(txn->success, txn->nsuccess, "success");
	if (err == NULL)
		err = pgraft_kv_validate_branch(txn->failure, txn->nfailure, "failure");
	return err;
}

/*
 * Queue a transaction for the background worker to process through Raft
 */
int
pgraft_kv_queue_txn(const pgraft_kv_txn_t *txn, const char *client_id)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	const char *key = "";
	char	   *payload;
	size_t		payload_len = 0;
	size_t		size;
	size_t		largest = 0;
	int			nputs;
	TimestampTz deadline = 0;
	int64_t		growth;
	int64_t		total;

	pgraft_kv_begin_write();
	(void) pgraft_kv_attach();

	payload = pgraft_json_create_kv_txn(txn, client_id, &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft_kv: failed to build the raft entry for a transaction");

	LWLockAcquire(store->lock, LW_SHARED);
	growth = pgraft_kv_txn_growth_locked(store, txn);
	total = pgraft_kv_size_locked(store);
	LWLockRelease(store->lock);

	if (payload_len <= (size_t) pgraft_guc_max_request_bytes)
	{
		pgraft_kv_check_quota(total, growth, "the transaction");
		while (!pgraft_kv_txn_has_memory(txn))
		{
			if (!pgraft_kv_wait_for_memory(&deadline))
				pgraft_kv_refuse_for_memory("the transaction");
		}
	}

	/* Something for pgraft.command_status to show. */
	if (txn->nsuccess > 0)
		key = txn->success[0].key;
	else if (txn->ncompares > 0)
		key = txn->compares[0].key;
	else if (txn->nfailure > 0)
		key = txn->failure[0].key;

	pgraft_kv_txn_memory(txn, &size, &largest, &nputs);
	pgraft_kv_queue_payload(COMMAND_KV_TXN, key, payload, payload_len, nputs == 0,
							client_id, "the transaction");

	elog(DEBUG1, "pgraft_kv: transaction queued for Raft replication");
	return 0;
}

void
pgraft_kv_make_client_id(char *buf)
{
	static uint64 call_counter = 0;

	snprintf(buf, PGRAFT_KV_CLIENT_ID_LEN, "pg_%d_c%llx_" UINT64_FORMAT,
			 MyProcPid, (unsigned long long) MyStartTimestamp, ++call_counter);
}

/*
 * Queue the grant or the revoke of a lease for the background worker.
 *
 * Whether the lease exists is not looked at here: only the entry's place in
 * the log decides that, and it is the same for every node.
 */
void
pgraft_kv_queue_lease(int cmd_type, int64_t lease_id, int64_t ttl,
					  const char *client_id)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	bool		grant = (cmd_type == COMMAND_LEASE_GRANT);
	char	   *payload;
	char	   *what;
	size_t		payload_len = 0;

	pgraft_kv_begin_write();
	(void) pgraft_kv_attach();
	what = psprintf("lease " INT64_FORMAT, lease_id);

	payload = pgraft_json_create_lease_entry(grant, lease_id, ttl, client_id,
											 &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft_kv: failed to build the raft entry for %s", what);

	if (grant)
	{
		int64_t		total;

		LWLockAcquire(store->lock, LW_SHARED);
		total = pgraft_kv_size_locked(store);
		LWLockRelease(store->lock);
		pgraft_kv_check_quota(total, sizeof(pgraft_kv_file_lease), "a lease");
		if (!pgraft_kv_lease_has_memory())
			pgraft_kv_refuse_for_memory(what);
	}

	pgraft_kv_queue_payload((COMMAND_TYPE) cmd_type, "", payload, payload_len,
							!grant, client_id, what);
}

/*
 * Queue a change of the client users and roles.  Its limit is one of its own,
 * checked where the entry is applied, not pgraft.quota_backend_bytes.
 */
void
pgraft_kv_queue_auth(char *payload, size_t payload_len, const char *client_id)
{
	pgraft_kv_begin_write();
	if (!pgraft_kv_auth_has_memory(payload_len))
		pgraft_kv_refuse_for_memory("a change of the client users");
	pgraft_kv_queue_payload(COMMAND_AUTH, "", payload, payload_len, false,
							client_id, "a change of the client users");
}

/*
 * Whether a compare holds for an entry, or, with a NULL entry, for a key that
 * does not exist.
 */
static bool
pgraft_kv_compare_entry(const pgraft_kv_compare_t *cmp,
						const pgraft_kv_entry_t *entry)
{
	int64_t		have = 0;
	int			r;

	if (cmp->target == PGRAFT_KV_TARGET_VALUE)
	{
		/* A key that does not exist has no value to compare. */
		if (entry == NULL || cmp->value == NULL)
			return false;
		r = pgraft_kv_bytes_cmp(PGRAFT_KV_ENTRY_VALUE(entry), entry->value_len,
								cmp->value, cmp->value_len);
	}
	else
	{
		/* A key that does not exist compares as 0. */
		if (entry != NULL)
		{
			if (cmp->target == PGRAFT_KV_TARGET_VERSION)
				have = entry->version;
			else if (cmp->target == PGRAFT_KV_TARGET_CREATE)
				have = entry->create_revision;
			else if (cmp->target == PGRAFT_KV_TARGET_MOD)
				have = entry->mod_revision;
			else if (cmp->target == PGRAFT_KV_TARGET_LEASE)
				have = entry->lease_id;
			else
				return false;
		}
		r = (have > cmp->number) - (have < cmp->number);
	}

	switch (cmp->op)
	{
		case PGRAFT_KV_CMP_EQUAL:
			return r == 0;
		case PGRAFT_KV_CMP_NOT_EQUAL:
			return r != 0;
		case PGRAFT_KV_CMP_LESS:
			return r < 0;
		case PGRAFT_KV_CMP_GREATER:
			return r > 0;
	}
	return false;
}

/* Whether a compare holds.  Caller holds the store lock. */
static bool
pgraft_kv_compare_holds(pgraft_kv_store_t *store, const pgraft_kv_compare_t *cmp)
{
	pgraft_kv_range_t range;
	int64_t		first;
	int64_t		n;
	int64_t		i;

	/* Not a prefix, whose end would have to be allocated. */
	pgraft_kv_span_range(cmp->span, cmp->key, cmp->key_len,
						 cmp->range_end, cmp->range_end_len, &range);
	n = pgraft_kv_locate_range_locked(store, &range, &first);
	if (n == 0)
		return pgraft_kv_compare_entry(cmp, NULL);

	for (i = first; i < first + n; i++)
	{
		if (!pgraft_kv_compare_entry(cmp, pgraft_kv_entry_at(pgraft_kv_index(store)[i])))
			return false;
	}
	return true;
}

/* Whether every key of a transaction is one the store can hold. */
static bool
pgraft_kv_txn_keys_ok(const pgraft_kv_txn_t *txn)
{
	int			i;

	for (i = 0; i < txn->ncompares; i++)
	{
		const pgraft_kv_compare_t *cmp = &txn->compares[i];

		if (cmp->key == NULL ||
			cmp->op < PGRAFT_KV_CMP_EQUAL || cmp->op > PGRAFT_KV_CMP_GREATER ||
			cmp->span == PGRAFT_KV_SPAN_PREFIX ||
			(cmp->span == PGRAFT_KV_SPAN_RANGE && cmp->range_end == NULL))
			return false;
	}
	for (i = 0; i < txn->nsuccess + txn->nfailure; i++)
	{
		const pgraft_kv_txn_op_t *op = (i < txn->nsuccess) ?
			&txn->success[i] : &txn->failure[i - txn->nsuccess];

		if (op->type == PGRAFT_KV_TXN)
		{
			if (op->txn == NULL || !pgraft_kv_txn_keys_ok(op->txn))
				return false;
			continue;
		}
		if (op->key == NULL ||
			(op->type == PGRAFT_KV_PUT &&
			 (op->value == NULL || op->span != PGRAFT_KV_SPAN_KEY)) ||
			(op->span == PGRAFT_KV_SPAN_RANGE && op->range_end == NULL))
			return false;
		if (op->key_len > PGRAFT_KV_MAX_KEY_LEN ||
			(op->key_len == 0 && !pgraft_kv_op_allows_empty_key(op)))
			return false;
	}
	return true;
}

/* One operation of a transaction, those of nested ones included */
typedef struct pgraft_kv_step
{
	const pgraft_kv_txn_op_t *op;
	pgraft_kv_range_t range;	/* the keys it covers */
	dsa_pointer newdp;			/* the entry a put stores */
	bool		succeeded;		/* PGRAFT_KV_TXN: its compares held */
} pgraft_kv_step_t;

/* How many operations a transaction has, in both branches and nested ones. */
static int
pgraft_kv_txn_count_ops(const pgraft_kv_txn_t *txn)
{
	int			n = txn->nsuccess + txn->nfailure;
	int			i;

	for (i = 0; i < txn->nsuccess + txn->nfailure; i++)
	{
		const pgraft_kv_txn_op_t *op = (i < txn->nsuccess) ?
			&txn->success[i] : &txn->failure[i - txn->nsuccess];

		if (op->type == PGRAFT_KV_TXN)
			n += pgraft_kv_txn_count_ops(op->txn);
	}
	return n;
}

/*
 * List every operation of a transaction in steps, from *next on: the success
 * branch and then the failure branch, a nested transaction followed by its
 * own operations.  May allocate memory.
 */
static void
pgraft_kv_txn_list_steps(const pgraft_kv_txn_t *txn, pgraft_kv_step_t *steps,
						 int *next)
{
	int			i;

	for (i = 0; i < txn->nsuccess + txn->nfailure; i++)
	{
		const pgraft_kv_txn_op_t *op = (i < txn->nsuccess) ?
			&txn->success[i] : &txn->failure[i - txn->nsuccess];
		pgraft_kv_step_t *step = &steps[(*next)++];

		step->op = op;
		step->newdp = InvalidDsaPointer;
		if (op->type == PGRAFT_KV_TXN)
			pgraft_kv_txn_list_steps(op->txn, steps, next);
		else
			pgraft_kv_op_range(op, &step->range);
	}
}

/*
 * Evaluate the compares of a transaction and of those nested in the branch
 * taken, and collect the steps to carry out in chosen.  steps is what
 * pgraft_kv_txn_list_steps() made and is walked in the same order; nothing of
 * a transaction that is not itself taken is chosen.  Returns whether the
 * compares held.  Caller holds the store lock.
 */
static bool
pgraft_kv_txn_choose_locked(pgraft_kv_store_t *store, const pgraft_kv_txn_t *txn,
							bool taken, pgraft_kv_step_t *steps, int *next,
							pgraft_kv_step_t **chosen, int *nchosen)
{
	bool		succeeded = taken;
	int			i;

	for (i = 0; i < txn->ncompares && succeeded; i++)
		succeeded = pgraft_kv_compare_holds(store, &txn->compares[i]);

	for (i = 0; i < txn->nsuccess + txn->nfailure; i++)
	{
		pgraft_kv_step_t *step = &steps[(*next)++];
		bool		use = taken && (i < txn->nsuccess) == succeeded;

		if (use)
			chosen[(*nchosen)++] = step;
		if (step->op->type == PGRAFT_KV_TXN)
			step->succeeded = pgraft_kv_txn_choose_locked(store, step->op->txn, use,
														  steps, next,
														  chosen, nchosen);
	}
	return succeeded;
}

/*
 * Apply a committed transaction.
 *
 * The compares are evaluated and the branch they select is applied under one
 * exclusive hold of the store lock, so no other write can fall between a
 * compare and the writes that depend on it, and a reader sees the store
 * before the transaction or after it.  All the memory the branch needs is
 * allocated before the first change, so running out of it leaves the store as
 * it was and the entry can be applied again later.
 *
 * The operations run in order and each sees the ones before it.  Those that
 * change the store all carry the same new revision; a transaction that
 * changes nothing leaves the revision alone.
 *
 * A put with a lease that does not exist, in the branch taken, refuses the
 * whole transaction with PGRAFT_KV_NO_LEASE, and one with a lease the client
 * may not use with PGRAFT_KV_DENIED.
 *
 * Nothing here depends on this node's settings, or the nodes would end up
 * with different stores.
 */
int
pgraft_kv_txn_apply(const pgraft_kv_txn_t *txn, int64_t log_index,
					bool want_items, pgraft_kv_txn_result_t *result)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_step_t *steps;
	pgraft_kv_step_t **chosen;
	int64_t		timestamp = GetCurrentTimestamp();
	int64_t		revision;
	int64_t		pos;
	int64_t		n;
	int			maxops;
	int			nops = 0;
	int			nputs = 0;
	int			next = 0;
	int			i;
	int64_t		nevents = 0;
	int64_t		room = PGRAFT_KV_TXN_MAX_RESULT;
	MemoryContext items_cxt = NULL;
	bool		found;
	bool		succeeded;
	bool		changed = false;
	bool		shrink = false;
	bool		have_memory = true;

	memset(result, 0, sizeof(*result));

	if (!store || !txn || !pgraft_kv_txn_keys_ok(txn))
	{
		elog(WARNING, "pgraft_kv: invalid transaction");
		return PGRAFT_KV_REJECTED;
	}

	(void) pgraft_kv_attach();

	/* Nothing may be palloc'd while the store is half changed. */
	maxops = Max(pgraft_kv_txn_count_ops(txn), 1);
	steps = palloc0(sizeof(pgraft_kv_step_t) * maxops);
	chosen = palloc(sizeof(pgraft_kv_step_t *) * maxops);
	result->responses = palloc0(sizeof(pgraft_kv_txn_response_t) * maxops);
	pgraft_kv_txn_list_steps(txn, steps, &next);
	if (want_items)
		items_cxt = AllocSetContextCreate(CurrentMemoryContext,
										  "pgraft transaction result",
										  ALLOCSET_DEFAULT_SIZES);

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	next = 0;
	succeeded = pgraft_kv_txn_choose_locked(store, txn, true, steps, &next,
											chosen, &nops);

	for (i = 0; i < nops; i++)
	{
		const pgraft_kv_txn_op_t *op = chosen[i]->op;

		const pgraft_kv_lease_t *lease;

		if (op->type != PGRAFT_KV_PUT || op->lease_id == 0)
			continue;
		lease = pgraft_kv_lease_find(&store->leases, op->lease_id);
		if (lease == NULL ||
			!pgraft_kv_lease_admits(lease, txn->client_prefix, txn->client_prefix_len))
		{
			LWLockRelease(store->lock);
			return lease == NULL ? PGRAFT_KV_NO_LEASE : PGRAFT_KV_DENIED;
		}
	}

	/* Allocate before changing anything, so a failure changes nothing. */
	for (i = 0; i < nops && have_memory; i++)
	{
		const pgraft_kv_txn_op_t *op = chosen[i]->op;

		if (op->type == PGRAFT_KV_DELETE)
			nevents += pgraft_kv_locate_range_locked(store, &chosen[i]->range, &pos);
		if (op->type != PGRAFT_KV_PUT)
			continue;
		chosen[i]->newdp = pgraft_kv_new_entry(op->key, op->key_len,
											   op->value, op->value_len);
		if (chosen[i]->newdp == InvalidDsaPointer)
			have_memory = false;
		else
		{
			pgraft_kv_entry_at(chosen[i]->newdp)->lease_id = op->lease_id;
			nputs++;
		}
	}
	if (have_memory && nputs > 0 &&
		!pgraft_kv_resize_index(store, store->num_entries + nputs))
		have_memory = false;
	if (!have_memory)
	{
		for (i = 0; i < nops; i++)
		{
			if (chosen[i]->newdp != InvalidDsaPointer)
				dsa_free(kv_area, chosen[i]->newdp);
		}
		pgraft_kv_shed_history_locked(store);
		LWLockRelease(store->lock);
		ereport(WARNING,
				(errcode(ERRCODE_OUT_OF_MEMORY),
				 errmsg("pgraft_kv: out of shared memory applying a transaction of %d operations",
						nops)));
		return PGRAFT_KV_NO_MEMORY;
	}

	/* A key that is put may be one that a later delete covers. */
	pgraft_kv_reserve_events_locked(store, nevents + 2 * (int64_t) nputs);

	revision = store->revision + 1;
	for (i = 0; i < nops; i++)
	{
		const pgraft_kv_step_t *step = chosen[i];
		const pgraft_kv_txn_op_t *op = step->op;
		pgraft_kv_txn_response_t *resp = &result->responses[i];

		resp->type = op->type;

		/*
		 * What the operation reads: the entries of a range, or those that a
		 * put or a delete is about to end.  Without the copy, for want of
		 * memory or of anyone to give it to, or because it is too large, the
		 * store is still right; only this node's answer is lost.  Then the
		 * rest need not be copied either.
		 */
		if (op->type == PGRAFT_KV_GET || op->want_prev)
		{
			resp->keys_only = op->keys_only;
			if (!want_items)
				result->incomplete = true;
			if (!result->incomplete)
			{
				MemoryContext old_cxt = MemoryContextSwitchTo(items_cxt);

				result->incomplete =
					!pgraft_kv_collect_range_locked(store, &step->range, op->limit,
													op->keys_only, op->count_only,
													MCXT_ALLOC_NO_OOM, &room,
													&resp->range);
				MemoryContextSwitchTo(old_cxt);
			}
		}

		switch (op->type)
		{
			case PGRAFT_KV_PUT:
				pos = pgraft_kv_search(store, op->key, op->key_len, &found);
				pgraft_kv_place_entry_locked(store, pos, found, step->newdp,
											 revision, log_index, timestamp);
				changed = true;
				break;
			case PGRAFT_KV_DELETE:
				n = pgraft_kv_locate_range_locked(store, &step->range, &pos);
				if (n > 0)
				{
					pgraft_kv_remove_entries_locked(store, pos, n);
					resp->deleted = n;
					changed = true;
					shrink = true;
				}
				break;
			case PGRAFT_KV_TXN:
				resp->succeeded = step->succeeded;
				resp->nested = step->succeeded ? op->txn->nsuccess : op->txn->nfailure;
				break;
			default:
				/* A read, or not an operation, which every node skips. */
				break;
		}
	}

	if (changed)
		pgraft_kv_set_revision_locked(store, revision);

	/* The entry has been applied, whether or not it changed anything. */
	pgraft_kv_advance_applied_locked(store, log_index);

	/* Shrinking is optional, so its failure does not matter. */
	if (shrink)
		(void) pgraft_kv_resize_index(store, store->num_entries);

	result->succeeded = succeeded;
	result->revision = store->revision;
	result->nresponses = nops;
	result->changed = changed;
	result->too_large = room < 0;

	LWLockRelease(store->lock);

	/* An answer that nobody gets must not take memory any longer. */
	if (result->incomplete)
	{
		for (i = 0; i < nops; i++)
			memset(&result->responses[i].range, 0, sizeof(pgraft_kv_range_result_t));
		if (items_cxt != NULL)
			MemoryContextDelete(items_cxt);
	}
	if (changed)
		ConditionVariableBroadcast(&store->revision_cv);

	pfree(chosen);

	elog(DEBUG1, "pgraft_kv: applied a transaction (%s branch, %d operations, revision " INT64_FORMAT ")",
		 succeeded ? "success" : "failure", nops, result->revision);

	return PGRAFT_KV_OK;
}

/*
 * The store revision and the size of the store, out of one state of it.
 */
void
pgraft_kv_get_size(int64_t *revision, int64_t *total_bytes)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	(void) pgraft_kv_attach();

	LWLockAcquire(store->lock, LW_SHARED);
	*revision = store->revision;
	*total_bytes = pgraft_kv_size_locked(store);
	LWLockRelease(store->lock);
}

/* What GET /metrics shows of the store (see pgraft_kv.h). */
void
pgraft_kv_get_report(pgraft_client_store_report *report)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();

	(void) pgraft_kv_attach();

	report->quota_bytes = pgraft_kv_quota();
	LWLockAcquire(store->lock, LW_SHARED);
	report->size_bytes = pgraft_kv_size_locked(store);
	report->keys = store->num_entries;
	report->leases = store->leases.num_leases;
	report->history_events = store->history.num_events;
	report->history_bytes = store->history.bytes;
	report->oldest_revision = store->history.compact_revision;
	LWLockRelease(store->lock);
}

/*
 * Show a key or a value as text (see pgraft_kv.h).
 */
char *
pgraft_kv_bytes_to_text(const char *data, size_t len, int encoding)
{
	static const char digits[] = "0123456789abcdef";
	char	   *result;
	size_t		i;

	/* It stops at a NUL, which no encoding allows in text. */
	if (len <= INT_MAX &&
		pg_encoding_verifymbstr(encoding, data, (int) len) == (int) len)
	{
		result = palloc_extended(len + 1, MCXT_ALLOC_HUGE);
		memcpy(result, data, len);
		result[len] = '\0';
		return result;
	}

	result = palloc_extended(len * 2 + 3, MCXT_ALLOC_HUGE);
	result[0] = '\\';
	result[1] = 'x';
	for (i = 0; i < len; i++)
	{
		result[2 + i * 2] = digits[((unsigned char) data[i]) >> 4];
		result[3 + i * 2] = digits[((unsigned char) data[i]) & 0x0f];
	}
	result[2 + len * 2] = '\0';
	return result;
}

/*
 * Leave the outcome of a transaction for the backend waiting for it.
 *
 * Called by the background worker, before it marks the command applied.  The
 * store has changed, so this must not fail.  If there is no shared memory for
 * the response document, not even with that of the reserve, the backend gets
 * the outcome without it.
 */
void
pgraft_kv_post_result(const char *client_id, bool succeeded, int64_t revision,
					  const char *response)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_result_slot_t *slot;
	dsa_area   *area;
	dsa_pointer dp = InvalidDsaPointer;
	dsa_pointer old;
	size_t		len = 0;

	if (!store || !client_id || client_id[0] == '\0')
		return;

	area = pgraft_kv_attach();

	if (response != NULL)
	{
		len = strlen(response);
		dp = pgraft_kv_alloc(len + 1);
		if (dp == InvalidDsaPointer)
		{
			LWLockAcquire(store->lock, LW_EXCLUSIVE);
			pgraft_kv_release_reserve_locked(store);
			LWLockRelease(store->lock);
			dp = pgraft_kv_alloc(len + 1);
		}
		if (dp != InvalidDsaPointer)
			memcpy(dsa_get_address(area, dp), response, len + 1);
		else
			elog(WARNING, "pgraft_kv: out of shared memory for the result of a transaction");
	}

	LWLockAcquire(store->result_lock, LW_EXCLUSIVE);
	slot = &store->results[store->next_result];
	store->next_result = (store->next_result + 1) % PGRAFT_KV_RESULT_SLOTS;
	old = (slot->client_id[0] != '\0') ? slot->response : InvalidDsaPointer;
	strlcpy(slot->client_id, client_id, sizeof(slot->client_id));
	slot->succeeded = succeeded;
	slot->revision = revision;
	slot->response = dp;
	slot->response_len = len;
	LWLockRelease(store->result_lock);

	/* An outcome nobody came for. */
	if (old != InvalidDsaPointer)
		dsa_free(area, old);
}

/*
 * Take the outcome of the transaction queued under client_id.
 */
bool
pgraft_kv_take_result(const char *client_id, bool *succeeded, int64_t *revision,
					  char **response)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	dsa_area   *area;
	dsa_pointer dp = InvalidDsaPointer;
	size_t		len = 0;
	bool		found = false;
	int			i;

	*response = NULL;
	if (!store || !client_id || client_id[0] == '\0')
		return false;

	area = pgraft_kv_attach();

	LWLockAcquire(store->result_lock, LW_EXCLUSIVE);
	for (i = 0; i < PGRAFT_KV_RESULT_SLOTS; i++)
	{
		pgraft_kv_result_slot_t *slot = &store->results[i];

		if (strcmp(slot->client_id, client_id) != 0)
			continue;
		*succeeded = slot->succeeded;
		*revision = slot->revision;
		dp = slot->response;
		len = slot->response_len;
		slot->client_id[0] = '\0';
		slot->response = InvalidDsaPointer;
		found = true;
		break;
	}
	LWLockRelease(store->result_lock);

	if (dp != InvalidDsaPointer)
	{
		/* Not an ERROR for lack of memory: the copy in shared memory must go. */
		*response = palloc_extended(len + 1, MCXT_ALLOC_NO_OOM | MCXT_ALLOC_HUGE);
		if (*response != NULL)
			memcpy(*response, dsa_get_address(area, dp), len + 1);
		dsa_free(area, dp);
	}

	return found;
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
	return pgraft_kv_put(key, value, 0, raft_index); /* Skip replication flag */
}

int
pgraft_kv_delete_local(const char *key, int64_t raft_index)
{
	return pgraft_kv_delete(key, raft_index); /* Skip replication flag */
}
