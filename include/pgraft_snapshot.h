/*
 * pgraft_snapshot.h
 * Snapshots of the key/value store in files: writing one, checking it, and
 * starting a new cluster from it
 */

#ifndef PGRAFT_SNAPSHOT_H
#define PGRAFT_SNAPSHOT_H

#include "postgres.h"
#include "common/sha2.h"

#include "pgraft_go.h"

/*
 * A snapshot file is this header, an image of the store as kv_store.dat has
 * it (see pgraft_kv.c), and the SHA-256 of both.  Numbers are in the byte
 * order of the machine that wrote it, as in the image; byte_order tells.
 *
 * token_check is derived from the cluster token of the cluster the snapshot
 * was taken in, with PBKDF2-HMAC-SHA-256 and a random salt, so that a cluster
 * that is started from the file can refuse to use the same token again.
 *
 * A change of this struct needs a new PGRAFT_SNAPSHOT_VERSION.
 */
#define PGRAFT_SNAPSHOT_MAGIC		"PGRFTSNP"
#define PGRAFT_SNAPSHOT_VERSION		1
#define PGRAFT_SNAPSHOT_BYTE_ORDER	0x01020304
#define PGRAFT_SNAPSHOT_SALT_LEN	16

typedef struct pgraft_snapshot_header
{
	char		magic[8];
	uint32		byte_order;
	uint32		version;
	uint32		header_size;
	uint32		token_iterations;
	int64		created_at;		/* TimestampTz */
	int64		cluster_id;		/* of the cluster it was taken in */
	int64		applied_index;	/* raft index of the store */
	int64		revision;
	int64		compact_revision;
	int64		num_keys;
	int64		num_leases;
	int64		num_events;
	uint64		image_len;
	uint8		token_salt[PGRAFT_SNAPSHOT_SALT_LEN];
	uint8		token_check[PG_SHA256_DIGEST_LENGTH];
} pgraft_snapshot_header;

/*
 * Largest image a snapshot may have: the raft log, in which it is the first
 * record of a member that starts from it, limits a record to 1 GB.
 */
#define PGRAFT_SNAPSHOT_IMAGE_MAX	((size_t) 1024 * 1024 * 1024 - 64 * 1024)

/*
 * If pgraft.initial_snapshot is set, read the file and fill in the restore_*
 * fields of *config, whose members must have been set.  An error is left in
 * restore_error and not raised: the setting is without effect on a node that
 * started from the file before, and the Go layer finds out about that.
 */
void		pgraft_restore_prepare(pgraft_go_config_t *config);

#endif							/* PGRAFT_SNAPSHOT_H */
