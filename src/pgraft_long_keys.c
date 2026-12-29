/*-------------------------------------------------------------------------
 *
 * pgraft_long_keys.c
 *      Keys longer than 255 bytes in a cluster with older members
 *
 * Earlier builds take keys of at most PGRAFT_KV_SHORT_KEY_LEN bytes.  A
 * member that runs one would refuse an entry with a longer key when it
 * applies it, and would no longer have the same store as the others.  Such an
 * entry must therefore not get into the raft log before every member has
 * announced that it takes long keys.  The background worker asks for that
 * here, right before an entry is proposed: only its process knows the members.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include <json-c/json.h>

#include "mb/pg_wchar.h"

#include "../include/pgraft_go.h"
#include "../include/pgraft_kv.h"

/* How many bytes a base64 string stands for */
static size_t
base64_decoded_len(const char *str, size_t len)
{
	size_t		padding = 0;

	while (padding < 2 && padding < len && str[len - 1 - padding] == '=')
		padding++;
	return (len - padding) * 3 / 4;
}

/*
 * Whether a member of a raft entry is a key longer than earlier builds take.
 * The end of a range and the prefix a client is limited to are keys too.
 */
static bool
member_is_long_key(const char *name, json_object *val)
{
	static const char *const text_members[] = {"key", "range_end", "key_prefix"};
	static const char *const base64_members[] = {"key_b64", "range_end_b64", "key_prefix_b64"};
	size_t		len;
	int			i;

	if (!json_object_is_type(val, json_type_string))
		return false;
	len = (size_t) json_object_get_string_len(val);

	for (i = 0; i < (int) lengthof(text_members); i++)
	{
		if (strcmp(name, text_members[i]) == 0)
			return len > PGRAFT_KV_SHORT_KEY_LEN;
		if (strcmp(name, base64_members[i]) == 0)
			return base64_decoded_len(json_object_get_string(val), len) >
				PGRAFT_KV_SHORT_KEY_LEN;
	}
	return false;
}

/* Whether there is such a key in node or below it.  The parser limits the depth. */
static bool
node_has_long_key(json_object *node)
{
	if (json_object_is_type(node, json_type_object))
	{
		json_object_object_foreach(node, name, val)
		{
			if (member_is_long_key(name, val) || node_has_long_key(val))
				return true;
		}
	}
	else if (json_object_is_type(node, json_type_array))
	{
		int			n = (int) json_object_array_length(node);
		int			i;

		for (i = 0; i < n; i++)
		{
			if (node_has_long_key(json_object_array_get_idx(node, i)))
				return true;
		}
	}
	return false;
}

/*
 * Whether an entry must not be proposed because of a long key (see
 * pgraft_kv.h).  The entry is looked at only while a member lacks support.
 */
bool
pgraft_kv_long_key_refused(const char *entry, size_t len)
{
	json_object *root;
	bool		result;

	if (len <= PGRAFT_KV_SHORT_KEY_LEN ||
		pgraft_go_cluster_supports(PGRAFT_FEATURE_LONG_KEYS))
		return false;

	/* What is not valid JSON has no key; whoever reads the entry says so. */
	root = json_tokener_parse(entry);
	if (root == NULL)
		return false;
	result = node_has_long_key(root);
	json_object_put(root);
	return result;
}

/*
 * A key as messages and pgraft.command_status show it: the key itself, or the
 * beginning of a long one and three dots, PGRAFT_KV_SHORT_KEY_LEN bytes at
 * most.
 */
const char *
pgraft_kv_key_excerpt(const char *key)
{
	size_t		len = strlen(key);

	if (len <= PGRAFT_KV_SHORT_KEY_LEN)
		return key;
	return psprintf("%.*s...",
					pg_mbcliplen(key, (int) len, PGRAFT_KV_SHORT_KEY_LEN - 3), key);
}
