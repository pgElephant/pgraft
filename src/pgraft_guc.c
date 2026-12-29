/*-------------------------------------------------------------------------
 *
 * pgraft_guc.c
 *		Configuration management for pgraft extension
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_client_go.h"
#include "utils/guc.h"
#include "utils/elog.h"
#include "miscadmin.h"
#include <sys/stat.h>
#include <errno.h>
#include <stdlib.h>
#include "lib/stringinfo.h"
#include <limits.h>
#include <string.h>
#include <ctype.h>

/* etcd-compatible configuration variables - exact same names and types */
char	   *pgraft_guc_name = NULL;
char	   *pgraft_guc_data_dir = NULL;
char	   *pgraft_guc_initial_cluster = NULL;
char	   *pgraft_guc_initial_cluster_state = NULL;
char	   *pgraft_guc_initial_cluster_token = NULL;
bool		pgraft_guc_force_new_cluster = false;
char	   *pgraft_guc_initial_snapshot = NULL;
char	   *pgraft_guc_advertise_client_urls = NULL;
char	   *pgraft_guc_listen_client_urls = NULL;
char	   *pgraft_guc_listen_peer_urls = NULL;

/* etcd-compatible consensus settings - exact same names and types */
int			pgraft_guc_election_timeout = 1000;
int			pgraft_guc_heartbeat_interval = 100;
int			pgraft_guc_tick_interval = 100;
int			pgraft_guc_snapshot_count = 10000;
int			pgraft_guc_quota_backend_bytes = 2147483647; /* 2GB default (max int32) */
int			pgraft_guc_max_request_bytes = 1572864; /* 1.5MB default */

/* Lowest level of the raft layer's messages that is logged */
int			pgraft_guc_log_level = PGRAFT_LOG_INFO;

/* etcd-compatible performance and security settings - exact same names and types */
bool		pgraft_guc_client_cert_auth = false;
char	   *pgraft_guc_trusted_ca_file = "";
char	   *pgraft_guc_cert_file = "";
char	   *pgraft_guc_key_file = "";
char	   *pgraft_guc_client_cert_file = "";
char	   *pgraft_guc_client_key_file = "";
char	   *pgraft_guc_peer_trusted_ca_file = "";
char	   *pgraft_guc_peer_cert_file = "";
char	   *pgraft_guc_peer_key_file = "";
bool		pgraft_guc_peer_client_cert_auth = false;

/* The client port */
char	   *pgraft_guc_client_api_cert_file = "";
char	   *pgraft_guc_client_api_key_file = "";
char	   *pgraft_guc_client_api_trusted_ca_file = "";
bool		pgraft_guc_client_api_cert_auth = false;
char	   *pgraft_guc_client_api_password_file = "";
char	   *pgraft_guc_client_api_access_file = "";
int			pgraft_guc_client_api_max_connections = 200;
int			pgraft_guc_client_api_request_timeout = 10000;
int			pgraft_guc_client_api_metrics = PGRAFT_METRICS_AUTHENTICATED;

/* PostgreSQL-specific settings (not in etcd) */
char	   *pgraft_guc_go_library_path = "";
int			pgraft_guc_worker_restart_delay = 5;
int			pgraft_max_log_entries = 1000;
int			pgraft_write_timeout = 10000;
int			pgraft_guc_history_revisions = 10000;
int			pgraft_guc_history_max_bytes = 64 * 1024 * 1024;
char	   *pgraft_guc_notify_database = NULL;

/* Values of pgraft.log_level; the names are the ones etcd uses. */
static const struct config_enum_entry pgraft_log_level_options[] = {
	{"debug", PGRAFT_LOG_DEBUG, false},
	{"info", PGRAFT_LOG_INFO, false},
	{"warn", PGRAFT_LOG_WARN, false},
	{"warning", PGRAFT_LOG_WARN, true},
	{"error", PGRAFT_LOG_ERROR, false},
	{NULL, 0, false}
};

/* Values of pgraft.client_api_metrics */
static const struct config_enum_entry pgraft_metrics_options[] = {
	{"authenticated", PGRAFT_METRICS_AUTHENTICATED, false},
	{"public", PGRAFT_METRICS_PUBLIC, false},
	{"off", PGRAFT_METRICS_OFF, false},
	{NULL, 0, false}
};

/*
 * Settings that earlier versions defined and never acted on.  They are gone,
 * and a configuration that still sets one must not start as if it were in
 * effect.
 */
static const char *const pgraft_removed_settings[] = {
	"pgraft.initial_advertise_peer_urls",
	"pgraft.listen_metrics_urls",
	"pgraft.metrics",
	"pgraft.log_outputs",
	"pgraft.log_package_levels",
	"pgraft.max_snapshots",
	"pgraft.max_wals",
	"pgraft.auto_compaction_mode",
	"pgraft.auto_compaction_retention",
	"pgraft.compaction_batch_limit",
	"pgraft.batch_size",
	"pgraft.max_batch_delay",
	"pgraft.peer_cert_allowed_cn",
	"pgraft.peer_cert_allowed_hostname",
	"pgraft.cipher_suites",
	"pgraft.cors",
	"pgraft.host_whitelist",
};

/*
 * Refuse to load when the configuration sets a removed setting.
 *
 * This has to run before the "pgraft" prefix is reserved: until then a
 * setting that is not defined is held as a placeholder, which is how it can
 * be found, and reserving the prefix discards it with only a warning.
 */
void
pgraft_reject_removed_settings(void)
{
	StringInfoData names;
	int			count = 0;
	int			i;

	initStringInfo(&names);
	for (i = 0; i < (int) lengthof(pgraft_removed_settings); i++)
	{
		if (GetConfigOption(pgraft_removed_settings[i], true, false) == NULL)
			continue;

		appendStringInfo(&names, "%s\"%s\"", count > 0 ? ", " : "",
						 pgraft_removed_settings[i]);
		count++;
	}

	if (count > 0)
		ereport(ERROR,
				(errcode(ERRCODE_CONFIG_FILE_ERROR),
				 errmsg_plural("pgraft: configuration parameter %s is set, but pgraft no longer has it",
							   "pgraft: configuration parameters %s are set, but pgraft no longer has them",
							   count, names.data),
				 errdetail("pgraft 3.0 removed the parameters that never had an effect."),
				 errhint("Remove every such parameter from the configuration, including postgresql.auto.conf, and start the server again.")));

	pfree(names.data);
}

/*
 * Register GUC variables
 * Organized similar to etcd configuration structure
 */
void
pgraft_register_guc_variables(void)
{
	/* ========================================
	 * etcd-compatible core cluster configuration
	 * Exact same parameter names and types as etcd
	 * ======================================== */
	
	DefineCustomStringVariable("pgraft.name",
							"Human-readable name for this member (same as etcd name)",
							"Must be unique across cluster members",
							&pgraft_guc_name,
							"default",
							PGC_POSTMASTER,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomStringVariable("pgraft.data_dir",
							   "Directory for this node's raft state (same as etcd data-dir)",
							   "Required. An absolute path outside the PostgreSQL data directory.",
							   &pgraft_guc_data_dir,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.initial_cluster",
							   "Initial cluster configuration for bootstrapping (same as etcd initial-cluster)",
							   "Comma-separated list in format 'member1=http://peer1:2380,member2=http://peer2:2380'; "
							   "a member may be written 'name:id=url' to give it an explicit member ID",
							   &pgraft_guc_initial_cluster,
							  "default=http://localhost:2380",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.initial_cluster_state",
							   "Initial cluster state (same as etcd initial-cluster-state)",
							   "Options: 'new', 'existing' - whether this is a new or existing cluster",
							   &pgraft_guc_initial_cluster_state,
							   "new",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomBoolVariable("pgraft.force_new_cluster",
							 "Recover the cluster from this node alone after a majority of members is lost for good",
							 "At the next start this node removes every other member and becomes a single-member cluster. Unsafe while any other member is alive; turn it off again afterwards.",
							 &pgraft_guc_force_new_cluster,
							 false,
							 PGC_POSTMASTER,
							 0,
							 NULL,
							 NULL,
							 NULL);

	DefineCustomStringVariable("pgraft.initial_snapshot",
							   "File written by pgraft.snapshot_export() from which a new cluster starts",
							   "Set it on every member of the new cluster, to copies of the same file, and remove it once the cluster runs. Refused on a node that has raft state.",
							   &pgraft_guc_initial_snapshot,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.initial_cluster_token",
							   "Initial cluster token (same as etcd initial-cluster-token)",
							   "Shared secret with which the members authenticate each other; it must be set",
							   &pgraft_guc_initial_cluster_token,
							   "",
							   PGC_POSTMASTER,
							   GUC_SUPERUSER_ONLY,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.advertise_client_urls",
							   "Client URLs of this member that clients are told (same as etcd advertise-client-urls)",
							   "Comma-separated list; empty means pgraft.listen_client_urls",
							   &pgraft_guc_advertise_client_urls,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.listen_client_urls",
							   "URLs to listen on for clients (same as etcd listen-client-urls)",
							   "Comma-separated list of http:// and https:// URLs; empty means that no client port is opened",
							   &pgraft_guc_listen_client_urls,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.listen_peer_urls",
							   "Peer URLs (same as etcd listen-peer-urls)",
							   "Comma-separated list of peer URLs",
							   &pgraft_guc_listen_peer_urls,
							   "http://localhost:2380",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	/* ========================================
	 * etcd-compatible consensus/raft settings
	 * Exact same parameter names and types as etcd
	 * ======================================== */

	DefineCustomIntVariable("pgraft.election_timeout",
							"Election timeout in milliseconds (same as etcd election-timeout)",
							"Time before starting new election if no heartbeat received",
							&pgraft_guc_election_timeout,
							1000,
							100,
							30000,
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.heartbeat_interval",
							"Heartbeat interval in milliseconds (same as etcd heartbeat-interval)",
							"Frequency of heartbeat messages from leader",
							&pgraft_guc_heartbeat_interval,
							100,
							10,
							10000,
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.tick_interval",
							"Length of a raft tick in milliseconds",
							"Raft counts time in ticks. pgraft.election_timeout and "
							"pgraft.heartbeat_interval must be multiples of it.",
							&pgraft_guc_tick_interval,
							100,
							10,
							1000,
							PGC_SIGHUP,
							GUC_UNIT_MS,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.snapshot_count",
							"Number of committed transactions to trigger a snapshot (same as etcd snapshot-count)",
							"Number of committed entries before creating snapshot",
							&pgraft_guc_snapshot_count,
							10000,
							100,
							1000000,
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.quota_backend_bytes",
							"Maximum size of the key/value store in bytes (same as etcd quota-backend-bytes)",
							"The leader refuses a pgraft.kv_put() that would grow the store beyond this. "
							"The store is also kept below 2 GB, the largest snapshot a raft message can carry.",
							&pgraft_guc_quota_backend_bytes,
							2147483647, /* 2GB default (max int32) */
							1048576,    /* 1MB minimum */
							INT_MAX, /* Use max int value */
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.max_request_bytes",
							"Maximum size of one raft entry in bytes (same as etcd max-request-bytes)",
							"Bounds the value pgraft.kv_put() accepts: the entry holds the key, the value "
							"with JSON escaping, and about 100 bytes more.",
							&pgraft_guc_max_request_bytes,
							1572864, /* 1.5MB default */
							1024,    /* 1KB minimum */
							67108864, /* 64MB maximum */
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	/* ========================================
	 * Logging
	 * ======================================== */

	DefineCustomEnumVariable("pgraft.log_level",
							 "Lowest level of the raft layer's messages that is logged",
							 "Applies to the messages of the Go layer (raft, the peer transport and "
							 "the raft log), which log_min_messages does not filter.",
							 &pgraft_guc_log_level,
							 PGRAFT_LOG_INFO,
							 pgraft_log_level_options,
							 PGC_SIGHUP,
							 0,
							 NULL,
							 NULL,
							 NULL);

	/* Security settings - exact etcd names */
	DefineCustomBoolVariable("pgraft.client_cert_auth",
							"Require peers to present a certificate signed by pgraft.trusted_ca_file",
							"Applies to connections from other members; needs pgraft.cert_file and pgraft.key_file",
							&pgraft_guc_client_cert_auth,
							false,
							PGC_POSTMASTER,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomStringVariable("pgraft.trusted_ca_file",
							   "Path to the CA file that peer certificates are checked against",
							   "PEM file; empty means the system's certificate authorities for outgoing connections",
							   &pgraft_guc_trusted_ca_file,
							   "",
							   PGC_POSTMASTER,
                           0,
                           NULL,
                           NULL,
                           NULL);

	DefineCustomStringVariable("pgraft.cert_file",
							   "Path to the certificate of the peer listener; enables TLS with pgraft.key_file",
							   "PEM file; also presented on outgoing peer connections unless pgraft.client_cert_file is set",
							   &pgraft_guc_cert_file,
							   "",
							   PGC_POSTMASTER,
                              0,
                              NULL,
                              NULL,
                              NULL);

	DefineCustomStringVariable("pgraft.key_file",
							   "Path to the private key for pgraft.cert_file",
							   "PEM file, not encrypted",
							   &pgraft_guc_key_file,
							   "",
							   PGC_POSTMASTER,
                           0,
                           NULL,
                           NULL,
                           NULL);

	DefineCustomStringVariable("pgraft.client_cert_file",
							   "Path to the certificate presented on outgoing peer connections",
							   "PEM file; empty means pgraft.cert_file",
							   &pgraft_guc_client_cert_file,
							   "",
							   PGC_POSTMASTER,
                              0,
                              NULL,
                              NULL,
                              NULL);

	DefineCustomStringVariable("pgraft.client_key_file",
							   "Path to the private key for pgraft.client_cert_file",
							   "PEM file, not encrypted",
							   &pgraft_guc_client_key_file,
							   "",
							   PGC_POSTMASTER,
                            0,
                            NULL,
                            NULL,
                            NULL);

	DefineCustomStringVariable("pgraft.peer_trusted_ca_file",
							   "Same as pgraft.trusted_ca_file, and takes precedence over it (etcd peer-trusted-ca-file)",
							   "Path to the CA file that peer certificates are checked against",
							   &pgraft_guc_peer_trusted_ca_file,
							   "",
							   PGC_POSTMASTER,
                              0,
                              NULL,
                              NULL,
                              NULL);

	DefineCustomStringVariable("pgraft.peer_cert_file",
							   "Same as pgraft.cert_file, and takes precedence over it (etcd peer-cert-file)",
							   "Path to the certificate of the peer listener",
							   &pgraft_guc_peer_cert_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.peer_key_file",
							   "Same as pgraft.key_file, and takes precedence over it (etcd peer-key-file)",
							   "Path to the private key of the peer listener",
							   &pgraft_guc_peer_key_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomBoolVariable("pgraft.peer_client_cert_auth",
							"Same as pgraft.client_cert_auth; either one turns it on (etcd peer-client-cert-auth)",
							"Require authentication for peer communication",
							&pgraft_guc_peer_client_cert_auth,
							false,
							PGC_POSTMASTER,
							0,
							NULL,
							NULL,
							NULL);

	/* ========================================
	 * The client port (pgraft.listen_client_urls)
	 * ======================================== */

	DefineCustomStringVariable("pgraft.client_api_cert_file",
							   "Path to the certificate of the client port",
							   "PEM file; needed for an https:// URL in pgraft.listen_client_urls",
							   &pgraft_guc_client_api_cert_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.client_api_key_file",
							   "Path to the private key for pgraft.client_api_cert_file",
							   "PEM file, not encrypted",
							   &pgraft_guc_client_api_key_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.client_api_trusted_ca_file",
							   "Path to the CA file that certificates of clients are checked against",
							   "PEM file; needed for pgraft.client_api_cert_auth",
							   &pgraft_guc_client_api_trusted_ca_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomBoolVariable("pgraft.client_api_cert_auth",
							 "Authenticate clients by a certificate signed by pgraft.client_api_trusted_ca_file",
							 "If pgraft.client_api_password_file is set as well, a client needs either.",
							 &pgraft_guc_client_api_cert_auth,
							 false,
							 PGC_POSTMASTER,
							 0,
							 NULL,
							 NULL,
							 NULL);

	DefineCustomStringVariable("pgraft.client_api_password_file",
							   "Path to the file with the names and passwords of clients",
							   "Lines of the form name:password; the file must not be accessible to others.",
							   &pgraft_guc_client_api_password_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomStringVariable("pgraft.client_api_access_file",
							   "Path to the file with limits on what clients may do",
							   "Lines of the form name:read or name:full, with :prefix after it to allow only keys that start with the prefix.",
							   &pgraft_guc_client_api_access_file,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomIntVariable("pgraft.client_api_max_connections",
							"Maximum number of connections to the client port",
							"Further connections are closed at once.",
							&pgraft_guc_client_api_max_connections,
							200,
							1,
							10000,
							PGC_POSTMASTER,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.client_api_request_timeout",
							"Maximum time a client request may take",
							"Also bounds how long the server waits for a request to arrive.",
							&pgraft_guc_client_api_request_timeout,
							10000,
							100,
							3600000,
							PGC_POSTMASTER,
							GUC_UNIT_MS,
							NULL,
							NULL,
							NULL);

	DefineCustomEnumVariable("pgraft.client_api_metrics",
							 "Who may request GET /metrics on the client port",
							 "\"authenticated\" is whoever may make other requests, \"public\" is everyone who can connect, and \"off\" is nobody.",
							 &pgraft_guc_client_api_metrics,
							 PGRAFT_METRICS_AUTHENTICATED,
							 pgraft_metrics_options,
							 PGC_POSTMASTER,
							 0,
							 NULL,
							 NULL,
							 NULL);

	/* ========================================
	 * PostgreSQL-specific settings (not in etcd)
	 * ======================================== */


	DefineCustomStringVariable("pgraft.go_library_path",
							   "Path to the Go library",
							   "Path to the pgraft Go library file (.so on Linux, .dylib on macOS)",
							   &pgraft_guc_go_library_path,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);

	DefineCustomIntVariable("pgraft.worker_restart_delay",
							"Seconds before the background worker is restarted after a failure",
							"How long the postmaster waits before it starts the pgraft "
							"background worker again after the worker has exited with an error.",
							&pgraft_guc_worker_restart_delay,
							5,
							1,
							3600,
							PGC_POSTMASTER,
							GUC_UNIT_S,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.max_log_entries",
							"Number of raft log entries kept behind a snapshot",
							"When a snapshot is taken the log is compacted up to this many entries "
							"before it, so that a follower that is slightly behind can be caught up "
							"from the log instead of with the whole snapshot.",
							&pgraft_max_log_entries,
							1000,
							0,
							1000000,
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	/* Read by the calling backend, so each session may choose its own. */
	DefineCustomIntVariable("pgraft.write_timeout",
							"Maximum time a function waits for its change to be committed and applied",
							"Applies to pgraft.kv_put(), pgraft.kv_delete(), pgraft.add_node() "
							"and pgraft.remove_node().  When it expires the function returns NULL "
							"and the change may still take effect.  Also bounds the wait of a "
							"consistent read, which then fails.  Zero waits without limit.",
							&pgraft_write_timeout,
							10000,
							0,
							INT_MAX,
							PGC_USERSET,
							GUC_UNIT_MS,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.history_revisions",
							"Number of store revisions whose changes are kept for watches",
							"The leader compacts the history of the key/value store, on every node, "
							"once it holds a tenth more revisions than this.",
							&pgraft_guc_history_revisions,
							10000,
							100,
							INT_MAX / 2,
							PGC_SIGHUP,
							0,
							NULL,
							NULL,
							NULL);

	DefineCustomIntVariable("pgraft.history_max_bytes",
							"Maximum size of the history of the key/value store",
							"The leader compacts the history, on every node, once it is larger than "
							"this, even if fewer than pgraft.history_revisions remain.",
							&pgraft_guc_history_max_bytes,
							64 * 1024 * 1024,
							65536,
							1024 * 1024 * 1024,
							PGC_SIGHUP,
							GUC_UNIT_BYTE,
							NULL,
							NULL,
							NULL);

	DefineCustomStringVariable("pgraft.notify_database",
							   "Database in which changes of the key/value store are announced with NOTIFY",
							   "A background worker connects to it and notifies the channel \"pgraft_kv\". "
							   "Empty for no notifications.",
							   &pgraft_guc_notify_database,
							   "",
							   PGC_POSTMASTER,
							   0,
							   NULL,
							   NULL,
							   NULL);
}

/*
 * Whether a certificate and key are set for the peer transport, under either
 * of their names.  The Go layer reports a certificate without a key, or the
 * other way round, when it loads them.
 */
static bool
pgraft_peer_tls_configured(void)
{
	return (pgraft_guc_cert_file && pgraft_guc_cert_file[0] != '\0') ||
		(pgraft_guc_key_file && pgraft_guc_key_file[0] != '\0') ||
		(pgraft_guc_peer_cert_file && pgraft_guc_peer_cert_file[0] != '\0') ||
		(pgraft_guc_peer_key_file && pgraft_guc_peer_key_file[0] != '\0');
}

/*
 * Check that the timing settings go together.  Raft counts time in ticks, so
 * both timeouts must be whole numbers of ticks, and an election timeout of
 * fewer than ten heartbeat intervals lets a few delayed heartbeats start an
 * election against a healthy leader.
 *
 * Returns NULL if the settings are acceptable, and otherwise a palloc'd
 * sentence saying which rule they break.  The Go layer applies the same
 * rules (checkRaftTiming).
 */
char *
pgraft_check_timing(int tick_interval, int election_timeout,
					int heartbeat_interval)
{
	if (tick_interval <= 0)
		return psprintf("\"pgraft.tick_interval\" (%d ms) must be positive.",
						tick_interval);

	if (heartbeat_interval <= 0 || heartbeat_interval % tick_interval != 0)
		return psprintf("\"pgraft.heartbeat_interval\" (%d ms) must be a multiple of \"pgraft.tick_interval\" (%d ms).",
						heartbeat_interval, tick_interval);

	if (election_timeout <= 0 || election_timeout % tick_interval != 0)
		return psprintf("\"pgraft.election_timeout\" (%d ms) must be a multiple of \"pgraft.tick_interval\" (%d ms).",
						election_timeout, tick_interval);

	if (election_timeout / 10 < heartbeat_interval)
		return psprintf("\"pgraft.election_timeout\" (%d ms) must be at least ten times \"pgraft.heartbeat_interval\" (%d ms).",
						election_timeout, heartbeat_interval);

	return NULL;
}

/*
 * Validate configuration
 * Similar to etcd configuration validation
 */
void
pgraft_validate_configuration(void)
{
	/* Validate core cluster configuration */
	/*
	 * The token is what the members authenticate each other with, and the
	 * former default is known to everyone.
	 */
	if (!pgraft_guc_initial_cluster_token || pgraft_guc_initial_cluster_token[0] == '\0')
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: initial_cluster_token must be set"),
				 errhint("Set pgraft.initial_cluster_token to a random value, such as the output of \"openssl rand -hex 32\", that is the same on every node.")));
	if (strcmp(pgraft_guc_initial_cluster_token, PGRAFT_FORMER_DEFAULT_TOKEN) == 0)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: initial_cluster_token must not be the former default value"),
				 errhint("Set pgraft.initial_cluster_token to a random value, such as the output of \"openssl rand -hex 32\", that is the same on every node.")));

	if (!pgraft_guc_listen_peer_urls || strlen(pgraft_guc_listen_peer_urls) == 0)
	{
		elog(ERROR, "pgraft: listen_peer_urls must be set");
	}
	
	/* Validate initial_cluster format */
	if (!pgraft_guc_initial_cluster || strlen(pgraft_guc_initial_cluster) == 0)
	{
		elog(ERROR, "pgraft: initial_cluster must be set");
	}
	else
	{
		char	   *cluster_str;
		char	   *member_str;
		char	   *saveptr;
		int			member_count = 0;
		
		/* Parse and validate initial_cluster members */
		cluster_str = pstrdup(pgraft_guc_initial_cluster);
		member_str = strtok_r(cluster_str, ",", &saveptr);
		while (member_str != NULL)
		{
			char	   *equals_pos;
			char	   *name_part;
			char	   *url_part;
			char	   *written;
			
			/* Trim whitespace */
			while (*member_str && isspace((unsigned char) *member_str))
				member_str++;
			
			if (*member_str == '\0')
			{
				member_str = strtok_r(NULL, ",", &saveptr);
				continue;
			}
			
			/* The member is taken apart below; messages show it as written. */
			written = pstrdup(member_str);

			/* Find the '=' separator */
			equals_pos = strchr(member_str, '=');
			if (!equals_pos)
				elog(ERROR, "pgraft: invalid member \"%s\" in pgraft.initial_cluster (expected name=url)",
					 written);
			
			/* Split name and URL */
			*equals_pos = '\0';
			name_part = member_str;
			url_part = equals_pos + 1;
			while (*url_part && isspace((unsigned char) *url_part))
				url_part++;
			
			/* Take an explicit member ID off the name; reports a bad one */
			(void) pgraft_split_member_id(name_part);

			/* Validate name */
			if (strlen(name_part) == 0)
				elog(ERROR, "pgraft: invalid member \"%s\" in pgraft.initial_cluster (empty member name)",
					 written);
			
			/* Validate URL format */
			if (strncmp(url_part, "http://", 7) != 0 &&
				strncmp(url_part, "https://", 8) != 0)
				elog(ERROR, "pgraft: invalid member \"%s\" in pgraft.initial_cluster (the URL must start with http:// or https://)",
					 written);
			
			pfree(written);
			member_count++;
			elog(DEBUG2, "pgraft: validated cluster member: %s -> %s", name_part, url_part);
			member_str = strtok_r(NULL, ",", &saveptr);
		}
		pfree(cluster_str);
		
		if (member_count < 1)
		{
			elog(ERROR, "pgraft: initial_cluster must contain at least 1 member");
		}
		
		elog(DEBUG1, "pgraft: validated %d cluster members in initial_cluster", member_count);
	}
	
	/*
	 * TLS is turned on by the certificate settings, not by the scheme of a
	 * URL.  A node whose own URL says https:// with no certificate would run
	 * in plain text while its configuration reads as if it were protected.
	 */
	if (strncmp(pgraft_guc_listen_peer_urls, "https://", 8) == 0 &&
		!pgraft_peer_tls_configured())
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: listen_peer_urls is an https:// URL, but TLS is not configured"),
				 errhint("Set pgraft.cert_file and pgraft.key_file, or use an http:// URL.")));

	/* Validate cluster state */
	if (pgraft_guc_initial_cluster_state && strlen(pgraft_guc_initial_cluster_state) > 0)
	{
		if (strcmp(pgraft_guc_initial_cluster_state, "new") != 0 && strcmp(pgraft_guc_initial_cluster_state, "existing") != 0)
		{
			elog(ERROR, "pgraft: invalid initial_cluster_state '%s', must be 'new' or 'existing'", pgraft_guc_initial_cluster_state);
		}
	}

	/* Validate consensus settings */
	if (pgraft_guc_heartbeat_interval < 10 || pgraft_guc_heartbeat_interval > 10000)
	{
		elog(ERROR, "pgraft: invalid heartbeat_interval %d, must be between 10 and 10000 ms", 
			 pgraft_guc_heartbeat_interval);
	}

	if (pgraft_guc_election_timeout < 100 || pgraft_guc_election_timeout > 30000)
	{
		elog(ERROR, "pgraft: invalid election_timeout %d, must be between 100 and 30000 ms", 
			 pgraft_guc_election_timeout);
	}

	/* The timing settings must go together; a reload checks the same. */
	{
		char	   *reason = pgraft_check_timing(pgraft_guc_tick_interval,
												 pgraft_guc_election_timeout,
												 pgraft_guc_heartbeat_interval);

		if (reason != NULL)
			ereport(ERROR,
					(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
					 errmsg("pgraft: invalid timing settings"),
					 errdetail("%s", reason)));
	}

	/* Validate performance settings */
	if (pgraft_guc_snapshot_count < 100 || pgraft_guc_snapshot_count > 1000000)
	{
		elog(ERROR, "pgraft: invalid snapshot_count %d, must be between 100 and 1000000", 
			 pgraft_guc_snapshot_count);
	}

	elog(INFO, "pgraft: configuration validation completed successfully");
	/* The cluster token is a secret and is never logged. */
	elog(DEBUG1, "pgraft: name='%s', listen_peer_urls='%s'",
		 pgraft_guc_name ? pgraft_guc_name : "(null)",
		 pgraft_guc_listen_peer_urls ? pgraft_guc_listen_peer_urls : "(null)");
}

/*
 * Initialize GUC variables
 */
void
pgraft_guc_init(void)
{
	elog(DEBUG1, "pgraft: initializing GUC variables");
	/* GUC variables are automatically registered by DefineCustom*Variable */
}

/*
 * Shutdown GUC system
 */
void
pgraft_guc_shutdown(void)
{
	elog(DEBUG1, "pgraft: Shutting down GUC system");
	/* Cleanup if needed */
}

/*
 * Configuration parsing functions for etcd-compatible parameters
 */

/*
 * Parse comma-separated URL list
 */
/*
 * Parse a single URL into host and port
 * Format: http://host:port or https://host:port, where an IPv6 address is in
 * brackets as in any URL; host is returned without them
 * Returns: true on success, false on error
 */
bool
pgraft_parse_url(const char *url_str, char **host, int *port)
{
	const char *start;
	const char *colon_pos;
	const char *end;
	int			host_len;

	if (!url_str || strlen(url_str) == 0)
	{
		elog(WARNING, "pgraft: empty URL string");
		return false;
	}

	/* Skip http:// or https:// prefix */
	start = url_str;
	if (strncmp(start, "http://", 7) == 0)
	{
		start += 7;
	}
	else if (strncmp(start, "https://", 8) == 0)
	{
		start += 8;
	}

	/* Find the colon that separates host and port */
	if (*start == '[')
	{
		start++;
		host_len = strcspn(start, "]");
		colon_pos = start + host_len;
		if (*colon_pos == ']')
			colon_pos++;
	}
	else
	{
		host_len = strcspn(start, ":");
		colon_pos = start + host_len;
	}
	if (*colon_pos != ':')
	{
		elog(WARNING, "pgraft: no port found in URL: %s", url_str);
		return false;
	}

	/* Extract host */
	*host = (char *) palloc(host_len + 1);
	strncpy(*host, start, host_len);
	(*host)[host_len] = '\0';

	/* Extract port */
	end = colon_pos + 1;
	*port = atoi(end);

	if (*port <= 0 || *port > 65535)
	{
		elog(WARNING, "pgraft: invalid port %d in URL: %s", *port, url_str);
		pfree(*host);
		return false;
	}

	elog(DEBUG2, "pgraft: parsed URL '%s' -> host='%s', port=%d", url_str, *host, *port);
	return true;
}

void
pgraft_parse_url_list(const char *url_str, pgraft_url_list_t *url_list)
{
	char	   *str_copy;
	char	   *url_token;
	char	   *saveptr;
	int			url_count = 0;
	int			i;

	/* Initialize the structure */
	url_list->urls = NULL;
	url_list->count = 0;

	if (!url_str || strlen(url_str) == 0)
	{
		return;
	}
	
	/* Count URLs first */
	str_copy = pstrdup(url_str);
	url_token = strtok_r(str_copy, ",", &saveptr);
	while (url_token != NULL)
	{
		/* Trim whitespace */
		while (*url_token && isspace((unsigned char) *url_token))
			url_token++;
		
		if (*url_token != '\0')
		{
			url_count++;
		}
		url_token = strtok_r(NULL, ",", &saveptr);
	}
	pfree(str_copy);
	
	if (url_count == 0)
	{
		return;
	}
	
	/* Allocate array for URLs */
	url_list->urls = (char **) palloc(url_count * sizeof(char *));
	url_list->count = url_count;
	
	/* Parse URLs into array */
	str_copy = pstrdup(url_str);
	url_token = strtok_r(str_copy, ",", &saveptr);
	i = 0;
	while (url_token != NULL && i < url_count)
	{
		/* Trim whitespace */
		while (*url_token && isspace((unsigned char) *url_token))
			url_token++;
		
		if (*url_token != '\0')
		{
			url_list->urls[i] = pstrdup(url_token);
			i++;
		}
		url_token = strtok_r(NULL, ",", &saveptr);
	}
	pfree(str_copy);
	
	elog(DEBUG2, "pgraft: parsed %d URLs from '%s'", url_count, url_str);
}

/*
 * Split an explicit member ID off a member name of pgraft.initial_cluster.
 *
 * A member is written "name=url" or "name:id=url".  The name is cut at the
 * colon in place, and the ID returned; 0 means that none was given, and the
 * ID is then derived from the name.  Only a suffix made of digits alone is
 * an ID, so a name may contain a colon elsewhere.
 */
int32
pgraft_split_member_id(char *name)
{
	char	   *colon = strrchr(name, ':');
	char	   *end;
	char	   *p;
	long		id;

	if (colon == NULL || colon[1] == '\0')
		return 0;

	/* Trailing whitespace is not part of the ID */
	end = colon + strlen(colon);
	while (end > colon + 1 && isspace((unsigned char) end[-1]))
		end--;
	for (p = colon + 1; p < end; p++)
	{
		if (!isdigit((unsigned char) *p))
			return 0;
	}
	if (p == colon + 1)
		return 0;

	errno = 0;
	id = strtol(colon + 1, NULL, 10);
	if (errno != 0 || id < 1 || id > PG_INT32_MAX)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: invalid member ID in initial_cluster: %s", name),
				 errdetail("A member ID must be between 1 and %d.", PG_INT32_MAX)));

	*colon = '\0';
	return (int32) id;
}

/*
 * Parse initial_cluster string into cluster members
 */
void
pgraft_parse_initial_cluster(const char *cluster_str, pgraft_cluster_member_t **members, int *count)
{
	char	   *str_copy;
	char	   *member_token;
	char	   *saveptr;
	int			member_count = 0;
	int			i;
	
	/* Initialize */
	*members = NULL;
	*count = 0;
	
	if (!cluster_str || strlen(cluster_str) == 0)
	{
		elog(WARNING, "pgraft: initial_cluster is empty");
		return;
	}
	
	/* Count members first */
	str_copy = pstrdup(cluster_str);
	member_token = strtok_r(str_copy, ",", &saveptr);
	while (member_token != NULL)
	{
		/* Trim whitespace */
		while (*member_token && isspace((unsigned char) *member_token))
			member_token++;
		
		if (*member_token != '\0')
		{
			member_count++;
		}
		member_token = strtok_r(NULL, ",", &saveptr);
	}
	pfree(str_copy);
	
	if (member_count == 0)
	{
		elog(WARNING, "pgraft: no valid members found in initial_cluster");
		return;
	}
	
	/* Allocate array for members */
	*members = (pgraft_cluster_member_t *) palloc(member_count * sizeof(pgraft_cluster_member_t));
	*count = member_count;
	
	/* Parse members into array */
	str_copy = pstrdup(cluster_str);
	member_token = strtok_r(str_copy, ",", &saveptr);
	i = 0;
	while (member_token != NULL && i < member_count)
	{
		char	   *equals_pos;
		char	   *name_part;
		char	   *url_part;
		
		/* Trim whitespace */
		while (*member_token && isspace((unsigned char) *member_token))
			member_token++;
		
		if (*member_token == '\0')
		{
			member_token = strtok_r(NULL, ",", &saveptr);
			continue;
		}
		
		/* Find the '=' separator */
		equals_pos = strchr(member_token, '=');
		if (!equals_pos)
			elog(ERROR, "pgraft: invalid member \"%s\" in pgraft.initial_cluster (expected name=url)",
				 member_token);
		
		/* Split name and URL */
		*equals_pos = '\0';
		name_part = member_token;
		url_part = equals_pos + 1;
		
		/* Trim whitespace from parts */
		while (*name_part && isspace((unsigned char) *name_part))
			name_part++;
		while (*url_part && isspace((unsigned char) *url_part))
			url_part++;
		
		/* Store member */
		(*members)[i].id = pgraft_split_member_id(name_part);
		(*members)[i].name = pstrdup(name_part);
		(*members)[i].peer_url = pstrdup(url_part);
		
		elog(DEBUG2, "pgraft: parsed cluster member: %s -> %s", name_part, url_part);
		i++;
		
		member_token = strtok_r(NULL, ",", &saveptr);
	}
	pfree(str_copy);
	
	elog(DEBUG1, "pgraft: parsed %d cluster members from initial_cluster", member_count);
}

/*
 * Parse all configuration from GUC variables into structured format
 */
void
pgraft_parse_configuration(pgraft_parsed_config_t *config)
{
	/* Initialize the structure */
	memset(config, 0, sizeof(pgraft_parsed_config_t));
	
	/* Parse cluster configuration */
	pgraft_parse_initial_cluster(pgraft_guc_initial_cluster, &config->cluster_members, &config->cluster_member_count);
	config->cluster_state = pgraft_guc_initial_cluster_state ? pstrdup(pgraft_guc_initial_cluster_state) : NULL;
	config->cluster_token = pgraft_guc_initial_cluster_token ? pstrdup(pgraft_guc_initial_cluster_token) : NULL;
	
	/* Parse URL lists */
	pgraft_parse_url_list(pgraft_guc_listen_peer_urls, &config->peer_urls);
	pgraft_parse_url_list(pgraft_guc_listen_client_urls, &config->client_urls);
	pgraft_parse_url_list(pgraft_guc_advertise_client_urls, &config->advertise_client_urls);
	
	/* Parse consensus settings */
	config->election_timeout = pgraft_guc_election_timeout;
	config->heartbeat_interval = pgraft_guc_heartbeat_interval;
	config->snapshot_count = pgraft_guc_snapshot_count;
	config->quota_backend_bytes = pgraft_guc_quota_backend_bytes;
	config->max_request_bytes = pgraft_guc_max_request_bytes;
	
	/* Parse logging settings */
	config->log_level = pgraft_guc_log_level;
	
	/* Parse security settings */
	config->client_cert_auth = pgraft_guc_client_cert_auth;
	config->trusted_ca_file = pgraft_guc_trusted_ca_file ? pstrdup(pgraft_guc_trusted_ca_file) : NULL;
	config->cert_file = pgraft_guc_cert_file ? pstrdup(pgraft_guc_cert_file) : NULL;
	config->key_file = pgraft_guc_key_file ? pstrdup(pgraft_guc_key_file) : NULL;
	config->client_cert_file = pgraft_guc_client_cert_file ? pstrdup(pgraft_guc_client_cert_file) : NULL;
	config->client_key_file = pgraft_guc_client_key_file ? pstrdup(pgraft_guc_client_key_file) : NULL;
	config->peer_trusted_ca_file = pgraft_guc_peer_trusted_ca_file ? pstrdup(pgraft_guc_peer_trusted_ca_file) : NULL;
	config->peer_cert_file = pgraft_guc_peer_cert_file ? pstrdup(pgraft_guc_peer_cert_file) : NULL;
	config->peer_key_file = pgraft_guc_peer_key_file ? pstrdup(pgraft_guc_peer_key_file) : NULL;
	config->peer_client_cert_auth = pgraft_guc_peer_client_cert_auth;
	
	
	elog(INFO, "pgraft: parsed configuration with %d cluster members", config->cluster_member_count);
}

/*
 * Free parsed configuration structure
 */
void
pgraft_free_parsed_config(pgraft_parsed_config_t *config)
{
	int i;
	
	if (!config)
		return;
	
	/* Free cluster members */
	if (config->cluster_members)
	{
		for (i = 0; i < config->cluster_member_count; i++)
		{
			if (config->cluster_members[i].name)
				pfree(config->cluster_members[i].name);
			if (config->cluster_members[i].peer_url)
				pfree(config->cluster_members[i].peer_url);
		}
		pfree(config->cluster_members);
	}
	
	/* Free URL lists */
	if (config->peer_urls.urls)
	{
		for (i = 0; i < config->peer_urls.count; i++)
			pfree(config->peer_urls.urls[i]);
		pfree(config->peer_urls.urls);
	}
	
	if (config->client_urls.urls)
	{
		for (i = 0; i < config->client_urls.count; i++)
			pfree(config->client_urls.urls[i]);
		pfree(config->client_urls.urls);
	}
	
	if (config->advertise_client_urls.urls)
	{
		for (i = 0; i < config->advertise_client_urls.count; i++)
			pfree(config->advertise_client_urls.urls[i]);
		pfree(config->advertise_client_urls.urls);
	}
	
	/* Free string fields */
	if (config->cluster_state) pfree(config->cluster_state);
	if (config->cluster_token) pfree(config->cluster_token);
	if (config->trusted_ca_file) pfree(config->trusted_ca_file);
	if (config->cert_file) pfree(config->cert_file);
	if (config->key_file) pfree(config->key_file);
	if (config->client_cert_file) pfree(config->client_cert_file);
	if (config->client_key_file) pfree(config->client_key_file);
	if (config->peer_trusted_ca_file) pfree(config->peer_trusted_ca_file);
	if (config->peer_cert_file) pfree(config->peer_cert_file);
	if (config->peer_key_file) pfree(config->peer_key_file);
	
	/* Zero out the structure */
	memset(config, 0, sizeof(pgraft_parsed_config_t));
}

/*
 * pgraft.data_dir
 *
 * The directory holds one member's raft state, and that state must never
 * reach another member.  Inside the PostgreSQL data directory it would:
 * pg_basebackup copies it to every standby built from this node.  So the
 * setting has no default and must name an absolute path outside the data
 * directory.  The old default, "default.etcd", was relative and so resolved
 * inside it; a node that relied on it is told to move the directory rather
 * than left to start with empty state somewhere else.
 */
#define PGRAFT_OLD_DATA_DIR		"default.etcd"
#define PGRAFT_DATA_DIR_ADVICE \
	"Set pgraft.data_dir to an absolute path outside the PostgreSQL data directory, for example /var/lib/pgraft, and restart the server."

/* Outcome of the check; the setting cannot change while the server runs. */
static int	data_dir_checked = 0;	/* 0 not yet, 1 usable, -1 refused */
static char data_dir_msg[2 * MAXPGPATH + 128];
static char data_dir_detail[2 * MAXPGPATH + 256];
static char data_dir_hint[MAXPGPATH + 512];

/*
 * Resolve symbolic links and ".." in an absolute path whose last components
 * need not exist yet.  The result is malloc'd; NULL with errno set if the
 * path cannot be resolved.
 */
static char *
pgraft_resolve_path(const char *path)
{
	char		head[MAXPGPATH];
	char		tail[MAXPGPATH];
	char		tmp[MAXPGPATH];

	if (strlen(path) >= MAXPGPATH)
	{
		errno = ENAMETOOLONG;
		return NULL;
	}
	strlcpy(head, path, sizeof(head));
	tail[0] = '\0';

	for (;;)
	{
		char	   *resolved;
		char	   *sep;
		size_t		len;
		struct stat st;

		resolved = realpath(head, NULL);
		if (resolved != NULL)
		{
			char	   *result;

			len = strlen(resolved) + strlen(tail) + 1;
			result = malloc(len);
			if (result != NULL)
				snprintf(result, len, "%s%s", resolved, tail);
			else
				errno = ENOMEM;
			free(resolved);
			return result;
		}
		if (errno != ENOENT)
			return NULL;

		/* A symbolic link to nowhere exists, but leads nowhere known. */
		if (lstat(head, &st) == 0)
		{
			errno = ENOENT;
			return NULL;
		}

		/* Move the last component, which does not exist, to the tail. */
		len = strlen(head);
		while (len > 1 && head[len - 1] == '/')
			head[--len] = '\0';
		sep = strrchr(head, '/');
		if (sep == NULL || sep[1] == '\0')
			return NULL;		/* not even the root exists */

		/*
		 * ".." below a directory that does not exist cannot be followed, and
		 * dropping it by its spelling could step over a symbolic link.
		 */
		if (strcmp(sep + 1, "..") == 0)
		{
			errno = EINVAL;
			return NULL;
		}
		if (strcmp(sep + 1, ".") != 0)
		{
			if (snprintf(tmp, sizeof(tmp), "/%s%s", sep + 1, tail) >= (int) sizeof(tmp))
			{
				errno = ENAMETOOLONG;
				return NULL;
			}
			strlcpy(tail, tmp, sizeof(tail));
		}
		if (sep == head)
			sep[1] = '\0';
		else
			*sep = '\0';
	}
}

/*
 * Say what to set, or, when the refused directory already holds something,
 * that it has to be moved first.
 */
static void
pgraft_data_dir_set_hint(const char *existing)
{
	struct stat st;

	if (existing != NULL && stat(existing, &st) == 0)
		snprintf(data_dir_hint, sizeof(data_dir_hint),
				 "This node's raft state is in \"%s\". Stop the server, move that directory out of the PostgreSQL data directory, set pgraft.data_dir to its new absolute path and start the server. Do not start with an empty directory: the node would lose its raft state.",
				 existing);
	else
		strlcpy(data_dir_hint, PGRAFT_DATA_DIR_ADVICE, sizeof(data_dir_hint));
}

static void
pgraft_data_dir_examine(void)
{
	const char *dir = pgraft_guc_data_dir;
	char		inside[MAXPGPATH];
	char	   *pgdata;
	char	   *resolved;

	data_dir_checked = -1;
	data_dir_detail[0] = '\0';

	if (dir == NULL || dir[0] == '\0')
	{
		snprintf(data_dir_msg, sizeof(data_dir_msg),
				 "pgraft: pgraft.data_dir is not set");
		snprintf(data_dir_detail, sizeof(data_dir_detail),
				 "pgraft keeps this node's raft state there. The setting has no default, because the directory must be outside the PostgreSQL data directory: a base backup would copy this member's raft state to another node.");
		snprintf(inside, sizeof(inside), "%s/%s", DataDir, PGRAFT_OLD_DATA_DIR);
		pgraft_data_dir_set_hint(inside);
		return;
	}

	if (!is_absolute_path(dir))
	{
		snprintf(data_dir_msg, sizeof(data_dir_msg),
				 "pgraft: pgraft.data_dir \"%s\" is a relative path", dir);
		snprintf(data_dir_detail, sizeof(data_dir_detail),
				 "A relative path is inside the PostgreSQL data directory \"%s\", where a base backup would copy this member's raft state to another node.",
				 DataDir);
		snprintf(inside, sizeof(inside), "%s/%s", DataDir, dir);
		pgraft_data_dir_set_hint(inside);
		return;
	}

	resolved = pgraft_resolve_path(dir);
	if (resolved == NULL)
	{
		snprintf(data_dir_msg, sizeof(data_dir_msg),
				 "pgraft: could not resolve pgraft.data_dir \"%s\": %s",
				 dir, strerror(errno));
		snprintf(data_dir_detail, sizeof(data_dir_detail),
				 "pgraft has to know where the directory really is, to make sure that it is outside the PostgreSQL data directory.");
		pgraft_data_dir_set_hint(NULL);
		return;
	}

	/* Compare real locations, so a symbolic link or ".." does not hide one. */
	pgdata = realpath(DataDir, NULL);
	if (path_is_prefix_of_path(pgdata ? pgdata : DataDir, resolved))
	{
		snprintf(data_dir_msg, sizeof(data_dir_msg),
				 "pgraft: pgraft.data_dir \"%s\" is inside the PostgreSQL data directory",
				 dir);
		snprintf(data_dir_detail, sizeof(data_dir_detail),
				 "It resolves to \"%s\", and the data directory is \"%s\". A base backup would copy this member's raft state to another node.",
				 resolved, pgdata ? pgdata : DataDir);
		pgraft_data_dir_set_hint(resolved);
	}
	else
		data_dir_checked = 1;

	if (pgdata != NULL)
		free(pgdata);
	free(resolved);
}

/*
 * Check that pgraft.data_dir may be used.  If not, report why at elevel and,
 * unless that raised an error, return false.
 */
bool
pgraft_check_data_dir(int elevel)
{
	if (data_dir_checked == 0)
		pgraft_data_dir_examine();

	if (data_dir_checked > 0)
		return true;

	ereport(elevel,
			(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
			 errmsg("%s", data_dir_msg),
			 errdetail("%s", data_dir_detail),
			 errhint("%s", data_dir_hint)));
	return false;
}

/*
 * pgraft.data_dir, or NULL if it may not be used.  Says nothing: the worker
 * reports the reason when it refuses to start raft.
 */
const char *
pgraft_data_dir(void)
{
	if (data_dir_checked == 0)
		pgraft_data_dir_examine();

	return (data_dir_checked > 0) ? pgraft_guc_data_dir : NULL;
}
