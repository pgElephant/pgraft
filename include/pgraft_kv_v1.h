/*
 * pgraft_kv_v1.h
 * What releases 2.x left behind: images of the store in layout version 1,
 * and raft entries that were applied under other limits
 */

#ifndef PGRAFT_KV_V1_H
#define PGRAFT_KV_V1_H

#include "postgres.h"

/*
 * An image as 2.0 and 2.1 wrote it, to kv_store.dat and into raft snapshots:
 * this header, num_entries slots of the array the store was, and a CRC-32C of
 * both.  The structs are those of 2.x; do not change them.
 */
typedef struct pgraft_kv_v1_header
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
} pgraft_kv_v1_header;

typedef struct pgraft_kv_v1_entry
{
	char		key[256];		/* NUL-terminated, as is the value */
	char		value[1024];
	int64		version;
	int64		created_at;
	int64		updated_at;
	int64		log_index;
	uint8		deleted;		/* a bool; left behind by early releases */
} pgraft_kv_v1_entry;

#define PGRAFT_KV_V1_VERSION		1
#define PGRAFT_KV_V1_MAX_ENTRIES	1000

/* Whether an image, valid or not, says that it has this layout. */
bool		pgraft_kv_v1_is_image(const char *image, size_t len, uint32 magic);

/*
 * Check an image from end to end and return its header and a malloc'd array
 * of the entries in use, in key order.  Returns PGRAFT_KV_OK,
 * PGRAFT_KV_REJECTED after a WARNING that names "what", or
 * PGRAFT_KV_NO_MEMORY.
 */
int			pgraft_kv_v1_parse(const char *image, size_t len, const char *what,
							   pgraft_kv_v1_header *hdr,
							   pgraft_kv_v1_entry **entries, int *nentries);

/*
 * Why 2.x refused an entry of its raft log, or NULL if it did not.  The first
 * function looks at the type of any entry, the second at a put.
 *
 * An entry that 2.x refused changed nothing on the nodes that applied it
 * then, so a node that applies it only now has to refuse it too.
 */
const char *pgraft_kv_v1_type_refusal(const char *type);
const char *pgraft_kv_v1_put_refusal(const char *key, const char *value);

#endif
