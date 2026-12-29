/*
 * pgraft_json.c
 * JSON parsing utilities using json-c library
 * Separate compilation unit to avoid naming conflicts
 */

#include "postgres.h"

#include <json-c/json.h>
#include <stdlib.h>
#include <string.h>
#include "common/base64.h"
#include "mb/pg_wchar.h"
#include "utils/timestamp.h"

#include "../include/pgraft_core.h"
#include "../include/pgraft_apply.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_json.h"

/*
 * Parse nodes JSON from Go layer
 * Returns number of nodes parsed, -1 on error
 */
int
pgraft_parse_nodes_json(const char *nodes_json, int32_t *node_ids, char **addresses,
						int32_t *ports, int max_nodes)
{
	struct json_object *root;
	int node_count = 0;
	int i;
	int array_len;
	
	if (!nodes_json || !node_ids || !addresses || max_nodes <= 0)
		return -1;
	
	/* Parse JSON */
	root = json_tokener_parse(nodes_json);
	if (!root || !json_object_is_type(root, json_type_array))
	{
		if (root) json_object_put(root);
		return -1;
	}
	
	array_len = json_object_array_length(root);
	
	/* Parse each node in the array */
	for (i = 0; i < array_len && node_count < max_nodes; i++)
	{
		struct json_object *node_obj;
		struct json_object *id_obj;
		struct json_object *addr_obj;
		uint64_t node_id = 0;
		
		node_obj = json_object_array_get_idx(root, i);
		if (!node_obj || !json_object_is_type(node_obj, json_type_object))
			continue;
		
		/* Get id field */
		if (json_object_object_get_ex(node_obj, "id", &id_obj) && 
			json_object_is_type(id_obj, json_type_int))
		{
			node_id = json_object_get_int64(id_obj);
		}
		
		/* Get address field */
		if (json_object_object_get_ex(node_obj, "address", &addr_obj) && 
			json_object_is_type(addr_obj, json_type_string))
		{
			const char *address = json_object_get_string(addr_obj);

			if (address && node_id > 0)
			{
				node_ids[node_count] = (int32_t) node_id;
				strncpy(addresses[node_count], address, 255);
				addresses[node_count][255] = '\0';

				/*
				 * The Go layer reports each member as "host:port".  Split the
				 * port off so callers can keep it; the caller's shared-memory
				 * node array has a separate port field that would otherwise
				 * be left at zero.
				 */
				if (ports != NULL)
				{
					char	   *colon = strrchr(addresses[node_count], ':');

					ports[node_count] = 0;
					if (colon != NULL && colon[1] != '\0')
					{
						ports[node_count] = (int32_t) strtol(colon + 1, NULL, 10);
						*colon = '\0';	/* leave a bare host in the address */
					}
				}

				node_count++;
			}
		}
	}
	
	json_object_put(root);
	return node_count;
}

/*
 * Parse each member's role and progress from the node list the Go layer
 * reports.  A member without a "match" value, which only the leader knows,
 * gets -1.  Returns the number of members parsed, -1 on error.
 */
int
pgraft_parse_nodes_progress_json(const char *nodes_json, int32_t *node_ids,
								 bool *is_learner, int64_t *match_index,
								 int max_nodes)
{
	struct json_object *root;
	int			node_count = 0;
	int			array_len;
	int			i;

	if (!nodes_json || !node_ids || !is_learner || !match_index || max_nodes <= 0)
		return -1;

	root = json_tokener_parse(nodes_json);
	if (!root || !json_object_is_type(root, json_type_array))
	{
		if (root)
			json_object_put(root);
		return -1;
	}

	array_len = json_object_array_length(root);
	for (i = 0; i < array_len && node_count < max_nodes; i++)
	{
		struct json_object *node_obj;
		struct json_object *field;
		int64_t		node_id;

		node_obj = json_object_array_get_idx(root, i);
		if (!node_obj || !json_object_is_type(node_obj, json_type_object))
			continue;
		if (!json_object_object_get_ex(node_obj, "id", &field) ||
			!json_object_is_type(field, json_type_int))
			continue;
		node_id = json_object_get_int64(field);
		if (node_id <= 0)
			continue;

		node_ids[node_count] = (int32_t) node_id;

		is_learner[node_count] = false;
		if (json_object_object_get_ex(node_obj, "role", &field) &&
			json_object_is_type(field, json_type_string))
			is_learner[node_count] =
				strcmp(json_object_get_string(field), "learner") == 0;

		match_index[node_count] = -1;
		if (json_object_object_get_ex(node_obj, "match", &field) &&
			json_object_is_type(field, json_type_int))
			match_index[node_count] = json_object_get_int64(field);

		node_count++;
	}

	json_object_put(root);
	return node_count;
}

/*
 * Parse KV JSON entry from Raft log
 * Returns parsed entry or NULL on error
 */
PgRaftLogEntry *
pgraft_parse_kv_json_entry(const char *data, size_t len)
{
	PgRaftLogEntry *entry;
	struct json_object *json_obj;
	struct json_object *type_obj, *key_obj, *value_obj;
	const char *type_str, *key_str, *value_str;
	char	   *sql_cmd;
	char	   *quoted_key;
	char	   *quoted_value;
	size_t		sql_len;
	
	elog(DEBUG1, "pgraft: parsing JSON entry: %.*s", (int) len, data);
	
	/* Parse JSON using json-c library */
	json_obj = json_tokener_parse(data);
	if (json_obj == NULL) {
		elog(WARNING, "pgraft: failed to parse JSON entry");
		return NULL;
	}
	
	/* Check if it's a JSON object */
	if (!json_object_is_type(json_obj, json_type_object)) {
		elog(WARNING, "pgraft: JSON entry is not an object");
		json_object_put(json_obj);
		return NULL;
	}
	
	/* Get the type field */
	if (!json_object_object_get_ex(json_obj, "type", &type_obj)) {
		elog(WARNING, "pgraft: no 'type' field found in JSON entry");
		json_object_put(json_obj);
		return NULL;
	}
	
	if (!json_object_is_type(type_obj, json_type_string)) {
		elog(WARNING, "pgraft: 'type' field is not a string");
		json_object_put(json_obj);
		return NULL;
	}
	
	type_str = json_object_get_string(type_obj);
	
	/* Allocate entry structure */
	entry = (PgRaftLogEntry *) palloc0(sizeof(PgRaftLogEntry));
	
	/* Parse based on type */
	if (strcmp(type_str, "kv_put") == 0) {
		/* Parse key and value for PUT operation */
		if (!json_object_object_get_ex(json_obj, "key", &key_obj) ||
			!json_object_object_get_ex(json_obj, "value", &value_obj)) {
			elog(WARNING, "pgraft: missing key or value in kv_put JSON entry");
			json_object_put(json_obj);
			pfree(entry);
			return NULL;
		}
		
		if (!json_object_is_type(key_obj, json_type_string) ||
			!json_object_is_type(value_obj, json_type_string)) {
			elog(WARNING, "pgraft: key or value is not a string in kv_put JSON entry");
			json_object_put(json_obj);
			pfree(entry);
			return NULL;
		}
		
		key_str = json_object_get_string(key_obj);
		value_str = json_object_get_string(value_obj);

		/*
		 * Build the SQL with the key and value as properly quoted literals.
		 *
		 * These strings arrive from the Raft log, i.e. from whatever any node
		 * proposed, so interpolating them raw (as this used to do) let a key
		 * like  a'); DROP TABLE t; --  execute arbitrary SQL under
		 * SPI_execute() on every member of the cluster.  pgraft_quote_literal()
		 * escapes embedded quotes and backslashes and adds the delimiters.
		 */
		quoted_key = pgraft_quote_literal(key_str);
		quoted_value = pgraft_quote_literal(value_str);

		sql_len = strlen(quoted_key) + strlen(quoted_value) + 64;
		sql_cmd = palloc(sql_len);
		snprintf(sql_cmd, sql_len, "SELECT pgraft.kv_put_local(%s, %s)",
				 quoted_key, quoted_value);

		/* Set up entry */
		entry->op = 1; /* PUT operation */
		strncpy(entry->database, "postgres", sizeof(entry->database) - 1);
		strncpy(entry->schema, "public", sizeof(entry->schema) - 1);
		strncpy(entry->sql, sql_cmd, sizeof(entry->sql) - 1);
		entry->sql[sizeof(entry->sql) - 1] = '\0';

		elog(DEBUG1, "pgraft: parsed kv_put operation for key %s", quoted_key);

		pfree(quoted_value);
		pfree(quoted_key);
		pfree(sql_cmd);
		
	} else if (strcmp(type_str, "kv_delete") == 0) {
		/* Parse key for DELETE operation */
		if (!json_object_object_get_ex(json_obj, "key", &key_obj)) {
			elog(WARNING, "pgraft: missing key in kv_delete JSON entry");
			json_object_put(json_obj);
			pfree(entry);
			return NULL;
		}
		
		if (!json_object_is_type(key_obj, json_type_string)) {
			elog(WARNING, "pgraft: key is not a string in kv_delete JSON entry");
			json_object_put(json_obj);
			pfree(entry);
			return NULL;
		}
		
		key_str = json_object_get_string(key_obj);

		/* Quote the replicated key; see the comment in the kv_put branch. */
		quoted_key = pgraft_quote_literal(key_str);

		sql_len = strlen(quoted_key) + 64;
		sql_cmd = palloc(sql_len);
		snprintf(sql_cmd, sql_len, "SELECT pgraft.kv_delete_local(%s)", quoted_key);

		/* Set up entry */
		entry->op = 2; /* DELETE operation */
		strncpy(entry->database, "postgres", sizeof(entry->database) - 1);
		strncpy(entry->schema, "public", sizeof(entry->schema) - 1);
		strncpy(entry->sql, sql_cmd, sizeof(entry->sql) - 1);
		entry->sql[sizeof(entry->sql) - 1] = '\0';

		elog(DEBUG1, "pgraft: parsed kv_delete operation for key %s", quoted_key);

		pfree(quoted_key);
		pfree(sql_cmd);
		
	} else {
		elog(WARNING, "pgraft: unknown operation type in JSON entry: %s", type_str);
		json_object_put(json_obj);
		pfree(entry);
		return NULL;
	}
	
	/* Clean up JSON object */
	json_object_put(json_obj);
	
	return entry;
}

/* Compact, and without the optional escaping of "/", common in keys. */
#ifdef JSON_C_TO_STRING_NOSLASHESCAPE
#define PGRAFT_JSON_ENTRY_FLAGS (JSON_C_TO_STRING_PLAIN | JSON_C_TO_STRING_NOSLASHESCAPE)
#else
#define PGRAFT_JSON_ENTRY_FLAGS JSON_C_TO_STRING_PLAIN
#endif

/*
 * Create KV operation JSON using json-c library
 *
 * Returns a palloc'd string and its length in *json_len, or NULL on failure.
 * There is no size limit here; the caller checks the result against
 * pgraft.max_request_bytes.
 */
char *
pgraft_json_create_kv_operation(pgraft_kv_op_type_t op_type, const char *key, const char *value, int64_t lease_id, const char *client_id, size_t *json_len)
{
	json_object *json_obj;
	json_object *type_obj;
	json_object *key_obj;
	json_object *value_obj;
	json_object *timestamp_obj;
	json_object *client_id_obj;
	const char *json_string;
	char	   *result;
	int64_t timestamp;
	size_t len;
	
	/*
	 * Report failures via the return value only, releasing json_obj first:
	 * an ERROR raised here would leak the json-c object, which is not
	 * palloc'd.
	 */
	if (!key) {
		elog(WARNING, "pgraft_json: KV operation requires a key");
		return NULL;
	}

	/* Create JSON object */
	json_obj = json_object_new_object();
	if (!json_obj) {
		elog(WARNING, "pgraft_json: failed to create JSON object");
		return NULL;
	}

	/* Set operation type */
	if (op_type == PGRAFT_KV_PUT) {
		type_obj = json_object_new_string("kv_put");
	} else if (op_type == PGRAFT_KV_DELETE) {
		type_obj = json_object_new_string("kv_delete");
	} else {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: unknown KV operation type: %d", op_type);
		return NULL;
	}
	json_object_object_add(json_obj, "type", type_obj);
	
	/* Set key */
	key_obj = json_object_new_string(key);
	json_object_object_add(json_obj, "key", key_obj);
	
	/* Set value (only for PUT operations) */
	if (op_type == PGRAFT_KV_PUT && value) {
		value_obj = json_object_new_string(value);
		if (!value_obj) {
			json_object_put(json_obj);
			elog(WARNING, "pgraft_json: out of memory for a value of %zu bytes", strlen(value));
			return NULL;
		}
		json_object_object_add(json_obj, "value", value_obj);
		if (lease_id != 0)
			json_object_object_add(json_obj, "lease", json_object_new_int64(lease_id));
	}
	
	/* Set timestamp */
	timestamp = GetCurrentTimestamp();
	timestamp_obj = json_object_new_int64(timestamp);
	json_object_object_add(json_obj, "timestamp", timestamp_obj);
	
	/* Set client ID */
	client_id_obj = json_object_new_string(client_id ? client_id : "");
	json_object_object_add(json_obj, "client_id", client_id_obj);
	
	/* Convert to string */
	json_string = json_object_to_json_string_ext(json_obj, PGRAFT_JSON_ENTRY_FLAGS);
	
	if (!json_string) {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: failed to convert JSON to string");
		return NULL;
	}
	
	len = strlen(json_string);
	result = palloc_extended(len + 1, MCXT_ALLOC_NO_OOM | MCXT_ALLOC_HUGE);
	if (result != NULL)
		memcpy(result, json_string, len + 1);
	else
		elog(WARNING, "pgraft_json: out of memory for a KV operation of %zu bytes", len);
	
	/* Clean up */
	json_object_put(json_obj);
	
	if (result != NULL && json_len)
		*json_len = len;
	return result;
}

/*
 * Parse KV operation from JSON using json-c library
 */
int
pgraft_json_parse_kv_operation(const char *json_data, size_t len, int *op_type, char **key, char **value, int64_t *lease_id)
{
	json_object *json_obj;
	json_object *type_obj;
	json_object *key_obj;
	json_object *value_obj;
	json_object *lease_obj;
	const char *type_str;
	const char *key_str;
	const char *value_str;
	
	*lease_id = 0;

	/* Parse JSON */
	json_obj = json_tokener_parse(json_data);
	if (!json_obj) {
		elog(WARNING, "pgraft_json: failed to parse JSON");
		return -1;
	}
	
	/* Extract type */
	if (!json_object_object_get_ex(json_obj, "type", &type_obj)) {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: missing 'type' field in JSON");
		return -1;
	}
	type_str = json_object_get_string(type_obj);
	if (type_str == NULL) {
		elog(WARNING, "pgraft_json: 'type' field is not a string");
		json_object_put(json_obj);
		return -1;
	}

	/* Extract key */
	if (!json_object_object_get_ex(json_obj, "key", &key_obj)) {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: missing 'key' field in JSON");
		return -1;
	}
	key_str = json_object_get_string(key_obj);
	if (key_str == NULL) {
		elog(WARNING, "pgraft_json: 'key' field is not a string");
		json_object_put(json_obj);
		return -1;
	}

	/* Determine operation type */
	if (strcmp(type_str, "kv_put") == 0) {
		*op_type = PGRAFT_KV_PUT;
		
		/* Extract value for PUT operations */
		if (!json_object_object_get_ex(json_obj, "value", &value_obj)) {
			json_object_put(json_obj);
			elog(WARNING, "pgraft_json: missing 'value' field in PUT operation");
			return -1;
		}
		value_str = json_object_get_string(value_obj);
		if (value_str == NULL) {
			elog(WARNING, "pgraft_json: 'value' field is not a string");
			json_object_put(json_obj);
			return -1;
		}

		/* The lease to attach the key to, if any */
		if (json_object_object_get_ex(json_obj, "lease", &lease_obj)) {
			if (!json_object_is_type(lease_obj, json_type_int) ||
				json_object_get_int64(lease_obj) < 0) {
				json_object_put(json_obj);
				elog(WARNING, "pgraft_json: 'lease' field is not a lease ID");
				return -1;
			}
			*lease_id = json_object_get_int64(lease_obj);
		}
		*value = pstrdup(value_str);
	} else if (strcmp(type_str, "kv_delete") == 0) {
		*op_type = PGRAFT_KV_DELETE;
		*value = NULL; /* DELETE operations don't have values */
	} else {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: unknown operation type: %s", type_str);
		return -1;
	}
	
	/* Copy key */
	*key = pstrdup(key_str);
	
	/* Clean up */
	json_object_put(json_obj);
	
	return 0;
}

/*
 * Transactions.
 *
 * The document a client passes to pgraft.kv_txn() and the raft entry built
 * from it have the same three members, so one parser reads both:
 *
 *   {"compare": [{"key": "a", "target": "mod_revision", "cmp": "=", "value": 5}],
 *    "success": [{"op": "put", "key": "b", "value": "x"},
 *                {"op": "delete", "key": "c"}],
 *    "failure": [{"op": "range", "key": "a"}]}
 *
 * A delete or a range covers one key, or with one of "range_end": "k",
 * "prefix": true and "from_key": true a range of them; see pgraft_kv_span_t.
 * A range may also have "limit", "keys_only" and "count_only".
 *
 * The raft entry adds "type": "kv_txn", "timestamp" and "client_id".
 *
 * Entries proposed for clients of the etcd API are built in the Go layer
 * (src/client_etcd.go) and may have more: a key, value or range end that is
 * not valid text is in base64 in a member named "key_b64", "value_b64" or
 * "range_end_b64" instead; a compare may cover a range; a put or a delete may
 * have "prev_kv"; and an operation may be {"op": "txn", "compare": [...],
 * "success": [...], "failure": [...]}.  None of that is taken from a
 * client's document.
 */
static const char *const kv_txn_targets[] = {
	NULL, "value", "version", "create_revision", "mod_revision", "lease"
};
static const char *const kv_txn_cmps[] = {
	NULL, "=", "!=", "<", ">"
};

static const char *
kv_txn_op_name(int type)
{
	switch (type)
	{
		case PGRAFT_KV_PUT:
			return "put";
		case PGRAFT_KV_DELETE:
			return "delete";
		case PGRAFT_KV_GET:
			return "range";
	}
	return "unknown";
}

/* The index of name in names[1..n], or 0. */
static int
kv_txn_lookup(const char *const *names, int n, const char *name)
{
	int			i;

	for (i = 1; i <= n; i++)
	{
		if (strcmp(names[i], name) == 0)
			return i;
	}
	return 0;
}

/*
 * The name of the first member of obj that is not in the NULL-terminated
 * list allowed, or NULL.  The name belongs to obj.
 */
static const char *
kv_txn_unknown_member(json_object *obj, const char *const *allowed)
{
	json_object_object_foreach(obj, name, member)
	{
		int			i;

		(void) member;
		for (i = 0; allowed[i] != NULL; i++)
		{
			if (strcmp(name, allowed[i]) == 0)
				break;
		}
		if (allowed[i] == NULL)
			return name;
	}
	return NULL;
}

/* A palloc'd copy of the string member "field" of obj, or NULL. */
static char *
kv_txn_string_member(json_object *obj, const char *field)
{
	json_object *val;

	if (!json_object_object_get_ex(obj, field, &val) ||
		!json_object_is_type(val, json_type_string))
		return NULL;
	return pstrdup(json_object_get_string(val));
}

/*
 * The string member "field" of obj, or in a raft entry the bytes of its
 * base64 form, as a palloc'd copy with a NUL after it.  NULL if there is
 * neither, or it is not valid.
 */
static char *
kv_txn_bytes_member(json_object *obj, const char *field, bool is_entry,
					size_t *len)
{
	json_object *val;
	char	   *copy;

	*len = 0;
	if (json_object_object_get_ex(obj, field, &val))
	{
		if (!json_object_is_type(val, json_type_string))
			return NULL;
		*len = (size_t) json_object_get_string_len(val);
		copy = palloc_extended(*len + 1, MCXT_ALLOC_HUGE);
		memcpy(copy, json_object_get_string(val), *len);
		copy[*len] = '\0';
		return copy;
	}

	if (is_entry)
	{
		char		b64_field[32];
		int			src_len;
		int			n;

		snprintf(b64_field, sizeof(b64_field), "%s_b64", field);
		if (!json_object_object_get_ex(obj, b64_field, &val) ||
			!json_object_is_type(val, json_type_string))
			return NULL;
		src_len = json_object_get_string_len(val);
		copy = palloc_extended((Size) pg_b64_dec_len(src_len) + 1, MCXT_ALLOC_HUGE);
		/* The type of the destination differs between PostgreSQL versions. */
		n = pg_b64_decode(json_object_get_string(val), src_len, (void *) copy,
						  pg_b64_dec_len(src_len));
		if (n < 0)
			return NULL;
		*len = (size_t) n;
		copy[n] = '\0';
		return copy;
	}
	return NULL;
}

/* The array member "field" of root; false if it is there but not an array. */
static bool
kv_txn_array_member(json_object *root, const char *field, json_object **arr,
					int *n)
{
	*arr = NULL;
	*n = 0;
	if (!json_object_object_get_ex(root, field, arr) || *arr == NULL)
	{
		*arr = NULL;
		return true;
	}
	if (!json_object_is_type(*arr, json_type_array))
		return false;
	*n = (int) json_object_array_length(*arr);
	return true;
}

/* The boolean member "field" of obj; false if it is there but not a boolean. */
static bool
kv_txn_bool_member(json_object *obj, const char *field, bool *result)
{
	json_object *val;

	*result = false;
	if (!json_object_object_get_ex(obj, field, &val))
		return true;
	if (!json_object_is_type(val, json_type_boolean))
		return false;
	*result = json_object_get_boolean(val);
	return true;
}

/*
 * Parse the members of an operation that say which keys it covers and how a
 * range is read.  Returns NULL, or a palloc'd description of the error.
 */
static char *
kv_txn_parse_span(json_object *obj, const char *branch, int elem,
				  bool is_entry, pgraft_kv_txn_op_t *op)
{
	static const char *const span_members[] = {"range_end", "prefix", "from_key"};
	static const char *const read_members[] = {"limit", "keys_only", "count_only"};
	json_object *val;
	bool		prefix;
	bool		from_key;
	bool		has_end;
	int			i;

	for (i = 0; i < 3; i++)
	{
		if (op->type == PGRAFT_KV_PUT &&
			json_object_object_get_ex(obj, span_members[i], NULL))
			return psprintf("\"%s\" element %d is a put with \"%s\"; a put takes one key",
							branch, elem, span_members[i]);
		if (op->type != PGRAFT_KV_GET &&
			json_object_object_get_ex(obj, read_members[i], NULL))
			return psprintf("\"%s\" element %d has \"%s\", which only a range takes",
							branch, elem, read_members[i]);
	}

	if (!kv_txn_bool_member(obj, "prefix", &prefix) ||
		!kv_txn_bool_member(obj, "from_key", &from_key) ||
		!kv_txn_bool_member(obj, "keys_only", &op->keys_only) ||
		!kv_txn_bool_member(obj, "count_only", &op->count_only))
		return psprintf("\"%s\" element %d: \"prefix\", \"from_key\", \"keys_only\" and \"count_only\" must be true or false",
						branch, elem);

	has_end = json_object_object_get_ex(obj, "range_end", NULL) ||
		(is_entry && json_object_object_get_ex(obj, "range_end_b64", NULL));
	if (has_end + prefix + from_key > 1)
		return psprintf("\"%s\" element %d has more than one of \"range_end\", \"prefix\" and \"from_key\"",
						branch, elem);

	if (has_end)
	{
		/* Empty is refused: it could mean one key or every key from here. */
		op->range_end = kv_txn_bytes_member(obj, "range_end", is_entry,
											&op->range_end_len);
		if (op->range_end == NULL || op->range_end_len == 0)
			return psprintf("\"%s\" element %d has a \"range_end\" that is empty or not a string; use \"from_key\" for a range without an end",
							branch, elem);
		op->span = PGRAFT_KV_SPAN_RANGE;
	}
	else if (prefix)
		op->span = PGRAFT_KV_SPAN_PREFIX;
	else if (from_key)
		op->span = PGRAFT_KV_SPAN_FROM_KEY;

	if (json_object_object_get_ex(obj, "limit", &val))
	{
		if (!json_object_is_type(val, json_type_int) ||
			json_object_get_int64(val) < 0)
			return psprintf("\"%s\" element %d has a \"limit\" that is not a whole number of 0 or more",
							branch, elem);
		op->limit = json_object_get_int64(val);
	}
	return NULL;
}

static char *kv_txn_parse_body(json_object *root, bool is_entry,
							   pgraft_kv_txn_t *txn);

/* Parse one branch.  Returns NULL, or a palloc'd description of the error. */
static char *
kv_txn_parse_ops(json_object *arr, int n, const char *branch, bool is_entry,
				 pgraft_kv_txn_op_t *ops)
{
	static const char *const client_allowed[] = {
		"op", "key", "value", "range_end", "prefix", "from_key",
		"limit", "keys_only", "count_only", "lease", NULL
	};
	static const char *const entry_allowed[] = {
		"op", "key", "value", "range_end", "prefix", "from_key",
		"limit", "keys_only", "count_only", "lease",
		"key_b64", "value_b64", "range_end_b64", "prev_kv", NULL
	};
	int			i;

	for (i = 0; i < n; i++)
	{
		json_object *obj = json_object_array_get_idx(arr, i);
		json_object *lease;
		const char *unknown;
		char	   *opname;
		char	   *err;

		if (obj == NULL || !json_object_is_type(obj, json_type_object))
			return psprintf("\"%s\" element %d is not an object", branch, i + 1);
		opname = kv_txn_string_member(obj, "op");
		if (is_entry && opname != NULL && strcmp(opname, "txn") == 0)
		{
			ops[i].type = PGRAFT_KV_TXN;
			ops[i].txn = palloc0(sizeof(pgraft_kv_txn_t));
			err = kv_txn_parse_body(obj, is_entry, ops[i].txn);
			if (err != NULL)
				return err;
			continue;
		}

		unknown = kv_txn_unknown_member(obj, is_entry ? entry_allowed : client_allowed);
		if (unknown != NULL)
			return psprintf("\"%s\" element %d has an unknown member \"%s\"",
							branch, i + 1, unknown);
		if (opname == NULL)
			return psprintf("\"%s\" element %d has no \"op\"", branch, i + 1);
		if (strcmp(opname, "put") == 0)
			ops[i].type = PGRAFT_KV_PUT;
		else if (strcmp(opname, "delete") == 0)
			ops[i].type = PGRAFT_KV_DELETE;
		else if (strcmp(opname, "range") == 0)
			ops[i].type = PGRAFT_KV_GET;
		else
			return psprintf("\"%s\" element %d has an unknown \"op\" \"%s\"; it is \"put\", \"delete\" or \"range\"",
							branch, i + 1, opname);

		ops[i].key = kv_txn_bytes_member(obj, "key", is_entry, &ops[i].key_len);
		if (ops[i].key == NULL)
			return psprintf("\"%s\" element %d has no \"key\", or one that is not a string",
							branch, i + 1);

		ops[i].value = kv_txn_bytes_member(obj, "value", is_entry, &ops[i].value_len);
		if (ops[i].type == PGRAFT_KV_PUT && ops[i].value == NULL)
			return psprintf("\"%s\" element %d is a put with no \"value\", or one that is not a string",
							branch, i + 1);
		if (ops[i].type != PGRAFT_KV_PUT &&
			json_object_object_get_ex(obj, "value", NULL))
			return psprintf("\"%s\" element %d has a \"value\", which only a put takes",
							branch, i + 1);
		if (!kv_txn_bool_member(obj, "prev_kv", &ops[i].want_prev))
			return psprintf("\"%s\" element %d has a \"prev_kv\" that is not true or false",
							branch, i + 1);

		if (json_object_object_get_ex(obj, "lease", &lease))
		{
			if (ops[i].type != PGRAFT_KV_PUT)
				return psprintf("\"%s\" element %d has a \"lease\", which only a put takes",
								branch, i + 1);
			if (!json_object_is_type(lease, json_type_int) ||
				json_object_get_int64(lease) < 0)
				return psprintf("\"%s\" element %d has a \"lease\" that is not a lease ID",
								branch, i + 1);
			ops[i].lease_id = json_object_get_int64(lease);
		}

		err = kv_txn_parse_span(obj, branch, i + 1, is_entry, &ops[i]);
		if (err != NULL)
			return err;
	}
	return NULL;
}

/* Parse the compares.  Returns NULL, or a palloc'd description of the error. */
static char *
kv_txn_parse_compares(json_object *arr, int n, bool is_entry,
					  pgraft_kv_compare_t *compares)
{
	static const char *const client_allowed[] = {"key", "target", "cmp", "value", NULL};
	static const char *const entry_allowed[] = {
		"key", "target", "cmp", "value", "key_b64", "value_b64",
		"range_end", "range_end_b64", "from_key", NULL
	};
	int			i;

	for (i = 0; i < n; i++)
	{
		json_object *obj = json_object_array_get_idx(arr, i);
		json_object *val;
		const char *unknown;
		char	   *name;
		bool		from_key;

		if (obj == NULL || !json_object_is_type(obj, json_type_object))
			return psprintf("\"compare\" element %d is not an object", i + 1);
		unknown = kv_txn_unknown_member(obj, is_entry ? entry_allowed : client_allowed);
		if (unknown != NULL)
			return psprintf("\"compare\" element %d has an unknown member \"%s\"",
							i + 1, unknown);

		compares[i].key = kv_txn_bytes_member(obj, "key", is_entry,
											  &compares[i].key_len);
		if (compares[i].key == NULL)
			return psprintf("\"compare\" element %d has no \"key\", or one that is not a string",
							i + 1);

		name = kv_txn_string_member(obj, "target");
		compares[i].target = name ? kv_txn_lookup(kv_txn_targets, 5, name) : 0;
		if (compares[i].target == 0)
			return psprintf("\"compare\" element %d needs a \"target\": \"value\", \"version\", \"create_revision\", \"mod_revision\" or \"lease\"",
							i + 1);

		name = kv_txn_string_member(obj, "cmp");
		compares[i].op = name ? kv_txn_lookup(kv_txn_cmps, 4, name) : 0;
		if (compares[i].op == 0)
			return psprintf("\"compare\" element %d needs a \"cmp\": \"=\", \"!=\", \"<\" or \">\"",
							i + 1);

		/* Only a raft entry has these; they were refused above otherwise. */
		compares[i].range_end = kv_txn_bytes_member(obj, "range_end", is_entry,
													&compares[i].range_end_len);
		if (!kv_txn_bool_member(obj, "from_key", &from_key))
			return psprintf("\"compare\" element %d has a \"from_key\" that is not true or false",
							i + 1);
		if (from_key)
			compares[i].span = PGRAFT_KV_SPAN_FROM_KEY;
		else if (compares[i].range_end != NULL)
			compares[i].span = PGRAFT_KV_SPAN_RANGE;

		if (compares[i].target == PGRAFT_KV_TARGET_VALUE &&
			(compares[i].value = kv_txn_bytes_member(obj, "value", is_entry,
													 &compares[i].value_len)) != NULL)
			continue;
		if (!json_object_object_get_ex(obj, "value", &val) || val == NULL)
			return psprintf("\"compare\" element %d has no \"value\"", i + 1);
		if (compares[i].target == PGRAFT_KV_TARGET_VALUE)
			return psprintf("\"compare\" element %d compares a value, so its \"value\" must be a string",
							i + 1);
		else
		{
			if (!json_object_is_type(val, json_type_int))
				return psprintf("\"compare\" element %d compares a %s, so its \"value\" must be a whole number",
								i + 1, kv_txn_targets[compares[i].target]);
			compares[i].number = json_object_get_int64(val);
		}
	}
	return NULL;
}

/*
 * Parse the compares and the two branches of a transaction.  Returns NULL, or
 * a palloc'd description of the error.
 */
static char *
kv_txn_parse_body(json_object *root, bool is_entry, pgraft_kv_txn_t *txn)
{
	json_object *compare;
	json_object *success;
	json_object *failure;
	char	   *err;

	if (!kv_txn_array_member(root, "compare", &compare, &txn->ncompares) ||
		!kv_txn_array_member(root, "success", &success, &txn->nsuccess) ||
		!kv_txn_array_member(root, "failure", &failure, &txn->nfailure))
		return pstrdup("\"compare\", \"success\" and \"failure\" must be arrays");

	txn->compares = palloc0(sizeof(pgraft_kv_compare_t) * Max(txn->ncompares, 1));
	txn->success = palloc0(sizeof(pgraft_kv_txn_op_t) * Max(txn->nsuccess, 1));
	txn->failure = palloc0(sizeof(pgraft_kv_txn_op_t) * Max(txn->nfailure, 1));

	err = kv_txn_parse_compares(compare, txn->ncompares, is_entry, txn->compares);
	if (err == NULL)
		err = kv_txn_parse_ops(success, txn->nsuccess, "success", is_entry, txn->success);
	if (err == NULL)
		err = kv_txn_parse_ops(failure, txn->nfailure, "failure", is_entry, txn->failure);
	return err;
}

/*
 * Parse a transaction, from the document a client wrote (is_entry false) or
 * from a raft entry.  A client's document may have no members but "compare",
 * "success" and "failure", so that a misspelt one is not silently ignored.
 *
 * Returns 0 and fills *txn, whose contents are palloc'd, or returns -1 with a
 * palloc'd description of the error in *errmsg.
 */
int
pgraft_json_parse_kv_txn(const char *json_data, bool is_entry,
						 pgraft_kv_txn_t *txn, char **errmsg)
{
	static const char *const allowed[] = {"compare", "success", "failure", NULL};
	json_object *root;
	const char *unknown;
	char	   *err = NULL;

	memset(txn, 0, sizeof(*txn));
	*errmsg = NULL;

	root = json_tokener_parse(json_data);
	if (root == NULL || !json_object_is_type(root, json_type_object))
	{
		if (root)
			json_object_put(root);
		*errmsg = pstrdup("a transaction must be a JSON object");
		return -1;
	}

	if (!is_entry && (unknown = kv_txn_unknown_member(root, allowed)) != NULL)
		err = psprintf("unknown member \"%s\"; a transaction has \"compare\", \"success\" and \"failure\"",
					   unknown);
	else
		err = kv_txn_parse_body(root, is_entry, txn);

	/* A nested transaction may have one written in it, which counts nothing. */
	if (is_entry && err == NULL)
		txn->client_prefix = kv_txn_bytes_member(root, "key_prefix", true,
												 &txn->client_prefix_len);

	json_object_put(root);

	if (err != NULL)
	{
		*errmsg = err;
		return -1;
	}
	return 0;
}

/* One branch of a transaction, as a JSON array. */
static json_object *
kv_txn_ops_to_json(const pgraft_kv_txn_op_t *ops, int n)
{
	json_object *arr = json_object_new_array();
	int			i;

	for (i = 0; i < n; i++)
	{
		json_object *obj = json_object_new_object();

		json_object_object_add(obj, "op",
							   json_object_new_string(kv_txn_op_name(ops[i].type)));
		json_object_object_add(obj, "key", json_object_new_string(ops[i].key));
		if (ops[i].type == PGRAFT_KV_PUT)
			json_object_object_add(obj, "value",
								   json_object_new_string(ops[i].value));
		if (ops[i].lease_id != 0)
			json_object_object_add(obj, "lease",
								   json_object_new_int64(ops[i].lease_id));

		if (ops[i].span == PGRAFT_KV_SPAN_RANGE)
			json_object_object_add(obj, "range_end",
								   json_object_new_string(ops[i].range_end));
		else if (ops[i].span == PGRAFT_KV_SPAN_PREFIX)
			json_object_object_add(obj, "prefix", json_object_new_boolean(true));
		else if (ops[i].span == PGRAFT_KV_SPAN_FROM_KEY)
			json_object_object_add(obj, "from_key", json_object_new_boolean(true));

		if (ops[i].limit > 0)
			json_object_object_add(obj, "limit", json_object_new_int64(ops[i].limit));
		if (ops[i].keys_only)
			json_object_object_add(obj, "keys_only", json_object_new_boolean(true));
		if (ops[i].count_only)
			json_object_object_add(obj, "count_only", json_object_new_boolean(true));
		json_object_array_add(arr, obj);
	}
	return arr;
}

/* A palloc'd copy of obj as text, or NULL if memory runs out; frees obj. */
static char *
kv_txn_json_to_string(json_object *obj, size_t *json_len)
{
	const char *json_string;
	char	   *result = NULL;
	size_t		len = 0;

	json_string = json_object_to_json_string_ext(obj, PGRAFT_JSON_ENTRY_FLAGS);
	if (json_string != NULL)
	{
		len = strlen(json_string);
		result = palloc_extended(len + 1, MCXT_ALLOC_NO_OOM | MCXT_ALLOC_HUGE);
		if (result != NULL)
			memcpy(result, json_string, len + 1);
	}
	json_object_put(obj);

	if (result != NULL && json_len)
		*json_len = len;
	return result;
}

/*
 * Create the raft entry of a transaction.
 *
 * Returns a palloc'd string and its length in *json_len, or NULL on failure.
 * The caller checks the result against pgraft.max_request_bytes.
 */
char *
pgraft_json_create_kv_txn(const pgraft_kv_txn_t *txn, const char *client_id,
						  size_t *json_len)
{
	json_object *root;
	json_object *compares;
	char	   *result;
	int			i;

	root = json_object_new_object();
	if (!root)
	{
		elog(WARNING, "pgraft_json: failed to create JSON object");
		return NULL;
	}

	json_object_object_add(root, "type", json_object_new_string("kv_txn"));

	compares = json_object_new_array();
	for (i = 0; i < txn->ncompares; i++)
	{
		const pgraft_kv_compare_t *cmp = &txn->compares[i];
		json_object *obj = json_object_new_object();

		json_object_object_add(obj, "key", json_object_new_string(cmp->key));
		json_object_object_add(obj, "target",
							   json_object_new_string(kv_txn_targets[cmp->target]));
		json_object_object_add(obj, "cmp",
							   json_object_new_string(kv_txn_cmps[cmp->op]));
		if (cmp->target == PGRAFT_KV_TARGET_VALUE)
			json_object_object_add(obj, "value",
								   json_object_new_string(cmp->value));
		else
			json_object_object_add(obj, "value",
								   json_object_new_int64(cmp->number));
		json_object_array_add(compares, obj);
	}
	json_object_object_add(root, "compare", compares);
	json_object_object_add(root, "success",
						   kv_txn_ops_to_json(txn->success, txn->nsuccess));
	json_object_object_add(root, "failure",
						   kv_txn_ops_to_json(txn->failure, txn->nfailure));
	json_object_object_add(root, "timestamp",
						   json_object_new_int64(GetCurrentTimestamp()));
	json_object_object_add(root, "client_id",
						   json_object_new_string(client_id ? client_id : ""));

	result = kv_txn_json_to_string(root, json_len);
	if (result == NULL)
		elog(WARNING, "pgraft_json: out of memory for a transaction");
	return result;
}

/*
 * Create the document pgraft.kv_txn() returns:
 *
 *   {"succeeded": true, "revision": 7,
 *    "responses": [{"op": "put"}, {"op": "delete", "deleted": 1},
 *                  {"op": "range", "count": 1, "more": false,
 *                   "kvs": [{"key": "a", "value": "x", "create_revision": 3,
 *                            "mod_revision": 5, "version": 2}]}]}
 *
 * Returns a palloc'd string, or NULL on failure.
 */
char *
pgraft_json_create_kv_txn_result(const pgraft_kv_txn_result_t *res)
{
	json_object *root;
	json_object *responses;
	int			i;

	root = json_object_new_object();
	if (!root)
		return NULL;

	json_object_object_add(root, "succeeded",
						   json_object_new_boolean(res->succeeded));
	json_object_object_add(root, "revision",
						   json_object_new_int64(res->revision));

	responses = json_object_new_array();
	for (i = 0; i < res->nresponses; i++)
	{
		const pgraft_kv_txn_response_t *resp = &res->responses[i];
		json_object *obj = json_object_new_object();

		json_object_object_add(obj, "op",
							   json_object_new_string(kv_txn_op_name(resp->type)));
		if (resp->type == PGRAFT_KV_DELETE)
			json_object_object_add(obj, "deleted",
								   json_object_new_int64(resp->deleted));
		else if (resp->type == PGRAFT_KV_GET)
		{
			json_object *kvs = json_object_new_array();
			int64_t		k;

			json_object_object_add(obj, "count",
								   json_object_new_int64(resp->range.count));
			json_object_object_add(obj, "more",
								   json_object_new_boolean(resp->range.more));
			for (k = 0; k < resp->range.nitems; k++)
			{
				const pgraft_kv_item_t *item = &resp->range.items[k];
				json_object *kv = json_object_new_object();

				/*
				 * The worker, which runs this, does not know the encoding of
				 * the backend's database: see pgraft_json_fit_encoding().
				 */
				json_object_object_add(kv, "key",
									   json_object_new_string(pgraft_kv_bytes_to_text(item->key,
																					  item->key_len,
																					  PG_SQL_ASCII)));
				if (!resp->keys_only)
					json_object_object_add(kv, "value",
										   json_object_new_string(pgraft_kv_bytes_to_text(item->value,
																						  item->value_len,
																						  PG_SQL_ASCII)));
				json_object_object_add(kv, "create_revision",
									   json_object_new_int64(item->create_revision));
				json_object_object_add(kv, "mod_revision",
									   json_object_new_int64(item->mod_revision));
				json_object_object_add(kv, "version",
									   json_object_new_int64(item->version));
				if (item->lease_id != 0)
					json_object_object_add(kv, "lease",
										   json_object_new_int64(item->lease_id));
				json_object_array_add(kvs, kv);
			}
			json_object_object_add(obj, "kvs", kvs);
		}
		json_object_array_add(responses, obj);
	}
	json_object_object_add(root, "responses", responses);

	return kv_txn_json_to_string(root, NULL);
}

/*
 * Make that document valid in an encoding: a key or a value that is not is
 * replaced by the form pgraft_kv_bytes_to_text() gives it.  Returns response
 * itself if there is nothing to replace, as there is unless a client of the
 * etcd API has stored something that is not text.
 */
char *
pgraft_json_fit_encoding(char *response, int encoding)
{
	static const char *const members[] = {"key", "value"};
	size_t		len = strlen(response);
	json_object *root;
	json_object *responses;
	char	   *result;
	size_t		i;
	size_t		k;
	int			m;

	if (len <= INT_MAX &&
		pg_encoding_verifymbstr(encoding, response, (int) len) == (int) len)
		return response;

	root = json_tokener_parse(response);
	if (root == NULL)
		return response;

	if (json_object_object_get_ex(root, "responses", &responses))
	{
		for (i = 0; i < (size_t) json_object_array_length(responses); i++)
		{
			json_object *kvs;

			if (!json_object_object_get_ex(json_object_array_get_idx(responses, i),
										   "kvs", &kvs))
				continue;
			for (k = 0; k < (size_t) json_object_array_length(kvs); k++)
			{
				json_object *kv = json_object_array_get_idx(kvs, k);
				json_object *val;

				for (m = 0; m < 2; m++)
				{
					if (!json_object_object_get_ex(kv, members[m], &val))
						continue;
					val = json_object_new_string(pgraft_kv_bytes_to_text(json_object_get_string(val),
																		 json_object_get_string_len(val),
																		 encoding));
					json_object_object_add(kv, members[m], val);
				}
			}
		}
	}

	result = kv_txn_json_to_string(root, NULL);
	return result ? result : response;
}

/*
 * Read back from that document how many keys the first operation deleted.
 * Returns -1 if it was not a delete.
 */
int64_t
pgraft_json_get_txn_deleted(const char *response)
{
	json_object *root = json_tokener_parse(response);
	json_object *responses;
	json_object *deleted;
	int64_t		result = -1;

	if (root == NULL)
		return -1;
	if (json_object_object_get_ex(root, "responses", &responses) &&
		json_object_is_type(responses, json_type_array) &&
		json_object_array_length(responses) > 0 &&
		json_object_object_get_ex(json_object_array_get_idx(responses, 0),
								  "deleted", &deleted))
		result = json_object_get_int64(deleted);

	json_object_put(root);
	return result;
}

/*
 * Return a palloc'd copy of the string member "field" of the JSON object in
 * json_data, or NULL if it is missing or not a string.
 */
char *
pgraft_json_get_string_field(const char *json_data, const char *field)
{
	json_object *json_obj;
	json_object *val;
	char	   *result = NULL;

	if (json_data == NULL || field == NULL)
		return NULL;

	json_obj = json_tokener_parse(json_data);
	if (json_obj == NULL)
		return NULL;

	if (json_object_is_type(json_obj, json_type_object) &&
		json_object_object_get_ex(json_obj, field, &val) &&
		json_object_is_type(val, json_type_string))
		result = pstrdup(json_object_get_string(val));

	json_object_put(json_obj);
	return result;
}

/*
 * Set *result to the integer member "field" of the JSON object in json_data.
 * Returns false if it is missing or not an integer.
 */
bool
pgraft_json_get_int64_field(const char *json_data, const char *field,
							int64_t *result)
{
	json_object *root = json_tokener_parse(json_data);
	json_object *val;
	bool		found = false;

	if (root == NULL)
		return false;

	if (json_object_is_type(root, json_type_object) &&
		json_object_object_get_ex(root, field, &val) &&
		json_object_is_type(val, json_type_int))
	{
		*result = json_object_get_int64(val);
		found = true;
	}

	json_object_put(root);
	return found;
}

/*
 * Create the raft entry that compacts the store's history.  Returns a
 * palloc'd string and its length in *json_len, or NULL on failure.
 */
char *
pgraft_json_create_kv_compaction(int64_t revision, const char *client_id,
								 size_t *json_len)
{
	json_object *root = json_object_new_object();

	if (!root)
	{
		elog(WARNING, "pgraft_json: failed to create JSON object");
		return NULL;
	}

	json_object_object_add(root, "type", json_object_new_string("kv_compact"));
	json_object_object_add(root, "revision", json_object_new_int64(revision));
	json_object_object_add(root, "timestamp",
						   json_object_new_int64(GetCurrentTimestamp()));
	json_object_object_add(root, "client_id",
						   json_object_new_string(client_id ? client_id : ""));

	return kv_txn_json_to_string(root, json_len);
}

/*
 * Build the raft entry that grants or revokes a lease.
 */
char *
pgraft_json_create_lease_entry(bool grant, int64_t lease_id, int64_t ttl,
							   const char *client_id, size_t *json_len)
{
	json_object *root;
	char	   *result;

	root = json_object_new_object();
	if (!root)
		return NULL;

	json_object_object_add(root, "type",
						   json_object_new_string(grant ? "lease_grant" : "lease_revoke"));
	json_object_object_add(root, "lease_id", json_object_new_int64(lease_id));
	if (grant)
		json_object_object_add(root, "ttl", json_object_new_int64(ttl));
	json_object_object_add(root, "timestamp",
						   json_object_new_int64(GetCurrentTimestamp()));
	json_object_object_add(root, "client_id",
						   json_object_new_string(client_id ? client_id : ""));

	result = kv_txn_json_to_string(root, json_len);
	if (result == NULL)
		elog(WARNING, "pgraft_json: out of memory for a lease entry");
	return result;
}

/* Add bytes as hexadecimal digits. */
static void
json_add_hex(json_object *obj, const char *field, const char *data, size_t len)
{
	static const char digits[] = "0123456789abcdef";
	char	   *hex = palloc(len * 2 + 1);
	size_t		i;

	for (i = 0; i < len; i++)
	{
		hex[i * 2] = digits[(unsigned char) data[i] >> 4];
		hex[i * 2 + 1] = digits[(unsigned char) data[i] & 0x0f];
	}
	hex[len * 2] = '\0';
	json_object_object_add(obj, field, json_object_new_string(hex));
	pfree(hex);
}

/* Read such a member.  Returns false if it is there but not valid. */
static bool
json_hex_member(json_object *obj, const char *field, char **data, size_t *len)
{
	static const char digits[] = "0123456789abcdef";
	json_object *val;
	const char *hex;
	size_t		n;
	size_t		i;

	*data = NULL;
	*len = 0;
	if (!json_object_object_get_ex(obj, field, &val))
		return true;
	if (!json_object_is_type(val, json_type_string))
		return false;
	hex = json_object_get_string(val);
	n = strlen(hex);
	if (n % 2 != 0 || strspn(hex, digits) != n)
		return false;

	*len = n / 2;
	*data = palloc0(*len + 1);
	for (i = 0; i < n; i++)
		(*data)[i / 2] = (char) (((unsigned char) (*data)[i / 2] << 4) |
								 (strchr(digits, hex[i]) - digits));
	return true;
}

/*
 * Build the raft entry of a change to the client users and roles.  Both this
 * and the Go layer (src/client_auth.go) make them.
 */
char *
pgraft_json_create_auth_entry(const pgraft_auth_entry_t *entry,
							  const char *client_id, size_t *json_len)
{
	json_object *root = json_object_new_object();

	if (!root)
		return NULL;

	json_object_object_add(root, "type", json_object_new_string("auth"));
	json_object_object_add(root, "op", json_object_new_string(entry->op));
	if (entry->user != NULL)
		json_object_object_add(root, "user", json_object_new_string(entry->user));
	if (entry->role != NULL)
		json_object_object_add(root, "role", json_object_new_string(entry->role));
	if (entry->verifier != NULL)
		json_object_object_add(root, "verifier", json_object_new_string(entry->verifier));
	if (entry->perm >= 0)
		json_object_object_add(root, "perm", json_object_new_int64(entry->perm));
	if (entry->key != NULL)
	{
		json_add_hex(root, "key", entry->key, entry->key_len);
		json_add_hex(root, "end", entry->end, entry->end_len);
	}
	json_object_object_add(root, "client_id",
						   json_object_new_string(client_id ? client_id : ""));

	return kv_txn_json_to_string(root, json_len);
}

/* Parse it.  Returns false if it is not well-formed; members may be missing. */
bool
pgraft_json_parse_auth_entry(const char *json_data, pgraft_auth_entry_t *entry)
{
	json_object *root = json_tokener_parse(json_data);
	json_object *val;
	bool		ok;

	memset(entry, 0, sizeof(*entry));
	entry->perm = -1;
	if (root == NULL)
		return false;

	entry->op = kv_txn_string_member(root, "op");
	entry->user = kv_txn_string_member(root, "user");
	entry->role = kv_txn_string_member(root, "role");
	entry->verifier = kv_txn_string_member(root, "verifier");
	if (json_object_object_get_ex(root, "perm", &val))
		entry->perm = json_object_get_int(val);
	ok = entry->op != NULL &&
		json_hex_member(root, "key", &entry->key, &entry->key_len) &&
		json_hex_member(root, "end", &entry->end, &entry->end_len);

	json_object_put(root);
	return ok;
}

/* Get a whole-number member.  Returns false if it is missing or not one. */
static bool
json_int64_member(json_object *obj, const char *field, int64_t *result)
{
	json_object *val;

	if (!json_object_object_get_ex(obj, field, &val) ||
		!json_object_is_type(val, json_type_int))
		return false;
	*result = json_object_get_int64(val);
	return true;
}

/*
 * Parse a raft entry about leases, whose type member is type.  The entry that
 * expires leases is built by the leader's Go layer (see src/lease.go) as
 * {"type": "lease_expire", "term": T, "leases": [[id, grant_index], ...]}.  A
 * revoke for a client of the etcd API that is limited to a prefix has that in
 * "key_prefix" or "key_prefix_b64" (see src/client_lease.go).
 */
int
pgraft_json_parse_lease_entry(const char *json_data, const char *type,
							  pgraft_lease_entry_t *entry)
{
	json_object *root;
	json_object *arr;
	bool		ok = false;
	int			i;

	memset(entry, 0, sizeof(*entry));
	root = json_tokener_parse(json_data);
	if (root == NULL)
		return -1;

	if (strcmp(type, "lease_grant") == 0)
	{
		ok = json_int64_member(root, "lease_id", &entry->lease_id) &&
			json_int64_member(root, "ttl", &entry->ttl);
		entry->key_prefix = kv_txn_bytes_member(root, "key_prefix", true,
												&entry->key_prefix_len);
	}
	else if (strcmp(type, "lease_revoke") == 0)
	{
		ok = json_int64_member(root, "lease_id", &entry->lease_id);
		entry->key_prefix = kv_txn_bytes_member(root, "key_prefix", true,
												&entry->key_prefix_len);
	}
	else if (json_int64_member(root, "term", &entry->term) &&
			 json_object_object_get_ex(root, "leases", &arr) &&
			 json_object_is_type(arr, json_type_array))
	{
		entry->nleases = (int) json_object_array_length(arr);
		entry->leases = palloc0(Max(entry->nleases, 1) * sizeof(pgraft_kv_lease_ref_t));
		ok = true;
		for (i = 0; ok && i < entry->nleases; i++)
		{
			json_object *pair = json_object_array_get_idx(arr, i);

			if (pair == NULL || !json_object_is_type(pair, json_type_array) ||
				json_object_array_length(pair) != 2)
			{
				ok = false;
				break;
			}
			entry->leases[i].lease_id =
				json_object_get_int64(json_object_array_get_idx(pair, 0));
			entry->leases[i].grant_index =
				json_object_get_int64(json_object_array_get_idx(pair, 1));

			/* An expiry always names the grant it is about. */
			ok = entry->leases[i].lease_id > 0 && entry->leases[i].grant_index > 0;
		}
	}

	json_object_put(root);
	return ok ? 0 : -1;
}

/*
 * Create KV stats JSON using json-c library
 */
int
pgraft_json_create_kv_stats(pgraft_kv_counters_t *stats, char *json_buffer, size_t buffer_size)
{
	json_object *json_obj;
	json_object *num_entries_obj;
	json_object *total_ops_obj;
	json_object *last_applied_obj;
	json_object *puts_obj;
	json_object *deletes_obj;
	json_object *gets_obj;
	const char *json_string;
	
	/* Create JSON object */
	json_obj = json_object_new_object();
	if (!json_obj) {
		elog(WARNING, "pgraft_json: failed to create JSON object");
		return -1;
	}
	
	/* Add all fields */
	num_entries_obj = json_object_new_int(stats->num_entries);
	json_object_object_add(json_obj, "num_entries", num_entries_obj);
	
	total_ops_obj = json_object_new_int64(stats->total_operations);
	json_object_object_add(json_obj, "total_operations", total_ops_obj);
	
	last_applied_obj = json_object_new_int64(stats->last_applied_index);
	json_object_object_add(json_obj, "last_applied_index", last_applied_obj);
	
	puts_obj = json_object_new_int64(stats->puts);
	json_object_object_add(json_obj, "puts", puts_obj);
	
	deletes_obj = json_object_new_int64(stats->deletes);
	json_object_object_add(json_obj, "deletes", deletes_obj);
	
	gets_obj = json_object_new_int64(stats->gets);
	json_object_object_add(json_obj, "gets", gets_obj);
	
	json_object_object_add(json_obj, "total_bytes",
						   json_object_new_int64(stats->total_bytes));
	
	/* Convert to string */
	json_string = json_object_to_json_string(json_obj);
	if (!json_string) {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: failed to convert JSON to string");
		return -1;
	}
	
	/* Copy to buffer */
	if (strlen(json_string) >= buffer_size) {
		json_object_put(json_obj);
		elog(WARNING, "pgraft_json: JSON string too long for buffer");
		return -1;
	}
	strcpy(json_buffer, json_string);
	
	/* Clean up */
	json_object_put(json_obj);
	
	return 0;
}

/*
 * Create key list JSON array using json-c library
 *
 * Returns a palloc'd string, or NULL on failure.  There is no size limit:
 * the old fixed 8192-byte buffer made the function return an empty array
 * once the keys no longer fitted.
 */
char *
pgraft_json_create_key_list(const pgraft_kv_item_t *items, int64_t nitems)
{
	json_object *json_array;
	json_object *key_obj;
	int64_t i;
	const char *json_string;
	char	   *result;
	
	/* Create JSON array */
	json_array = json_object_new_array();
	if (!json_array) {
		elog(WARNING, "pgraft_json: failed to create JSON array");
		return NULL;
	}
	
	for (i = 0; i < nitems; i++) {
		key_obj = json_object_new_string(pgraft_kv_bytes_to_text(items[i].key,
																 items[i].key_len,
																 GetDatabaseEncoding()));
		json_object_array_add(json_array, key_obj);
	}
	
	/* Convert to string */
	json_string = json_object_to_json_string_ext(json_array, JSON_C_TO_STRING_PLAIN);
	if (!json_string) {
		json_object_put(json_array);
		elog(WARNING, "pgraft_json: failed to convert JSON array to string");
		return NULL;
	}
	
	result = pstrdup(json_string);
	
	/* Clean up */
	json_object_put(json_array);
	
	return result;
}

/*
 * Parse the cluster_state.json file written by the background worker.
 *
 * Any output pointer may be NULL.  *nodes_json, when requested, receives a
 * palloc'd copy of the "nodes" array (or NULL when the file has none).
 * Returns 0 when leader_id, term, node_id and updated_at were all present,
 * -1 otherwise.
 */
int
pgraft_json_parse_state_file(const char *content, int64_t *leader_id,
							 int64_t *term, int64_t *node_id,
							 int64_t *updated_at, char **nodes_json)
{
	struct json_object *root;
	struct json_object *obj;
	int			found = 0;

	if (nodes_json)
		*nodes_json = NULL;
	if (content == NULL)
		return -1;

	root = json_tokener_parse(content);
	if (root == NULL)
		return -1;
	if (!json_object_is_type(root, json_type_object))
	{
		json_object_put(root);
		return -1;
	}

	if (json_object_object_get_ex(root, "leader_id", &obj) &&
		json_object_is_type(obj, json_type_int))
	{
		if (leader_id)
			*leader_id = json_object_get_int64(obj);
		found++;
	}
	if (json_object_object_get_ex(root, "term", &obj) &&
		json_object_is_type(obj, json_type_int))
	{
		if (term)
			*term = json_object_get_int64(obj);
		found++;
	}
	if (json_object_object_get_ex(root, "node_id", &obj) &&
		json_object_is_type(obj, json_type_int))
	{
		if (node_id)
			*node_id = json_object_get_int64(obj);
		found++;
	}
	if (json_object_object_get_ex(root, "updated_at", &obj) &&
		json_object_is_type(obj, json_type_int))
	{
		if (updated_at)
			*updated_at = json_object_get_int64(obj);
		found++;
	}
	if (nodes_json &&
		json_object_object_get_ex(root, "nodes", &obj) &&
		json_object_is_type(obj, json_type_array))
	{
		const char *s = json_object_to_json_string_ext(obj, JSON_C_TO_STRING_PLAIN);

		if (s)
			*nodes_json = pstrdup(s);
	}

	json_object_put(root);

	return (found == 4) ? 0 : -1;
}

/*
 * Parse log entry from JSON using json-c library
 */
PgRaftLogEntry *
pgraft_json_parse_log_entry(const char *json_data, size_t len)
{
	/* For now, just return NULL since we're focusing on KV operations */
	/* This can be implemented later if needed for general SQL operations */
	return NULL;
}
