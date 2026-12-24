/*-------------------------------------------------------------------------
 *
 * pgraft_sql.c
 *      SQL interface functions for pgraft
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include <arpa/inet.h>

#include "fmgr.h"
#include "utils/elog.h"
#include "utils/builtins.h"
#include "access/htup_details.h"
#include "access/tupdesc.h"
#include "funcapi.h"
#include "utils/typcache.h"
#include "utils/tuplestore.h"
#include "utils/guc.h"
#include "miscadmin.h"
#include "storage/spin.h"
#include "storage/latch.h"
#include "utils/timestamp.h"
#include "common/cryptohash.h"
#include "common/sha2.h"

#include "../include/pgraft.h"
#include "../include/pgraft_sql.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_state.h"
#include "../include/pgraft_log.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_json.h"

/* Function info macros for core functions */
PG_FUNCTION_INFO_V1(pgraft_init);
PG_FUNCTION_INFO_V1(pgraft_init_guc);
PG_FUNCTION_INFO_V1(pgraft_add_node);
PG_FUNCTION_INFO_V1(pgraft_remove_node);
PG_FUNCTION_INFO_V1(pgraft_member_id);
PG_FUNCTION_INFO_V1(pgraft_transfer_leadership);
PG_FUNCTION_INFO_V1(pgraft_add_learner);
PG_FUNCTION_INFO_V1(pgraft_promote_learner);
PG_FUNCTION_INFO_V1(pgraft_get_cluster_status_table);
PG_FUNCTION_INFO_V1(pgraft_get_nodes_table);
PG_FUNCTION_INFO_V1(pgraft_get_leader);
PG_FUNCTION_INFO_V1(pgraft_get_term);
PG_FUNCTION_INFO_V1(pgraft_is_leader);
PG_FUNCTION_INFO_V1(pgraft_get_worker_state);
PG_FUNCTION_INFO_V1(pgraft_get_queue_status);
PG_FUNCTION_INFO_V1(pgraft_get_command_status_sql);
PG_FUNCTION_INFO_V1(pgraft_get_apply_queue_stats);
PG_FUNCTION_INFO_V1(pgraft_get_version);

/* Function info macros for log functions */
PG_FUNCTION_INFO_V1(pgraft_log_append);
PG_FUNCTION_INFO_V1(pgraft_log_commit);
PG_FUNCTION_INFO_V1(pgraft_log_apply);
PG_FUNCTION_INFO_V1(pgraft_log_get_entry_sql);
PG_FUNCTION_INFO_V1(pgraft_log_get_stats_table);
PG_FUNCTION_INFO_V1(pgraft_log_get_replication_status_table);

/* Background worker functions - removed as they are now handled automatically */
PG_FUNCTION_INFO_V1(pgraft_log_sync_with_leader_sql);

/* New function to get nodes from Go Raft layer (works on replicas) */
PG_FUNCTION_INFO_V1(pgraft_get_nodes_from_raft);



/*
 * Internal function to initialize raft from GUCs (callable from worker or SQL)
 */
int
pgraft_init_from_gucs(void)
{
	pgraft_go_config_t config;
	pgraft_cluster_member_t *cluster_members = NULL;
	pgraft_go_cluster_member_t *go_members = NULL;
	int			cluster_member_count = 0;
	char	   *cluster_id;
	int			result;
	int			i;
	
	/*
	 * Raft runs only in the pgraft background worker.  A raft node started
	 * anywhere else would share the worker's member name, node ID, data
	 * directory and peer port, giving the cluster two voters with one
	 * identity.  pgraft_go_is_initialized() below cannot catch that, because
	 * it only knows about the Go library loaded into the calling process.
	 */
	if (MyBackendType != B_BG_WORKER)
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("pgraft: raft can only be initialized by the pgraft background worker")));

	elog(LOG, "pgraft_init_from_gucs: initializing raft with etcd-style configuration");

	/* Check if already initialized in this process */
	if (pgraft_go_is_initialized())
	{
		elog(LOG, "pgraft_init_from_gucs: raft already initialized, skipping");
		return 0;
	}
	
	/* Initialize config structure */
	memset(&config, 0, sizeof(pgraft_go_config_t));
	
	/* Get basic configuration from etcd-compatible GUCs */
	config.name = pgraft_guc_name;
	config.initial_cluster_state = (strcmp(pgraft_guc_initial_cluster_state, "new") == 0) ? 1 : 0;
	config.force_new_cluster = pgraft_guc_force_new_cluster ? 1 : 0;
	
	/* A placeholder: the Go layer works out the member ID, see resolveIdentity(). */
	config.node_id = 1;
	
	/* Parse pgraft_guc_initial_cluster into structured array */
	elog(INFO, "pgraft_init: parsing pgraft_guc_initial_cluster='%s', pgraft_guc_name='%s'", 
		 pgraft_guc_initial_cluster ? pgraft_guc_initial_cluster : "(null)", 
		 pgraft_guc_name ? pgraft_guc_name : "(null)");
	
	pgraft_parse_initial_cluster(pgraft_guc_initial_cluster, &cluster_members, &cluster_member_count);
	
	if (cluster_member_count == 0)
	{
		elog(ERROR, "pgraft: no cluster members found in pgraft_guc_initial_cluster");
		return -1;
	}
	
	/* Convert to Go cluster member structure with parsed host/port */
	go_members = (pgraft_go_cluster_member_t *) palloc(cluster_member_count * sizeof(pgraft_go_cluster_member_t));
	
	for (i = 0; i < cluster_member_count; i++)
	{
		go_members[i].name = cluster_members[i].name;
		go_members[i].member_id = cluster_members[i].id;
		
		/* Parse peer URL into host and port */
		if (!pgraft_parse_url(cluster_members[i].peer_url, &go_members[i].peer_host, &go_members[i].peer_port))
		{
			elog(ERROR, "pgraft: failed to parse peer URL for member '%s' in pgraft.initial_cluster: %s (expected http://host:port or https://host:port)",
				 cluster_members[i].name, cluster_members[i].peer_url);
		}
		
		elog(INFO, "pgraft_init: cluster member %d: %s -> %s:%d", 
			 i + 1, go_members[i].name, go_members[i].peer_host, go_members[i].peer_port);
	}
	
	config.cluster_members = go_members;
	config.cluster_member_count = cluster_member_count;
	
	/* Parse pgraft_guc_listen_peer_urls into host/port */
	if (!pgraft_parse_url(pgraft_guc_listen_peer_urls, &config.listen_peer_host, &config.listen_peer_port))
	{
		elog(ERROR, "pgraft: failed to parse pgraft_guc_listen_peer_urls: %s", pgraft_guc_listen_peer_urls);
		return -1;
	}
	
	config.listen_client_urls = pgraft_guc_listen_client_urls;
	config.advertise_client_urls = pgraft_guc_advertise_client_urls;
	config.client_api_cert_file = pgraft_guc_client_api_cert_file;
	config.client_api_key_file = pgraft_guc_client_api_key_file;
	config.client_api_trusted_ca_file = pgraft_guc_client_api_trusted_ca_file;
	config.client_api_cert_auth = pgraft_guc_client_api_cert_auth ? 1 : 0;
	config.client_api_password_file = pgraft_guc_client_api_password_file;
	config.client_api_max_connections = pgraft_guc_client_api_max_connections;
	config.client_api_request_timeout = pgraft_guc_client_api_request_timeout;
	
	config.election_timeout = pgraft_guc_election_timeout;
	config.heartbeat_interval = pgraft_guc_heartbeat_interval;
	config.tick_interval = pgraft_guc_tick_interval;
	config.snapshot_interval = pgraft_guc_snapshot_count;
	config.quota_backend_bytes = pgraft_guc_quota_backend_bytes;
	config.max_request_bytes = pgraft_guc_max_request_bytes;
	
	config.client_cert_auth = pgraft_guc_client_cert_auth ? 1 : 0;
	config.trusted_ca_file = pgraft_guc_trusted_ca_file;
	config.cert_file = pgraft_guc_cert_file;
	config.key_file = pgraft_guc_key_file;
	config.client_cert_file = pgraft_guc_client_cert_file;
	config.client_key_file = pgraft_guc_client_key_file;
	config.peer_trusted_ca_file = pgraft_guc_peer_trusted_ca_file;
	config.peer_cert_file = pgraft_guc_peer_cert_file;
	config.peer_key_file = pgraft_guc_peer_key_file;
	config.peer_client_cert_auth = pgraft_guc_peer_client_cert_auth ? 1 : 0;
	
	/* Use etcd-compatible GUC variables */
	cluster_id = pgraft_guc_initial_cluster_token;
	if (!cluster_id || strlen(cluster_id) == 0) {
		elog(ERROR, "pgraft: pgraft_guc_initial_cluster_token must be set");
		return -1;
	}
	config.cluster_id = cluster_id;
	
	/* There is no fallback directory: raft state is never put in /tmp. */
	(void) pgraft_check_data_dir(ERROR);
	config.data_dir = pgraft_guc_data_dir;
	
	/* Validate that we have parsed peer URLs */
	if (!config.listen_peer_host || strlen(config.listen_peer_host) == 0)
	{
		elog(ERROR, "pgraft: pgraft_guc_listen_peer_urls must be set and valid");
		return -1;
	}
	
	if (config.listen_peer_port < 1024 || config.listen_peer_port > 65535)
	{
		elog(ERROR, "pgraft: pgraft_guc_listen_peer_urls port must be between 1024 and 65535 (got %d)", config.listen_peer_port);
		return -1;
	}
	
	/* For backward compatibility, also set address and port from parsed peer URL */
	config.address = config.listen_peer_host;
	config.port = config.listen_peer_port;
	
	pgraft_validate_configuration();
	
	if (!pgraft_go_is_loaded())
	{
		if (pgraft_go_load_library() != 0)
		{
			elog(ERROR, "pgraft: failed to load Go library");
			return -1;
		}
	}
	
	result = pgraft_go_init_with_config(&config);
	if (result != 0)
	{
		elog(ERROR, "pgraft: failed to initialize raft node");
		return -1;
	}
	
	result = pgraft_go_start();
	if (result != 0)
	{
		elog(ERROR, "pgraft: failed to start raft node");
		return -1;
	}
	
	result = pgraft_go_start_network_server(config.port);
	if (result != 0)
	{
		/*
		 * Without the listener this node would run without hearing from the
		 * members that connect to it.  Give up, so that the worker shows as
		 * stopped; the postmaster starts it again after a while, which tries
		 * the port again.
		 */
		ereport(ERROR,
				(errmsg("pgraft: could not listen for peers on %s:%d",
						config.listen_peer_host, config.listen_peer_port),
				 errdetail("The message before this one gives the reason."),
				 errhint("Check pgraft.listen_peer_urls, and whether another program uses the port.")));
	}
	
    return 0;
}

/*
 * pgraft.init()
 *
 * Kept for compatibility only.  Raft is started by the pgraft background
 * worker from the pgraft.* settings as soon as the server starts; there is
 * nothing for a SQL session to initialize, and it must not try: a raft node
 * started in this process would join the cluster as a second member with the
 * worker's identity.  So this only reports whether the worker has brought
 * raft up on this node.
 */
Datum
pgraft_init(PG_FUNCTION_ARGS)
{
	pgraft_worker_state_t *worker_state;
	pgraft_cluster_t *cluster;
	bool		running;
	bool		initialized;

	worker_state = pgraft_worker_get_state();
	cluster = pgraft_core_get_shared_memory();

	running = (worker_state->status == WORKER_STATUS_RUNNING);

	SpinLockAcquire(&cluster->mutex);
	initialized = cluster->initialized;
	SpinLockRelease(&cluster->mutex);

	if (running && initialized)
		PG_RETURN_BOOL(true);

	ereport(NOTICE,
			(errmsg("pgraft: raft has not been initialized by the background worker yet"),
			 errhint("Raft is started automatically by the pgraft background worker; "
					 "check pgraft.get_worker_state() and the server log.")));
	PG_RETURN_BOOL(false);
}

/*
 * Older entry point for pgraft.init(); behaves exactly the same and never
 * starts raft in the calling process.
 */
Datum
pgraft_init_guc(PG_FUNCTION_ARGS)
{
	return pgraft_init(fcinfo);
}

typedef enum
{
	MEMBERSHIP_APPLIED,
	MEMBERSHIP_FAILED,
	MEMBERSHIP_UNKNOWN
} membership_outcome;

/*
 * Hand a membership change to the background worker, which alone runs raft,
 * and wait until it reports the outcome.  Raises ERROR if this node is not
 * the leader, the command cannot be queued or the change is refused.
 */
static membership_outcome
pgraft_run_membership_change(COMMAND_TYPE type, int node_id,
							 const char *address, int port)
{
	static uint64 call_counter = 0;
	char		client_id[64];
	pgraft_command_t cmd;

	if (!pgraft_core_is_leader())
	{
		int64_t		leader_id = pgraft_core_get_leader_id();

		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft: membership changes are only allowed on the leader node"),
				 leader_id > 0 ?
				 errdetail("The current leader is node %lld.", (long long) leader_id) :
				 errdetail("No leader is known yet.")));
	}

	snprintf(client_id, sizeof(client_id), "pg_%d_m" UINT64_FORMAT,
			 MyProcPid, ++call_counter);

	if (!pgraft_queue_command(type, node_id, address, port, NULL, client_id))
		ereport(ERROR,
				(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
				 errmsg("pgraft: could not queue the membership change"),
				 errhint("The command queue is full; try again later.")));

	switch (pgraft_wait_for_command(client_id,
									pgraft_wait_event_membership_change(),
									&cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			return MEMBERSHIP_APPLIED;
		case PGRAFT_WAIT_FAILED:
			if (cmd.refused)
				ereport(ERROR,
						(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
						 errmsg("pgraft: %s", cmd.error_message),
						 errhint("Add another voting member, or promote a learner, before removing this one.")));
			ereport(WARNING,
					(errmsg("pgraft: %s", cmd.error_message),
					 errhint("See the server log for the reason.")));
			return MEMBERSHIP_FAILED;
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft: membership change for node %d was not confirmed within %d ms",
					node_id, pgraft_write_timeout),
			 errdetail("It may still take effect later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	return MEMBERSHIP_UNKNOWN;
}

/* The longest host name DNS allows */
#define PGRAFT_MAX_HOST_LEN	253

/*
 * Whether name can be a host name: labels of up to 63 letters, digits,
 * hyphens and underscores, separated by dots.  Digits and dots alone have to
 * make an IPv4 address.
 */
static bool
pgraft_valid_host_name(const char *name)
{
	const char *p;
	int			label_len = 0;
	struct in_addr v4;

	if (strspn(name, "0123456789.") == strlen(name))
		return inet_pton(AF_INET, name, &v4) == 1;

	for (p = name; *p != '\0'; p++)
	{
		if (*p == '.')
		{
			if (label_len == 0 || p[-1] == '-')
				return false;
			label_len = 0;
			continue;
		}
		if (!((*p >= 'a' && *p <= 'z') || (*p >= 'A' && *p <= 'Z') ||
			  (*p >= '0' && *p <= '9') || *p == '_' ||
			  (*p == '-' && label_len > 0)))
			return false;
		if (++label_len > 63)
			return false;
	}
	return p[-1] != '-';
}

/*
 * Check the address of a new member, and return it in the form in which the
 * member list shows it: an IPv6 address is in brackets, so that address and
 * port can be joined with a colon.  Raises ERROR if it is neither a host
 * name nor an IP address; a member at such an address could never be reached.
 */
static char *
pgraft_check_member_address(const char *address)
{
	size_t		len = strlen(address);
	char	   *host;
	char	   *zone;
	struct in6_addr v6;

	if (len == 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: address cannot be empty")));
	if (len > PGRAFT_MAX_HOST_LEN)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: address is too long")));

	if (pgraft_valid_host_name(address))
		return pstrdup(address);

	if (address[0] == '[' && address[len - 1] == ']')
		host = pnstrdup(address + 1, len - 2);
	else
		host = pstrdup(address);

	/* A link-local address may name its interface, as in fe80::1%eth0. */
	zone = strchr(host, '%');
	if (zone != NULL)
		*zone++ = '\0';

	if (inet_pton(AF_INET6, host, &v6) != 1 ||
		(zone != NULL && (zone[0] == '\0' || !pgraft_valid_host_name(zone))))
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid address \"%s\"", address),
				 errhint("Give a host name or an IP address, without a URL scheme or a port.")));

	if (zone != NULL)
		return psprintf("[%s%%%s]", host, zone);
	return psprintf("[%s]", host);
}

/*
 * Add a node to the cluster as a voter (COMMAND_ADD_NODE) or as a learner
 * (COMMAND_ADD_LEARNER).  Must be run on the leader; the change reaches
 * every other node through the raft log.  Returns true once the change has
 * been applied, false if it failed, and NULL if no outcome was reported in
 * time.
 */
static Datum
pgraft_add_member(FunctionCallInfo fcinfo, COMMAND_TYPE type)
{
	int32		node_id;
	char	   *address;
	int32		port;
	membership_outcome outcome;

	/* Declared STRICT; guard anyway in case of an older declaration. */
	if (PG_ARGISNULL(0) || PG_ARGISNULL(1) || PG_ARGISNULL(2))
		PG_RETURN_NULL();

	node_id = PG_GETARG_INT32(0);
	address = text_to_cstring(PG_GETARG_TEXT_PP(1));
	port = PG_GETARG_INT32(2);

	if (node_id < 1)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid node_id %d, must be at least 1", node_id)));
	address = pgraft_check_member_address(address);
	if (port < 1024 || port > 65535)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid port %d, must be between 1024 and 65535", port)));

	/*
	 * The member list in shared memory, and so everything that reports the
	 * members, has room for PGRAFT_MAX_NODES.  A member that is already
	 * there is let through, so that a retried call still gets its answer.
	 */
	{
		pgraft_cluster_t *cluster = palloc(sizeof(pgraft_cluster_t));
		bool		known = false;
		int			i;

		if (pgraft_core_get_cluster_state(cluster) == 0)
		{
			for (i = 0; i < cluster->num_nodes && i < PGRAFT_MAX_NODES; i++)
			{
				if (cluster->nodes[i].id == node_id)
					known = true;
			}
			if (!known && cluster->num_nodes >= PGRAFT_MAX_NODES)
				ereport(ERROR,
						(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
						 errmsg("pgraft: cannot add node %d, the cluster already has the maximum of %d members",
								node_id, PGRAFT_MAX_NODES)));
		}
		pfree(cluster);
	}

	outcome = pgraft_run_membership_change(type, node_id, address, port);
	pfree(address);

	if (outcome == MEMBERSHIP_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == MEMBERSHIP_APPLIED);
}

Datum
pgraft_add_node(PG_FUNCTION_ARGS)
{
	return pgraft_add_member(fcinfo, COMMAND_ADD_NODE);
}

/*
 * Add a node that receives the log but does not vote, so it does not count
 * towards the quorum while it catches up.  Same rules and results as
 * add_node().
 */
Datum
pgraft_add_learner(PG_FUNCTION_ARGS)
{
	return pgraft_add_member(fcinfo, COMMAND_ADD_LEARNER);
}

/*
 * Turn a learner into a voter.  Same rules and results as add_node(); false,
 * with a warning, while the learner has not caught up with the leader.
 */
Datum
pgraft_promote_learner(PG_FUNCTION_ARGS)
{
	int32		node_id;
	membership_outcome outcome;

	if (PG_ARGISNULL(0))
		PG_RETURN_NULL();

	node_id = PG_GETARG_INT32(0);
	if (node_id < 1)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid node_id %d, must be at least 1", node_id)));

	outcome = pgraft_run_membership_change(COMMAND_PROMOTE_LEARNER, node_id, NULL, 0);

	if (outcome == MEMBERSHIP_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == MEMBERSHIP_APPLIED);
}

/*
 * Remove a node from the cluster.  Same rules and results as add_node().
 * Raises ERROR for the only voting member, which a cluster cannot do without.
 */
Datum
pgraft_remove_node(PG_FUNCTION_ARGS)
{
	int32		node_id;
	membership_outcome outcome;

	if (PG_ARGISNULL(0))
		PG_RETURN_NULL();

	node_id = PG_GETARG_INT32(0);
	if (node_id < 1)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid node_id %d, must be at least 1", node_id)));

	outcome = pgraft_run_membership_change(COMMAND_REMOVE_NODE, node_id, NULL, 0);

	if (outcome == MEMBERSHIP_UNKNOWN)
		PG_RETURN_NULL();
	PG_RETURN_BOOL(outcome == MEMBERSHIP_APPLIED);
}

/*
 * The member ID that a member takes from its name when pgraft.initial_cluster
 * gives it no explicit one.  This must compute what derivedMemberID() in the
 * Go layer does: the first four bytes of a SHA-256 over a fixed prefix and
 * the name, with the top bits forced into the range kept for derived IDs.
 */
Datum
pgraft_member_id(PG_FUNCTION_ARGS)
{
	static const char prefix[] = "pgraft member";	/* hashed with its NUL */
	text	   *name;
	pg_cryptohash_ctx *ctx;
	uint8		digest[PG_SHA256_DIGEST_LENGTH];
	uint32		hash;

	if (PG_ARGISNULL(0))
		PG_RETURN_NULL();

	name = PG_GETARG_TEXT_PP(0);
	if (VARSIZE_ANY_EXHDR(name) == 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: member name cannot be empty")));

	ctx = pg_cryptohash_create(PG_SHA256);
	if (ctx == NULL ||
		pg_cryptohash_init(ctx) < 0 ||
		pg_cryptohash_update(ctx, (const uint8 *) prefix, sizeof(prefix)) < 0 ||
		pg_cryptohash_update(ctx, (const uint8 *) VARDATA_ANY(name),
							 VARSIZE_ANY_EXHDR(name)) < 0 ||
		pg_cryptohash_final(ctx, digest, sizeof(digest)) < 0)
		elog(ERROR, "pgraft: could not compute the member ID");
	pg_cryptohash_free(ctx);

	hash = ((uint32) digest[0] << 24) | ((uint32) digest[1] << 16) |
		((uint32) digest[2] << 8) | (uint32) digest[3];

	PG_RETURN_INT32((int32) (PGRAFT_DERIVED_ID_BASE |
							 (hash & (PGRAFT_DERIVED_ID_BASE - 1))));
}

/*
 * How long transfer_leadership() waits for the background worker to report
 * the outcome.  raft gives up on a transfer after one election timeout, so
 * the worker normally answers well within this.
 */
#define PGRAFT_TRANSFER_WAIT_TIMEOUT_MS		30000
#define PGRAFT_TRANSFER_WAIT_POLL_MS		20

/*
 * Hand leadership to another voting member: the one named, or with no
 * argument the follower whose log is the most up to date.  Must be run on
 * the leader.  Returns the new leader's ID once that node has taken over,
 * raises an error if the transfer is refused or fails, and returns NULL if
 * no outcome was reported in time.
 */
Datum
pgraft_transfer_leadership(PG_FUNCTION_ARGS)
{
	static uint64 call_counter = 0;
	int32		node_id = 0;
	char		client_id[64];
	pgraft_command_t cmd;
	TimestampTz deadline;

	if (PG_NARGS() > 0)
	{
		/* Declared STRICT; guard anyway. */
		if (PG_ARGISNULL(0))
			PG_RETURN_NULL();

		node_id = PG_GETARG_INT32(0);
		if (node_id < 1)
			ereport(ERROR,
					(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
					 errmsg("pgraft: invalid node_id %d, must be at least 1", node_id)));
	}

	if (!pgraft_core_is_leader())
	{
		int64_t		leader_id = pgraft_core_get_leader_id();

		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("pgraft: leadership can only be transferred from the leader node"),
				 leader_id > 0 ?
				 errdetail("The current leader is node %lld.", (long long) leader_id) :
				 errdetail("No leader is known yet.")));
	}

	snprintf(client_id, sizeof(client_id), "pg_%d_t" UINT64_FORMAT,
			 MyProcPid, ++call_counter);

	if (!pgraft_queue_command(COMMAND_TRANSFER_LEADERSHIP, node_id, NULL, 0,
							  NULL, client_id))
		ereport(ERROR,
				(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
				 errmsg("pgraft: could not queue the leadership transfer"),
				 errhint("The command queue is full; try again later.")));

	deadline = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
										   PGRAFT_TRANSFER_WAIT_TIMEOUT_MS);
	for (;;)
	{
		CHECK_FOR_INTERRUPTS();

		if (pgraft_find_command_by_client_id(client_id, &cmd))
		{
			if (cmd.status == COMMAND_STATUS_APPLIED)
				PG_RETURN_INT32(cmd.node_id);
			if (cmd.status == COMMAND_STATUS_FAILED)
				ereport(ERROR,
						(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
						 errmsg("pgraft: %s", cmd.error_message)));
		}

		if (GetCurrentTimestamp() >= deadline)
		{
			ereport(WARNING,
					(errmsg("pgraft: leadership transfer was not confirmed within %d ms",
							PGRAFT_TRANSFER_WAIT_TIMEOUT_MS),
					 errdetail("It may still take effect later."),
					 errhint("Check pgraft.get_leader(), and pgraft.command_status for client_id \"%s\".",
							 client_id)));
			PG_RETURN_NULL();
		}

		(void) WaitLatch(MyLatch,
						 WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
						 PGRAFT_TRANSFER_WAIT_POLL_MS,
						 pgraft_wait_event_leadership_transfer());
		ResetLatch(MyLatch);
	}
}


/*
 * Get cluster status as table with individual columns
 */
Datum
pgraft_get_cluster_status_table(PG_FUNCTION_ARGS)
{
    pgraft_cluster_t cluster;
    TupleDesc	tupdesc;
    Datum		values[8];
    bool		nulls[8];
    HeapTuple	tuple;
    
    if (pgraft_core_get_cluster_state(&cluster) != 0) {
        elog(ERROR, "pgraft: failed to get cluster state");
        PG_RETURN_NULL();
    }
    
    /* Build tuple descriptor */
    if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pgraft: return type must be a row type");
    
    /* Prepare values */
    values[0] = Int32GetDatum(cluster.node_id);
    values[1] = Int64GetDatum(cluster.current_term);
    values[2] = Int64GetDatum(cluster.leader_id);
    values[3] = CStringGetTextDatum(cluster.state);
    values[4] = Int32GetDatum(cluster.num_nodes);
    values[5] = Int64GetDatum(cluster.messages_processed);
    values[6] = Int64GetDatum(cluster.heartbeats_sent);
    values[7] = Int64GetDatum(cluster.elections_triggered);
    
    /* Set nulls */
    memset(nulls, 0, sizeof(nulls));
    
    /* Build and return tuple */
    tuple = heap_form_tuple(tupdesc, values, nulls);
    PG_RETURN_DATUM(HeapTupleGetDatum(tuple));
}

/*
 * Get nodes information as table
 */
Datum
pgraft_get_nodes_table(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	TupleDesc	tupdesc;
	Tuplestorestate *tupstore;
	MemoryContext per_query_ctx;
	MemoryContext oldcontext;
	pgraft_cluster_t cluster_state;
	
	/* Check to see if caller supports us returning a tuplestore */
	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("set-valued function called in context that cannot accept a set")));
	if (!(rsinfo->allowedModes & SFRM_Materialize))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("materialize mode required, but it is not allowed in this context")));
	
	/* Build a tuple descriptor for our result type */
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	
	/* Build tuplestore to hold the result rows */
	per_query_ctx = rsinfo->econtext->ecxt_per_query_memory;
	oldcontext = MemoryContextSwitchTo(per_query_ctx);
	
	tupstore = tuplestore_begin_heap(rsinfo->allowedModes & SFRM_Materialize_Random, false, 1024);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = tupstore;
	rsinfo->setDesc = tupdesc;
	
	MemoryContextSwitchTo(oldcontext);
	
	if (pgraft_core_get_cluster_state(&cluster_state) != 0)
	{
		PG_RETURN_NULL();
	}
	
	/* Return all nodes from shared memory */
	for (int i = 0; i < cluster_state.num_nodes && i < PGRAFT_MAX_NODES; i++)
	{
		pgraft_node_t *node = &cluster_state.nodes[i];
		Datum		values[6];
		bool		nulls[6];
		HeapTuple	tuple;
		
		/*
		 * The node list parser has already split "host:port" into address
		 * and port.  Splitting the address again at its first colon threw
		 * the port away (always 0) and cut IPv6 addresses short.
		 */
		values[0] = Int32GetDatum(node->id);
		values[1] = CStringGetTextDatum(node->address);
		values[2] = Int32GetDatum(node->port);
		values[3] = BoolGetDatum(cluster_state.leader_id == (int64_t)node->id);
		values[4] = CStringGetTextDatum(node->is_learner ? "learner" : "voter");
		values[5] = Int64GetDatum(node->match_index);

		memset(nulls, 0, sizeof(nulls));
		/* Only the leader tracks how far each member has got. */
		nulls[5] = (node->match_index < 0);
		
		tuple = heap_form_tuple(tupdesc, values, nulls);
		tuplestore_puttuple(tupstore, tuple);
		heap_freetuple(tuple);
	}
	
	/* clean up and return the tuplestore */
	PG_RETURN_NULL();
}

/*
 * Get current leader
 */
Datum
pgraft_get_leader(PG_FUNCTION_ARGS)
{
	pgraft_cluster_t cluster_state;
	int64_t leader_id = 0;
	int64_t term = 0;
	int64_t node_id = 0;
	
	/* Try shared memory first */
	if (pgraft_core_get_cluster_state(&cluster_state) == 0 && cluster_state.leader_id > 0)
	{
		leader_id = cluster_state.leader_id;
	}
	/* Fallback to persistence file for replicas */
	else if (pgraft_read_state_from_file(&leader_id, &term, &node_id) == 0)
	{
		/* Successfully read from file */
		elog(DEBUG1, "pgraft_get_leader: read leader_id=%lld from persistence file", (long long)leader_id);
	}
	
	PG_RETURN_INT64(leader_id);
}

/*
 * Get current term
 */
Datum
pgraft_get_term(PG_FUNCTION_ARGS)
{
	pgraft_cluster_t cluster_state;
	int64_t term;
	
	term = 0;
	
	if (pgraft_core_get_cluster_state(&cluster_state) == 0)
	{
		term = cluster_state.current_term;
	}
	
	PG_RETURN_INT64(term);
}

/*
 * Check if current node is leader
 */
Datum
pgraft_is_leader(PG_FUNCTION_ARGS)
{
	/*
	 * pgraft_core_is_leader() reports false while no leader is known.  This
	 * used to compare the cluster's leader_id with the worker's node_id
	 * directly, and before raft had started both were 0, so every node
	 * claimed to be the leader.
	 */
	PG_RETURN_BOOL(pgraft_core_is_leader());
}

/*
 * Get background worker state as simple text
 */
Datum
pgraft_get_worker_state(PG_FUNCTION_ARGS)
{
	pgraft_worker_state_t *state;
	
	state = pgraft_worker_get_state();
	if (state == NULL) {
		elog(WARNING, "pgraft: failed to get worker state");
		PG_RETURN_TEXT_P(cstring_to_text("ERROR"));
	}
	
	switch (state->status) {
		case WORKER_STATUS_STOPPED:
			PG_RETURN_TEXT_P(cstring_to_text("STOPPED"));
		case WORKER_STATUS_INITIALIZING:
			PG_RETURN_TEXT_P(cstring_to_text("INITIALIZING"));
		case WORKER_STATUS_RUNNING:
			PG_RETURN_TEXT_P(cstring_to_text("RUNNING"));
		case WORKER_STATUS_STOPPING:
			PG_RETURN_TEXT_P(cstring_to_text("STOPPING"));
		default:
			PG_RETURN_TEXT_P(cstring_to_text("UNKNOWN"));
	}
}



/*
 * Get pgraft version
 */
Datum
pgraft_get_version(PG_FUNCTION_ARGS)
{
    if (pgraft_go_is_loaded()) {
        pgraft_go_version_func version_func = pgraft_go_get_version_func();
        if (version_func) {
            char *version = version_func();
            if (version) {
                text *result = cstring_to_text(version);
                pgraft_go_free_string_func free_func = pgraft_go_get_free_string_func();
                if (free_func) {
                    free_func(version);
                }
                PG_RETURN_TEXT_P(result);
            }
        }
    }
    
    PG_RETURN_TEXT_P(cstring_to_text("pgraft-" PGRAFT_VERSION));
}

/*
 * Functions that 3.0 no longer has.  The scripts that install 1.0 and 2.0
 * still create them on the way to 3.0, and CREATE FUNCTION wants the symbol
 * to exist.  They are reached only while the extension has not been updated.
 */
#define PGRAFT_REMOVED_FUNCTION(symbol, sqlname) \
PG_FUNCTION_INFO_V1(symbol); \
Datum \
symbol(PG_FUNCTION_ARGS) \
{ \
	ereport(ERROR, \
			(errcode(ERRCODE_FEATURE_NOT_SUPPORTED), \
			 errmsg("%s was removed in pgraft 3.0", sqlname), \
			 errhint("Run ALTER EXTENSION pgraft UPDATE."))); \
	PG_RETURN_NULL(); \
}

PGRAFT_REMOVED_FUNCTION(pgraft_test, "pgraft.test()")
PGRAFT_REMOVED_FUNCTION(pgraft_set_debug, "pgraft.set_debug()")
PGRAFT_REMOVED_FUNCTION(pgraft_replicate_entry_func, "pgraft.replicate_entry()")
PGRAFT_REMOVED_FUNCTION(pgraft_record_applied_index_func, "pgraft.record_applied_index()")

/*
 * The log of pgraft.log_append(), kept in shared memory on this node only.
 * raft has its own log and uses nothing of this one.
 *
 * Hand a command on it to the background worker and wait for the outcome:
 * true if it was carried out, false with a warning if it was not, and NULL
 * if no outcome was reported within pgraft.write_timeout.
 */
static Datum
pgraft_run_log_command(FunctionCallInfo fcinfo, COMMAND_TYPE type,
					   const char *data, int64 index)
{
	static uint64 call_counter = 0;
	char		client_id[64];
	pgraft_command_t cmd;

	snprintf(client_id, sizeof(client_id), "pg_%d_l" UINT64_FORMAT,
			 MyProcPid, ++call_counter);

	if (!pgraft_queue_log_command(type, data, index, client_id))
		ereport(ERROR,
				(errcode(ERRCODE_CONFIGURATION_LIMIT_EXCEEDED),
				 errmsg("pgraft: could not queue the log command"),
				 errhint("The command queue is full; try again later.")));

	switch (pgraft_wait_for_command(client_id, pgraft_wait_event_log_command(), &cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			PG_RETURN_BOOL(true);
		case PGRAFT_WAIT_FAILED:
			ereport(WARNING, (errmsg("pgraft: %s", cmd.error_message)));
			PG_RETURN_BOOL(false);
		case PGRAFT_WAIT_TIMED_OUT:
			break;
	}

	ereport(WARNING,
			(errmsg("pgraft: log command was not confirmed within %d ms",
					pgraft_write_timeout),
			 errdetail("It may still take effect later."),
			 errhint("Check pgraft.command_status for client_id \"%s\".",
					 client_id)));
	PG_RETURN_NULL();
}

/*
 * Append log entry
 */
Datum
pgraft_log_append(PG_FUNCTION_ARGS)
{
    int64_t term;
    text *data_text;
    char *data;
    
    /* Declared STRICT; guard anyway in case of an older declaration. */
    if (PG_ARGISNULL(0) || PG_ARGISNULL(1))
        PG_RETURN_NULL();
    
    term = PG_GETARG_INT64(0);
    data_text = PG_GETARG_TEXT_PP(1);
    data = text_to_cstring(data_text);

    /*
     * The queued command and the log entry both hold at most 1023 bytes;
     * reject longer data here rather than truncating it silently.
     */
    if (strlen(data) >= sizeof(((pgraft_log_entry_t *) 0)->data))
        ereport(ERROR,
                (errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
                 errmsg("pgraft: log entry data is too long (%zu bytes, maximum %zu)",
                        strlen(data), sizeof(((pgraft_log_entry_t *) 0)->data) - 1)));

    return pgraft_run_log_command(fcinfo, COMMAND_LOG_APPEND, data, term);
}

/*
 * Commit log entry
 */
Datum
pgraft_log_commit(PG_FUNCTION_ARGS)
{
    return pgraft_run_log_command(fcinfo, COMMAND_LOG_COMMIT, NULL, PG_GETARG_INT64(0));
}

/*
 * Apply log entry
 */
Datum
pgraft_log_apply(PG_FUNCTION_ARGS)
{
    return pgraft_run_log_command(fcinfo, COMMAND_LOG_APPLY, NULL, PG_GETARG_INT64(0));
}

/*
 * Get log entry
 */
Datum
pgraft_log_get_entry_sql(PG_FUNCTION_ARGS)
{
    int64_t index = PG_GETARG_INT64(0);
    pgraft_log_entry_t entry;
    StringInfoData result;
    
    if (pgraft_log_get_entry(index, &entry) != 0) {
        elog(ERROR, "pgraft: failed to get log entry %lld", (long long)index);
        PG_RETURN_NULL();
    }
    initStringInfo(&result);
    
    appendStringInfo(&result, "Index: %lld, Term: %lld, Timestamp: %lld, Data: %s, Committed: %s, Applied: %s",
                    (long long)entry.index, (long long)entry.term, (long long)entry.timestamp, entry.data,
                    entry.committed ? "yes" : "no", entry.applied ? "yes" : "no");
    
    PG_RETURN_TEXT_P(cstring_to_text(result.data));
}


/*
 * Get log statistics as table with individual columns
 */
Datum
pgraft_log_get_stats_table(PG_FUNCTION_ARGS)
{
    pgraft_log_stats_t stats;
    TupleDesc	tupdesc;
    Datum		values[8];
    bool		nulls[8];
    HeapTuple	tuple;
    
    if (pgraft_log_get_statistics(&stats) != 0) {
        elog(ERROR, "pgraft: failed to get log statistics");
        PG_RETURN_NULL();
    }
    
    /* Build tuple descriptor */
    if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pgraft: return type must be a row type");
    
    /* Prepare values */
    values[0] = Int64GetDatum(stats.log_size);
    values[1] = Int64GetDatum(stats.last_index);
    values[2] = Int64GetDatum(stats.commit_index);
    values[3] = Int64GetDatum(stats.last_applied);
    values[4] = Int64GetDatum(stats.entries_replicated);
    values[5] = Int64GetDatum(stats.entries_committed);
    values[6] = Int64GetDatum(stats.entries_applied);
    values[7] = Int64GetDatum(stats.replication_errors);
    
    /* Set nulls */
    memset(nulls, 0, sizeof(nulls));
    
    /* Build and return tuple */
    tuple = heap_form_tuple(tupdesc, values, nulls);
    PG_RETURN_DATUM(HeapTupleGetDatum(tuple));
}


/*
 * Get replication status as table with individual columns
 */
Datum
pgraft_log_get_replication_status_table(PG_FUNCTION_ARGS)
{
    pgraft_log_stats_t stats;
    TupleDesc	tupdesc;
    Datum		values[8];
    bool		nulls[8];
    HeapTuple	tuple;
    
    if (pgraft_log_get_statistics(&stats) != 0) {
        elog(ERROR, "pgraft: failed to get replication status");
        PG_RETURN_NULL();
    }
    
    /* Build tuple descriptor */
    if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pgraft: return type must be a row type");
    
    /* Prepare values */
    values[0] = Int64GetDatum(stats.log_size);
    values[1] = Int64GetDatum(stats.last_index);
    values[2] = Int64GetDatum(stats.commit_index);
    values[3] = Int64GetDatum(stats.last_applied);
    values[4] = Int64GetDatum(stats.entries_replicated);
    values[5] = Int64GetDatum(stats.entries_committed);
    values[6] = Int64GetDatum(stats.entries_applied);
    values[7] = Int64GetDatum(stats.replication_errors);
    
    /* Set nulls */
    memset(nulls, 0, sizeof(nulls));
    
    /* Build and return tuple */
    tuple = heap_form_tuple(tupdesc, values, nulls);
    PG_RETURN_DATUM(HeapTupleGetDatum(tuple));
}


/*
 * pgraft.get_queue_status()
 *
 * The commands waiting for the background worker, the next one first.
 */
Datum
pgraft_get_queue_status(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	TupleDesc	tupdesc;
	Tuplestorestate *tupstore;
	MemoryContext per_query_mcxt;
	MemoryContext oldcontext;
	pgraft_worker_state_t *state;

	/* Check to ensure we were called as a set-returning function */
	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("set-valued function called in context that cannot accept a set")));

	/* Switch into long-lived context to construct returned data structures */
	per_query_mcxt = rsinfo->econtext->ecxt_per_query_memory;
	oldcontext = MemoryContextSwitchTo(per_query_mcxt);

	/* Build a tuple descriptor for our result type */
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");

	tupstore = tuplestore_begin_heap(true, false, 1024);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = tupstore;
	rsinfo->setDesc = tupdesc;

	MemoryContextSwitchTo(oldcontext);

	/*
	 * Copy what we report out of the queue under its lock, then build the
	 * result without it.  Reading the ring unlocked raced with the worker and
	 * with backends queueing commands.
	 */
	state = pgraft_worker_get_state();
	{
		typedef struct
		{
			int32		type;
			int32		node_id;
			int32		port;
			char		address[sizeof(((pgraft_command_t *) 0)->address)];
			char		log_data[sizeof(((pgraft_command_t *) 0)->log_data)];
		} queue_row;
		queue_row  *rows = palloc(sizeof(queue_row) * MAX_COMMANDS);
		int			nrows;
		int			i;

		SpinLockAcquire(&state->mutex);
		nrows = state->command_count;
		for (i = 0; i < nrows; i++)
		{
			pgraft_command_t *cmd = &state->commands[(state->command_head + i) % MAX_COMMANDS];

			rows[i].type = (int32) cmd->type;
			rows[i].node_id = cmd->node_id;
			rows[i].port = cmd->port;
			memcpy(rows[i].address, cmd->address, sizeof(rows[i].address));
			memcpy(rows[i].log_data, cmd->log_data, sizeof(rows[i].log_data));
		}
		SpinLockRelease(&state->mutex);

		for (i = 0; i < nrows; i++)
		{
			Datum		values[6];
			bool		nulls[6];

			memset(nulls, 0, sizeof(nulls));
			rows[i].address[sizeof(rows[i].address) - 1] = '\0';
			rows[i].log_data[sizeof(rows[i].log_data) - 1] = '\0';

			values[0] = Int32GetDatum(i);
			values[1] = Int32GetDatum(rows[i].type);
			values[2] = Int32GetDatum(rows[i].node_id);
			values[3] = CStringGetTextDatum(rows[i].address);
			values[4] = Int32GetDatum(rows[i].port);
			values[5] = CStringGetTextDatum(rows[i].log_data);

			tuplestore_putvalues(tupstore, tupdesc, values, nulls);
		}
		pfree(rows);
	}

	/* Clean up and return the tuplestore */
	/* tuplestore_donestoring not needed when using SFRM_Materialize */

	return (Datum) 0;
}


/*
 * Sync with leader
 */
Datum
pgraft_log_sync_with_leader_sql(PG_FUNCTION_ARGS)
{
    if (pgraft_log_sync_with_leader() != 0) {
        elog(ERROR, "pgraft: failed to sync with leader");
        PG_RETURN_BOOL(false);
    }

    PG_RETURN_BOOL(true);
}

/* Network worker functions removed - handled automatically by background worker */

/*
 * Get nodes directly from Go Raft layer
 * This function works on replicas because it queries the Raft cluster directly
 * instead of reading from PostgreSQL shared memory
 */
Datum
pgraft_get_nodes_from_raft(PG_FUNCTION_ARGS)
{
	char	   *content;
	char	   *nodes = NULL;

	/*
	 * Read the nodes list from the state file written by the background
	 * worker, so SQL functions never call into the Go library.  The file is
	 * read in full and parsed as JSON: reading it line by line into a 4096-
	 * byte buffer cut a long nodes line in the middle of the array and
	 * returned invalid JSON.
	 */
	content = pgraft_read_state_file();
	if (content == NULL)
	{
		elog(DEBUG1, "pgraft_get_nodes_from_raft: could not read state file");
		PG_RETURN_TEXT_P(cstring_to_text("[]"));
	}

	(void) pgraft_json_parse_state_file(content, NULL, NULL, NULL, NULL, &nodes);
	pfree(content);

	if (nodes == NULL)
	{
		elog(DEBUG1, "pgraft_get_nodes_from_raft: nodes field not found in file");
		PG_RETURN_TEXT_P(cstring_to_text("[]"));
	}

	PG_RETURN_TEXT_P(cstring_to_text(nodes));
}


/*
 * Text name of a command type and status, for the command status view.
 */
static const char *
pgraft_command_type_name(COMMAND_TYPE type)
{
	switch (type)
	{
		case COMMAND_INIT:
			return "init";
		case COMMAND_ADD_NODE:
			return "add_node";
		case COMMAND_REMOVE_NODE:
			return "remove_node";
		case COMMAND_ADD_LEARNER:
			return "add_learner";
		case COMMAND_PROMOTE_LEARNER:
			return "promote_learner";
		case COMMAND_LOG_APPEND:
			return "log_append";
		case COMMAND_LOG_COMMIT:
			return "log_commit";
		case COMMAND_LOG_APPLY:
			return "log_apply";
		case COMMAND_SHUTDOWN:
			return "shutdown";
		case COMMAND_KV_PUT:
			return "kv_put";
		case COMMAND_KV_DELETE:
			return "kv_delete";
		case COMMAND_KV_TXN:
			return "kv_txn";
		case COMMAND_KV_COMPACT:
			return "kv_compact";
		case COMMAND_LEASE_GRANT:
			return "lease_grant";
		case COMMAND_LEASE_REVOKE:
			return "lease_revoke";
		case COMMAND_TRANSFER_LEADERSHIP:
			return "transfer_leadership";
	}
	return "unknown";
}

static const char *
pgraft_command_status_name(COMMAND_STATUS status)
{
	switch (status)
	{
		case COMMAND_STATUS_PENDING:
			return "pending";
		case COMMAND_STATUS_PROCESSING:
			return "processing";
		case COMMAND_STATUS_COMPLETED:
			return "proposed";
		case COMMAND_STATUS_FAILED:
			return "failed";
		case COMMAND_STATUS_APPLIED:
			return "applied";
	}
	return "unknown";
}

/* Only the fields returned by pgraft.get_command_status(). */
typedef struct
{
	int64		timestamp;
	COMMAND_TYPE type;
	COMMAND_STATUS status;
	int32		node_id;
	bool		queued;
	char		kv_key[sizeof(((pgraft_command_t *) 0)->kv_key)];
	char		kv_client_id[sizeof(((pgraft_command_t *) 0)->kv_client_id)];
	char		error_message[sizeof(((pgraft_command_t *) 0)->error_message)];
} pgraft_command_status_row;

static void
pgraft_project_command_status(pgraft_command_status_row *row,
							  const pgraft_command_t *cmd, bool queued)
{
	row->timestamp = cmd->timestamp;
	row->type = cmd->type;
	row->status = cmd->status;
	row->node_id = cmd->node_id;
	row->queued = queued;

	memcpy(row->kv_key, cmd->kv_key, sizeof(row->kv_key));
	memcpy(row->kv_client_id, cmd->kv_client_id, sizeof(row->kv_client_id));
	memcpy(row->error_message, cmd->error_message, sizeof(row->error_message));
}

/*
 * pgraft.get_command_status()
 *
 * One row per command still waiting in the worker's queue and per command
 * the worker has recently processed (the status buffer keeps the last
 * MAX_COMMANDS).  A backend whose kv_put or kv_delete timed out can find its
 * command here by client_id.  Values and log data are not shown.
 */
Datum
pgraft_get_command_status_sql(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	TupleDesc	tupdesc;
	Tuplestorestate *tupstore;
	MemoryContext oldcontext;
	pgraft_worker_state_t *state;
	pgraft_command_status_row *rows;
	int			nrows = 0;
	int			i;

	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("set-valued function called in context that cannot accept a set")));

	oldcontext = MemoryContextSwitchTo(rsinfo->econtext->ecxt_per_query_memory);
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	tupstore = tuplestore_begin_heap(true, false, work_mem);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = tupstore;
	rsinfo->setDesc = tupdesc;
	MemoryContextSwitchTo(oldcontext);

	/*
	 * Project both rings under the lock; do not copy payloads that this
	 * view never returns. Build the tuples after releasing the lock.
	 */
	rows = palloc(sizeof(*rows) * MAX_COMMANDS * 2);
	state = pgraft_worker_get_state();

	SpinLockAcquire(&state->mutex);
	for (i = 0; i < state->status_count && i < MAX_COMMANDS; i++)
	{
		pgraft_project_command_status(&rows[nrows++],
									  &state->status_commands[(state->status_head + i) % MAX_COMMANDS],
									  false);
	}
	for (i = 0; i < state->command_count && i < MAX_COMMANDS; i++)
	{
		pgraft_project_command_status(&rows[nrows++],
									  &state->commands[(state->command_head + i) % MAX_COMMANDS],
									  true);
	}
	SpinLockRelease(&state->mutex);

	for (i = 0; i < nrows; i++)
	{
		pgraft_command_status_row *cmd = &rows[i];
		bool		is_kv = PGRAFT_IS_KV_COMMAND_TYPE(cmd->type);
		Datum		values[8];
		bool		nulls[8];

		memset(nulls, 0, sizeof(nulls));
		cmd->kv_key[sizeof(cmd->kv_key) - 1] = '\0';
		cmd->kv_client_id[sizeof(cmd->kv_client_id) - 1] = '\0';
		cmd->error_message[sizeof(cmd->error_message) - 1] = '\0';

		values[0] = Int64GetDatum(cmd->timestamp);
		values[1] = CStringGetTextDatum(pgraft_command_type_name(cmd->type));
		values[2] = CStringGetTextDatum(pgraft_command_status_name(cmd->status));
		values[3] = BoolGetDatum(cmd->queued);

		/* A transfer that leaves the choice to raft has no node until done. */
		if (PGRAFT_IS_MEMBERSHIP_COMMAND(cmd->type) ||
			(cmd->type == COMMAND_TRANSFER_LEADERSHIP && cmd->node_id > 0))
			values[4] = Int32GetDatum(cmd->node_id);
		else
			nulls[4] = true;

		if (is_kv && cmd->kv_key[0] != '\0')
			values[5] = CStringGetTextDatum(cmd->kv_key);
		else
			nulls[5] = true;

		if (cmd->kv_client_id[0] != '\0')
			values[6] = CStringGetTextDatum(cmd->kv_client_id);
		else
			nulls[6] = true;

		if (cmd->status == COMMAND_STATUS_FAILED && cmd->error_message[0] != '\0')
			values[7] = CStringGetTextDatum(cmd->error_message);
		else
			nulls[7] = true;

		tuplestore_putvalues(tupstore, tupdesc, values, nulls);
	}

	pfree(rows);

	return (Datum) 0;
}

/*
 * pgraft.get_apply_queue_stats()
 *
 * Health of the path that applies committed raft entries on this node: the
 * entries waiting in the apply queue, those the Go layer had to drop before
 * they reached it, those rejected when applied, and the entry the worker is
 * retrying, if any.  All counters are since server start.
 */
Datum
pgraft_get_apply_queue_stats(PG_FUNCTION_ARGS)
{
	TupleDesc	tupdesc;
	pgraft_worker_state_t *state;
	Datum		values[12];
	bool		nulls[12];
	uint64		written;
	uint64		consumed;
	uint64		retry_index;
	int			command_depth;

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	tupdesc = BlessTupleDesc(tupdesc);

	state = pgraft_worker_get_state();
	memset(nulls, 0, sizeof(nulls));

	/*
	 * Read the consumer's position first: it can only fall further behind
	 * the producer's, so the depth computed below is never negative.
	 */
	consumed = pg_atomic_read_u64(&state->apply_read);
	pg_read_barrier();
	written = pg_atomic_read_u64(&state->apply_write);
	retry_index = pg_atomic_read_u64(&state->apply_retry_index);

	SpinLockAcquire(&state->mutex);
	command_depth = state->command_count;
	SpinLockRelease(&state->mutex);

	values[0] = Int64GetDatum((int64) (written >= consumed ? written - consumed : 0));
	values[1] = Int32GetDatum(MAX_APPLY_ENTRIES);
	values[2] = Int64GetDatum((int64) written);
	values[3] = Int64GetDatum((int64) consumed);
	values[4] = Int64GetDatum((int64) (pg_atomic_read_u64(&state->apply_dropped_full_total) +
									   pg_atomic_read_u64(&state->apply_dropped_full)));
	values[5] = Int64GetDatum((int64) (pg_atomic_read_u64(&state->apply_dropped_size_total) +
									   pg_atomic_read_u64(&state->apply_dropped_size)));
	values[6] = Int64GetDatum((int64) pg_atomic_read_u64(&state->apply_dropped_detached));
	values[7] = Int64GetDatum((int64) pg_atomic_read_u64(&state->apply_rejected_total));
	values[8] = Int64GetDatum((int64) pg_atomic_read_u64(&state->last_applied_index));
	if (retry_index != 0)
	{
		values[9] = Int64GetDatum((int64) retry_index);
		values[10] = Int64GetDatum((int64) pg_atomic_read_u64(&state->apply_retry_attempts));
	}
	else
	{
		nulls[9] = true;
		nulls[10] = true;
	}
	values[11] = Int32GetDatum(command_depth);

	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}
