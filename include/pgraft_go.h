#ifndef PGRAFT_GO_H
#define PGRAFT_GO_H

#include "postgres.h"

#include "pgraft_client_go.h"
#include "pgraft_lease_go.h"

/* Cluster member structure - parsed from initial_cluster */
typedef struct pgraft_go_cluster_member {
	char   *name;          /* Member name (e.g., "primary1") */
	char   *peer_host;     /* Peer host/IP (e.g., "127.0.0.1") */
	int		peer_port;     /* Peer port (e.g., 2380) */
	int		member_id;     /* ID from the name:id form, or 0 */
} pgraft_go_cluster_member_t;

/* Configuration structure for Go init (etcd-style) */
typedef struct pgraft_go_config {
	int		node_id;
	char   *cluster_id;
	char   *address;
	int		port;
	char   *data_dir;
	
	/* Parsed cluster members (from initial_cluster) */
	pgraft_go_cluster_member_t *cluster_members;
	int		cluster_member_count;
	
	int		initial_cluster_state;
	int		force_new_cluster;
	char   *name;
	
	/* Parsed URL - split into host/port */
	char   *listen_peer_host;
	int		listen_peer_port;

	/* The client port; the Go layer parses these itself (client_config.go) */
	char   *listen_client_urls;
	char   *advertise_client_urls;
	char   *client_api_cert_file;
	char   *client_api_key_file;
	char   *client_api_trusted_ca_file;
	int		client_api_cert_auth;
	char   *client_api_password_file;
	char   *client_api_access_file;
	int		client_api_max_connections;
	int		client_api_request_timeout;
	int		client_api_metrics;
	int		election_timeout;
	int		heartbeat_interval;
	int		tick_interval;
	int		snapshot_interval;
	int		quota_backend_bytes;
	int		max_request_bytes;
	int		client_cert_auth;
	char   *trusted_ca_file;
	char   *cert_file;
	char   *key_file;
	char   *client_cert_file;
	char   *client_key_file;
	char   *peer_trusted_ca_file;
	char   *peer_cert_file;
	char   *peer_key_file;
	int		peer_client_cert_auth;

	/*
	 * pgraft.initial_snapshot, NULL if it is not set, and what
	 * pgraft_restore_prepare() made of it: either an error, or the store for
	 * the new cluster, malloc'd.
	 */
	char   *restore_file;
	char   *restore_error;
	char   *restore_digest;
	char   *restore_image;
	unsigned long restore_image_len;
	unsigned long long restore_index;
} pgraft_go_config_t;

/*
 * Results of pgraft_go_transfer_leadership, which returns the new leader's
 * ID on success.  They match the constants in pgraft_go.go.
 */
#define PGRAFT_GO_NOT_RUNNING			(-1)
#define PGRAFT_GO_STOPPED				(-5)
#define PGRAFT_GO_TRANSFER_NOT_LEADER	(-10)
#define PGRAFT_GO_TRANSFER_NOT_VOTER	(-11)
#define PGRAFT_GO_TRANSFER_UNREACHABLE	(-12)
#define PGRAFT_GO_TRANSFER_NO_TARGET	(-13)
#define PGRAFT_GO_TRANSFER_FAILED		(-14)
/* Results of the Go membership functions that have their own message */
#define PGRAFT_GO_NOT_CAUGHT_UP	(-6)	/* learner too far behind to promote */
#define PGRAFT_GO_WRONG_ROLE	(-7)	/* member has the other role, or none */
#define PGRAFT_GO_LAST_VOTER	(-8)	/* no voting member would be left */
#define PGRAFT_GO_CHANGE_PENDING	(-9)	/* an earlier change is not finished */
#define PGRAFT_GO_TIMED_OUT		(-4)	/* proposed, but not applied in time */

/*
 * Results of pgraft_go_append_start and pgraft_go_append_poll, and of the
 * same functions for announcements, that need special treatment.  After the last two the entry may still be committed.
 */
#define PGRAFT_GO_APPEND_PENDING	1		/* no outcome yet, poll again */
#define PGRAFT_GO_APPEND_TIMED_OUT	(-4)
#define PGRAFT_GO_APPEND_STOPPED	(-5)

/* Function pointers for Go functions */
/* Legacy init; the Go library no longer exports it (see pgraft_go_get_init_func) */
typedef int (*pgraft_go_init_func) (int nodeID, char *address, int port);
typedef int (*pgraft_go_init_config_func) (pgraft_go_config_t *config);
typedef int (*pgraft_go_start_func) (void);
typedef int (*pgraft_go_stop_func) (void);
typedef int (*pgraft_go_add_peer_func) (int nodeID, char *address, int port);
typedef int (*pgraft_go_remove_peer_func) (int nodeID);
typedef int (*pgraft_go_transfer_leadership_func) (int nodeID);
typedef int (*pgraft_go_add_learner_func) (int nodeID, char *address, int port);
typedef int (*pgraft_go_promote_learner_func) (int nodeID);
typedef char *(*pgraft_go_get_state_func) (void);
typedef int64_t (*pgraft_go_get_leader_func) (void);
typedef int64_t (*pgraft_go_get_term_func) (void);
typedef int (*pgraft_go_is_initialized_func) (void);
typedef int (*pgraft_go_is_leader_func) (void);
typedef int (*pgraft_go_append_start_func) (char *data, int length);
typedef int (*pgraft_go_append_poll_func) (int wait_ms);
typedef int (*pgraft_go_announce_start_func) (char *data, int length);
typedef int (*pgraft_go_announce_poll_func) (void);
typedef char *(*pgraft_go_get_network_status_func) (void);
typedef void (*pgraft_go_free_string_func) (char *str);
typedef int (*pgraft_go_update_cluster_state_func) (int64_t leaderID, int64_t currentTerm, const char *state);
typedef int (*pgraft_go_start_network_server_func) (int port);
typedef int (*pgraft_go_trigger_heartbeat_func) (void);
typedef char *(*pgraft_go_get_nodes_func) (void);
typedef int64_t (*pgraft_go_get_node_id_func) (void);
typedef char *(*pgraft_go_version_func) (void);
typedef void (*pgraft_go_cleanup_func) (void);
typedef int64_t (*pgraft_go_settled_term_func) (void);


/* C wrappers for Go functions */
extern int pgraft_go_init_with_config(pgraft_go_config_t *config);  /* New etcd-style */
extern int pgraft_go_start(void);
extern int pgraft_go_start_background(void);  /* Start ticker and background processing */
extern int pgraft_go_stop(void);
extern int pgraft_go_connect_to_peers(void);
extern int pgraft_go_add_peer(int nodeID, char *address, int port);
extern int pgraft_go_remove_peer(int nodeID);
extern int pgraft_go_add_learner(int nodeID, char *address, int port);
extern int pgraft_go_promote_learner(int nodeID);
extern char *pgraft_go_get_state(void);
extern int64_t pgraft_go_get_leader(void);
extern int64_t pgraft_go_get_term(void);
extern int pgraft_go_is_initialized(void);
extern int pgraft_go_is_leader(void);
extern int pgraft_go_append_start(char *data, int length);
extern int pgraft_go_append_poll(int wait_ms);
extern int pgraft_go_announce_start(char *data, int length);
extern int pgraft_go_announce_poll(void);
extern int64_t pgraft_go_settled_term(void);
extern char *pgraft_go_get_network_status(void);
extern void pgraft_go_free_string(char *str);
extern int pgraft_go_update_cluster_state(int64_t leaderID, int64_t currentTerm, const char *state);
extern int pgraft_go_start_network_server(int port);
extern int pgraft_go_trigger_heartbeat(void);
extern int64_t pgraft_go_get_node_id(void);

/*
 * Whether every member of the cluster has announced a feature (see
 * features.go).  Only the worker's process knows the members.
 */
#define PGRAFT_FEATURE_LONG_KEYS	2
#define PGRAFT_FEATURE_AUTH_STORE	3
extern bool pgraft_go_cluster_supports(int feature);

extern int pgraft_go_tick(void);  /* Worker-driven tick function */
extern int pgraft_go_apply_settings(int tick_interval, int election_timeout,
									int heartbeat_interval, int snapshot_count);

/* The client port and its requests (see client_export.go) */
extern int pgraft_go_client_start(int *wake_fd, char *reason, size_t reason_size);
extern void pgraft_go_client_wake(bool again);
extern bool pgraft_go_client_next(uint64 applied, pgraft_client_request *req);
extern void pgraft_go_client_complete(uint64 id, int status, const char *data, size_t len);
extern bool pgraft_go_client_awaits(const char *client_id);
extern void pgraft_go_client_outcome(const char *client_id, int status, const char *data, size_t len);
extern void pgraft_go_client_report(const pgraft_client_store_report *report);

/*
 * The leases in the store, for the Go layer to keep their time (see
 * lease.go).  Only the worker calls these.
 */
extern void pgraft_go_lease_changing(void);
extern void pgraft_go_lease_changed(void);
extern void pgraft_go_lease_granted(int64 lease_id, int64 ttl, uint64 grant_index);
extern void pgraft_go_lease_removed(int64 lease_id, uint64 grant_index);
extern void pgraft_go_lease_load(const pgraft_go_lease *leases, size_t nleases);

/*
 * The cluster version (see features.go).  Only the worker calls these.
 */
extern int	pgraft_go_set_cluster_version(int version, int *oldest, int *latest);
extern void pgraft_go_raise_cluster_version(void);

/*
 * The client users and roles in the store, for the Go layer to check clients
 * against (see client_auth_store.go).  Only the worker calls this.
 */
extern void pgraft_go_auth_load(const char *data, size_t len);

extern void cleanup_pgraft(void);

/* C-side Go library management functions */
extern bool pgraft_go_is_loaded(void);
extern int pgraft_go_load_library(void);
extern void pgraft_go_unload_library(void);
extern void pgraft_go_init_shared_memory(void);

/* Go function pointer accessors (C-side) */
extern pgraft_go_init_func pgraft_go_get_init_func(void);
extern pgraft_go_start_func pgraft_go_get_start_func(void);
extern pgraft_go_stop_func pgraft_go_get_stop_func(void);
extern pgraft_go_add_peer_func pgraft_go_get_add_peer_func(void);
extern pgraft_go_remove_peer_func pgraft_go_get_remove_peer_func(void);
extern pgraft_go_transfer_leadership_func pgraft_go_get_transfer_leadership_func(void);
extern pgraft_go_add_learner_func pgraft_go_get_add_learner_func(void);
extern pgraft_go_promote_learner_func pgraft_go_get_promote_learner_func(void);
extern pgraft_go_get_leader_func pgraft_go_get_get_leader_func(void);
extern pgraft_go_get_term_func pgraft_go_get_get_term_func(void);
extern pgraft_go_is_leader_func pgraft_go_get_is_leader_func(void);
extern pgraft_go_get_nodes_func pgraft_go_get_get_nodes_func(void);
extern pgraft_go_get_node_id_func pgraft_go_get_get_node_id_func(void);
extern pgraft_go_version_func pgraft_go_get_version_func(void);
extern pgraft_go_start_network_server_func pgraft_go_get_start_network_server_func(void);
extern pgraft_go_trigger_heartbeat_func pgraft_go_get_trigger_heartbeat_func(void);
extern pgraft_go_free_string_func pgraft_go_get_free_string_func(void);
extern pgraft_go_update_cluster_state_func pgraft_go_get_update_cluster_state_func(void);

#endif
