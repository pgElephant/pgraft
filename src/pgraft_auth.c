/*-------------------------------------------------------------------------
 *
 * pgraft_auth.c
 *      Client users and roles in the replicated store
 *
 * The store keeps all users and roles as one piece of data, in the form
 *
 *   auth  := int32 format, int64 revision, byte enabled,
 *            int32 n, n roles, int32 n, n users
 *   role  := string name, int32 n, n permissions
 *   permission := byte type (PGRAFT_AUTH_READ ...), string key, string end
 *   user  := string name, string hashed password, int64 login revision,
 *            int32 n, n strings, the names of the roles
 *
 * with big-endian numbers, and strings as their length in 32 bits and their
 * bytes.  Roles, users and what belongs to them are in order, so the same
 * changes give the same bytes on every node.  The same data goes to disk, into
 * snapshots and to the Go layer, which checks the clients
 * (client_auth_store.go).
 *
 * A change is a raft entry.  To apply it the worker reads the data, changes it
 * and writes it anew.  Users change rarely, and there are not many.
 *
 * The rights of a client are checked by the Go layer of the member that has
 * the request, before the entry is proposed, with the users and roles that
 * member has then.  The entry names their revision.  If another one has been
 * reached when the entry is applied, no node applies it, and the member checks
 * again.  So no write is made with rights withdrawn before it in the log.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "lib/stringinfo.h"
#include "libpq/pqformat.h"
#include "utils/memutils.h"

#include "../include/pgraft_auth.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_kv.h"

#define PGRAFT_AUTH_FORMAT	1

/* What the client IDs of the etcd API begin with; see client_write.go. */
#define PGRAFT_AUTH_API_CLIENT	"api-"

/*
 * Reading.  The pq_getmsg functions raise an ERROR at the end of the data,
 * but what is on disk has to be checked without one.  "bad" is set instead,
 * and zeros are returned from then on.
 */
typedef struct auth_reader
{
	const unsigned char *p;
	const unsigned char *end;
	bool		bad;
} auth_reader;

static uint64
read_number(auth_reader *r, int size)
{
	uint64		v = 0;

	if (r->bad || r->end - r->p < size)
	{
		r->bad = true;
		return 0;
	}
	while (size-- > 0)
		v = (v << 8) | *r->p++;
	return v;
}

static char *
read_string(auth_reader *r, size_t *len)
{
	size_t		n = (size_t) read_number(r, 4);
	char	   *s;

	if (r->bad || (size_t) (r->end - r->p) < n)
	{
		r->bad = true;
		n = 0;
	}
	s = palloc(n + 1);
	memcpy(s, r->p, n);
	s[n] = '\0';
	r->p += n;
	if (len != NULL)
		*len = n;
	else if (strlen(s) != n)
		r->bad = true;			/* a name has no NUL */
	return s;
}

/* A number of things that each take at least "size" bytes */
static int
read_count(auth_reader *r, int size)
{
	uint64		n = read_number(r, 4);

	if (n > (uint64) (r->end - r->p) / size)
	{
		r->bad = true;
		return 0;
	}
	return (int) n;
}

/* Returns NULL if the data is not valid. */
static pgraft_auth_t *
auth_decode(const char *data, size_t len)
{
	pgraft_auth_t *auth = palloc0(sizeof(pgraft_auth_t));
	auth_reader r;
	int			i;
	int			j;

	if (len == 0)
		return auth;

	r.p = (const unsigned char *) data;
	r.end = r.p + len;
	r.bad = false;

	if (read_number(&r, 4) != PGRAFT_AUTH_FORMAT)
		return NULL;
	auth->revision = (int64) read_number(&r, 8);
	auth->enabled = read_number(&r, 1) != 0;

	auth->nroles = read_count(&r, 8);
	auth->roles = palloc0(sizeof(pgraft_auth_role_t) * (auth->nroles + 1));
	for (i = 0; i < auth->nroles && !r.bad; i++)
	{
		pgraft_auth_role_t *role = &auth->roles[i];

		role->name = read_string(&r, NULL);
		role->nperms = read_count(&r, 9);
		role->perms = palloc0(sizeof(pgraft_auth_perm_t) * (role->nperms + 1));
		for (j = 0; j < role->nperms && !r.bad; j++)
		{
			pgraft_auth_perm_t *perm = &role->perms[j];

			perm->type = (int) read_number(&r, 1);
			perm->key = read_string(&r, &perm->key_len);
			perm->end = read_string(&r, &perm->end_len);
			if (perm->type > PGRAFT_AUTH_READWRITE)
				r.bad = true;
		}
	}

	auth->nusers = read_count(&r, 20);
	auth->users = palloc0(sizeof(pgraft_auth_user_t) * (auth->nusers + 1));
	for (i = 0; i < auth->nusers && !r.bad; i++)
	{
		pgraft_auth_user_t *user = &auth->users[i];

		user->name = read_string(&r, NULL);
		user->verifier = read_string(&r, NULL);
		user->login_revision = (int64) read_number(&r, 8);
		user->nroles = read_count(&r, 4);
		user->roles = palloc0(sizeof(char *) * (user->nroles + 1));
		for (j = 0; j < user->nroles && !r.bad; j++)
			user->roles[j] = read_string(&r, NULL);
	}

	if (r.bad || r.p != r.end || auth->revision <= 0)
		return NULL;
	return auth;
}

static void
send_string(StringInfo buf, const char *data, size_t len)
{
	pq_sendint32(buf, (uint32) len);
	appendBinaryStringInfo(buf, data, (int) len);
}

static void
auth_encode(const pgraft_auth_t *auth, StringInfo buf)
{
	int			i;
	int			j;

	pq_sendint32(buf, PGRAFT_AUTH_FORMAT);
	pq_sendint64(buf, (uint64) auth->revision);
	pq_sendint8(buf, auth->enabled ? 1 : 0);

	pq_sendint32(buf, (uint32) auth->nroles);
	for (i = 0; i < auth->nroles; i++)
	{
		const pgraft_auth_role_t *role = &auth->roles[i];

		send_string(buf, role->name, strlen(role->name));
		pq_sendint32(buf, (uint32) role->nperms);
		for (j = 0; j < role->nperms; j++)
		{
			pq_sendint8(buf, (uint8) role->perms[j].type);
			send_string(buf, role->perms[j].key, role->perms[j].key_len);
			send_string(buf, role->perms[j].end, role->perms[j].end_len);
		}
	}

	pq_sendint32(buf, (uint32) auth->nusers);
	for (i = 0; i < auth->nusers; i++)
	{
		const pgraft_auth_user_t *user = &auth->users[i];

		send_string(buf, user->name, strlen(user->name));
		send_string(buf, user->verifier, strlen(user->verifier));
		pq_sendint64(buf, (uint64) user->login_revision);
		pq_sendint32(buf, (uint32) user->nroles);
		for (j = 0; j < user->nroles; j++)
			send_string(buf, user->roles[j], strlen(user->roles[j]));
	}
}

bool
pgraft_auth_check(const char *data, size_t len, int64 *revision)
{
	MemoryContext context = AllocSetContextCreate(CurrentMemoryContext,
												  "pgraft auth check",
												  ALLOCSET_DEFAULT_SIZES);
	MemoryContext caller = MemoryContextSwitchTo(context);
	pgraft_auth_t *auth = auth_decode(data, len);
	bool		valid = auth != NULL;

	*revision = valid ? auth->revision : 0;
	MemoryContextSwitchTo(caller);
	MemoryContextDelete(context);
	return valid;
}

pgraft_auth_t *
pgraft_auth_read(void)
{
	size_t		len;
	char	   *data = pgraft_kv_get_auth(&len);
	pgraft_auth_t *auth = auth_decode(data, len);

	/* It was checked before it went into the store. */
	if (auth == NULL)
		elog(ERROR, "pgraft: the client users and roles in the store are damaged");
	return auth;
}

void
pgraft_auth_load(void)
{
	size_t		len;
	char	   *data = pgraft_kv_get_auth(&len);

	pgraft_go_auth_load(data, len);
	if (data != NULL)
		pfree(data);
}

const char *
pgraft_auth_message(int status)
{
	switch (status)
	{
		case PGRAFT_AUTH_CHANGED:
			return "the client users or roles have changed since the rights were checked";
		case PGRAFT_AUTH_USER_EXISTS:
			return "user name already exists";
		case PGRAFT_AUTH_NO_USER:
			return "user name not found";
		case PGRAFT_AUTH_ROLE_EXISTS:
			return "role name already exists";
		case PGRAFT_AUTH_NO_ROLE:
			return "role name not found";
		case PGRAFT_AUTH_NOT_GRANTED:
			return "role is not granted to the user";
		case PGRAFT_AUTH_NO_PERMISSION:
			return "permission is not granted to the role";
		case PGRAFT_AUTH_NO_ROOT_USER:
			return "root user does not exist";
		case PGRAFT_AUTH_NO_ROOT_ROLE:
			return "root user does not have root role";
		case PGRAFT_AUTH_INVALID:
			return "invalid auth management";
		case PGRAFT_AUTH_TOO_LARGE:
			return "too many client users, roles and permissions";
	}
	return "unknown error";
}

/*
 * Lists in order.  These return the position of an item, or with *found false
 * the one where it belongs.
 */
static int
find_role(const pgraft_auth_t *auth, const char *name, bool *found)
{
	int			i;

	*found = false;
	for (i = 0; i < auth->nroles; i++)
	{
		int			cmp = strcmp(auth->roles[i].name, name);

		*found = cmp == 0;
		if (cmp >= 0)
			break;
	}
	return i;
}

static int
find_user(const pgraft_auth_t *auth, const char *name, bool *found)
{
	int			i;

	*found = false;
	for (i = 0; i < auth->nusers; i++)
	{
		int			cmp = strcmp(auth->users[i].name, name);

		*found = cmp == 0;
		if (cmp >= 0)
			break;
	}
	return i;
}

static int
find_granted(const pgraft_auth_user_t *user, const char *role, bool *found)
{
	int			i;

	*found = false;
	for (i = 0; i < user->nroles; i++)
	{
		int			cmp = strcmp(user->roles[i], role);

		*found = cmp == 0;
		if (cmp >= 0)
			break;
	}
	return i;
}

static int
bytes_cmp(const char *a, size_t alen, const char *b, size_t blen)
{
	int			cmp = memcmp(a, b, Min(alen, blen));

	if (cmp != 0)
		return cmp;
	return (alen > blen) - (alen < blen);
}

static int
find_perm(const pgraft_auth_role_t *role, const pgraft_auth_entry_t *entry, bool *found)
{
	int			i;

	*found = false;
	for (i = 0; i < role->nperms; i++)
	{
		const pgraft_auth_perm_t *perm = &role->perms[i];
		int			cmp = bytes_cmp(perm->key, perm->key_len, entry->key, entry->key_len);

		if (cmp == 0)
			cmp = bytes_cmp(perm->end, perm->end_len, entry->end, entry->end_len);
		*found = cmp == 0;
		if (cmp >= 0)
			break;
	}
	return i;
}

/* Take the item at pos out of an array of n, or make room for one there. */
#define ARRAY_REMOVE(array, n, pos) \
	do { \
		memmove(&(array)[pos], &(array)[(pos) + 1], \
				sizeof((array)[0]) * (size_t) ((n) - (pos) - 1)); \
		(n)--; \
	} while (0)

#define ARRAY_INSERT(array, n, pos) \
	do { \
		(array) = (array) == NULL ? palloc0(sizeof((array)[0])) : \
			repalloc(array, sizeof((array)[0]) * (size_t) ((n) + 1)); \
		memmove(&(array)[(pos) + 1], &(array)[pos], \
				sizeof((array)[0]) * (size_t) ((n) - (pos))); \
		memset(&(array)[pos], 0, sizeof((array)[0])); \
		(n)++; \
	} while (0)

/* Whether the text is made of n lower case hexadecimal digits. */
static bool
is_hex(const char *text, size_t n)
{
	return strspn(text, "0123456789abcdef") >= n;
}

bool
pgraft_auth_is_verifier(const char *text)
{
	const size_t scheme_len = strlen(PGRAFT_AUTH_SCHEME "$");
	char	   *rest;
	long		iterations;

	if (strncmp(text, PGRAFT_AUTH_SCHEME "$", scheme_len) != 0 ||
		text[scheme_len] < '1' || text[scheme_len] > '9')
		return false;
	iterations = strtol(text + scheme_len, &rest, 10);
	return iterations >= PGRAFT_AUTH_ITERATIONS_MIN &&
		iterations <= PGRAFT_AUTH_ITERATIONS_MAX &&
		*rest == '$' &&
		strlen(rest) == 2 + (PGRAFT_AUTH_SALT_LEN + PGRAFT_AUTH_HASH_LEN) * 2 &&
		is_hex(rest + 1, PGRAFT_AUTH_SALT_LEN * 2) &&
		rest[1 + PGRAFT_AUTH_SALT_LEN * 2] == '$' &&
		is_hex(rest + 2 + PGRAFT_AUTH_SALT_LEN * 2, PGRAFT_AUTH_HASH_LEN * 2);
}

static bool
name_valid(const char *name)
{
	return name != NULL && name[0] != '\0' && strlen(name) <= PGRAFT_AUTH_NAME_MAX;
}

/* Whether the entry has a range of keys that is not empty. */
static bool
range_valid(const pgraft_auth_entry_t *entry)
{
	if (entry->key == NULL || entry->end == NULL)
		return false;
	if (entry->end_len == 0)
		return entry->key_len > 0;
	return (entry->end_len == 1 && entry->end[0] == '\0') ||
		bytes_cmp(entry->key, entry->key_len, entry->end, entry->end_len) < 0;
}

/* Whether the entry has what its operation needs.  Every node must agree. */
static bool
entry_valid(const pgraft_auth_entry_t *entry)
{
	if (strcmp(entry->op, "enable") == 0 || strcmp(entry->op, "disable") == 0)
		return true;
	if (strcmp(entry->op, "user_add") == 0)
		return name_valid(entry->user) &&
			(entry->verifier == NULL || pgraft_auth_is_verifier(entry->verifier));
	if (strcmp(entry->op, "user_password") == 0)
		return name_valid(entry->user) && entry->verifier != NULL &&
			pgraft_auth_is_verifier(entry->verifier);
	if (strcmp(entry->op, "user_delete") == 0)
		return name_valid(entry->user);
	if (strcmp(entry->op, "user_grant") == 0 || strcmp(entry->op, "user_revoke") == 0)
		return name_valid(entry->user) && name_valid(entry->role);
	if (strcmp(entry->op, "role_add") == 0 || strcmp(entry->op, "role_delete") == 0)
		return name_valid(entry->role);
	if (strcmp(entry->op, "role_grant") == 0)
		return name_valid(entry->role) && range_valid(entry) &&
			entry->perm >= PGRAFT_AUTH_READ && entry->perm <= PGRAFT_AUTH_READWRITE;
	if (strcmp(entry->op, "role_revoke") == 0)
		return name_valid(entry->role) && range_valid(entry);
	return false;
}

static int
change_user(pgraft_auth_t *auth, const pgraft_auth_entry_t *entry)
{
	bool		is_root = strcmp(entry->user, PGRAFT_AUTH_ROOT) == 0;
	pgraft_auth_user_t *user;
	bool		found;
	int			pos = find_user(auth, entry->user, &found);

	if (strcmp(entry->op, "user_add") == 0)
	{
		if (found)
			return PGRAFT_AUTH_USER_EXISTS;
		ARRAY_INSERT(auth->users, auth->nusers, pos);
		user = &auth->users[pos];
		user->name = entry->user;
		user->verifier = entry->verifier ? entry->verifier : "";
		user->login_revision = auth->revision;
		return 0;
	}
	if (!found)
		return PGRAFT_AUTH_NO_USER;
	user = &auth->users[pos];

	if (strcmp(entry->op, "user_delete") == 0)
	{
		if (auth->enabled && is_root)
			return PGRAFT_AUTH_INVALID;
		ARRAY_REMOVE(auth->users, auth->nusers, pos);
	}
	else if (strcmp(entry->op, "user_password") == 0)
	{
		user->verifier = entry->verifier;
		user->login_revision = auth->revision;
	}
	else if (strcmp(entry->op, "user_grant") == 0)
	{
		/* As in etcd, the root role need not have been added. */
		(void) find_role(auth, entry->role, &found);
		if (!found && strcmp(entry->role, PGRAFT_AUTH_ROOT) != 0)
			return PGRAFT_AUTH_NO_ROLE;
		pos = find_granted(user, entry->role, &found);
		if (!found)
		{
			ARRAY_INSERT(user->roles, user->nroles, pos);
			user->roles[pos] = entry->role;
		}
	}
	else						/* user_revoke */
	{
		if (auth->enabled && is_root && strcmp(entry->role, PGRAFT_AUTH_ROOT) == 0)
			return PGRAFT_AUTH_INVALID;
		pos = find_granted(user, entry->role, &found);
		if (!found)
			return PGRAFT_AUTH_NOT_GRANTED;
		ARRAY_REMOVE(user->roles, user->nroles, pos);
	}
	return 0;
}

static int
change_role(pgraft_auth_t *auth, const pgraft_auth_entry_t *entry)
{
	pgraft_auth_role_t *role;
	bool		found;
	int			pos = find_role(auth, entry->role, &found);
	int			i;

	if (strcmp(entry->op, "role_add") == 0)
	{
		if (found)
			return PGRAFT_AUTH_ROLE_EXISTS;
		ARRAY_INSERT(auth->roles, auth->nroles, pos);
		auth->roles[pos].name = entry->role;
		return 0;
	}
	if (strcmp(entry->op, "role_delete") == 0 && auth->enabled &&
		strcmp(entry->role, PGRAFT_AUTH_ROOT) == 0)
		return PGRAFT_AUTH_INVALID;
	if (!found)
		return PGRAFT_AUTH_NO_ROLE;
	role = &auth->roles[pos];

	if (strcmp(entry->op, "role_delete") == 0)
	{
		ARRAY_REMOVE(auth->roles, auth->nroles, pos);
		for (i = 0; i < auth->nusers; i++)
		{
			pgraft_auth_user_t *user = &auth->users[i];

			pos = find_granted(user, entry->role, &found);
			if (found)
				ARRAY_REMOVE(user->roles, user->nroles, pos);
		}
		return 0;
	}

	pos = find_perm(role, entry, &found);
	if (strcmp(entry->op, "role_grant") == 0)
	{
		pgraft_auth_perm_t *perm;

		if (!found)
			ARRAY_INSERT(role->perms, role->nperms, pos);
		perm = &role->perms[pos];
		perm->type = entry->perm;
		perm->key = entry->key;
		perm->key_len = entry->key_len;
		perm->end = entry->end;
		perm->end_len = entry->end_len;
	}
	else						/* role_revoke */
	{
		if (!found)
			return PGRAFT_AUTH_NO_PERMISSION;
		ARRAY_REMOVE(role->perms, role->nperms, pos);
	}
	return 0;
}

static int
change_enabled(pgraft_auth_t *auth, bool enable)
{
	bool		found;
	int			pos;

	if (enable)
	{
		pos = find_user(auth, PGRAFT_AUTH_ROOT, &found);
		if (!found)
			return PGRAFT_AUTH_NO_ROOT_USER;
		(void) find_granted(&auth->users[pos], PGRAFT_AUTH_ROOT, &found);
		if (!found)
			return PGRAFT_AUTH_NO_ROOT_ROLE;
	}
	auth->enabled = enable;
	return 0;
}

int
pgraft_auth_apply(const char *json_data, int64 raft_index, int *status,
				  const char **reason)
{
	pgraft_auth_entry_t entry;
	pgraft_auth_t *auth;
	StringInfoData buf;
	int			rc;

	if (!pgraft_json_parse_auth_entry(json_data, &entry) || !entry_valid(&entry))
	{
		*reason = "malformed change of the client users";
		return PGRAFT_KV_REJECTED;
	}

	auth = pgraft_auth_read();
	auth->revision++;
	if (strncmp(entry.op, "user_", 5) == 0)
		*status = change_user(auth, &entry);
	else if (strncmp(entry.op, "role_", 5) == 0)
		*status = change_role(auth, &entry);
	else
		*status = change_enabled(auth, strcmp(entry.op, "enable") == 0);

	if (*status == 0)
	{
		initStringInfo(&buf);
		auth_encode(auth, &buf);
		if (buf.len > PGRAFT_AUTH_BYTES_MAX)
			*status = PGRAFT_AUTH_TOO_LARGE;
	}
	if (*status != 0)
	{
		*reason = pgraft_auth_message(*status);
		return PGRAFT_KV_AUTH_REFUSED;
	}

	rc = pgraft_kv_set_auth(buf.data, buf.len, auth->revision, raft_index);
	if (rc != PGRAFT_KV_OK)
		return rc;

	/* From here on this member checks its clients against the new rights. */
	pgraft_go_auth_load(buf.data, buf.len);
	ereport(LOG,
			(errmsg("pgraft: client users and roles changed at raft index " INT64_FORMAT ": %s%s%s%s%s",
					raft_index, entry.op,
					entry.user ? " user " : "", entry.user ? entry.user : "",
					entry.role ? " role " : "", entry.role ? entry.role : "")));
	return PGRAFT_KV_OK;
}

bool
pgraft_auth_outdated(const char *client_id, const char *json_data)
{
	int64_t		current;
	int64_t		checked = 0;

	/* SQL is subject to the grants on its functions, not to these rights. */
	if (client_id == NULL ||
		strncmp(client_id, PGRAFT_AUTH_API_CLIENT, strlen(PGRAFT_AUTH_API_CLIENT)) != 0)
		return false;
	current = pgraft_kv_auth_revision();
	if (current == 0)
		return false;
	(void) pgraft_json_get_int64_field(json_data, "auth_rev", &checked);
	return checked != current;
}

/*
 * The users and roles as they are now, kept from one entry to the next.  Only
 * for the worker, as other processes do not need them often.
 */
static const pgraft_auth_t *
auth_current(void)
{
	static MemoryContext context = NULL;
	static pgraft_auth_t *auth = NULL;
	MemoryContext caller;

	if (auth != NULL && auth->revision == pgraft_kv_auth_revision())
		return auth;

	if (context == NULL)
		context = AllocSetContextCreate(TopMemoryContext, "pgraft auth",
										ALLOCSET_DEFAULT_SIZES);
	auth = NULL;
	MemoryContextReset(context);
	caller = MemoryContextSwitchTo(context);
	auth = pgraft_auth_read();
	MemoryContextSwitchTo(caller);
	return auth;
}

/*
 * Whether a user may write every key from start on and before end, which is
 * NULL for no end.
 */
static bool
may_write(const pgraft_auth_t *auth, const pgraft_auth_user_t *user,
		  const char *start, size_t start_len, const char *end, size_t end_len)
{
	bool		progress = true;

	/* Several permissions together may cover the range: go on from each. */
	while (progress)
	{
		int			i;

		progress = false;
		for (i = 0; i < user->nroles; i++)
		{
			const pgraft_auth_role_t *role;
			bool		found;
			int			pos;
			int			j;

			if (strcmp(user->roles[i], PGRAFT_AUTH_ROOT) == 0)
				return true;
			pos = find_role(auth, user->roles[i], &found);
			if (!found)
				continue;
			role = &auth->roles[pos];
			for (j = 0; j < role->nperms; j++)
			{
				const pgraft_auth_perm_t *perm = &role->perms[j];
				const char *perm_end = perm->end;
				size_t		perm_end_len = perm->end_len;

				if (perm->type == PGRAFT_AUTH_READ ||
					bytes_cmp(perm->key, perm->key_len, start, start_len) > 0)
					continue;
				if (perm_end_len == 1 && perm_end[0] == '\0')
					return true;
				if (perm_end_len == 0)
				{
					/* The first string after a key is the key and its NUL. */
					perm_end = perm->key;
					perm_end_len = perm->key_len + 1;
				}
				if (bytes_cmp(perm_end, perm_end_len, start, start_len) <= 0)
					continue;
				if (end != NULL && bytes_cmp(perm_end, perm_end_len, end, end_len) >= 0)
					return true;
				start = perm_end;
				start_len = perm_end_len;
				progress = true;
			}
		}
	}
	return false;
}

bool
pgraft_auth_may_use_lease(const char *user_name, int64 lease_id)
{
	const pgraft_auth_t *auth;
	const pgraft_auth_user_t *user;
	pgraft_kv_lease_t lease;
	pgraft_kv_key_t *keys;
	pgraft_kv_key_t prefix;
	bool		found;
	int			pos;
	int64_t		i;

	if (user_name == NULL)
		return true;
	auth = auth_current();
	pos = find_user(auth, user_name, &found);
	if (!found)
		return false;
	user = &auth->users[pos];

	if (!pgraft_kv_lease_lookup(lease_id, &lease, &keys, &prefix))
		return true;
	if (prefix.len > 0)
	{
		pgraft_kv_range_t range;

		pgraft_kv_range_prefix(&range, prefix.data, prefix.len);
		if (!may_write(auth, user, range.start, range.start_len, range.end, range.end_len))
			return false;
	}
	for (i = 0; i < lease.num_keys; i++)
	{
		if (!may_write(auth, user, keys[i].data, keys[i].len,
					   keys[i].data, keys[i].len + 1))
			return false;
	}
	return true;
}
