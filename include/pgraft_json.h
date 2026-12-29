/*
 * pgraft_json.h
 * JSON parsing utilities using json-c library
 */

#ifndef PGRAFT_JSON_H
#define PGRAFT_JSON_H

#include "postgres.h"
#include "pgraft_auth.h"
#include "pgraft_kv.h"

/* Forward declarations */
typedef struct PgRaftLogEntry PgRaftLogEntry;

/* Parse nodes JSON from Go layer */
int pgraft_parse_nodes_json(const char *nodes_json, int32_t *node_ids, char **addresses,
							int32_t *ports, int max_nodes);

/* Parse each member's role and progress from the same JSON */
int pgraft_parse_nodes_progress_json(const char *nodes_json, int32_t *node_ids,
									 bool *is_learner, int64_t *match_index,
									 int max_nodes);

/* Parse KV JSON entry from Raft log */
PgRaftLogEntry *pgraft_parse_kv_json_entry(const char *data, size_t len);

/* Create KV operation JSON using json-c library */
char *pgraft_json_create_kv_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, int64_t lease_id, const char *client_id, size_t *json_len);

/* Parse KV operation from JSON using json-c library */
int pgraft_json_parse_kv_operation(const char *json_data, size_t len, int *op_type, char **key, char **value, int64_t *lease_id);

/*
 * Leases: build the raft entry of a grant or a revoke, and parse one of a
 * grant, a revoke or an expiry, whose type the caller has looked at.  The
 * parser returns 0, or -1 for a malformed entry.
 */
typedef struct pgraft_lease_entry
{
	int64_t		lease_id;		/* grant and revoke */
	int64_t		ttl;			/* grant */
	char	   *key_prefix;		/* grant and revoke: the client is limited to it */
	size_t		key_prefix_len;
	int64_t		term;			/* expiry: the term of the leader that decided */
	pgraft_kv_lease_ref_t *leases;	/* expiry */
	int			nleases;
} pgraft_lease_entry_t;

char *pgraft_json_create_lease_entry(bool grant, int64_t lease_id, int64_t ttl,
									 const char *client_id, size_t *json_len);
char *pgraft_json_create_auth_entry(const pgraft_auth_entry_t *entry,
									const char *client_id, size_t *json_len);
bool pgraft_json_parse_auth_entry(const char *json_data, pgraft_auth_entry_t *entry);
int pgraft_json_parse_lease_entry(const char *json_data, const char *type,
								  pgraft_lease_entry_t *entry);

/*
 * Transactions: parse one from a client's document or from a raft entry,
 * build the raft entry, and build the document that reports the outcome.
 */
int pgraft_json_parse_kv_txn(const char *json_data, bool is_entry,
							 pgraft_kv_txn_t *txn, char **errmsg);
char *pgraft_json_create_kv_txn(const pgraft_kv_txn_t *txn, const char *client_id,
								size_t *json_len);
char *pgraft_json_create_kv_txn_result(const pgraft_kv_txn_result_t *res);

/* Make such a document valid text in an encoding; may return it as it is */
char *pgraft_json_fit_encoding(char *response, int encoding);

/* The keys deleted by the first operation, from such a document; -1 if none */
int64_t pgraft_json_get_txn_deleted(const char *response);

/* Return a palloc'd copy of a string member of a JSON object, or NULL */
char *pgraft_json_get_string_field(const char *json_data, const char *field);

/* Read an integer member of a JSON object; false if there is none */
bool pgraft_json_get_int64_field(const char *json_data, const char *field, int64_t *result);

/* Create the raft entry that compacts the store's history to a revision */
char *pgraft_json_create_kv_compaction(int64_t revision, const char *client_id,
									   size_t *json_len);

/* Create KV stats JSON using json-c library */
int pgraft_json_create_kv_stats(pgraft_kv_counters_t *stats, char *json_buffer, size_t buffer_size);

/* Create key list JSON array using json-c library */
char *pgraft_json_create_key_list(const pgraft_kv_item_t *items, int64_t nitems);

/* Parse the worker's cluster_state.json file */
int pgraft_json_parse_state_file(const char *content, int64_t *leader_id,
								 int64_t *term, int64_t *node_id,
								 int64_t *updated_at, char **nodes_json);

/* Parse log entry from JSON using json-c library */
PgRaftLogEntry *pgraft_json_parse_log_entry(const char *json_data, size_t len);

/*
 * SQL literal quoting, implemented in pgraft_util.c (see the note there for
 * why it is not called directly from this module).
 */
extern char *pgraft_quote_literal(const char *rawstr);

#endif /* PGRAFT_JSON_H */
