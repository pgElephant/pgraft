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

/*
 * Replicate PUT operation through Raft
 */
int
pgraft_kv_replicate_put(const char *key, const char *value, const char *client_id)
{
	char json_data[PGRAFT_APPLY_MAX_PAYLOAD + 1];
	int result;
	
	/* Create JSON using json-c library */
	if (pgraft_json_create_kv_operation(PGRAFT_KV_PUT, key, value, client_id, json_data, sizeof(json_data)) != 0) {
		elog(ERROR, "pgraft_kv: failed to create JSON for PUT operation");
		return -1;
	}
	
	elog(DEBUG1, "pgraft_kv: replicating PUT operation: %s", json_data);
	
	/* Queue the operation for the background worker to process through Raft */
	result = pgraft_kv_queue_operation(PGRAFT_KV_PUT, key, value, client_id);
	if (result < 0)
	{
		elog(ERROR, "pgraft_kv: failed to queue operation for replication. Operation rejected to prevent split-brain.");
		return -1;
	}
	
	return result;
}

/*
 * Replicate DELETE operation through Raft
 */
int
pgraft_kv_replicate_delete(const char *key, const char *client_id)
{
	char json_data[PGRAFT_APPLY_MAX_PAYLOAD + 1];
	int result;
	
	/* Create JSON using json-c library */
	if (pgraft_json_create_kv_operation(PGRAFT_KV_DELETE, key, NULL, client_id, json_data, sizeof(json_data)) != 0) {
		elog(ERROR, "pgraft_kv: failed to create JSON for DELETE operation");
		return -1;
	}
	
	elog(DEBUG1, "pgraft_kv: replicating DELETE operation: %s", json_data);
	
	/* Queue the operation for the background worker to process through Raft */
	result = pgraft_kv_queue_operation(PGRAFT_KV_DELETE, key, NULL, client_id);
	if (result < 0)
	{
		elog(ERROR, "pgraft_kv: failed to queue DELETE operation for replication. Operation rejected to prevent split-brain.");
		return -1;
	}
	
	return result;
}

/*
 * Apply log entry to key/value store
 */
int
pgraft_kv_apply_log_entry(const pgraft_kv_log_entry_t *log_entry, int64_t log_index)
{
	int result = 0;
	
	if (!log_entry) {
		elog(WARNING, "pgraft_kv: null log entry provided");
		return -1;
	}
	
	switch (log_entry->op_type) {
		case PGRAFT_KV_PUT:
			result = pgraft_kv_put(log_entry->key, log_entry->value, log_index);
			break;
		case PGRAFT_KV_DELETE:
			result = pgraft_kv_delete(log_entry->key, log_index);
			break;
		default:
			elog(WARNING, "pgraft_kv: unknown operation type: %d", log_entry->op_type);
			result = -1;
			break;
	}
	
	return result;
}

#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
#include <fcntl.h>
#include <errno.h>

#include "common/file_perm.h"
#include "storage/fd.h"
#include "../include/pgraft_guc.h"

/* Global shared memory pointer */
static pgraft_kv_store_t *g_kv_store = NULL;

/*
 * Persistence.
 *
 * The store is saved as kv_store.dat in pgraft.data_dir, next to raft's own
 * state for this member, so that every instance has its own copy and it
 * survives a reboot.  It used to live at a fixed path in /tmp, shared by every
 * instance on the host, cleared on reboot, and open to symlink attacks.  The
 * old file is never read: its contents may belong to another instance.
 *
 * The file holds a small header, the counters and the used part of the entry
 * array, followed by a CRC.  It is written to a temporary file, fsync'd and
 * renamed into place with durable_rename(), and writers are serialized by
 * the store's persistence lock so that an older snapshot can never overwrite
 * a newer one.
 */
#define PGRAFT_KV_FILE_NAME			"kv_store.dat"
#define PGRAFT_KV_LEGACY_FILE		"/tmp/pgraft_kv_store.dat"
#define PGRAFT_KV_FILE_MAGIC		0x4B565247	/* "GRVK" */
#define PGRAFT_KV_FILE_VERSION		1

typedef struct pgraft_kv_file_header
{
	uint32		magic;
	uint32		version;
	uint32		entry_size;
	int32		num_entries;
	int64		total_operations;
	int64		last_applied_index;
	int64		puts;
	int64		deletes;
	int64		gets;
} pgraft_kv_file_header;

/* Path of the persisted store; computed once per process. */
static const char *
pgraft_kv_persist_path(void)
{
	static char path[MAXPGPATH] = "";

	if (path[0] == '\0')
	{
		const char *dir = (pgraft_guc_data_dir && pgraft_guc_data_dir[0] != '\0') ?
			pgraft_guc_data_dir : "pgraft-data";

		snprintf(path, sizeof(path), "%s/%s", dir, PGRAFT_KV_FILE_NAME);
	}
	return path;
}

/*
 * Initialize shared memory for key/value store
 */
void
pgraft_kv_init_shared_memory(void)
{
	bool		found;

	Assert(LWLockHeldByMe(AddinShmemInitLock));

	elog(INFO, "pgraft: initializing key/value store shared memory");
	
	/* Allocate shared memory */
	g_kv_store = (pgraft_kv_store_t *) ShmemInitStruct("pgraft_kv_store",
														sizeof(pgraft_kv_store_t),
														&found);
	
	if (!found)
	{
		elog(INFO, "pgraft: creating new key/value store shared memory");
		
		/* Initialize shared memory */
		memset(g_kv_store, 0, sizeof(pgraft_kv_store_t));
		
		/* Locks (see pgraft_kv.h) */
		g_kv_store->lock = &(GetNamedLWLockTranche("pgraft_kv"))[0].lock;
		g_kv_store->persist_lock = &(GetNamedLWLockTranche("pgraft_kv"))[1].lock;
		pg_atomic_init_u64(&g_kv_store->last_applied_atomic, 0);
		
		/* Initialize default values */
		g_kv_store->num_entries = 0;
		g_kv_store->total_operations = 0;
		g_kv_store->last_applied_index = 0;
		g_kv_store->puts = 0;
		g_kv_store->deletes = 0;
		g_kv_store->gets = 0;
		
		elog(INFO, "pgraft: key/value store initialized");
		
		/* Try to load existing data from disk */
		if (pgraft_kv_load_from_disk(pgraft_kv_persist_path()) == 0)
		{
			elog(LOG, "pgraft: loaded existing key/value data from disk");
		}
		else
		{
			struct stat st;

			if (lstat(PGRAFT_KV_LEGACY_FILE, &st) == 0)
				ereport(LOG,
						(errmsg("pgraft: ignoring legacy key/value file \"%s\"",
								PGRAFT_KV_LEGACY_FILE),
						 errdetail("The key/value store is now kept in \"%s\". The old file is shared by every instance on the host and is not read.",
								   pgraft_kv_persist_path())));
		}
	}
	else
	{
		elog(INFO, "pgraft: using existing key/value store shared memory");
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
 * Advance last_applied_index (only ever forward) and its lock-free copy.
 * Caller holds the store lock exclusively.
 */
static void
pgraft_kv_advance_applied_locked(pgraft_kv_store_t *store, int64_t log_index)
{
	if ((uint64) log_index > (uint64) store->last_applied_index)
		store->last_applied_index = log_index;
	pg_atomic_write_u64(&store->last_applied_atomic,
						(uint64) store->last_applied_index);
}

/*
 * Highest Raft index reflected in the persisted store.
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
 * Advance the applied index past an entry that was rejected, and persist it.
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

	if (pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;
	return PGRAFT_KV_OK;
}

/*
 * Find entry index by key
 */
static int
pgraft_kv_find_entry_index(const char *key)
{
	int i;
	
	if (!g_kv_store || !key)
		return -1;
	
	for (i = 0; i < g_kv_store->num_entries; i++)
	{
		if (!g_kv_store->entries[i].deleted && 
			strcmp(g_kv_store->entries[i].key, key) == 0)
		{
			return i;
		}
	}
	
	return -1;
}

/*
 * Remove deleted entries, keeping the order of the remaining ones.  Deletes
 * no longer leave tombstones behind, but a store saved by an older release
 * can still contain some.  Caller must hold the store lock.  Returns the
 * number of entries reclaimed.
 */
static int
pgraft_kv_compact_locked(pgraft_kv_store_t *store)
{
	int			i;
	int			j = 0;
	int			removed;

	for (i = 0; i < store->num_entries; i++)
	{
		if (store->entries[i].deleted)
			continue;
		if (i != j)
			store->entries[j] = store->entries[i];
		j++;
	}
	removed = store->num_entries - j;
	if (removed > 0)
		memset(&store->entries[j], 0, sizeof(pgraft_kv_entry_t) * removed);
	store->num_entries = j;

	return removed;
}

/*
 * PUT operation - store or update a key/value pair
 */
int
pgraft_kv_put(const char *key, const char *value, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_entry_t *entry;
	int entry_index;
	bool created = false;
	int64_t timestamp = GetCurrentTimestamp();
	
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
	
	if (strlen(key) >= 256)
	{
		elog(WARNING, "pgraft_kv: key too long (max 255 characters, got %zu)", strlen(key));
		return PGRAFT_KV_REJECTED;
	}
	
	if (strlen(value) >= 1024)
	{
		elog(WARNING, "pgraft_kv: value too long (max 1023 characters, got %zu)", strlen(value));
		return PGRAFT_KV_REJECTED;
	}
	
	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	
	/* Check if key already exists */
	entry_index = pgraft_kv_find_entry_index(key);
	
	if (entry_index >= 0)
	{
		/* Update existing entry */
		entry = &store->entries[entry_index];
		strncpy(entry->value, value, sizeof(entry->value) - 1);
		entry->value[sizeof(entry->value) - 1] = '\0';
		entry->version++;
		entry->updated_at = timestamp;
		entry->log_index = log_index;
		entry->deleted = false;
	}
	else
	{
		/* Create new entry, reclaiming leftover tombstones if full */
		if (store->num_entries >= (int32) lengthof(store->entries))
			(void) pgraft_kv_compact_locked(store);
		if (store->num_entries >= (int32) lengthof(store->entries))
		{
			LWLockRelease(store->lock);
			elog(WARNING, "pgraft_kv: key/value store is full (%d entries)",
				 (int) lengthof(store->entries));
			return PGRAFT_KV_REJECTED;
		}
		
		entry = &store->entries[store->num_entries];
		strncpy(entry->key, key, sizeof(entry->key) - 1);
		entry->key[sizeof(entry->key) - 1] = '\0';
		strncpy(entry->value, value, sizeof(entry->value) - 1);
		entry->value[sizeof(entry->value) - 1] = '\0';
		entry->version = 1;
		entry->created_at = timestamp;
		entry->updated_at = timestamp;
		entry->log_index = log_index;
		entry->deleted = false;
		
		store->num_entries++;
		created = true;
	}
	
	store->puts++;
	store->total_operations++;
	/*
	 * Only ever advance.  This value is persisted with the store and is what
	 * we recover the state machine's position from after a restart, so a local
	 * (unreplicated) operation passing log_index = 0 must not erase it.
	 */
	pgraft_kv_advance_applied_locked(store, log_index);
	
	LWLockRelease(store->lock);
	
	elog(DEBUG1, "pgraft_kv: %s key '%s'", created ? "created" : "updated", key);
	
	/* Persist to disk */
	if (pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;
	
	return PGRAFT_KV_OK;
}

/*
 * GET operation - retrieve value for a key
 */
int
pgraft_kv_get(const char *key, char *value, size_t value_size, int64_t *version)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_entry_t *entry;
	int entry_index;
	int64_t entry_version;

	if (!store || !key || !value)
	{
		elog(ERROR, "pgraft_kv: invalid parameters for GET operation");
		return -1;
	}

	LWLockAcquire(store->lock, LW_EXCLUSIVE);

	entry_index = pgraft_kv_find_entry_index(key);

	if (entry_index < 0)
	{
		LWLockRelease(store->lock);
		elog(DEBUG1, "pgraft_kv: Key '%s' not found", key);
		return -1;  /* Key not found */
	}

	entry = &store->entries[entry_index];

	/* Copy value */
	strncpy(value, entry->value, value_size - 1);
	value[value_size - 1] = '\0';

	entry_version = entry->version;
	if (version)
		*version = entry_version;

	store->gets++;
	store->total_operations++;

	LWLockRelease(store->lock);

	elog(DEBUG1, "pgraft_kv: Retrieved key '%s' (version %lld)", key, (long long)entry_version);

	return 0;  /* Success */
}

/*
 * DELETE operation - remove a key
 *
 * Returns PGRAFT_KV_OK if the key was removed, PGRAFT_KV_NOT_FOUND if it did
 * not exist (not an error when applying a replicated delete: the result is
 * the same on every node), PGRAFT_KV_REJECTED on invalid input and
 * PGRAFT_KV_PERSIST_FAILED if the change could not be saved.
 *
 * The entry is removed outright rather than marked deleted.  Tombstones were
 * never reclaimed automatically and still counted toward the entry limit, so
 * a store that had seen enough deletes refused every new key on every node.
 */
int
pgraft_kv_delete(const char *key, int64_t log_index)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int entry_index;
	int last;
	
	if (!store || !key)
	{
		elog(WARNING, "pgraft_kv: invalid parameters for DELETE operation");
		return PGRAFT_KV_REJECTED;
	}
	
	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	
	entry_index = pgraft_kv_find_entry_index(key);
	
	if (entry_index >= 0)
	{
		/* Fill the hole with the last entry. */
		last = store->num_entries - 1;
		if (entry_index != last)
			store->entries[entry_index] = store->entries[last];
		memset(&store->entries[last], 0, sizeof(pgraft_kv_entry_t));
		store->num_entries--;
		store->deletes++;
		store->total_operations++;
	}
	
	/*
	 * Advance only; see the matching comment in pgraft_kv_put().  A
	 * replicated delete of a missing key has still been applied.
	 */
	pgraft_kv_advance_applied_locked(store, log_index);
	
	LWLockRelease(store->lock);
	
	if (entry_index < 0)
	{
		elog(DEBUG1, "pgraft_kv: key '%s' not found for deletion", key);
		if (log_index > 0 &&
			pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
			return PGRAFT_KV_PERSIST_FAILED;
		return PGRAFT_KV_NOT_FOUND;
	}
	
	/* Persist to disk */
	if (pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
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
	bool exists;
	
	if (!store || !key)
		return false;
	
	LWLockAcquire(store->lock, LW_SHARED);
	exists = (pgraft_kv_find_entry_index(key) >= 0);
	LWLockRelease(store->lock);
	
	return exists;
}

/*
 * Get statistics
 *
 * Copies only the counters; the entries themselves are not needed and would
 * mean copying more than a megabyte.
 */
int
pgraft_kv_get_stats(pgraft_kv_counters_t *stats)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int			i;
	
	if (!store || !stats)
		return -1;
	
	memset(stats, 0, sizeof(*stats));
	
	LWLockAcquire(store->lock, LW_SHARED);
	stats->num_entries = store->num_entries;
	stats->total_operations = store->total_operations;
	stats->last_applied_index = store->last_applied_index;
	stats->puts = store->puts;
	stats->deletes = store->deletes;
	stats->gets = store->gets;
	for (i = 0; i < store->num_entries; i++)
	{
		if (store->entries[i].deleted)
			stats->deleted_entries++;
		else
			stats->active_entries++;
	}
	LWLockRelease(store->lock);
	
	return 0;
}

/*
 * Largest image the store can produce: the header, a full entry array and
 * the CRC.  About 1.3 MB.
 */
#define PGRAFT_KV_IMAGE_MAX \
	(sizeof(pgraft_kv_file_header) + \
	 sizeof(((pgraft_kv_store_t *) 0)->entries) + sizeof(pg_crc32c))

/*
 * Write an image of the store into buf, which must hold PGRAFT_KV_IMAGE_MAX
 * bytes, and return its length.  The image is kv_store.dat's layout: a
 * header, the entries in use and a CRC of both.  It is taken under the store
 * lock, so it is consistent.  If applied_index is not negative it is recorded
 * as the image's applied index instead of the store's own.
 */
static size_t
pgraft_kv_build_image(pgraft_kv_store_t *store, int64_t applied_index, char *buf)
{
	pgraft_kv_file_header hdr;
	size_t		entries_len;
	pg_crc32c	crc;

	memset(&hdr, 0, sizeof(hdr));
	hdr.magic = PGRAFT_KV_FILE_MAGIC;
	hdr.version = PGRAFT_KV_FILE_VERSION;
	hdr.entry_size = sizeof(pgraft_kv_entry_t);

	LWLockAcquire(store->lock, LW_SHARED);
	entries_len = sizeof(pgraft_kv_entry_t) * (size_t) store->num_entries;
	memcpy(buf + sizeof(hdr), store->entries, entries_len);
	hdr.num_entries = store->num_entries;
	hdr.total_operations = store->total_operations;
	hdr.last_applied_index = store->last_applied_index;
	hdr.puts = store->puts;
	hdr.deletes = store->deletes;
	hdr.gets = store->gets;
	LWLockRelease(store->lock);

	if (applied_index >= 0)
		hdr.last_applied_index = applied_index;
	memcpy(buf, &hdr, sizeof(hdr));

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, buf, sizeof(hdr) + entries_len);
	FIN_CRC32C(crc);
	memcpy(buf + sizeof(hdr) + entries_len, &crc, sizeof(crc));

	return sizeof(hdr) + entries_len + sizeof(crc);
}

/*
 * Check an image of the store and return its header in *hdr and its entries
 * in *entries (pointing into image).  On failure, a WARNING naming "what" is
 * emitted and false returned.
 */
static bool
pgraft_kv_parse_image(const char *image, size_t len, const char *what,
					  pgraft_kv_file_header *hdr, const char **entries)
{
	size_t		entries_len;
	pg_crc32c	crc;
	pg_crc32c	image_crc;

	if (len < sizeof(*hdr))
	{
		elog(WARNING, "pgraft_kv: %s is truncated", what);
		return false;
	}
	memcpy(hdr, image, sizeof(*hdr));

	/*
	 * Validate the header before trusting it; in particular num_entries
	 * drives every later loop over the fixed-size entries[] array.
	 */
	if (hdr->magic != PGRAFT_KV_FILE_MAGIC ||
		hdr->version != PGRAFT_KV_FILE_VERSION ||
		hdr->entry_size != sizeof(pgraft_kv_entry_t) ||
		hdr->num_entries < 0 ||
		hdr->num_entries > (int32) lengthof(((pgraft_kv_store_t *) 0)->entries))
	{
		elog(WARNING, "pgraft_kv: %s is not a valid key/value store image", what);
		return false;
	}

	entries_len = sizeof(pgraft_kv_entry_t) * (size_t) hdr->num_entries;
	if (len != sizeof(*hdr) + entries_len + sizeof(crc))
	{
		elog(WARNING, "pgraft_kv: %s has the wrong length (%zu bytes, expected %zu)",
			 what, len, sizeof(*hdr) + entries_len + sizeof(crc));
		return false;
	}

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, image, sizeof(*hdr) + entries_len);
	FIN_CRC32C(crc);
	memcpy(&image_crc, image + sizeof(*hdr) + entries_len, sizeof(image_crc));
	if (!EQ_CRC32C(crc, image_crc))
	{
		elog(WARNING, "pgraft_kv: checksum mismatch in %s", what);
		return false;
	}

	*entries = image + sizeof(*hdr);
	return true;
}

/*
 * Replace the contents of the store with a parsed image.  Caller holds the
 * store lock exclusively.
 */
static void
pgraft_kv_install_image_locked(pgraft_kv_store_t *store,
							   const pgraft_kv_file_header *hdr,
							   const char *entries)
{
	memset(store->entries, 0, sizeof(store->entries));
	memcpy(store->entries, entries,
		   sizeof(pgraft_kv_entry_t) * (size_t) hdr->num_entries);
	store->num_entries = hdr->num_entries;
	store->total_operations = hdr->total_operations;
	store->last_applied_index = hdr->last_applied_index;
	store->puts = hdr->puts;
	store->deletes = hdr->deletes;
	store->gets = hdr->gets;
	pg_atomic_write_u64(&store->last_applied_atomic,
						(uint64) hdr->last_applied_index);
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
	size_t		image_len;
	char		tmppath[MAXPGPATH];
	char		dirpath[MAXPGPATH];
	int			fd;
	int			result = -1;

	if (!store || !path)
		return -1;

	snprintf(tmppath, sizeof(tmppath), "%s.tmp", path);

	image = palloc(PGRAFT_KV_IMAGE_MAX);

	/*
	 * Serialize writers for the whole snapshot-and-write sequence; otherwise
	 * two writers could take their snapshots in one order and rename them in
	 * the other, leaving the older state on disk.  The image is taken under
	 * the store lock, which is released before any file I/O.
	 */
	LWLockAcquire(store->persist_lock, LW_EXCLUSIVE);

	image_len = pgraft_kv_build_image(store, -1, image);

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

	errno = 0;
	if (write(fd, image, image_len) != (ssize_t) image_len)
	{
		if (errno == 0)
			errno = ENOSPC;
		ereport(WARNING,
				(errcode_for_file_access(),
				 errmsg("pgraft_kv: could not write file \"%s\": %m", tmppath)));
		CloseTransientFile(fd);
		(void) unlink(tmppath);
		goto done;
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

	result = 0;

done:
	LWLockRelease(store->persist_lock);
	pfree(image);

	if (result == 0)
		elog(DEBUG1, "pgraft_kv: saved store to disk (%zu bytes)", image_len);
	return result;
}

/*
 * Load key/value store from disk
 *
 * Called from the shmem startup hook, before any other process can use the
 * store.  Returns 0 if a valid file was loaded, -1 otherwise.
 */
int
pgraft_kv_load_from_disk(const char *path)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	pgraft_kv_file_header hdr;
	const char *entries;
	char	   *image;
	char		what[MAXPGPATH + 2];
	int			fd;
	struct stat st;

	if (!store || !path)
		return -1;

	fd = OpenTransientFile(path, O_RDONLY | PG_BINARY);
	if (fd < 0)
	{
		if (errno != ENOENT)
			ereport(WARNING,
					(errcode_for_file_access(),
					 errmsg("pgraft_kv: could not open file \"%s\": %m", path)));
		return -1;
	}

	if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) ||
		st.st_size > (off_t) PGRAFT_KV_IMAGE_MAX)
	{
		CloseTransientFile(fd);
		elog(WARNING, "pgraft_kv: \"%s\" is not a valid key/value store file, ignoring it", path);
		return -1;
	}

	image = palloc((size_t) st.st_size + 1);
	if (read(fd, image, (size_t) st.st_size) != (ssize_t) st.st_size)
	{
		CloseTransientFile(fd);
		pfree(image);
		elog(WARNING, "pgraft_kv: could not read \"%s\", ignoring it", path);
		return -1;
	}
	CloseTransientFile(fd);

	snprintf(what, sizeof(what), "\"%s\"", path);
	if (!pgraft_kv_parse_image(image, (size_t) st.st_size, what, &hdr, &entries))
	{
		pfree(image);
		return -1;
	}

	/* Only called at startup, before any other process can see the store. */
	pgraft_kv_install_image_locked(store, &hdr, entries);

	pfree(image);

	elog(LOG, "pgraft_kv: loaded store from \"%s\" (%d entries)", path, hdr.num_entries);
	return 0;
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

	image = malloc(PGRAFT_KV_IMAGE_MAX);
	if (image == NULL)
	{
		elog(WARNING, "pgraft_kv: out of memory serializing a snapshot at index " INT64_FORMAT,
			 log_index);
		return NULL;
	}

	*len = pgraft_kv_build_image(store, log_index, image);
	return image;
}

/*
 * Replace the store with the image of a raft snapshot taken at log_index.
 *
 * This is how a node that has fallen behind the leader's compacted log, or
 * lost its kv_store.dat, gets the state the compacted entries produced.  The
 * store is replaced as a whole, its applied index becomes exactly log_index,
 * and it is saved to disk before returning.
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
	const char *entries;
	char		what[64];
	int64_t		current;

	if (!store || !image)
		return PGRAFT_KV_REJECTED;

	snprintf(what, sizeof(what), "raft snapshot at index " INT64_FORMAT, log_index);
	if (!pgraft_kv_parse_image(image, len, what, &hdr, &entries))
		return PGRAFT_KV_REJECTED;

	if (hdr.last_applied_index != log_index)
	{
		elog(WARNING, "pgraft_kv: %s records applied index " INT64_FORMAT,
			 what, (int64_t) hdr.last_applied_index);
		return PGRAFT_KV_REJECTED;
	}

	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	current = store->last_applied_index;
	if (current < log_index)
		pgraft_kv_install_image_locked(store, &hdr, entries);
	LWLockRelease(store->lock);

	if (current > log_index)
	{
		elog(LOG, "pgraft_kv: not restoring %s: the store has already applied up to index " INT64_FORMAT,
			 what, current);
		return PGRAFT_KV_OK;
	}

	if (pgraft_kv_save_to_disk(pgraft_kv_persist_path()) != 0)
		return PGRAFT_KV_PERSIST_FAILED;

	if (current < log_index)
		elog(LOG, "pgraft_kv: restored the store from %s (%d entries, previously at index " INT64_FORMAT ")",
			 what, hdr.num_entries, current);
	return PGRAFT_KV_OK;
}

/*
 * List all keys as a JSON array (palloc'd)
 */
char *
pgraft_kv_list_keys(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	char	   *keys_json;
	
	if (!store)
		return pstrdup("[]");
	
	LWLockAcquire(store->lock, LW_SHARED);
	keys_json = pgraft_json_create_key_list(store);
	LWLockRelease(store->lock);
	
	if (keys_json == NULL)
		ereport(ERROR,
				(errmsg("pgraft_kv: failed to create JSON key list")));
	
	return keys_json;
}

/*
 * Compact the store by removing deleted entries
 *
 * Deletes remove entries outright, so this only reclaims tombstones left in a
 * store saved by an older release.  It does not change the store's contents,
 * so running it on one node does not make that node diverge.
 */
void
pgraft_kv_compact(void)
{
	pgraft_kv_store_t *store = pgraft_kv_get_store();
	int			removed;
	int			remaining;
	
	if (!store)
		return;
	
	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	removed = pgraft_kv_compact_locked(store);
	remaining = store->num_entries;
	LWLockRelease(store->lock);
	
	/* Persist the compacted store */
	if (removed > 0)
		pgraft_kv_save_to_disk(pgraft_kv_persist_path());
	
	elog(DEBUG1, "pgraft_kv: compacted store to %d entries (%d reclaimed)",
		 remaining, removed);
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
	
	if (!store)
		return;
	
	LWLockAcquire(store->lock, LW_EXCLUSIVE);
	
	memset(store->entries, 0, sizeof(store->entries));
	store->num_entries = 0;
	store->total_operations = 0;
	store->last_applied_index = 0;
	store->puts = 0;
	store->deletes = 0;
	store->gets = 0;
	pg_atomic_write_u64(&store->last_applied_atomic, 0);
	
	LWLockRelease(store->lock);
	
	/* Persist the now empty store */
	pgraft_kv_save_to_disk(pgraft_kv_persist_path());
	
	elog(LOG, "pgraft_kv: store reset");
}

/*
 * Queue KV operation for background worker to process through Raft
 */
int
pgraft_kv_queue_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, const char *client_id)
{
	COMMAND_TYPE cmd_type;
	bool queued = false;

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
	
	/* Queue the operation for the background worker to process through Raft */
	queued = pgraft_queue_kv_command(cmd_type, key, value, client_id);
	if (!queued) {
		elog(ERROR, "pgraft_kv: failed to queue operation for Raft replication");
		return -1;
	}
	
	elog(DEBUG1, "pgraft_kv: operation queued for Raft replication (type=%d, key=%s)", op_type, key);
	return 0;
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