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

#endif							/* PGRAFT_CLIENT_H */
