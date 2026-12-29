/*-------------------------------------------------------------------------
 *
 * pgraft_kv_v1.c
 *      Reading what releases 2.x left behind
 *
 * A node that is upgraded from 2.x can have its store in three places: in
 * kv_store.dat, in its raft snapshot, and as entries in the raft log.  The
 * first two are images in layout version 1, which is read here and turned
 * into the current layout in pgraft_kv.c.  The third needs the limits of 2.x.
 *
 * None of the three has revisions.  How every node comes to the same ones is
 * described at pgraft_kv_set_cluster_id() in pgraft_kv.h.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "port/pg_crc32c.h"

#include "../include/pgraft_kv.h"
#include "../include/pgraft_kv_v1.h"

StaticAssertDecl(sizeof(pgraft_kv_v1_header) == 56,
				 "header of layout version 1 has the wrong size");
StaticAssertDecl(offsetof(pgraft_kv_v1_entry, version) == 1280 &&
				 offsetof(pgraft_kv_v1_entry, deleted) == 1312 &&
				 sizeof(pgraft_kv_v1_entry) == 1320,
				 "entry of layout version 1 has the wrong size");

bool
pgraft_kv_v1_is_image(const char *image, size_t len, uint32 magic)
{
	uint32		start[2];

	if (len < sizeof(start))
		return false;
	memcpy(start, image, sizeof(start));
	return start[0] == magic && start[1] == PGRAFT_KV_V1_VERSION;
}

/* Keys in the order of the current layout: bytewise. */
static int
pgraft_kv_v1_entry_cmp(const void *a, const void *b)
{
	return strcmp(((const pgraft_kv_v1_entry *) a)->key,
				  ((const pgraft_kv_v1_entry *) b)->key);
}

int
pgraft_kv_v1_parse(const char *image, size_t len, const char *what,
				   pgraft_kv_v1_header *hdr,
				   pgraft_kv_v1_entry **entries, int *nentries)
{
	pgraft_kv_v1_entry *used;
	size_t		entries_len;
	pg_crc32c	crc;
	pg_crc32c	image_crc;
	int			n = 0;
	int			i;

	if (len < sizeof(*hdr) + sizeof(crc))
	{
		elog(WARNING, "pgraft_kv: %s is truncated", what);
		return PGRAFT_KV_REJECTED;
	}
	memcpy(hdr, image, sizeof(*hdr));

	if (hdr->entry_size != sizeof(pgraft_kv_v1_entry) ||
		hdr->num_entries < 0 || hdr->num_entries > PGRAFT_KV_V1_MAX_ENTRIES ||
		hdr->last_applied_index < 0)
	{
		elog(WARNING, "pgraft_kv: %s is not a valid key/value store image", what);
		return PGRAFT_KV_REJECTED;
	}

	entries_len = sizeof(pgraft_kv_v1_entry) * (size_t) hdr->num_entries;
	if (len != sizeof(*hdr) + entries_len + sizeof(crc))
	{
		elog(WARNING, "pgraft_kv: %s has the wrong length (%zu bytes, expected %zu)",
			 what, len, sizeof(*hdr) + entries_len + sizeof(crc));
		return PGRAFT_KV_REJECTED;
	}

	INIT_CRC32C(crc);
	COMP_CRC32C(crc, image, len - sizeof(crc));
	FIN_CRC32C(crc);
	memcpy(&image_crc, image + len - sizeof(crc), sizeof(image_crc));
	if (!EQ_CRC32C(crc, image_crc))
	{
		elog(WARNING, "pgraft_kv: checksum mismatch in %s", what);
		return PGRAFT_KV_REJECTED;
	}

	used = malloc(Max(entries_len, 1));
	if (used == NULL)
		return PGRAFT_KV_NO_MEMORY;

	for (i = 0; i < hdr->num_entries; i++)
	{
		pgraft_kv_v1_entry *entry = &used[n];

		memcpy(entry, image + sizeof(*hdr) + sizeof(*entry) * (size_t) i,
			   sizeof(*entry));
		if (memchr(entry->key, '\0', sizeof(entry->key)) == NULL ||
			memchr(entry->value, '\0', sizeof(entry->value)) == NULL ||
			entry->deleted > 1)
			goto corrupt;

		/*
		 * No SQL function of 2.x writes an empty key, and this release refuses
		 * a raft entry that has one, so leave it out here as well.
		 */
		if (!entry->deleted && entry->key[0] != '\0')
			n++;
	}

	qsort(used, n, sizeof(*used), pgraft_kv_v1_entry_cmp);
	for (i = 1; i < n; i++)
	{
		if (strcmp(used[i - 1].key, used[i].key) == 0)
			goto corrupt;
	}

	*entries = used;
	*nentries = n;
	return PGRAFT_KV_OK;

corrupt:
	free(used);
	elog(WARNING, "pgraft_kv: %s is not consistent (at entry %d of %d)",
		 what, i, hdr->num_entries);
	return PGRAFT_KV_REJECTED;
}

const char *
pgraft_kv_v1_type_refusal(const char *type)
{
	if (strcmp(type, "kv_put") == 0 || strcmp(type, "kv_delete") == 0)
		return NULL;
	return "the cluster has no ID yet, and 2.x has no such entry";
}

const char *
pgraft_kv_v1_put_refusal(const char *key, const char *value)
{
	pgraft_kv_counters_t stats;

	if (strlen(key) >= sizeof(((pgraft_kv_v1_entry *) 0)->key))
		return "the key is longer than 2.x accepted";
	if (strlen(value) >= sizeof(((pgraft_kv_v1_entry *) 0)->value))
		return "the value is longer than 2.x accepted";

	/* Only the worker, which is the caller, changes the store. */
	if (pgraft_kv_get_stats(&stats) == 0 &&
		stats.active_entries >= PGRAFT_KV_V1_MAX_ENTRIES &&
		!pgraft_kv_exists(key))
		return "the store held as many keys as 2.x accepted";
	return NULL;
}
