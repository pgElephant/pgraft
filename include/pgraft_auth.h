/*-------------------------------------------------------------------------
 *
 * pgraft_auth.h
 *      Client users and roles in the replicated store
 *
 * The model is etcd's: a user has a password and roles, and a role has
 * permissions, each a range of keys that may be read, written or both.  The
 * role "root" may do everything.  All of it is changed by raft entries only,
 * and is saved and carried by snapshots with the store.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#ifndef PGRAFT_AUTH_H
#define PGRAFT_AUTH_H

#include "postgres.h"

#include "pgraft_client_go.h"

/* The user that has to exist, and the role that has every permission */
#define PGRAFT_AUTH_ROOT		"root"

/* Longest name of a user or a role, in bytes */
#define PGRAFT_AUTH_NAME_MAX	255

/* Most bytes that all users and roles together may take up in an image */
#define PGRAFT_AUTH_BYTES_MAX	(4 * 1024 * 1024)

/*
 * A password is stored as "pbkdf2-sha256$iterations$salt$hash", salt and hash
 * in lower case hexadecimal digits.  src/client_auth_store.go has the same
 * numbers.
 */
#define PGRAFT_AUTH_SCHEME		"pbkdf2-sha256"
#define PGRAFT_AUTH_ITERATIONS	600000
#define PGRAFT_AUTH_ITERATIONS_MIN	100000
#define PGRAFT_AUTH_ITERATIONS_MAX	10000000
#define PGRAFT_AUTH_SALT_LEN	16
#define PGRAFT_AUTH_HASH_LEN	32

/* What a permission allows; etcd's numbers */
#define PGRAFT_AUTH_READ		0
#define PGRAFT_AUTH_WRITE		1
#define PGRAFT_AUTH_READWRITE	2

/*
 * A permission.  As in etcd's API the end is empty for the key alone, and one
 * NUL for the key and every key after it.  Both are followed by a NUL that the
 * length does not count.
 */
typedef struct pgraft_auth_perm
{
	int			type;
	char	   *key;
	size_t		key_len;
	char	   *end;
	size_t		end_len;
} pgraft_auth_perm_t;

typedef struct pgraft_auth_role
{
	char	   *name;
	int			nperms;
	pgraft_auth_perm_t *perms;	/* ordered by key and end */
} pgraft_auth_role_t;

typedef struct pgraft_auth_user
{
	char	   *name;
	char	   *verifier;		/* the hashed password, or "" for none */
	int64		login_revision; /* auth revision that set the password */
	int			nroles;
	char	  **roles;			/* ordered by name */
} pgraft_auth_user_t;

/*
 * All users and roles.  revision counts the changes, from 0 for a store that
 * never had any.  Without "enabled" they have no effect.
 */
typedef struct pgraft_auth
{
	int64		revision;
	bool		enabled;
	int			nroles;
	pgraft_auth_role_t *roles;	/* ordered by name */
	int			nusers;
	pgraft_auth_user_t *users;	/* ordered by name */
} pgraft_auth_t;

/*
 * A change, as its raft entry has it.  What an operation does not need is
 * NULL.  Everything is text but key and end.
 */
typedef struct pgraft_auth_entry
{
	char	   *op;
	char	   *user;
	char	   *role;
	char	   *verifier;
	int			perm;			/* PGRAFT_AUTH_READ ..., or -1 */
	char	   *key;
	size_t		key_len;
	char	   *end;
	size_t		end_len;
} pgraft_auth_entry_t;

/*
 * Whether data is a list of users and roles as the store keeps it, and its
 * revision.  Empty data is one: nothing was ever defined.  Does not raise an
 * ERROR for data that is not valid.
 */
extern bool pgraft_auth_check(const char *data, size_t len, int64 *revision);

/* The users and roles this node has, palloc'd. */
extern pgraft_auth_t *pgraft_auth_read(void);

/*
 * Give the Go layer, which checks the clients, the users and roles this node
 * has.  Only the worker calls this: before raft starts, and whenever they have
 * changed.
 */
extern void pgraft_auth_load(void);

/*
 * Apply a committed change.  Returns a PGRAFT_KV_* code.  With
 * PGRAFT_KV_AUTH_REFUSED nothing was changed, on every node alike, *status
 * is the PGRAFT_AUTH_* code and *reason its text.
 */
extern int	pgraft_auth_apply(const char *json_data, int64 raft_index,
							  int *status, const char **reason);

/*
 * Whether an entry for a client of the etcd API was checked against users and
 * roles that have changed since, in which case it must not be applied.
 */
extern bool pgraft_auth_outdated(const char *client_id, const char *json_data);

/*
 * Whether a client may write every key attached to a lease and, if the lease
 * was granted under a prefix, every key with that.  user is NULL for a client
 * that is not limited by roles.  True for a lease that does not exist.
 */
extern bool pgraft_auth_may_use_lease(const char *user, int64 lease_id);

/* Text of a PGRAFT_AUTH_* code, which is etcd's where etcd has one */
extern const char *pgraft_auth_message(int status);

/* Whether text is a hashed password in the form above */
extern bool pgraft_auth_is_verifier(const char *text);

#endif							/* PGRAFT_AUTH_H */
