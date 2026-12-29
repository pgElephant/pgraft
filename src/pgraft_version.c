/*-------------------------------------------------------------------------
 *
 * pgraft_version.c
 *      The cluster version
 *
 * See pgraft_version.h, and src/features.go for how the version is agreed.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "fmgr.h"
#include "miscadmin.h"

#include "../include/pgraft_go.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_version.h"

PG_FUNCTION_INFO_V1(pgraft_get_cluster_version);

int
pgraft_cluster_version(void)
{
	return Max(pgraft_kv_get_cluster_version(), PGRAFT_CLUSTER_VERSION_OLDEST);
}

void
pgraft_version_require(int feature, const char *what)
{
	int			version = pgraft_cluster_version();

	if (version >= feature)
		return;

	ereport(ERROR,
			(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
			 errmsg("pgraft: not every member of the cluster is known to support %s", what),
			 errdetail("This needs cluster version %d, and the cluster runs at version %d.",
					   feature, version),
			 errhint("The version goes up by itself once every member runs a release that supports it and is connected to the leader, where pgraft.peer_stats shows what each member supports."),
			 errhidestmt(true)));	/* it may have a password in it */
}

/*
 * Hand a version to the Go layer.  If the build does not support it, the
 * worker ends here, before anything has been changed: going on would skip or
 * lose what the build does not know.  The postmaster starts it again after
 * pgraft.worker_restart_delay, with the same result until a release that
 * supports the version is installed.
 */
static void
pgraft_version_accept(int64 version, const char *what)
{
	int			oldest = 0;
	int			latest = 0;

	if (version >= 0 && version <= PG_INT32_MAX &&
		pgraft_go_set_cluster_version((int) version, &oldest, &latest) == 0)
		return;

	ereport(FATAL,
			(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
			 errmsg("pgraft: %s has cluster version " INT64_FORMAT ", which this release of pgraft does not support",
					what, version),
			 errdetail("It supports cluster versions %d to %d.", oldest, latest),
			 errhint("Install the release of pgraft that the other members run. A cluster cannot go back to an earlier version.")));
}

void
pgraft_version_check(int64 version, const char *what)
{
	int			oldest;
	int			latest;

	/*
	 * The saved store is read before the Go library is loaded, possibly by
	 * another process; pgraft_version_load() has the check for that.
	 */
	if (version == 0 || MyBackendType != B_BG_WORKER || !pgraft_go_is_loaded())
		return;

	/* The version itself takes effect only with the image. */
	(void) pgraft_go_set_cluster_version(0, &oldest, &latest);
	if (version < oldest || version > latest)
		pgraft_version_accept(version, what);
}

void
pgraft_version_load(void)
{
	pgraft_version_accept(pgraft_kv_get_cluster_version(), "the key/value store");
}

int
pgraft_version_apply(uint64 raft_index, uint64 raft_term, const char *json_data)
{
	int64_t		version;
	int64_t		term;
	int			previous = pgraft_cluster_version();
	char		what[64];

	if (!pgraft_json_get_int64_field(json_data, "version", &version) ||
		!pgraft_json_get_int64_field(json_data, "term", &term) ||
		version <= 0 || version > PG_INT32_MAX)
		return PGRAFT_KV_REJECTED;

	/*
	 * The leader of another term made this entry for a cluster it no longer
	 * leads.  Every node passes over it alike.
	 */
	if ((uint64) term != raft_term)
		return pgraft_kv_advance_applied_index((int64_t) raft_index);

	snprintf(what, sizeof(what), "raft entry " UINT64_FORMAT, raft_index);
	pgraft_version_accept(version, what);
	if (version > previous)
		elog(LOG, "pgraft: the cluster now runs at cluster version %d", (int) version);
	return pgraft_kv_set_cluster_version((int) version, (int64_t) raft_index);
}

/*
 * pgraft.get_cluster_version()
 */
Datum
pgraft_get_cluster_version(PG_FUNCTION_ARGS)
{
	PG_RETURN_INT32(pgraft_cluster_version());
}
