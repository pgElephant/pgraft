/*-------------------------------------------------------------------------
 *
 * pgraft_go.c
 *      Go library interface for pgraft
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"
#include "miscadmin.h"
#include "storage/ipc.h"
#include "utils/elog.h"
#include "utils/guc.h"

#include <dlfcn.h>
#include <unistd.h>

#include "../include/pgraft.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_state.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_stats.h"

/* Platform-specific library extension */
#ifdef __APPLE__
#define GO_LIB_NAME "pgraft_go.dylib"
#else
#define GO_LIB_NAME "pgraft_go.so"
#endif

/* Function declarations */
static int pgraft_go_load_symbols(void);
static int pgraft_go_check_version(void);

/* Global variables */
static void *go_lib_handle = NULL;

/* Function pointers */
static pgraft_go_init_config_func pgraft_go_init_config_ptr = NULL;
static pgraft_go_start_func pgraft_go_start_ptr = NULL;
static pgraft_go_start_func pgraft_go_start_background_ptr = NULL;  /* Same signature as start */
static pgraft_go_stop_func pgraft_go_stop_ptr = NULL;
static pgraft_go_add_peer_func pgraft_go_add_peer_ptr = NULL;
static pgraft_go_remove_peer_func pgraft_go_remove_peer_ptr = NULL;
static pgraft_go_transfer_leadership_func pgraft_go_transfer_leadership_ptr = NULL;
static pgraft_go_add_learner_func pgraft_go_add_learner_ptr = NULL;
static pgraft_go_promote_learner_func pgraft_go_promote_learner_ptr = NULL;
static pgraft_go_get_leader_func pgraft_go_get_leader_ptr = NULL;
static pgraft_go_get_term_func pgraft_go_get_term_ptr = NULL;
static pgraft_go_get_node_id_func pgraft_go_get_node_id_ptr = NULL;
static pgraft_go_is_initialized_func pgraft_go_is_initialized_ptr = NULL;
static pgraft_go_is_leader_func pgraft_go_is_leader_ptr = NULL;
static pgraft_go_append_start_func pgraft_go_append_start_ptr = NULL;
static pgraft_go_append_poll_func pgraft_go_append_poll_ptr = NULL;
static pgraft_go_announce_start_func pgraft_go_announce_start_ptr = NULL;
static pgraft_go_announce_poll_func pgraft_go_announce_poll_ptr = NULL;
static pgraft_go_get_nodes_func pgraft_go_get_nodes_ptr = NULL;
static pgraft_go_version_func pgraft_go_version_ptr = NULL;
static pgraft_go_start_network_server_func pgraft_go_start_network_server_ptr = NULL;
static pgraft_go_trigger_heartbeat_func pgraft_go_trigger_heartbeat_ptr = NULL;
static pgraft_go_free_string_func pgraft_go_free_string_ptr = NULL;
static pgraft_go_update_cluster_state_func pgraft_go_update_cluster_state_ptr = NULL;
static pgraft_go_settled_term_func pgraft_go_settled_term_ptr = NULL;

/* Resolved lazily on first tick; cleared by pgraft_go_reset_symbols(). */
typedef int (*pgraft_go_tick_func) (void);
static pgraft_go_tick_func pgraft_go_tick_ptr = NULL;
typedef int (*pgraft_go_get_stats_func) (pgraft_go_stats *stats);
static pgraft_go_get_stats_func pgraft_go_get_stats_ptr = NULL;
typedef int (*pgraft_go_apply_settings_func) (int tick_interval, int election_timeout,
											  int heartbeat_interval, int snapshot_count);
static pgraft_go_apply_settings_func pgraft_go_apply_settings_ptr = NULL;
typedef int (*pgraft_go_client_start_func) (int *wake_fd, char *reason, unsigned long reason_size);
static pgraft_go_client_start_func pgraft_go_client_start_ptr = NULL;
typedef void (*pgraft_go_client_wake_func) (int again);
static pgraft_go_client_wake_func pgraft_go_client_wake_ptr = NULL;
typedef int (*pgraft_go_client_next_func) (unsigned long long applied, pgraft_client_request *req);
static pgraft_go_client_next_func pgraft_go_client_next_ptr = NULL;
typedef void (*pgraft_go_client_complete_func) (unsigned long long id, int status,
												const char *data, unsigned long len);
static pgraft_go_client_complete_func pgraft_go_client_complete_ptr = NULL;
typedef void (*pgraft_go_lease_mark_func) (void);
typedef void (*pgraft_go_lease_granted_func) (const pgraft_go_lease *lease);
typedef void (*pgraft_go_lease_removed_func) (long long lease_id, unsigned long long grant_index);
typedef void (*pgraft_go_lease_load_func) (const pgraft_go_lease *leases, unsigned long nleases);
static pgraft_go_lease_mark_func pgraft_go_lease_changing_ptr = NULL;
static pgraft_go_lease_mark_func pgraft_go_lease_changed_ptr = NULL;
static pgraft_go_lease_granted_func pgraft_go_lease_granted_ptr = NULL;
static pgraft_go_lease_removed_func pgraft_go_lease_removed_ptr = NULL;
static pgraft_go_lease_load_func pgraft_go_lease_load_ptr = NULL;
typedef int (*pgraft_go_client_awaits_func) (const char *client_id);
static pgraft_go_client_awaits_func pgraft_go_client_awaits_ptr = NULL;
typedef void (*pgraft_go_client_outcome_func) (const char *client_id, int status,
											   const char *data, unsigned long len);
static pgraft_go_client_outcome_func pgraft_go_client_outcome_ptr = NULL;
typedef int (*pgraft_go_set_cluster_version_func) (int version, int *oldest, int *latest);
static pgraft_go_set_cluster_version_func pgraft_go_set_cluster_version_ptr = NULL;
typedef void (*pgraft_go_raise_cluster_version_func) (void);
static pgraft_go_raise_cluster_version_func pgraft_go_raise_cluster_version_ptr = NULL;
typedef void (*pgraft_go_client_report_func) (const pgraft_client_store_report *report);
static pgraft_go_client_report_func pgraft_go_client_report_ptr = NULL;
typedef void (*pgraft_go_auth_load_func) (const char *data, unsigned long len);
static pgraft_go_auth_load_func pgraft_go_auth_load_ptr = NULL;

/*
 * Reset every cached function pointer to NULL.
 *
 * Used both when unloading the library and when symbol loading fails partway
 * through, so we never leave dangling pointers into an unmapped (or partially
 * bound) library that later callers might invoke.
 */
static void
pgraft_go_reset_symbols(void)
{
	pgraft_go_init_config_ptr = NULL;
	pgraft_go_start_ptr = NULL;
	pgraft_go_start_background_ptr = NULL;
	pgraft_go_stop_ptr = NULL;
	pgraft_go_add_peer_ptr = NULL;
	pgraft_go_remove_peer_ptr = NULL;
	pgraft_go_transfer_leadership_ptr = NULL;
	pgraft_go_add_learner_ptr = NULL;
	pgraft_go_promote_learner_ptr = NULL;
	pgraft_go_get_leader_ptr = NULL;
	pgraft_go_get_term_ptr = NULL;
	pgraft_go_get_node_id_ptr = NULL;
	pgraft_go_is_initialized_ptr = NULL;
	pgraft_go_is_leader_ptr = NULL;
	pgraft_go_append_start_ptr = NULL;
	pgraft_go_append_poll_ptr = NULL;
	pgraft_go_announce_start_ptr = NULL;
	pgraft_go_announce_poll_ptr = NULL;
	pgraft_go_get_nodes_ptr = NULL;
	pgraft_go_version_ptr = NULL;
	pgraft_go_start_network_server_ptr = NULL;
	pgraft_go_trigger_heartbeat_ptr = NULL;
	pgraft_go_free_string_ptr = NULL;
	pgraft_go_update_cluster_state_ptr = NULL;
	pgraft_go_settled_term_ptr = NULL;
	pgraft_go_tick_ptr = NULL;
	pgraft_go_get_stats_ptr = NULL;
	pgraft_go_apply_settings_ptr = NULL;
	pgraft_go_client_start_ptr = NULL;
	pgraft_go_client_wake_ptr = NULL;
	pgraft_go_client_next_ptr = NULL;
	pgraft_go_client_complete_ptr = NULL;
	pgraft_go_lease_changing_ptr = NULL;
	pgraft_go_lease_changed_ptr = NULL;
	pgraft_go_lease_granted_ptr = NULL;
	pgraft_go_lease_removed_ptr = NULL;
	pgraft_go_lease_load_ptr = NULL;
	pgraft_go_client_awaits_ptr = NULL;
	pgraft_go_client_outcome_ptr = NULL;
	pgraft_go_set_cluster_version_ptr = NULL;
	pgraft_go_raise_cluster_version_ptr = NULL;
	pgraft_go_client_report_ptr = NULL;
	pgraft_go_auth_load_ptr = NULL;
}

/*
 * Load Go Raft library dynamically
 */
int
pgraft_go_load_library(void)
{
	char	   *lib_path_to_load;

	/* Check if already loaded in this process */
	if (go_lib_handle != NULL && pgraft_go_init_config_ptr != NULL)
	{
		elog(DEBUG1, "pgraft: go library already loaded in this process");
		return 0; /* Already loaded */
	}
	
	/* If handle exists but function pointers are NULL, we need to reload symbols */
	if (go_lib_handle != NULL && pgraft_go_init_config_ptr == NULL)
	{
		elog(LOG, "pgraft: go library handle exists but symbols not loaded, reloading symbols");
		if (pgraft_go_load_symbols() != 0)
		{
			return -1;
		}
		elog(LOG, "pgraft: go library symbols reloaded successfully");
		return 0;
	}

	/* Determine library path with multiple fallbacks for cross-platform compatibility */
	lib_path_to_load = pgraft_guc_go_library_path;
	if (lib_path_to_load == NULL || strlen(lib_path_to_load) == 0)
	{
		/* Fallback to pkglibdir if GUC is not set */
		static char default_path[MAXPGPATH];
		snprintf(default_path, sizeof(default_path), "%s/%s", PKGLIBDIR, GO_LIB_NAME);
		lib_path_to_load = default_path;
		elog(LOG, "pgraft: pgraft.go_library_path is empty, using default path: %s", lib_path_to_load);
	}

	/* Verify library exists, with fallback search paths */
	if (access(lib_path_to_load, R_OK) != 0)
	{
		/* Try alternative paths for different platforms */
		static char alt_paths[5][MAXPGPATH];
		int alt_count = 0;
		bool found = false;
		int i;
		
		/* Path 1: Current directory (for development) */
		snprintf(alt_paths[alt_count++], MAXPGPATH, "./src/%s", GO_LIB_NAME);
		
		/* Path 2: PostgreSQL lib dir */
		snprintf(alt_paths[alt_count++], MAXPGPATH, "%s/%s", PKGLIBDIR, GO_LIB_NAME);
		
		/* Path 3: /usr/lib/postgresql/XX/lib (Debian/Ubuntu) */
		snprintf(alt_paths[alt_count++], MAXPGPATH, "/usr/lib/postgresql/%d/lib/%s", 
				 PG_VERSION_NUM / 10000, GO_LIB_NAME);
		
		/* Path 4: /usr/local/lib/postgresql (macOS/FreeBSD) */
		snprintf(alt_paths[alt_count++], MAXPGPATH, "/usr/local/lib/postgresql/%s", GO_LIB_NAME);
		
		/* Path 5: /usr/pgsql-XX/lib (RHEL/Rocky) */
		snprintf(alt_paths[alt_count++], MAXPGPATH, "/usr/pgsql-%d/lib/%s",
				 PG_VERSION_NUM / 10000, GO_LIB_NAME);
		
		/* Try each alternative path */
		for (i = 0; i < alt_count; i++)
		{
			if (access(alt_paths[i], R_OK) == 0)
			{
				lib_path_to_load = alt_paths[i];
				found = true;
				elog(LOG, "pgraft: found Go library at alternative path: %s", lib_path_to_load);
				break;
			}
		}
		
		if (!found)
		{
			elog(ERROR, "pgraft: go library does not exist or is not readable: %s (tried %d alternative paths)", 
				 lib_path_to_load, alt_count);
			return -1;
		}
	}

		elog(LOG, "pgraft: attempting to load Go library from %s", lib_path_to_load);

	/* Load the library */
	go_lib_handle = dlopen(lib_path_to_load, RTLD_LAZY | RTLD_GLOBAL);
	if (go_lib_handle == NULL)
	{
		elog(ERROR, "pgraft: failed to load Go library from %s: %s", lib_path_to_load, dlerror());
		return -1;
	}

	elog(LOG, "pgraft: go library loaded successfully");

	/* Load function symbols with proper error handling */
	if (pgraft_go_load_symbols() != 0)
	{
		/* Symbol loading failed - drop the handle AND clear any pointers that
		 * were bound before the failure, so we don't report a partially-bound
		 * library as "already loaded" on the next attempt. */
		dlclose(go_lib_handle);
		go_lib_handle = NULL;
		pgraft_go_reset_symbols();
		return -1;
	}

	/* Verify version compatibility */
	if (pgraft_go_check_version() != 0)
	{
		dlclose(go_lib_handle);
		go_lib_handle = NULL;
		pgraft_go_reset_symbols();
		return -1;
	}

	/* Update shared memory state */
	pgraft_state_set_go_lib_loaded(true);

	elog(INFO, "pgraft: go library loaded successfully");

	return 0;
}

/*
 * Unload Go Raft library
 */
void
pgraft_go_unload_library(void)
{
	if (go_lib_handle)
	{
		dlclose(go_lib_handle);
		go_lib_handle = NULL;
	}

	/* Reset ALL function pointers so none dangle into the unmapped library */
	pgraft_go_reset_symbols();

	/* Update shared memory state */
	pgraft_state_set_go_lib_loaded(false);
	
	elog(INFO, "pgraft: go library unloaded");
}

/*
 * Check if Go library is loaded
 */
bool
pgraft_go_is_loaded(void)
{
	/* Check if loaded in THIS process (process-local check only) */
	/* Each process must load its own copy of the shared library */
	return (go_lib_handle != NULL);
}

/*
 * Function pointer accessors
 *
 * The legacy pgraft_go_init(), with its hardcoded /tmp data directory and a
 * single-member bootstrap, is gone from the Go library; raft is initialized
 * only through pgraft_go_init_with_config().  The accessor stays so existing
 * callers fail cleanly.
 */
pgraft_go_init_func
pgraft_go_get_init_func(void)
{
	return NULL;
}

pgraft_go_start_func
pgraft_go_get_start_func(void)
{
	elog(INFO, "pgraft: returning pgraft_go_start_ptr");
	return pgraft_go_start_ptr;
}

pgraft_go_stop_func
pgraft_go_get_stop_func(void)
{
	return pgraft_go_stop_ptr;
}

pgraft_go_add_peer_func
pgraft_go_get_add_peer_func(void)
{
	return pgraft_go_add_peer_ptr;
}

pgraft_go_remove_peer_func
pgraft_go_get_remove_peer_func(void)
{
	return pgraft_go_remove_peer_ptr;
}

pgraft_go_transfer_leadership_func
pgraft_go_get_transfer_leadership_func(void)
{
	return pgraft_go_transfer_leadership_ptr;
}

pgraft_go_add_learner_func
pgraft_go_get_add_learner_func(void)
{
	return pgraft_go_add_learner_ptr;
}

pgraft_go_promote_learner_func
pgraft_go_get_promote_learner_func(void)
{
	return pgraft_go_promote_learner_ptr;
}

pgraft_go_get_leader_func
pgraft_go_get_get_leader_func(void)
{
	return pgraft_go_get_leader_ptr;
}

pgraft_go_get_term_func
pgraft_go_get_get_term_func(void)
{
	return pgraft_go_get_term_ptr;
}

pgraft_go_get_node_id_func
pgraft_go_get_get_node_id_func(void)
{
	return pgraft_go_get_node_id_ptr;
}

pgraft_go_is_leader_func
pgraft_go_get_is_leader_func(void)
{
	return pgraft_go_is_leader_ptr;
}

pgraft_go_get_nodes_func
pgraft_go_get_get_nodes_func(void)
{
	return pgraft_go_get_nodes_ptr;
}

pgraft_go_version_func
pgraft_go_get_version_func(void)
{
	return pgraft_go_version_ptr;
}

pgraft_go_start_network_server_func
pgraft_go_get_start_network_server_func(void)
{
	return pgraft_go_start_network_server_ptr;
}

pgraft_go_free_string_func
pgraft_go_get_free_string_func(void)
{
	return pgraft_go_free_string_ptr;
}

pgraft_go_update_cluster_state_func
pgraft_go_get_update_cluster_state_func(void)
{
	return pgraft_go_update_cluster_state_ptr;
}

/*
 * Initialize the Go library with etcd-style configuration
 */
int
pgraft_go_init_with_config(pgraft_go_config_t *config)
{
	if (!pgraft_go_is_loaded()) {
		elog(ERROR, "pgraft: go library not loaded");
		return -1;
	}
	
	if (pgraft_go_init_config_ptr == NULL)
	{
		elog(ERROR, "pgraft: go library has no pgraft_go_init_config function");
		return -1;
	}
	
	elog(INFO, "pgraft: initializing with configuration");
	/* config->cluster_id is the cluster token, a secret: do not log it. */
	elog(INFO, "pgraft: node_id=%d, address=%s:%d",
		 config->node_id,
		 config->address ? config->address : "(null)",
		 config->port);
	elog(DEBUG1, "pgraft: data_dir=%s, election_timeout=%dms, heartbeat_interval=%dms",
		 config->data_dir ? config->data_dir : "(null)",
		 config->election_timeout,
		 config->heartbeat_interval);
	
	return pgraft_go_init_config_ptr(config);
}

/*
 * Stop raft as the process exits.
 *
 * Runs from before_shmem_exit, on the process's main thread, so raft's node
 * is stopped, the peer connections are closed and its storage is made durable
 * before the process goes away instead of being cut off mid-write.
 */
static void
pgraft_go_shutdown(int code, Datum arg)
{
	pgraft_go_cleanup_func cleanup;

	(void) code;
	(void) arg;

	if (go_lib_handle == NULL)
		return;

	cleanup = (pgraft_go_cleanup_func) dlsym(go_lib_handle, "cleanup_pgraft");
	if (cleanup != NULL)
		cleanup();
}

/*
 * Start the Go library
 */
int
pgraft_go_start(void)
{
	static bool shutdown_registered = false;
	pgraft_go_start_func start_func;
	int			result;
	
	if (!pgraft_go_is_loaded()) {
		elog(ERROR, "pgraft: go library not loaded");
		return -1;
	}
	
	start_func = pgraft_go_get_start_func();
	if (start_func == NULL) {
		elog(ERROR, "pgraft: failed to get start function");
		return -1;
	}
	
	result = start_func();

	/* Once raft runs in this process, make sure it is stopped on exit. */
	if (result == 0 && !shutdown_registered)
	{
		before_shmem_exit(pgraft_go_shutdown, (Datum) 0);
		shutdown_registered = true;
	}

	return result;
}

/*
 * Start the Go Raft background ticker and processing loops
 */
int
pgraft_go_start_background(void)
{
	if (!pgraft_go_is_loaded()) {
		elog(ERROR, "pgraft: go library not loaded");
		return -1;
	}
	
	if (pgraft_go_start_background_ptr == NULL) {
		elog(WARNING, "pgraft: start_background function not available");
		return -1;
	}
	
	return pgraft_go_start_background_ptr();
}

/*
 * Connect to all cluster peers
 */
int
pgraft_go_connect_to_peers(void)
{
	typedef int (*connect_peers_func)(void);
	connect_peers_func func;
	char	   *error;

	if (!pgraft_go_is_loaded()) {
		elog(WARNING, "pgraft: go library not loaded, cannot connect to peers");
		return -1;
	}

	dlerror();  /* Clear any existing error */
	func = (connect_peers_func) dlsym(go_lib_handle, "pgraft_go_connect_to_peers");
	if (func == NULL) {
		error = dlerror();
		elog(WARNING, "pgraft: pgraft_go_connect_to_peers function not found: %s",
			 error ? error : "unknown error");
		return -1;
	}

	return func();
}

/*
 * Start the Go network server
 */
int
pgraft_go_start_network_server(int port)
{
	pgraft_go_start_network_server_func start_network_server;
	
	if (!pgraft_go_is_loaded()) {
		elog(ERROR, "pgraft: go library not loaded");
		return -1;
	}
	
	start_network_server = pgraft_go_get_start_network_server_func();
	if (start_network_server == NULL) {
		elog(ERROR, "pgraft: failed to get start_network_server function");
		return -1;
	}
	
	return start_network_server(port);
}

/*
 * Check if this node is the leader
 */
int
pgraft_go_is_initialized(void)
{
	if (!pgraft_go_is_loaded() || pgraft_go_is_initialized_ptr == NULL) {
		return 0;
	}
	
	return pgraft_go_is_initialized_ptr();
}

int
pgraft_go_is_leader(void)
{
	pgraft_go_is_leader_func is_leader_func;
	
	if (!pgraft_go_is_loaded()) {
		elog(DEBUG1, "pgraft: go library not loaded, cannot check leader status");
		return -1; /* Not ready */
	}
	
	is_leader_func = pgraft_go_get_is_leader_func();
	if (is_leader_func == NULL) {
		elog(DEBUG1, "pgraft: is_leader function not available");
		return -1; /* Not ready */
	}
	
	return is_leader_func();
}

/*
 * Initialize Go shared memory
 */
void
pgraft_go_init_shared_memory(void)
{
	/* Go library manages its own state, no shared memory needed */
	elog(LOG, "pgraft: go shared memory initialization completed");
}

/*
 * Load Go library symbols with proper error handling
 */
static int
pgraft_go_load_symbols(void)
{
	char *error;
	
	/* Clear any existing error */
	dlerror();
	
	/* Load function pointers with error checking */
	pgraft_go_init_config_ptr = (pgraft_go_init_config_func) dlsym(go_lib_handle, "pgraft_go_init_config");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_init_config': %s", error);
		return -1;
	}
	
	pgraft_go_start_ptr = (pgraft_go_start_func) dlsym(go_lib_handle, "pgraft_go_start");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_start': %s", error);
		return -1;
	}
	
	pgraft_go_start_background_ptr = (pgraft_go_start_func) dlsym(go_lib_handle, "pgraft_go_start_background");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_start_background': %s (optional)", error);
		pgraft_go_start_background_ptr = NULL;  /* Optional function */
	}
	
	pgraft_go_stop_ptr = (pgraft_go_stop_func) dlsym(go_lib_handle, "pgraft_go_stop");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_stop': %s", error);
		return -1;
	}
	
	pgraft_go_add_peer_ptr = (pgraft_go_add_peer_func) dlsym(go_lib_handle, "pgraft_go_add_peer");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_add_peer': %s", error);
		return -1;
	}
	
	pgraft_go_get_leader_ptr = (pgraft_go_get_leader_func) dlsym(go_lib_handle, "pgraft_go_get_leader");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_get_leader': %s", error);
		return -1;
	}
	
	pgraft_go_get_term_ptr = (pgraft_go_get_term_func) dlsym(go_lib_handle, "pgraft_go_get_term");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_get_term': %s", error);
		return -1;
	}
	
	pgraft_go_get_node_id_ptr = (pgraft_go_get_node_id_func) dlsym(go_lib_handle, "pgraft_go_get_node_id");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_get_node_id': %s", error);
		return -1;
	}
	
	pgraft_go_version_ptr = (pgraft_go_version_func) dlsym(go_lib_handle, "pgraft_go_version");
	if ((error = dlerror()) != NULL)
	{
		elog(WARNING, "pgraft: failed to load symbol 'pgraft_go_version': %s", error);
		return -1;
	}
	
	/* Load optional symbols - clear dlerror() before each to avoid false positives */
	dlerror(); /* Clear any existing error */
	pgraft_go_remove_peer_ptr = (pgraft_go_remove_peer_func) dlsym(go_lib_handle, "pgraft_go_remove_peer");

	dlerror();
	pgraft_go_transfer_leadership_ptr = (pgraft_go_transfer_leadership_func) dlsym(go_lib_handle, "pgraft_go_transfer_leadership");

	dlerror();
	pgraft_go_add_learner_ptr = (pgraft_go_add_learner_func) dlsym(go_lib_handle, "pgraft_go_add_learner");

	dlerror();
	pgraft_go_promote_learner_ptr = (pgraft_go_promote_learner_func) dlsym(go_lib_handle, "pgraft_go_promote_learner");
	
	dlerror();
	pgraft_go_is_initialized_ptr = (pgraft_go_is_initialized_func) dlsym(go_lib_handle, "pgraft_go_is_initialized");
	if (pgraft_go_is_initialized_ptr != NULL) {
		elog(DEBUG1, "pgraft: is_initialized function loaded successfully");
	} else {
		elog(WARNING, "pgraft: failed to load pgraft_go_is_initialized: %s", dlerror());
	}
	
	dlerror();
	pgraft_go_is_leader_ptr = (pgraft_go_is_leader_func) dlsym(go_lib_handle, "pgraft_go_is_leader");
	if (pgraft_go_is_leader_ptr != NULL) {
		elog(DEBUG1, "pgraft: is_leader function loaded successfully");
	} else {
		elog(WARNING, "pgraft: is_leader function not found in library");
	}
	
	dlerror();
	pgraft_go_append_start_ptr = (pgraft_go_append_start_func) dlsym(go_lib_handle, "pgraft_go_append_start");
	pgraft_go_append_poll_ptr = (pgraft_go_append_poll_func) dlsym(go_lib_handle, "pgraft_go_append_poll");
	if (pgraft_go_append_start_ptr == NULL || pgraft_go_append_poll_ptr == NULL) {
		elog(DEBUG1, "pgraft: append functions not found (optional)");
	}
	
	dlerror(); /* Clear error */
	pgraft_go_get_nodes_ptr = (pgraft_go_get_nodes_func) dlsym(go_lib_handle, "pgraft_go_get_nodes");
	
	dlerror(); /* Clear error */
	pgraft_go_start_network_server_ptr = (pgraft_go_start_network_server_func) dlsym(go_lib_handle, "pgraft_go_start_network_server");
	
	dlerror(); /* Clear error */
	pgraft_go_trigger_heartbeat_ptr = (pgraft_go_trigger_heartbeat_func) dlsym(go_lib_handle, "pgraft_go_trigger_heartbeat");
	
	dlerror(); /* Clear error */
	pgraft_go_free_string_ptr = (pgraft_go_free_string_func) dlsym(go_lib_handle, "pgraft_go_free_string");
	
	dlerror(); /* Clear error */
	pgraft_go_update_cluster_state_ptr = (pgraft_go_update_cluster_state_func) dlsym(go_lib_handle, "pgraft_go_update_cluster_state");
	
	dlerror(); /* Clear error */
	pgraft_go_settled_term_ptr = (pgraft_go_settled_term_func) dlsym(go_lib_handle, "pgraft_go_settled_term");
	pgraft_go_announce_start_ptr = (pgraft_go_announce_start_func) dlsym(go_lib_handle, "pgraft_go_announce_start");
	pgraft_go_announce_poll_ptr = (pgraft_go_announce_poll_func) dlsym(go_lib_handle, "pgraft_go_announce_poll");
	if (pgraft_go_settled_term_ptr == NULL || pgraft_go_announce_start_ptr == NULL ||
		pgraft_go_announce_poll_ptr == NULL)
		elog(WARNING, "pgraft: announcement functions not found in library");
	
   	elog(LOG, "pgraft: all go library symbols loaded successfully");
	return 0;
}

/*
 * Check Go library version compatibility
 */
static int
pgraft_go_check_version(void)
{
	const char *version;
	const char *expected_version = PGRAFT_VERSION;
	
	if (pgraft_go_version_ptr == NULL)
	{
		elog(WARNING, "pgraft: version function not available, skipping version check");
		return 0;
	}
	
	version = pgraft_go_version_ptr();
	if (version == NULL)
	{
		elog(WARNING, "pgraft: version function returned NULL, skipping version check");
		return 0;
	}
	
	if (strcmp(version, expected_version) != 0)
	{
		elog(WARNING, "pgraft: version mismatch - expected %s, got %s", expected_version, version);
		/* Don't fail, just warn */
	}
	else
	{
		elog(LOG, "pgraft: version check passed - %s", version);
	}

	/* The version string is a C.CString allocated on the C heap by the Go
	 * layer; free it via the Go allocator to avoid a per-load leak. */
	if (pgraft_go_free_string_ptr != NULL)
		pgraft_go_free_string_ptr((char *) version);

	return 0;
}

/*
 * Trigger heartbeat manually
 */
int
pgraft_go_trigger_heartbeat(void)
{
	if (!pgraft_go_is_loaded())
	{
		elog(ERROR, "pgraft: go library not loaded");
		return -1;
	}
	
	if (pgraft_go_trigger_heartbeat_ptr == NULL)
	{
		/* Function not available - silently ignore */
		return 0;
	}
	
	return pgraft_go_trigger_heartbeat_ptr();
}

int
pgraft_go_tick(void)
{
	char	   *error;

	if (!pgraft_go_is_loaded())
		return -1;

	/*
	 * Resolve once and cache in a file-scope pointer that
	 * pgraft_go_reset_symbols() clears.  It used to be cached in a function
	 * static, which unload/reload left dangling into the unmapped library -
	 * and a one-shot "load_attempted" flag meant a single failed lookup
	 * disabled ticking for the life of the process.
	 */
	if (pgraft_go_tick_ptr == NULL)
	{
		dlerror();
		pgraft_go_tick_ptr = (pgraft_go_tick_func) dlsym(go_lib_handle, "pgraft_go_tick");
		if (pgraft_go_tick_ptr == NULL)
		{
			error = dlerror();
			elog(WARNING, "pgraft: failed to load pgraft_go_tick: %s",
				 error ? error : "unknown error");
			return -1;
		}
		elog(LOG, "pgraft: pgraft_go_tick function loaded successfully");
	}

	return pgraft_go_tick_ptr();
}

/*
 * Fetch the Go layer's statistics.  Returns 0 on success and -1 if the
 * library is not loaded, raft is not running, or the library predates the
 * statistics.  Resolved on first use, like pgraft_go_tick().
 */
int
pgraft_go_get_stats(pgraft_go_stats *stats)
{
	if (!pgraft_go_is_loaded())
		return -1;

	if (pgraft_go_get_stats_ptr == NULL)
	{
		pgraft_go_get_stats_ptr = (pgraft_go_get_stats_func) dlsym(go_lib_handle, "pgraft_go_get_stats");
		if (pgraft_go_get_stats_ptr == NULL)
			return -1;
	}

	return pgraft_go_get_stats_ptr(stats);
}

/*
 * Put the settings that a reload may change into effect in the running raft
 * node.  Returns 0 on success, -1 if raft is not running or the library has
 * no such function, and -2 if the timing settings do not go together.
 * Resolved on first use, like pgraft_go_tick().
 */
int
pgraft_go_apply_settings(int tick_interval, int election_timeout,
						 int heartbeat_interval, int snapshot_count)
{
	if (!pgraft_go_is_loaded())
		return -1;

	if (pgraft_go_apply_settings_ptr == NULL)
	{
		pgraft_go_apply_settings_ptr = (pgraft_go_apply_settings_func)
			dlsym(go_lib_handle, "pgraft_go_apply_settings");
		if (pgraft_go_apply_settings_ptr == NULL)
			return -1;
	}

	return pgraft_go_apply_settings_ptr(tick_interval, election_timeout,
										heartbeat_interval, snapshot_count);
}

/*
 * Open the client port.  Returns 0 and sets *wake_fd to a descriptor that is
 * readable while requests wait, 1 if no client port is configured, in which
 * case *wake_fd is set as well, or -1 with the reason.
 */
int
pgraft_go_client_start(int *wake_fd, char *reason, size_t reason_size)
{
	reason[0] = '\0';
	if (!pgraft_go_is_loaded())
	{
		strlcpy(reason, "the Go library is not loaded", reason_size);
		return -1;
	}

	/* All or none, so that the others need no check of their own. */
	if (pgraft_go_client_start_ptr == NULL)
	{
		pgraft_go_client_wake_ptr = (pgraft_go_client_wake_func)
			dlsym(go_lib_handle, "pgraft_go_client_wake");
		pgraft_go_client_next_ptr = (pgraft_go_client_next_func)
			dlsym(go_lib_handle, "pgraft_go_client_next");
		pgraft_go_client_complete_ptr = (pgraft_go_client_complete_func)
			dlsym(go_lib_handle, "pgraft_go_client_complete");
		pgraft_go_client_awaits_ptr = (pgraft_go_client_awaits_func)
			dlsym(go_lib_handle, "pgraft_go_client_awaits");
		pgraft_go_client_outcome_ptr = (pgraft_go_client_outcome_func)
			dlsym(go_lib_handle, "pgraft_go_client_outcome");
		if (pgraft_go_client_wake_ptr != NULL &&
			pgraft_go_client_next_ptr != NULL && pgraft_go_client_complete_ptr != NULL &&
			pgraft_go_client_awaits_ptr != NULL && pgraft_go_client_outcome_ptr != NULL)
			pgraft_go_client_start_ptr = (pgraft_go_client_start_func)
				dlsym(go_lib_handle, "pgraft_go_client_start");
		if (pgraft_go_client_start_ptr == NULL)
		{
			strlcpy(reason, "the Go library has no client server", reason_size);
			return -1;
		}
	}

	return pgraft_go_client_start_ptr(wake_fd, reason, (unsigned long) reason_size);
}

/*
 * The worker has been woken by the descriptor and will now apply entries and
 * take requests; or, with "again", it has left requests and wants to be woken
 * at once.  Only for use after pgraft_go_client_start() has set a descriptor.
 */
void
pgraft_go_client_wake(bool again)
{
	pgraft_go_client_wake_ptr(again ? 1 : 0);
}

/*
 * Take the next request from a client that a store which reflects the raft
 * log up to "applied" can serve.  Returns false if there is none.  Only for use
 * after pgraft_go_client_start() has set a descriptor.
 */
bool
pgraft_go_client_next(uint64 applied, pgraft_client_request *req)
{
	return pgraft_go_client_next_ptr((unsigned long long) applied, req) != 0;
}

/* Deliver the answer to a request; data is copied. */
void
pgraft_go_client_complete(uint64 id, int status, const char *data, size_t len)
{
	pgraft_go_client_complete_ptr((unsigned long long) id, status, data,
								  (unsigned long) len);
}

/*
 * Hand over the figures of the store for GET /metrics; they are copied.
 * Resolved on first use, like pgraft_go_tick().
 */
void
pgraft_go_client_report(const pgraft_client_store_report *report)
{
	if (!pgraft_go_is_loaded())
		return;

	if (pgraft_go_client_report_ptr == NULL)
	{
		pgraft_go_client_report_ptr = (pgraft_go_client_report_func)
			dlsym(go_lib_handle, "pgraft_go_client_report");
		if (pgraft_go_client_report_ptr == NULL)
			return;
	}

	pgraft_go_client_report_ptr(report);
}

/*
 * The worker tells the Go layer, which keeps the time of every lease, about
 * the leases in the store.  Raises an ERROR if the library does not have
 * these functions: the worker cannot go on without them.
 */
static void
pgraft_go_resolve_leases(void)
{
	if (pgraft_go_lease_load_ptr != NULL)
		return;
	if (!pgraft_go_is_loaded())
		elog(ERROR, "pgraft: go library not loaded");

	pgraft_go_lease_changing_ptr = (pgraft_go_lease_mark_func)
		dlsym(go_lib_handle, "pgraft_go_lease_changing");
	pgraft_go_lease_changed_ptr = (pgraft_go_lease_mark_func)
		dlsym(go_lib_handle, "pgraft_go_lease_changed");
	pgraft_go_lease_granted_ptr = (pgraft_go_lease_granted_func)
		dlsym(go_lib_handle, "pgraft_go_lease_granted");
	pgraft_go_lease_removed_ptr = (pgraft_go_lease_removed_func)
		dlsym(go_lib_handle, "pgraft_go_lease_removed");
	if (pgraft_go_lease_changing_ptr != NULL && pgraft_go_lease_changed_ptr != NULL &&
		pgraft_go_lease_granted_ptr != NULL && pgraft_go_lease_removed_ptr != NULL)
		pgraft_go_lease_load_ptr = (pgraft_go_lease_load_func)
			dlsym(go_lib_handle, "pgraft_go_lease_load");
	if (pgraft_go_lease_load_ptr == NULL)
		elog(ERROR, "pgraft: the Go library has no support for leases");
}

/* The store's leases are about to change; see pgraft_go_lease_changed(). */
void
pgraft_go_lease_changing(void)
{
	pgraft_go_resolve_leases();
	pgraft_go_lease_changing_ptr();
}

/* The change is complete, and every call below that belongs to it was made. */
void
pgraft_go_lease_changed(void)
{
	pgraft_go_resolve_leases();
	pgraft_go_lease_changed_ptr();
}

void
pgraft_go_lease_granted(int64 lease_id, int64 ttl, uint64 grant_index)
{
	pgraft_go_lease lease;

	pgraft_go_resolve_leases();
	lease.lease_id = lease_id;
	lease.ttl = ttl;
	lease.grant_index = grant_index;
	pgraft_go_lease_granted_ptr(&lease);
}

/* grant_index 0 stands for whichever lease has the ID. */
void
pgraft_go_lease_removed(int64 lease_id, uint64 grant_index)
{
	pgraft_go_resolve_leases();
	pgraft_go_lease_removed_ptr((long long) lease_id, (unsigned long long) grant_index);
}

/* These are all the leases there are.  The array is copied. */
void
pgraft_go_lease_load(const pgraft_go_lease *leases, size_t nleases)
{
	pgraft_go_resolve_leases();
	pgraft_go_lease_load_ptr(leases, (unsigned long) nleases);
}

/*
 * Whether a request on this node waits for the outcome of the raft entry
 * with this client ID.  Entries are applied before the client port is open,
 * and nobody can be waiting then.
 */
bool
pgraft_go_client_awaits(const char *client_id)
{
	return pgraft_go_client_start_ptr != NULL &&
		pgraft_go_client_awaits_ptr(client_id) != 0;
}

/* Deliver the outcome of such an entry; data is copied. */
void
pgraft_go_client_outcome(const char *client_id, int status, const char *data, size_t len)
{
	pgraft_go_client_outcome_ptr(client_id, status, data, (unsigned long) len);
}

/*
 * Tell the Go layer the cluster version of the store.  Returns 0, or -1 if the
 * library does not support that version, and the versions it does support.
 * Raises an ERROR if it has no such function.
 */
int
pgraft_go_set_cluster_version(int version, int *oldest, int *latest)
{
	if (!pgraft_go_is_loaded())
		elog(ERROR, "pgraft: go library not loaded");
	if (pgraft_go_set_cluster_version_ptr == NULL)
		pgraft_go_set_cluster_version_ptr = (pgraft_go_set_cluster_version_func)
			dlsym(go_lib_handle, "pgraft_go_set_cluster_version");
	if (pgraft_go_set_cluster_version_ptr == NULL)
		elog(ERROR, "pgraft: the Go library has no support for cluster versions");

	return pgraft_go_set_cluster_version_ptr(version, oldest, latest);
}

/* Propose a higher cluster version if this node leads and all support it. */
void
pgraft_go_raise_cluster_version(void)
{
	if (!pgraft_go_is_loaded())
		return;
	if (pgraft_go_raise_cluster_version_ptr == NULL)
		pgraft_go_raise_cluster_version_ptr = (pgraft_go_raise_cluster_version_func)
			dlsym(go_lib_handle, "pgraft_go_raise_cluster_version");
	if (pgraft_go_raise_cluster_version_ptr != NULL)
		pgraft_go_raise_cluster_version_ptr();
}

/*
 * Replace the users and roles the Go layer checks clients against; data is
 * copied.  Raises an ERROR if the library cannot take them, as it would go on
 * with rights that have been withdrawn.
 */
void
pgraft_go_auth_load(const char *data, size_t len)
{
	if (pgraft_go_auth_load_ptr == NULL && pgraft_go_is_loaded())
		pgraft_go_auth_load_ptr = (pgraft_go_auth_load_func)
			dlsym(go_lib_handle, "pgraft_go_auth_load");
	if (pgraft_go_auth_load_ptr == NULL)
		elog(ERROR, "pgraft: the Go library has no support for client users");
	pgraft_go_auth_load_ptr(data, (unsigned long) len);
}

int
pgraft_go_append_start(char *data, int length)
{
	if (!pgraft_go_is_loaded())
		elog(ERROR, "pgraft: go library not loaded");
	if (pgraft_go_append_start_ptr == NULL || pgraft_go_append_poll_ptr == NULL)
		elog(ERROR, "pgraft: append functions not available");

	return pgraft_go_append_start_ptr(data, length);
}

/* Only for use after pgraft_go_append_start() has returned 0. */
int
pgraft_go_append_poll(int wait_ms)
{
	return pgraft_go_append_poll_ptr(wait_ms);
}

/* False also if the library cannot tell. */
bool
pgraft_go_cluster_supports(int feature)
{
	typedef int (*cluster_supports_func) (int feature);
	cluster_supports_func func;

	if (!pgraft_go_is_loaded())
		return false;

	func = (cluster_supports_func) dlsym(go_lib_handle, "pgraft_go_cluster_supports");
	return func != NULL && func(feature) != 0;
}

/* The term in which this node may announce the cluster ID, or 0. */
int64_t
pgraft_go_settled_term(void)
{
	if (pgraft_go_settled_term_ptr == NULL)
		return 0;

	return pgraft_go_settled_term_ptr();
}

/* Propose an entry without waiting for it.  Returns 0 if it was started. */
int
pgraft_go_announce_start(char *data, int length)
{
	if (pgraft_go_announce_start_ptr == NULL || pgraft_go_announce_poll_ptr == NULL)
		return -1;

	return pgraft_go_announce_start_ptr(data, length);
}

/* Only for use after pgraft_go_announce_start() has returned 0. */
int
pgraft_go_announce_poll(void)
{
	return pgraft_go_announce_poll_ptr();
}

void
pgraft_go_free_string(char *str)
{
	if (!pgraft_go_is_loaded())
	{
		return;
	}
	
	if (pgraft_go_free_string_ptr != NULL)
	{
		pgraft_go_free_string_ptr(str);
	}
}

