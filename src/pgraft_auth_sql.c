/*-------------------------------------------------------------------------
 *
 * pgraft_auth_sql.c
 *      SQL functions for the client users and roles
 *
 * They are for the clients of the etcd API and have nothing to do with the
 * roles of PostgreSQL.  A password is hashed here, in the session that sets
 * it, so that neither the background worker nor the raft log ever has it.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "catalog/pg_type.h"
#include "common/hmac.h"
#include "common/sha2.h"
#include "fmgr.h"
#include "funcapi.h"
#include "mb/pg_wchar.h"
#include "miscadmin.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "utils/tuplestore.h"

#include "../include/pgraft_auth.h"
#include "../include/pgraft_core.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_guc.h"
#include "../include/pgraft_json.h"
#include "../include/pgraft_kv.h"
#include "../include/pgraft_version.h"

PG_FUNCTION_INFO_V1(pgraft_auth_enable_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_disable_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_status_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_add_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_password_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_delete_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_grant_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_revoke_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_user_list_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_add_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_delete_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_grant_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_grant_range_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_revoke_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_revoke_range_sql);
PG_FUNCTION_INFO_V1(pgraft_auth_role_list_sql);

/* Clients of the etcd API send UTF-8, whatever this database's encoding is. */
static char *
arg_utf8(FunctionCallInfo fcinfo, int n)
{
	char	   *arg = text_to_cstring(PG_GETARG_TEXT_PP(n));

	return pg_server_to_any(arg, strlen(arg), PG_UTF8);
}

static char *
arg_name(FunctionCallInfo fcinfo, int n, const char *what)
{
	char	   *name = arg_utf8(fcinfo, n);

	if (name[0] == '\0' || strlen(name) > PGRAFT_AUTH_NAME_MAX)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: the name of a %s must be 1 to %d bytes long",
						what, PGRAFT_AUTH_NAME_MAX),
				 errhidestmt(true)));
	return name;
}

/* PBKDF2 (RFC 8018) with HMAC-SHA-256, one block of output */
static void
hash_password(const char *password, const uint8 *salt, uint8 *result)
{
	static const uint8 block[4] = {0, 0, 0, 1};
	const uint8 *key = (const uint8 *) password;
	size_t		key_len = strlen(password);
	pg_hmac_ctx *ctx = pg_hmac_create(PG_SHA256);
	uint8		u[PG_SHA256_DIGEST_LENGTH];
	bool		ok;
	int			i;
	int			j;

	StaticAssertStmt(PGRAFT_AUTH_HASH_LEN == PG_SHA256_DIGEST_LENGTH,
					 "a hashed password is one SHA-256 digest");

	if (ctx == NULL)
		elog(ERROR, "pgraft: could not hash a password");
	PG_TRY();
	{
		ok = pg_hmac_init(ctx, key, key_len) == 0 &&
			pg_hmac_update(ctx, salt, PGRAFT_AUTH_SALT_LEN) == 0 &&
			pg_hmac_update(ctx, block, sizeof(block)) == 0 &&
			pg_hmac_final(ctx, u, sizeof(u)) == 0;
		memcpy(result, u, sizeof(u));
		for (i = 1; ok && i < PGRAFT_AUTH_ITERATIONS; i++)
		{
			if (i % 1000 == 0)
				CHECK_FOR_INTERRUPTS();
			ok = pg_hmac_init(ctx, key, key_len) == 0 &&
				pg_hmac_update(ctx, u, sizeof(u)) == 0 &&
				pg_hmac_final(ctx, u, sizeof(u)) == 0;
			for (j = 0; j < PG_SHA256_DIGEST_LENGTH; j++)
				result[j] ^= u[j];
		}
		if (!ok)
			elog(ERROR, "pgraft: could not hash a password");
	}
	PG_FINALLY();
	{
		pg_hmac_free(ctx);
	}
	PG_END_TRY();
}

/*
 * The hashed form of a password.  As with ALTER ROLE, one that is in that form
 * already is taken as it is, so that the password need not be sent at all.
 */
static char *
arg_verifier(FunctionCallInfo fcinfo, int n)
{
	char	   *password = arg_utf8(fcinfo, n);
	uint8		salt[PGRAFT_AUTH_SALT_LEN];
	uint8		hash[PGRAFT_AUTH_HASH_LEN];
	char		salt_hex[PGRAFT_AUTH_SALT_LEN * 2 + 1];
	char		hash_hex[PGRAFT_AUTH_HASH_LEN * 2 + 1];

	if (pgraft_auth_is_verifier(password))
		return password;
	if (password[0] == '\0')
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: the password must not be empty"),
				 errhint("Leave it out for a user that has a certificate only.")));

	if (!pg_strong_random(salt, sizeof(salt)))
		elog(ERROR, "pgraft: could not generate a random salt");
	hash_password(password, salt, hash);
	explicit_bzero(password, strlen(password));

	salt_hex[hex_encode((const char *) salt, sizeof(salt), salt_hex)] = '\0';
	hash_hex[hex_encode((const char *) hash, sizeof(hash), hash_hex)] = '\0';
	return psprintf("%s$%d$%s$%s", PGRAFT_AUTH_SCHEME, PGRAFT_AUTH_ITERATIONS,
					salt_hex, hash_hex);
}

/*
 * Refuse, before a password is hashed, on a node that does not lead and in a
 * cluster with members that lack support.  These are the errors most likely to
 * be raised, so they keep the statement, which may have a password in it, out
 * of the server log.
 */
static void
check_leader(void)
{
	int64_t		leader_id;

	if (pgraft_core_is_leader())
	{
		pgraft_version_require(PGRAFT_FEATURE_AUTH_STORE,
							   "client users and roles in the store");
		return;
	}
	leader_id = pgraft_core_get_leader_id();
	ereport(ERROR,
			(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
			 errmsg("pgraft: client users and roles can be changed only on the leader node"),
			 leader_id > 0 ?
			 errdetail("The current leader is node %lld.", (long long) leader_id) :
			 errdetail("No leader is known yet."),
			 errhidestmt(true)));
}

/* Replicate a change and wait until it is applied here. */
static Datum
auth_replicate(pgraft_auth_entry_t *entry)
{
	char		client_id[PGRAFT_KV_CLIENT_ID_LEN];
	pgraft_command_t cmd;
	char	   *payload;
	size_t		payload_len = 0;

	check_leader();
	pgraft_kv_make_client_id(client_id);
	payload = pgraft_json_create_auth_entry(entry, client_id, &payload_len);
	if (payload == NULL)
		elog(ERROR, "pgraft: failed to build the raft entry for a change of the client users");
	pgraft_kv_queue_auth(payload, payload_len, client_id);

	switch (pgraft_wait_for_command(client_id, pgraft_wait_event_kv_apply(), &cmd))
	{
		case PGRAFT_WAIT_APPLIED:
			break;
		case PGRAFT_WAIT_FAILED:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft: client users and roles not changed: %s", cmd.error_message),
					 errhidestmt(true)));
			break;
		case PGRAFT_WAIT_TIMED_OUT:
			ereport(ERROR,
					(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
					 errmsg("pgraft: the change was not confirmed within %d ms",
							pgraft_write_timeout),
					 errdetail("It may still be committed later."),
					 errhint("Check pgraft.command_status for client_id \"%s\".",
							 client_id),
					 errhidestmt(true)));
			break;
	}
	PG_RETURN_BOOL(true);
}

static void
begin_entry(pgraft_auth_entry_t *entry, char *op)
{
	memset(entry, 0, sizeof(*entry));
	entry->op = op;
	entry->perm = -1;
}

Datum
pgraft_auth_enable_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	(void) fcinfo;
	begin_entry(&entry, "enable");
	return auth_replicate(&entry);
}

Datum
pgraft_auth_disable_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	(void) fcinfo;
	begin_entry(&entry, "disable");
	return auth_replicate(&entry);
}

/* auth_user_add(name) and auth_user_add(name, password) */
Datum
pgraft_auth_user_add_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "user_add");
	entry.user = arg_name(fcinfo, 0, "user");
	check_leader();
	if (PG_NARGS() > 1)
		entry.verifier = arg_verifier(fcinfo, 1);
	return auth_replicate(&entry);
}

Datum
pgraft_auth_user_password_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "user_password");
	entry.user = arg_name(fcinfo, 0, "user");
	check_leader();
	entry.verifier = arg_verifier(fcinfo, 1);
	return auth_replicate(&entry);
}

Datum
pgraft_auth_user_delete_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "user_delete");
	entry.user = arg_name(fcinfo, 0, "user");
	return auth_replicate(&entry);
}

Datum
pgraft_auth_user_grant_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "user_grant");
	entry.user = arg_name(fcinfo, 0, "user");
	entry.role = arg_name(fcinfo, 1, "role");
	return auth_replicate(&entry);
}

Datum
pgraft_auth_user_revoke_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "user_revoke");
	entry.user = arg_name(fcinfo, 0, "user");
	entry.role = arg_name(fcinfo, 1, "role");
	return auth_replicate(&entry);
}

Datum
pgraft_auth_role_add_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "role_add");
	entry.role = arg_name(fcinfo, 0, "role");
	return auth_replicate(&entry);
}

Datum
pgraft_auth_role_delete_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "role_delete");
	entry.role = arg_name(fcinfo, 0, "role");
	return auth_replicate(&entry);
}

/*
 * The keys a permission is about: the key alone, every key with the prefix,
 * or with range_end those from key on and before it.
 */
static void
set_keys(pgraft_auth_entry_t *entry, char *key, char *range_end, bool prefix)
{
	entry->key = key;
	entry->key_len = strlen(key);
	if (range_end != NULL)
	{
		entry->end = range_end;
		entry->end_len = strlen(range_end);
		if (strcmp(key, range_end) >= 0)
			ereport(ERROR,
					(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
					 errmsg("pgraft: the range of keys is empty"),
					 errhint("range_end must be after the key.")));
		return;
	}
	entry->end = "";
	if (prefix)
	{
		pgraft_kv_range_t range;

		pgraft_kv_range_prefix(&range, key, strlen(key));
		entry->end = range.end ? unconstify(char *, range.end) : "";
		entry->end_len = range.end ? range.end_len : 1;
	}
	else if (key[0] == '\0')
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: the key must not be empty"),
				 errhint("Use prefix => true for every key.")));
}

static Datum
role_grant(FunctionCallInfo fcinfo, char *range_end, bool prefix)
{
	pgraft_auth_entry_t entry;
	char	   *permission = text_to_cstring(PG_GETARG_TEXT_PP(1));

	begin_entry(&entry, "role_grant");
	entry.role = arg_name(fcinfo, 0, "role");
	if (strcmp(permission, "read") == 0)
		entry.perm = PGRAFT_AUTH_READ;
	else if (strcmp(permission, "write") == 0)
		entry.perm = PGRAFT_AUTH_WRITE;
	else if (strcmp(permission, "readwrite") == 0)
		entry.perm = PGRAFT_AUTH_READWRITE;
	else
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("pgraft: unknown permission \"%s\"", permission),
				 errhint("Use \"read\", \"write\" or \"readwrite\".")));
	set_keys(&entry, arg_utf8(fcinfo, 2), range_end, prefix);
	return auth_replicate(&entry);
}

/* auth_role_grant(role, permission, key, prefix) */
Datum
pgraft_auth_role_grant_sql(PG_FUNCTION_ARGS)
{
	return role_grant(fcinfo, NULL, PG_GETARG_BOOL(3));
}

/* auth_role_grant(role, permission, key, range_end) */
Datum
pgraft_auth_role_grant_range_sql(PG_FUNCTION_ARGS)
{
	return role_grant(fcinfo, arg_utf8(fcinfo, 3), false);
}

static Datum
role_revoke(FunctionCallInfo fcinfo, char *range_end, bool prefix)
{
	pgraft_auth_entry_t entry;

	begin_entry(&entry, "role_revoke");
	entry.role = arg_name(fcinfo, 0, "role");
	set_keys(&entry, arg_utf8(fcinfo, 1), range_end, prefix);
	return auth_replicate(&entry);
}

/* auth_role_revoke(role, key, prefix) */
Datum
pgraft_auth_role_revoke_sql(PG_FUNCTION_ARGS)
{
	return role_revoke(fcinfo, NULL, PG_GETARG_BOOL(2));
}

/* auth_role_revoke(role, key, range_end) */
Datum
pgraft_auth_role_revoke_range_sql(PG_FUNCTION_ARGS)
{
	return role_revoke(fcinfo, arg_utf8(fcinfo, 2), false);
}

/*
 * What this node has.  The hashed passwords are not shown.
 */
Datum
pgraft_auth_status_sql(PG_FUNCTION_ARGS)
{
	pgraft_auth_t *auth = pgraft_auth_read();
	TupleDesc	tupdesc;
	Datum		values[4];
	bool		nulls[4] = {false, false, false, false};

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	values[0] = BoolGetDatum(auth->enabled);
	values[1] = Int64GetDatum(auth->revision);
	values[2] = Int32GetDatum(auth->nusers);
	values[3] = Int32GetDatum(auth->nroles);
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(tupdesc),
													  values, nulls)));
}

/* Text of the store, which is UTF-8 for names and any bytes for keys. */
static Datum
name_datum(const char *name)
{
	return CStringGetTextDatum(pg_any_to_server(name, (int) strlen(name), PG_UTF8));
}

Datum
pgraft_auth_user_list_sql(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	pgraft_auth_t *auth;
	int			i;
	int			j;

	InitMaterializedSRF(fcinfo, 0);

	auth = pgraft_auth_read();
	for (i = 0; i < auth->nusers; i++)
	{
		const pgraft_auth_user_t *user = &auth->users[i];
		Datum	   *roles = palloc(sizeof(Datum) * (user->nroles + 1));
		Datum		values[3];
		bool		nulls[3] = {false, false, false};

		for (j = 0; j < user->nroles; j++)
			roles[j] = name_datum(user->roles[j]);
		values[0] = name_datum(user->name);
		values[1] = BoolGetDatum(user->verifier[0] != '\0');
		values[2] = PointerGetDatum(construct_array(roles, user->nroles, TEXTOID,
													-1, false, TYPALIGN_INT));
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
	}
	return (Datum) 0;
}

/* One row for each permission, and one for a role that has none. */
Datum
pgraft_auth_role_list_sql(PG_FUNCTION_ARGS)
{
	static const char *const names[] = {"read", "write", "readwrite"};
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	pgraft_auth_t *auth;
	int			i;
	int			j;

	InitMaterializedSRF(fcinfo, 0);

	auth = pgraft_auth_read();
	for (i = 0; i < auth->nroles; i++)
	{
		const pgraft_auth_role_t *role = &auth->roles[i];

		for (j = 0; j < Max(role->nperms, 1); j++)
		{
			Datum		values[5] = {0};
			bool		nulls[5] = {false, true, true, true, true};

			values[0] = name_datum(role->name);
			if (j < role->nperms)
			{
				const pgraft_auth_perm_t *perm = &role->perms[j];
				bool		open_end = perm->end_len == 1 && perm->end[0] == '\0';

				values[1] = CStringGetTextDatum(names[perm->type]);
				values[2] = CStringGetTextDatum(pgraft_kv_bytes_to_text(perm->key, perm->key_len,
																		GetDatabaseEncoding()));
				values[3] = CStringGetTextDatum(pgraft_kv_bytes_to_text(perm->end, perm->end_len,
																		GetDatabaseEncoding()));
				values[4] = BoolGetDatum(open_end);
				nulls[1] = nulls[2] = nulls[4] = false;
				nulls[3] = open_end || perm->end_len == 0;
			}
			tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
		}
	}
	return (Datum) 0;
}
