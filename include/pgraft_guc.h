#ifndef PGRAFT_GUC_H
#define PGRAFT_GUC_H

#include "postgres.h"
#include "utils/guc.h"

/* Configuration data structures for etcd-compatible parameters */

/* Cluster member structure */
typedef struct {
	char	   *name;
	char	   *peer_url;
	int32		id;				/* from the name:id form, or 0 */
} pgraft_cluster_member_t;

/* URL list structure for comma-separated URLs */
typedef struct {
	char	  **urls;
	int			count;
} pgraft_url_list_t;

/* Configuration structure to hold parsed values */
typedef struct {
	/* Cluster configuration */
	pgraft_cluster_member_t *cluster_members;
	int			cluster_member_count;
	char	   *cluster_state;
	char	   *cluster_token;
	
	/* URL lists */
	pgraft_url_list_t peer_urls;
	pgraft_url_list_t client_urls;
	pgraft_url_list_t advertise_client_urls;
	
	/* Consensus settings */
	int			election_timeout;
	int			heartbeat_interval;
	int			snapshot_count;
	int			quota_backend_bytes;
	int			max_request_bytes;
	
	/* Logging settings */
	int			log_level;
	
	/* Security settings */
	bool		client_cert_auth;
	char	   *trusted_ca_file;
	char	   *cert_file;
	char	   *key_file;
	char	   *client_cert_file;
	char	   *client_key_file;
	char	   *peer_trusted_ca_file;
	char	   *peer_cert_file;
	char	   *peer_key_file;
	bool		peer_client_cert_auth;
} pgraft_parsed_config_t;

/* etcd-compatible core cluster configuration - exact same parameter names and types as etcd */
extern char	   *pgraft_guc_name;
extern char	   *pgraft_guc_data_dir;
extern char	   *pgraft_guc_initial_cluster;
extern char	   *pgraft_guc_initial_cluster_state;
extern bool		pgraft_guc_force_new_cluster;
extern char	   *pgraft_guc_initial_snapshot;
extern char	   *pgraft_guc_initial_cluster_token;

/* The default token up to 2.0.  Raft does not start with it. */
#define PGRAFT_FORMER_DEFAULT_TOKEN	"etcd-cluster"

extern char	   *pgraft_guc_advertise_client_urls;
extern char	   *pgraft_guc_listen_client_urls;
extern char	   *pgraft_guc_listen_peer_urls;

/* etcd-compatible consensus settings - exact same parameter names and types as etcd */
extern int		pgraft_guc_election_timeout;
extern int		pgraft_guc_heartbeat_interval;
extern int		pgraft_guc_tick_interval;
extern int		pgraft_guc_snapshot_count;
extern int		pgraft_guc_quota_backend_bytes;
extern int		pgraft_guc_max_request_bytes;

/*
 * Values of pgraft.log_level, in increasing severity.  They match the
 * constants in pgraft_go.go.
 */
#define PGRAFT_LOG_DEBUG	0
#define PGRAFT_LOG_INFO		1
#define PGRAFT_LOG_WARN		2
#define PGRAFT_LOG_ERROR	3

extern int		pgraft_guc_log_level;

/* etcd-compatible security settings - exact same parameter names and types as etcd */
extern bool		pgraft_guc_client_cert_auth;
extern char	   *pgraft_guc_trusted_ca_file;
extern char	   *pgraft_guc_cert_file;
extern char	   *pgraft_guc_key_file;
extern char	   *pgraft_guc_client_cert_file;
extern char	   *pgraft_guc_client_key_file;
extern char	   *pgraft_guc_peer_trusted_ca_file;
extern char	   *pgraft_guc_peer_cert_file;
extern char	   *pgraft_guc_peer_key_file;
extern bool		pgraft_guc_peer_client_cert_auth;

/* The client port; the names without "api" belong to the peer transport */
extern char	   *pgraft_guc_client_api_cert_file;
extern char	   *pgraft_guc_client_api_key_file;
extern char	   *pgraft_guc_client_api_trusted_ca_file;
extern bool		pgraft_guc_client_api_cert_auth;
extern char	   *pgraft_guc_client_api_password_file;
extern char	   *pgraft_guc_client_api_access_file;
extern int		pgraft_guc_client_api_max_connections;
extern int		pgraft_guc_client_api_request_timeout;
extern int		pgraft_guc_client_api_metrics;

/* PostgreSQL-specific settings (not in etcd) */
extern char	   *pgraft_guc_go_library_path;
extern int		pgraft_guc_worker_restart_delay;
extern int		pgraft_max_log_entries;
extern int		pgraft_write_timeout;
extern int		pgraft_guc_history_revisions;
extern int		pgraft_guc_history_max_bytes;
extern char	   *pgraft_guc_notify_database;

/* GUC functions */
void		pgraft_guc_init(void);
void		pgraft_guc_shutdown(void);
void		pgraft_register_guc_variables(void);
void		pgraft_validate_configuration(void);
char	   *pgraft_check_timing(int tick_interval, int election_timeout,
								int heartbeat_interval);
bool		pgraft_check_data_dir(int elevel);
const char *pgraft_data_dir(void);
void		pgraft_reject_removed_settings(void);

/* Configuration parsing functions */
void		pgraft_parse_configuration(pgraft_parsed_config_t *config);
void		pgraft_parse_initial_cluster(const char *cluster_str, pgraft_cluster_member_t **members, int *count);
int32		pgraft_split_member_id(char *name);
void		pgraft_parse_url_list(const char *url_str, pgraft_url_list_t *url_list);
bool		pgraft_parse_url(const char *url_str, char **host, int *port);
void		pgraft_free_parsed_config(pgraft_parsed_config_t *config);

/* GUC validation functions - TODO: implement proper PostgreSQL GUC callbacks */

#endif
