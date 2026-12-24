/*-------------------------------------------------------------------------
 *
 * pgraft_lease_go.h
 *      Leases, as passed between the C extension and the Go layer
 *
 * Included by both the C extension and the cgo preamble of lease_export.go,
 * so it must not include postgres.h or use anything but plain C types.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_LEASE_GO_H
#define PGRAFT_LEASE_GO_H

/* A lease in the store; see pgraft_kv_lease_t */
typedef struct pgraft_go_lease
{
	long long	lease_id;
	long long	ttl;			/* seconds */
	unsigned long long grant_index;
} pgraft_go_lease;

/* What a backend asks the Go layer about a lease */
#define PGRAFT_LEASE_KEEPALIVE		1	/* start its time to live again */
#define PGRAFT_LEASE_REMAINING		2	/* how much of it is left */

/* Outcome of such a request */
#define PGRAFT_LEASE_OK				0	/* value holds the answer */
#define PGRAFT_LEASE_NOT_LEADER		1	/* this node does not lead, or no longer */
#define PGRAFT_LEASE_UNCONFIRMED	2	/* no majority confirmed it in time */

typedef struct pgraft_lease_request
{
	int			slot;			/* to be handed back with the answer */
	int			op;				/* PGRAFT_LEASE_KEEPALIVE or _REMAINING */
	long long	lease_id;
	int			timeout_ms;
} pgraft_lease_request;

#endif							/* PGRAFT_LEASE_GO_H */
