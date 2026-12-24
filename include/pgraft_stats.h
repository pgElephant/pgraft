/*-------------------------------------------------------------------------
 *
 * pgraft_stats.h
 *      Cumulative raft and replication statistics
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_STATS_H
#define PGRAFT_STATS_H

#include "postgres.h"

#include "pgraft_stats_go.h"

/* Shared memory */
extern Size pgraft_stats_shmem_size(void);
extern void pgraft_stats_init_shared_memory(void);

/*
 * Fetch the Go layer's counters and fold them into the shared totals.
 * Background worker only.
 */
extern void pgraft_stats_collect(void);

/*
 * Count an entry the worker has applied; enqueued_at is when it entered the
 * apply queue, or 0 if that is not known.  Background worker only.
 */
extern void pgraft_stats_count_applied(int64 enqueued_at);

/* Go library call, see pgraft_go.c.  Returns 0 on success. */
extern int	pgraft_go_get_stats(pgraft_go_stats *stats);

#endif							/* PGRAFT_STATS_H */
