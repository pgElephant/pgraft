--
-- Functions that take arguments are STRICT: NULL in, NULL out, and nothing
-- reaches the C code.
--
SELECT p.oid::regprocedure::text AS not_strict
  FROM pg_proc p
 WHERE p.pronamespace = 'pgraft'::regnamespace
   AND p.pronargs > 0 AND NOT p.proisstrict
 ORDER BY 1;

SELECT pgraft.add_node(NULL, NULL, NULL) IS NULL AS add_node,
       pgraft.add_node(4, NULL, 7001) IS NULL AS add_node_address,
       pgraft.remove_node(NULL) IS NULL AS remove_node,
       pgraft.transfer_leadership(NULL) IS NULL AS transfer_leadership;

SELECT pgraft.add_learner(NULL, NULL, NULL) IS NULL AS add_learner,
       pgraft.add_learner(4, NULL, 7001) IS NULL AS add_learner_address,
       pgraft.promote_learner(NULL) IS NULL AS promote_learner;

SELECT pgraft.kv_put(NULL, 'v') IS NULL AS kv_put_key,
       pgraft.kv_put('k', NULL) IS NULL AS kv_put_value,
       pgraft.kv_get(NULL) IS NULL AS kv_get,
       pgraft.kv_exists(NULL) IS NULL AS kv_exists,
       pgraft.kv_delete(NULL) IS NULL AS kv_delete,
       pgraft.kv_put_local(NULL, NULL) IS NULL AS kv_put_local,
       pgraft.kv_delete_local(NULL) IS NULL AS kv_delete_local;

SELECT pgraft.kv_put_if(NULL, 'v', 0) IS NULL AS kv_put_if_key,
       pgraft.kv_put_if('k', 'v', NULL) IS NULL AS kv_put_if_revision,
       pgraft.kv_delete_if('k', NULL) IS NULL AS kv_delete_if,
       pgraft.kv_txn(NULL) IS NULL AS kv_txn,
       pgraft.kv_get_entry(NULL) IS NULL AS kv_get_entry;

SELECT (pgraft.snapshot_export(NULL)).revision IS NULL AS snapshot_export,
       (pgraft.snapshot_export('/x', NULL)).revision IS NULL AS snapshot_consistent,
       (pgraft.snapshot_verify(NULL)).revision IS NULL AS snapshot_verify;

SELECT pgraft.lease_grant(NULL) IS NULL AS lease_grant,
       pgraft.lease_grant(60, NULL) IS NULL AS lease_grant_id,
       pgraft.lease_keepalive(NULL) IS NULL AS lease_keepalive,
       pgraft.lease_revoke(NULL) IS NULL AS lease_revoke,
       pgraft.kv_put('k', 'v', NULL) IS NULL AS kv_put_lease;

SELECT (SELECT count(*) FROM pgraft.kv_range(NULL, 'b')) AS kv_range,
       (SELECT count(*) FROM pgraft.kv_get_prefix(NULL)) AS kv_get_prefix,
       pgraft.kv_count_range('a', NULL) IS NULL AS kv_count_range,
       pgraft.kv_count_prefix(NULL) IS NULL AS kv_count_prefix,
       pgraft.kv_delete_prefix(NULL) IS NULL AS kv_delete_prefix;

SELECT pgraft.kv_get(NULL, true) IS NULL AS kv_get_key,
       pgraft.kv_get('k', NULL) IS NULL AS kv_get,
       pgraft.kv_exists('k', NULL) IS NULL AS kv_exists,
       pgraft.kv_list_keys(NULL) IS NULL AS kv_list_keys,
       pgraft.kv_get_entry('k', NULL) IS NULL AS kv_get_entry,
       pgraft.kv_revision(NULL) IS NULL AS kv_revision;

SELECT (SELECT count(*) FROM pgraft.kv_watch(NULL, 0)) AS kv_watch,
       (SELECT count(*) FROM pgraft.kv_watch('k', NULL)) AS kv_watch_revision,
       (SELECT count(*) FROM pgraft.kv_watch_range('a', NULL, 0)) AS kv_watch_range,
       (SELECT count(*) FROM pgraft.kv_watch_prefix(NULL, 0)) AS kv_watch_prefix,
       pgraft.kv_compact(NULL) IS NULL AS kv_compact;

SELECT pgraft.auth_user_add(NULL) IS NULL AS user_add,
       pgraft.auth_user_add('u', NULL) IS NULL AS user_add_password,
       pgraft.auth_user_password('u', NULL) IS NULL AS user_password,
       pgraft.auth_user_delete(NULL) IS NULL AS user_delete,
       pgraft.auth_user_grant('u', NULL) IS NULL AS user_grant,
       pgraft.auth_user_revoke(NULL, 'r') IS NULL AS user_revoke;

SELECT pgraft.auth_role_add(NULL) IS NULL AS role_add,
       pgraft.auth_role_delete(NULL) IS NULL AS role_delete,
       pgraft.auth_role_grant('r', NULL, 'k') IS NULL AS role_grant,
       pgraft.auth_role_grant('r', 'read', 'k', NULL::text) IS NULL AS role_grant_range,
       pgraft.auth_role_revoke('r', NULL) IS NULL AS role_revoke,
       pgraft.auth_role_revoke('r', 'k', NULL::text) IS NULL AS role_revoke_range;

-- A node ID out of range is refused before anything else is looked at.
SELECT pgraft.transfer_leadership(0);
SELECT pgraft.transfer_leadership(-1);
SELECT pgraft.remove_node(0);
SELECT pgraft.promote_learner(0);
SELECT pgraft.add_node(0, '127.0.0.1', 7001);

-- The member ID derived from a name does not depend on anything else, and
-- is always in the upper half of the range, clear of explicit IDs.
SELECT pgraft.member_id(NULL) IS NULL AS member_id;
SELECT pgraft.member_id('node1') AS node1,
       pgraft.member_id('node2') AS node2,
       pgraft.member_id('pg-1') AS pg_1;
SELECT bool_and(pgraft.member_id('m' || i) >= 1073741824) AS derived_range,
       count(DISTINCT pgraft.member_id('m' || i)) AS distinct_ids
  FROM generate_series(1, 64) AS i;
SELECT pgraft.member_id('');
