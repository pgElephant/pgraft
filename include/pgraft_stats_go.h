/*-------------------------------------------------------------------------
 *
 * pgraft_stats_go.h
 *      Statistics the Go layer reports to the background worker
 *
 * Included by both the C extension and the cgo preamble of pgraft_go.go, so
 * it must not include postgres.h or use anything but plain C types.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_STATS_GO_H
#define PGRAFT_STATS_GO_H

/* Peers reported at most; matches PGRAFT_MAX_NODES. */
#define PGRAFT_STATS_MAX_PEERS 64

/* Replication state of a peer, as raft's progress tracker names it. */
#define PGRAFT_PEER_STATE_PROBE		0
#define PGRAFT_PEER_STATE_REPLICATE	1
#define PGRAFT_PEER_STATE_SNAPSHOT	2

/* How the leader sees one other member. */
typedef struct pgraft_go_peer_stats
{
	unsigned long long node_id;
	unsigned long long match_index; /* highest entry known to be on the peer */
	unsigned long long next_index;	/* next entry to send to it */
	long long	last_contact_ms;	/* since its last message; -1 if never */
	int			state;			/* PGRAFT_PEER_STATE_* */
	int			active;			/* heard from within an election timeout */
	int			is_learner;
	int			oldest_version; /* cluster versions it supports, as of its */
	int			latest_version; /* last handshake; 0 if there was none */
} pgraft_go_peer_stats;

/*
 * Counters since the Go layer started, and the peers as of this call.  The
 * worker turns the counters into totals that outlive its own restarts.
 */
typedef struct pgraft_go_stats
{
	unsigned long long proposals;
	unsigned long long proposals_failed;
	unsigned long long entries_committed;
	unsigned long long leader_changes;
	unsigned long long elections;
	unsigned long long snapshots_sent;
	unsigned long long snapshots_received;
	unsigned long long peer_send_failures;
	unsigned long long commits_timed;
	unsigned long long commit_time_us;
	unsigned long long messages;	/* sent to and received from peers */
	unsigned long long heartbeats_sent;

	unsigned long long last_index;	/* last entry in this node's raft log */
	int			is_leader;
	int			num_peers;		/* entries used in peers[]; leader only */
	pgraft_go_peer_stats peers[PGRAFT_STATS_MAX_PEERS];
} pgraft_go_stats;

#endif							/* PGRAFT_STATS_GO_H */
