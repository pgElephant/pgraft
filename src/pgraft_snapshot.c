/*-------------------------------------------------------------------------
 *
 * pgraft_snapshot.c
 *      Snapshots of the key/value store in files
 *
 * pgraft.snapshot_export() writes one while the node runs,
 * pgraft.snapshot_verify() checks one, and with pgraft.initial_snapshot set
 * the members of a new cluster start from one.
 *
 * The new cluster has the keys, revisions, leases and history of the old one
 * but not its identity: it needs another pgraft.initial_cluster_token, without
 * which the peers do not talk to each other, and it gets another cluster ID.
 * That is made from the file and pgraft.initial_cluster, so all members come
 * to the same one if they have the same of both.  The rest of the restore is
 * in restore.go.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>

#include "access/htup_details.h"
#include "catalog/pg_authid.h"
#include "common/cryptohash.h"
#include "common/hmac.h"
#include "fmgr.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "port/pg_bswap.h"
#include "storage/fd.h"
#include "utils/acl.h"
#include "utils/builtins.h"
#include "utils/resowner.h"
#include "utils/timestamp.h"

#include "../include/pgraft_guc.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_read.h"
#include "../include/pgraft_snapshot.h"

PG_FUNCTION_INFO_V1(pgraft_snapshot_export_sql);
PG_FUNCTION_INFO_V1(pgraft_snapshot_verify_sql);

StaticAssertDecl(sizeof(pgraft_snapshot_header) == 144,
				 "header of a snapshot file has the wrong size");

/* Iterations of PBKDF2 for token_check, and the most that are accepted */
#define PGRAFT_SNAPSHOT_ITERATIONS		100000
#define PGRAFT_SNAPSHOT_ITERATIONS_MAX	10000000

/* Bytes hashed, read or written between two looks for a cancel request */
#define PGRAFT_SNAPSHOT_CHUNK			((size_t) 8 * 1024 * 1024)

/* A snapshot file that has been read and checked */
typedef struct pgraft_snapshot
{
	pgraft_snapshot_header hdr;
	char	   *image;			/* malloc'd */
	uint8		digest[PG_SHA256_DIGEST_LENGTH];

	int			read_errno;		/* of a failed system call, or 0 */
} pgraft_snapshot;

static void
sha256_start(pg_cryptohash_ctx **ctx)
{
	*ctx = pg_cryptohash_create(PG_SHA256);
	if (*ctx == NULL || pg_cryptohash_init(*ctx) < 0)
		elog(ERROR, "pgraft: could not start a SHA-256 checksum");
}

static void
sha256_add(pg_cryptohash_ctx *ctx, const void *data, size_t len)
{
	const uint8 *p = data;

	while (len > 0)
	{
		size_t		n = Min(len, PGRAFT_SNAPSHOT_CHUNK);

		CHECK_FOR_INTERRUPTS();
		if (pg_cryptohash_update(ctx, p, n) < 0)
			elog(ERROR, "pgraft: could not compute a SHA-256 checksum");
		p += n;
		len -= n;
	}
}

static void
sha256_finish(pg_cryptohash_ctx *ctx, uint8 *digest)
{
	if (pg_cryptohash_final(ctx, digest, PG_SHA256_DIGEST_LENGTH) < 0)
		elog(ERROR, "pgraft: could not compute a SHA-256 checksum");
	pg_cryptohash_free(ctx);
}

static char *
digest_to_hex(const uint8 *digest)
{
	char	   *hex = palloc(PG_SHA256_DIGEST_LENGTH * 2 + 1);
	int			i;

	for (i = 0; i < PG_SHA256_DIGEST_LENGTH; i++)
		snprintf(hex + i * 2, 3, "%02x", digest[i]);
	return hex;
}

/*
 * PBKDF2-HMAC-SHA-256 of a cluster token, one block.  It is slow on purpose:
 * whoever has the file could try tokens with it.
 */
static void
derive_token_check(const char *token, const uint8 *salt, uint32 iterations,
				   uint8 *result)
{
	pg_hmac_ctx *ctx = pg_hmac_create(PG_SHA256);
	uint8		block[PG_SHA256_DIGEST_LENGTH];
	uint32		one = pg_hton32(1);
	uint32		i;
	int			j;

	if (ctx == NULL)
		elog(ERROR, "pgraft: could not start an HMAC");

	for (i = 0; i < iterations; i++)
	{
		if (pg_hmac_init(ctx, (const uint8 *) token, strlen(token)) < 0 ||
			(i == 0 && pg_hmac_update(ctx, salt, PGRAFT_SNAPSHOT_SALT_LEN) < 0) ||
			(i == 0 && pg_hmac_update(ctx, (uint8 *) &one, sizeof(one)) < 0) ||
			(i > 0 && pg_hmac_update(ctx, block, sizeof(block)) < 0) ||
			pg_hmac_final(ctx, block, sizeof(block)) < 0)
			elog(ERROR, "pgraft: could not compute an HMAC");
		if (i == 0)
			memcpy(result, block, sizeof(block));
		else
			for (j = 0; j < PG_SHA256_DIGEST_LENGTH; j++)
				result[j] ^= block[j];
		if (i % 4096 == 0)
			CHECK_FOR_INTERRUPTS();
	}
	pg_hmac_free(ctx);
}

/* Check the path an SQL function was given, and return a palloc'd copy. */
static char *
snapshot_path(text *arg)
{
	char	   *path = text_to_cstring(arg);

	canonicalize_path(path);
	if (!is_absolute_path(path))
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_NAME),
				 errmsg("pgraft: a relative path is not allowed for a snapshot file")));
	/* Room for the suffix of the temporary file */
	if (strlen(path) + 32 >= MAXPGPATH)
		ereport(ERROR,
				(errcode(ERRCODE_NAME_TOO_LONG),
				 errmsg("pgraft: the path of the snapshot file is too long")));
	return path;
}

static void
write_all(int fd, const char *path, const void *data, size_t len)
{
	const char *p = data;

	while (len > 0)
	{
		ssize_t		n;

		CHECK_FOR_INTERRUPTS();
		errno = 0;
		n = write(fd, p, Min(len, PGRAFT_SNAPSHOT_CHUNK));
		if (n < 0 && errno == EINTR)
			continue;
		if (n <= 0)
		{
			/* if write didn't set errno, assume problem is no disk space */
			if (errno == 0)
				errno = ENOSPC;
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: could not write file \"%s\": %m", path)));
		}
		p += n;
		len -= (size_t) n;
	}
}

static void
refuse_existing_file(const char *path)
{
	ereport(ERROR,
			(errcode(ERRCODE_DUPLICATE_FILE),
			 errmsg("pgraft: file \"%s\" already exists", path),
			 errhint("A snapshot never replaces a file. Remove it, or give another name.")));
}

/*
 * Write a snapshot file.  It gets its name only once it is complete and on
 * disk, and never takes the place of another file.
 *
 * rename() would replace a file that somebody created meanwhile, so the name
 * is first taken with an empty file, which fails if there is one.  A crash
 * right then leaves the empty file, which is not a valid snapshot.
 */
static void
write_snapshot_file(const char *path, const pgraft_snapshot_header *hdr,
					const char *image, const uint8 *digest)
{
	char		tmppath[MAXPGPATH];
	volatile bool have_tmp = false;
	volatile bool have_name = false;
	uint32		suffix;

	if (!pg_strong_random(&suffix, sizeof(suffix)))
		elog(ERROR, "pgraft: could not generate a random number");
	snprintf(tmppath, sizeof(tmppath), "%s.tmp.%08x", path, suffix);

	PG_TRY();
	{
		int			fd;

		fd = OpenTransientFilePerm(tmppath, O_WRONLY | O_CREAT | O_EXCL | PG_BINARY,
								   S_IRUSR | S_IWUSR);
		if (fd < 0)
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: could not create file \"%s\": %m", tmppath)));
		have_tmp = true;

		write_all(fd, tmppath, hdr, sizeof(*hdr));
		write_all(fd, tmppath, image, (size_t) hdr->image_len);
		write_all(fd, tmppath, digest, PG_SHA256_DIGEST_LENGTH);

		if (pg_fsync(fd) != 0)
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: could not fsync file \"%s\": %m", tmppath)));
		if (CloseTransientFile(fd) != 0)
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: could not close file \"%s\": %m", tmppath)));

		fd = OpenTransientFilePerm(path, O_WRONLY | O_CREAT | O_EXCL | PG_BINARY,
								   S_IRUSR | S_IWUSR);
		if (fd < 0)
		{
			if (errno == EEXIST)
				refuse_existing_file(path);
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: could not create file \"%s\": %m", path)));
		}
		have_name = true;
		(void) CloseTransientFile(fd);

		/* Also syncs the directory. */
		(void) durable_rename(tmppath, path, ERROR);
	}
	PG_CATCH();
	{
		if (have_tmp)
			(void) unlink(tmppath);
		if (have_name)
			(void) unlink(path);
		PG_RE_THROW();
	}
	PG_END_TRY();
}

/* Read len bytes, or say what went wrong. */
static char *
read_all(int fd, const char *path, void *data, size_t len, int *read_errno)
{
	char	   *p = data;

	while (len > 0)
	{
		ssize_t		n;

		CHECK_FOR_INTERRUPTS();
		n = read(fd, p, Min(len, PGRAFT_SNAPSHOT_CHUNK));
		if (n < 0 && errno == EINTR)
			continue;
		if (n < 0)
		{
			*read_errno = errno;
			return psprintf("could not read file \"%s\": %s", path, strerror(*read_errno));
		}
		if (n == 0)
			return psprintf("the snapshot file \"%s\" is truncated", path);
		p += n;
		len -= (size_t) n;
	}
	return NULL;
}

/* The checks of read_snapshot(), with the file open. */
static char *
read_open_snapshot(int fd, const char *path, pgraft_snapshot *snap)
{
	pgraft_snapshot_header *hdr = &snap->hdr;
	pgraft_kv_image_info_t info;
	pg_cryptohash_ctx *ctx;
	struct stat st;
	uint8		stored[PG_SHA256_DIGEST_LENGTH];
	uint64		size;
	char	   *failed;

	if (fstat(fd, &st) != 0)
	{
		snap->read_errno = errno;
		return psprintf("could not stat file \"%s\": %s", path, strerror(snap->read_errno));
	}
	size = (uint64) st.st_size;

	if (size < sizeof(*hdr))
		return psprintf("\"%s\" is not a pgraft snapshot file, or it is truncated", path);
	failed = read_all(fd, path, hdr, sizeof(*hdr), &snap->read_errno);
	if (failed != NULL)
		return failed;

	if (memcmp(hdr->magic, PGRAFT_SNAPSHOT_MAGIC, sizeof(hdr->magic)) != 0)
		return psprintf("\"%s\" is not a pgraft snapshot file", path);
	if (hdr->byte_order != PGRAFT_SNAPSHOT_BYTE_ORDER)
		return psprintf("the snapshot file \"%s\" was written on a machine with another byte order", path);
	if (hdr->version != PGRAFT_SNAPSHOT_VERSION)
		return psprintf("the snapshot file \"%s\" has format version %u, but this release of pgraft reads version %d",
						path, hdr->version, PGRAFT_SNAPSHOT_VERSION);
	if (hdr->header_size != sizeof(*hdr) ||
		hdr->image_len > PGRAFT_SNAPSHOT_IMAGE_MAX ||
		hdr->token_iterations < 1 ||
		hdr->token_iterations > PGRAFT_SNAPSHOT_ITERATIONS_MAX)
		return psprintf("the header of the snapshot file \"%s\" is damaged", path);
	if (size != sizeof(*hdr) + hdr->image_len + PG_SHA256_DIGEST_LENGTH)
		return psprintf("the snapshot file \"%s\" has the wrong length: " UINT64_FORMAT " bytes instead of " UINT64_FORMAT,
						path, size,
						(uint64) sizeof(*hdr) + hdr->image_len + PG_SHA256_DIGEST_LENGTH);

	snap->image = malloc(Max((size_t) hdr->image_len, 1));
	if (snap->image == NULL)
	{
		snap->read_errno = ENOMEM;
		return psprintf("out of memory reading the snapshot file \"%s\"", path);
	}
	failed = read_all(fd, path, snap->image, (size_t) hdr->image_len, &snap->read_errno);
	if (failed == NULL)
		failed = read_all(fd, path, stored, sizeof(stored), &snap->read_errno);
	if (failed != NULL)
		return failed;

	sha256_start(&ctx);
	sha256_add(ctx, hdr, sizeof(*hdr));
	sha256_add(ctx, snap->image, (size_t) hdr->image_len);
	sha256_finish(ctx, snap->digest);
	if (memcmp(snap->digest, stored, sizeof(stored)) != 0)
		return psprintf("checksum mismatch in the snapshot file \"%s\"", path);

	/* What is wrong with the image has been logged. */
	if (!pgraft_kv_describe_image(snap->image, (size_t) hdr->image_len, path, &info))
		return psprintf("this release of pgraft cannot read the store in the snapshot file \"%s\"", path);
	if (info.cluster_id <= 0 || info.applied_index <= 0 ||
		info.cluster_id != hdr->cluster_id ||
		info.applied_index != hdr->applied_index ||
		info.revision != hdr->revision ||
		info.compact_revision != hdr->compact_revision ||
		info.num_keys != hdr->num_keys ||
		info.num_leases != hdr->num_leases ||
		info.num_events != hdr->num_events)
		return psprintf("the header of the snapshot file \"%s\" does not describe its contents", path);
	return NULL;
}

/*
 * Read a snapshot file and check it from end to end.  Returns NULL, or a
 * palloc'd description of what is wrong.  The caller frees snap->image either
 * way.
 */
static char *
read_snapshot(const char *path, pgraft_snapshot *snap)
{
	struct stat st;
	char	   *failed;
	int			fd;

	/* Opening something else, a pipe for example, could wait forever. */
	if (stat(path, &st) == 0 && !S_ISREG(st.st_mode))
		return psprintf("\"%s\" is not a regular file", path);

	fd = OpenTransientFile(path, O_RDONLY | PG_BINARY);
	if (fd < 0)
	{
		snap->read_errno = errno;
		return psprintf("could not open file \"%s\": %s", path, strerror(snap->read_errno));
	}
	failed = read_open_snapshot(fd, path, snap);
	(void) CloseTransientFile(fd);
	return failed;
}

/*
 * EXPORT - write a snapshot of this node's store to a new file on the server
 * Usage: SELECT * FROM pgraft.snapshot_export('/backup/store.snap');
 *
 * With consistent => true the snapshot has every write that was committed
 * anywhere in the cluster before the call.
 */
Datum
pgraft_snapshot_export_sql(PG_FUNCTION_ARGS)
{
	char	   *path;
	char	   *volatile image = NULL;
	pgraft_snapshot_header hdr;
	uint8		digest[PG_SHA256_DIGEST_LENGTH];
	struct stat st;
	TupleDesc	tupdesc;
	Datum		values[5];
	bool		nulls[5] = {false, false, false, false, false};

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft: return type must be a row type");

	/* As for COPY TO a file: whoever may name one can harm the server. */
	if (!has_privs_of_role(GetUserId(), ROLE_PG_WRITE_SERVER_FILES))
		ereport(ERROR,
				(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
				 errmsg("permission denied to write a snapshot file"),
				 errdetail("Only roles with privileges of the \"%s\" role may write files on the server.",
						   "pg_write_server_files")));

	path = snapshot_path(PG_GETARG_TEXT_PP(0));
	if (lstat(path, &st) == 0)
		refuse_existing_file(path);

	if (PG_GETARG_BOOL(1))
		pgraft_wait_for_consistent_read();

	memset(&hdr, 0, sizeof(hdr));
	memcpy(hdr.magic, PGRAFT_SNAPSHOT_MAGIC, sizeof(hdr.magic));
	hdr.byte_order = PGRAFT_SNAPSHOT_BYTE_ORDER;
	hdr.version = PGRAFT_SNAPSHOT_VERSION;
	hdr.header_size = sizeof(hdr);
	hdr.token_iterations = PGRAFT_SNAPSHOT_ITERATIONS;
	if (!pg_strong_random(hdr.token_salt, sizeof(hdr.token_salt)))
		elog(ERROR, "pgraft: could not generate a random salt");
	derive_token_check(pgraft_guc_initial_cluster_token, hdr.token_salt,
					   hdr.token_iterations, hdr.token_check);

	PG_TRY();
	{
		pgraft_kv_image_info_t info;
		pg_cryptohash_ctx *ctx;
		size_t		len;

		hdr.created_at = GetCurrentTimestamp();
		image = pgraft_kv_export_image(&len);
		if (image == NULL)
			ereport(ERROR,
					(errcode(ERRCODE_OUT_OF_MEMORY),
					 errmsg("pgraft: out of memory copying the key/value store")));
		if (len > PGRAFT_SNAPSHOT_IMAGE_MAX)
			ereport(ERROR,
					(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
					 errmsg("pgraft: the key/value store is too large for a snapshot file"),
					 errdetail("With its history it has %zu bytes; the limit is %zu.",
							   len, PGRAFT_SNAPSHOT_IMAGE_MAX),
					 errhint("pgraft.kv_compact() drops history.")));
		if (!pgraft_kv_describe_image(image, len, "the key/value store", &info))
			elog(ERROR, "pgraft: the copy of the key/value store is not valid");

		/* Without an ID the store may be that of 2.x, with no revisions yet. */
		if (info.cluster_id <= 0 || info.applied_index <= 0)
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft: this node does not know the ID of its cluster yet"),
					 errhint("The first leader makes the ID. Try again once pgraft.get_cluster_id() returns it.")));

		hdr.cluster_id = info.cluster_id;
		hdr.applied_index = info.applied_index;
		hdr.revision = info.revision;
		hdr.compact_revision = info.compact_revision;
		hdr.num_keys = info.num_keys;
		hdr.num_leases = info.num_leases;
		hdr.num_events = info.num_events;
		hdr.image_len = len;

		sha256_start(&ctx);
		sha256_add(ctx, &hdr, sizeof(hdr));
		sha256_add(ctx, image, len);
		sha256_finish(ctx, digest);

		write_snapshot_file(path, &hdr, image, digest);
	}
	PG_FINALLY();
	{
		free(image);
	}
	PG_END_TRY();

	ereport(LOG,
			(errmsg("pgraft: wrote a snapshot of the key/value store to \"%s\": revision " INT64_FORMAT ", " INT64_FORMAT " keys",
					path, hdr.revision, hdr.num_keys)));

	values[0] = Int64GetDatum(hdr.revision);
	values[1] = Int64GetDatum(hdr.num_keys);
	values[2] = Int64GetDatum(hdr.num_leases);
	values[3] = Int64GetDatum((int64) (sizeof(hdr) + hdr.image_len + sizeof(digest)));
	values[4] = CStringGetTextDatum(digest_to_hex(digest));
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

/*
 * VERIFY - check a snapshot file on the server and show what is in it
 * Usage: SELECT * FROM pgraft.snapshot_verify('/backup/store.snap');
 *
 * Raises an ERROR if the file is not a valid snapshot.
 */
Datum
pgraft_snapshot_verify_sql(PG_FUNCTION_ARGS)
{
	pgraft_snapshot snap;
	char	   *path;
	char	   *failed;
	TupleDesc	tupdesc;
	Datum		values[11];
	bool		nulls[11] = {false};

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "pgraft: return type must be a row type");

	if (!has_privs_of_role(GetUserId(), ROLE_PG_READ_SERVER_FILES))
		ereport(ERROR,
				(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
				 errmsg("permission denied to read a snapshot file"),
				 errdetail("Only roles with privileges of the \"%s\" role may read files on the server.",
						   "pg_read_server_files")));

	path = snapshot_path(PG_GETARG_TEXT_PP(0));
	memset(&snap, 0, sizeof(snap));
	PG_TRY();
	{
		failed = read_snapshot(path, &snap);
		if (failed != NULL && snap.read_errno != 0)
		{
			errno = snap.read_errno;
			ereport(ERROR,
					(errcode_for_file_access(),
					 errmsg("pgraft: %s", failed)));
		}
		if (failed != NULL)
			ereport(ERROR,
					(errcode(ERRCODE_DATA_CORRUPTED),
					 errmsg("pgraft: %s", failed)));
	}
	PG_FINALLY();
	{
		free(snap.image);
	}
	PG_END_TRY();

	values[0] = Int32GetDatum((int32) snap.hdr.version);
	values[1] = TimestampTzGetDatum(snap.hdr.created_at);
	values[2] = Int64GetDatum(snap.hdr.cluster_id);
	values[3] = Int64GetDatum(snap.hdr.applied_index);
	values[4] = Int64GetDatum(snap.hdr.revision);
	values[5] = Int64GetDatum(snap.hdr.compact_revision);
	values[6] = Int64GetDatum(snap.hdr.num_keys);
	values[7] = Int64GetDatum(snap.hdr.num_leases);
	values[8] = Int64GetDatum(snap.hdr.num_events);
	values[9] = Int64GetDatum((int64) (sizeof(snap.hdr) + snap.hdr.image_len +
									   PG_SHA256_DIGEST_LENGTH));
	values[10] = CStringGetTextDatum(digest_to_hex(snap.digest));
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}

static int
compare_members(const void *a, const void *b)
{
	return strcmp(((const pgraft_go_cluster_member_t *) a)->name,
				  ((const pgraft_go_cluster_member_t *) b)->name);
}

/*
 * Digest of a snapshot file and of the members that start from it, whatever
 * their order in pgraft.initial_cluster.  The cluster token is not in it: the
 * cluster ID is made from it, which everybody may see.
 */
static void
digest_restored_cluster(const pgraft_go_config_t *config,
						const uint8 *file_digest, uint8 *digest)
{
	static const char label[] = "pgraft restored cluster";
	pgraft_go_cluster_member_t *members;
	pg_cryptohash_ctx *ctx;
	Size		size = config->cluster_member_count * sizeof(*members);
	int			i;

	members = palloc(size);
	memcpy(members, config->cluster_members, size);
	qsort(members, config->cluster_member_count, sizeof(*members), compare_members);

	sha256_start(&ctx);
	sha256_add(ctx, label, sizeof(label));
	sha256_add(ctx, file_digest, PG_SHA256_DIGEST_LENGTH);
	for (i = 0; i < config->cluster_member_count; i++)
	{
		char	   *member = psprintf("%s\n%d\n%s\n%d\n", members[i].name,
									  members[i].member_id, members[i].peer_host,
									  members[i].peer_port);

		sha256_add(ctx, member, strlen(member));
		pfree(member);
	}
	sha256_finish(ctx, digest);
	pfree(members);
}

static void
restore_prepare(pgraft_go_config_t *config)
{
	pgraft_snapshot snap;
	uint8		check[PG_SHA256_DIGEST_LENGTH];
	uint8		digest[PG_SHA256_DIGEST_LENGTH];
	uint64		cluster_id;

	config->restore_file = pgraft_guc_initial_snapshot;

	if (!is_absolute_path(pgraft_guc_initial_snapshot))
	{
		config->restore_error = psprintf("\"%s\" is not an absolute path",
										 pgraft_guc_initial_snapshot);
		return;
	}

	memset(&snap, 0, sizeof(snap));
	config->restore_error = read_snapshot(pgraft_guc_initial_snapshot, &snap);
	if (config->restore_error == NULL)
	{
		derive_token_check(pgraft_guc_initial_cluster_token, snap.hdr.token_salt,
						   snap.hdr.token_iterations, check);
		if (memcmp(check, snap.hdr.token_check, sizeof(check)) == 0)
			config->restore_error =
				pstrdup("pgraft.initial_cluster_token is that of the cluster the snapshot was taken in; "
						"give the new cluster a token of its own, so that members of the two cannot mix");
	}
	if (config->restore_error != NULL)
	{
		free(snap.image);
		return;
	}

	digest_restored_cluster(config, snap.digest, digest);
	memcpy(&cluster_id, digest, sizeof(cluster_id));
	cluster_id = pg_ntoh64(cluster_id) & PG_INT64_MAX;	/* a bigint in SQL */
	if (cluster_id == 0)
		cluster_id = 1;
	pgraft_kv_set_image_cluster_id(snap.image, (size_t) snap.hdr.image_len,
								   (int64_t) cluster_id);

	config->restore_digest = digest_to_hex(digest);
	config->restore_image = snap.image;
	config->restore_image_len = (unsigned long) snap.hdr.image_len;
	config->restore_index = (unsigned long long) snap.hdr.applied_index;
}

/*
 * The worker runs outside transactions and has no resource owner, but the
 * checksums need one if PostgreSQL uses OpenSSL.
 */
void
pgraft_restore_prepare(pgraft_go_config_t *config)
{
	ResourceOwner caller_owner = CurrentResourceOwner;
	ResourceOwner owner;

	if (pgraft_guc_initial_snapshot == NULL || pgraft_guc_initial_snapshot[0] == '\0')
		return;

	owner = ResourceOwnerCreate(caller_owner, "pgraft snapshot file");
	CurrentResourceOwner = owner;
	PG_TRY();
	{
		restore_prepare(config);
	}
	PG_FINALLY();
	{
		CurrentResourceOwner = caller_owner;
		ResourceOwnerRelease(owner, RESOURCE_RELEASE_BEFORE_LOCKS, false, true);
		ResourceOwnerRelease(owner, RESOURCE_RELEASE_LOCKS, false, true);
		ResourceOwnerRelease(owner, RESOURCE_RELEASE_AFTER_LOCKS, false, true);
		ResourceOwnerDelete(owner);
	}
	PG_END_TRY();
}
