/*-------------------------------------------------------------------------
 *
 * pgraft_version.h
 *      The cluster version
 *
 * One number stands for everything the members share: the raft entries, the
 * messages and what is in a snapshot.  The leader raises it, with a raft
 * entry, once every member supports a higher one, and it never goes down.
 * src/features.go has the versions and decides when; the store holds the
 * version, so that it is saved with the store and part of snapshots.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_VERSION_H
#define PGRAFT_VERSION_H

/*
 * What a cluster runs at before a version has been agreed.  It matches
 * featureOldest in features.go.
 */
#define PGRAFT_CLUSTER_VERSION_OLDEST	1

/* The version the cluster runs at, as far as this node knows.  Any process. */
extern int	pgraft_cluster_version(void);

/*
 * Raise an ERROR unless the cluster runs at a version that has a feature,
 * which "what" names, such as "keys longer than 255 bytes".  For sessions,
 * which have no raft node to ask.
 */
extern void pgraft_version_require(int feature, const char *what);

/* The rest is for the background worker. */

/*
 * End the worker if this build does not support the version found in "what".
 * Does nothing in other processes.
 */
extern void pgraft_version_check(int64 version, const char *what);

/* Give the Go layer the version of the store that was just read. */
extern void pgraft_version_load(void);

/* Apply a cluster_version entry; returns a PGRAFT_KV_* code. */
extern int	pgraft_version_apply(uint64 raft_index, uint64 raft_term,
								 const char *json_data);

#endif							/* PGRAFT_VERSION_H */
