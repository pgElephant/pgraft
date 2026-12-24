/*-------------------------------------------------------------------------
 *
 * pgraft_client_go.h
 *      Requests the client server hands to the background worker
 *
 * Included by both the C extension and the cgo preamble of
 * client_export.go, so it must not include postgres.h or use anything but
 * plain C types.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_CLIENT_GO_H
#define PGRAFT_CLIENT_GO_H

/*
 * What the worker is asked to do.  Each kind has a handler in
 * pgraft_client.c and a constant in client_export.go.
 */
#define PGRAFT_CLIENT_REQ_HEALTH	1	/* no payload, no answer: is it alive */

/* Outcome of a request.  Anything but OK comes with a message as answer. */
#define PGRAFT_CLIENT_OK			0
#define PGRAFT_CLIENT_FAILED		1	/* the handler raised an ERROR */
#define PGRAFT_CLIENT_UNKNOWN		2	/* no handler for the kind */

/* One request.  data is malloc'd, followed by a NUL, and the worker frees it. */
typedef struct pgraft_client_request
{
	unsigned long long id;
	int			kind;			/* PGRAFT_CLIENT_REQ_* */
	char	   *data;
	unsigned long data_len;
} pgraft_client_request;

#endif							/* PGRAFT_CLIENT_GO_H */
