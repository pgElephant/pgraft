/*-------------------------------------------------------------------------
 *
 * pgraft_client.h
 *      The background worker's side of the client port
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_CLIENT_H
#define PGRAFT_CLIENT_H

#include "postgres.h"

#include "lib/stringinfo.h"

#include "pgraft_client_go.h"
#include "pgraft_kv.h"

/*
 * Open the client port if one is configured and it is not open yet.  A
 * failure is reported and tried again later; raft runs without it.
 */
extern void pgraft_client_start(void);

/*
 * The descriptor that is readable while requests wait, or PGINVALID_SOCKET if
 * the client port is not open.
 */
extern pgsocket pgraft_client_wake_fd(void);

/* Serve the requests that wait, up to a limit for one call. */
extern void pgraft_client_serve(void);

/*
 * Handlers of requests about the store (pgraft_client_kv.c); see
 * pgraft_client_handler.
 */
extern int	pgraft_client_range(const char *data, size_t len, StringInfo answer);
extern int	pgraft_client_status(const char *data, size_t len, StringInfo answer);
extern int	pgraft_client_check_write(const char *data, size_t len, StringInfo answer);
extern int	pgraft_client_events(const char *data, size_t len, StringInfo answer);
extern int	pgraft_client_lease(const char *data, size_t len, StringInfo answer);
extern int	pgraft_client_leases(const char *data, size_t len, StringInfo answer);

/*
 * Hand the outcome of an applied entry to the request that proposed it, on
 * the node where pgraft_go_client_awaits() says there is one.
 */
extern void pgraft_client_post_outcome(const char *client_id, int status,
									   const char *reason,
									   const pgraft_kv_txn_result_t *result);

#endif							/* PGRAFT_CLIENT_H */
