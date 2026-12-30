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
#define PGRAFT_CLIENT_REQ_RANGE		2	/* read a range */
#define PGRAFT_CLIENT_REQ_STATUS	3	/* revision, cluster ID, size */
#define PGRAFT_CLIENT_REQ_CHECK		4	/* may a raft entry be proposed */
#define PGRAFT_CLIENT_REQ_EVENTS	5	/* read changes from the history */
#define PGRAFT_CLIENT_REQ_LEASE		6	/* describe a lease */
#define PGRAFT_CLIENT_REQ_LEASES	7	/* list the leases */

/* Outcome of a request.  Anything but OK comes with a message as answer. */
#define PGRAFT_CLIENT_OK			0
#define PGRAFT_CLIENT_FAILED		1	/* the handler raised an ERROR */
#define PGRAFT_CLIENT_UNKNOWN		2	/* no handler for the kind */
#define PGRAFT_CLIENT_COMPACTED		3	/* a revision that is no longer kept */
#define PGRAFT_CLIENT_FUTURE		4	/* a revision not reached yet */
#define PGRAFT_CLIENT_NO_SPACE		5	/* pgraft.quota_backend_bytes */
#define PGRAFT_CLIENT_NO_ANSWER		6	/* applied, but the outcome is lost */
#define PGRAFT_CLIENT_NO_LEASE		7	/* no such lease */
#define PGRAFT_CLIENT_LEASE_EXISTS	8	/* a grant of a lease there is */
#define PGRAFT_CLIENT_DENIED		9	/* it would touch keys it may not */
#define PGRAFT_CLIENT_LONG_KEY		10	/* a member lacks support for the key */
#define PGRAFT_CLIENT_TOO_LARGE		11	/* the answer; a write was carried out */
#define PGRAFT_CLIENT_AUTH			40	/* plus one of the codes below */

/* Why a change of the users and roles, or a write under them, was refused */
#define PGRAFT_AUTH_CHANGED			1	/* the rights were checked before a change */
#define PGRAFT_AUTH_USER_EXISTS		2
#define PGRAFT_AUTH_NO_USER			3
#define PGRAFT_AUTH_ROLE_EXISTS		4
#define PGRAFT_AUTH_NO_ROLE			5
#define PGRAFT_AUTH_NOT_GRANTED		6	/* the user does not have the role */
#define PGRAFT_AUTH_NO_PERMISSION	7	/* the role has no such permission */
#define PGRAFT_AUTH_NO_ROOT_USER	8
#define PGRAFT_AUTH_NO_ROOT_ROLE	9
#define PGRAFT_AUTH_INVALID			10	/* would leave nobody to manage them */
#define PGRAFT_AUTH_TOO_LARGE		11

/* One request.  data is malloc'd, followed by a NUL, and the worker frees it. */
typedef struct pgraft_client_request
{
	unsigned long long id;
	int			kind;			/* PGRAFT_CLIENT_REQ_* */
	char	   *data;
	unsigned long data_len;
} pgraft_client_request;

/*
 * Values of pgraft.client_api_metrics: who may request GET /metrics.  They
 * match the constants in client_metrics.go.
 */
#define PGRAFT_METRICS_AUTHENTICATED	0
#define PGRAFT_METRICS_PUBLIC			1
#define PGRAFT_METRICS_OFF				2

/*
 * What the worker reports for GET /metrics.  The two counters start with the
 * worker process, as those of the Go layer do.
 */
typedef struct pgraft_client_store_report
{
	long long	size_bytes;		/* what the quota bounds */
	long long	quota_bytes;	/* the limit in force */
	long long	keys;
	long long	leases;
	long long	history_events;
	long long	history_bytes;
	long long	oldest_revision;	/* the history has all changes after it */
	unsigned long long entries_applied;
	unsigned long long apply_time_us;
} pgraft_client_store_report;

#endif							/* PGRAFT_CLIENT_GO_H */
