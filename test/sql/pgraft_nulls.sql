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
       pgraft.set_debug(NULL) IS NULL AS set_debug,
       pgraft.transfer_leadership(NULL) IS NULL AS transfer_leadership;

SELECT pgraft.add_learner(NULL, NULL, NULL) IS NULL AS add_learner,
       pgraft.add_learner(4, NULL, 7001) IS NULL AS add_learner_address,
       pgraft.promote_learner(NULL) IS NULL AS promote_learner;

SELECT pgraft.log_append(NULL, NULL) IS NULL AS log_append,
       pgraft.log_commit(NULL) IS NULL AS log_commit,
       pgraft.log_apply(NULL) IS NULL AS log_apply,
       pgraft.log_get_entry(NULL) IS NULL AS log_get_entry,
       pgraft.replicate_entry(NULL) IS NULL AS replicate_entry,
       pgraft.record_applied_index(NULL) IS NULL AS record_applied_index;

SELECT pgraft.kv_put(NULL, 'v') IS NULL AS kv_put_key,
       pgraft.kv_put('k', NULL) IS NULL AS kv_put_value,
       pgraft.kv_get(NULL) IS NULL AS kv_get,
       pgraft.kv_exists(NULL) IS NULL AS kv_exists,
       pgraft.kv_delete(NULL) IS NULL AS kv_delete,
       pgraft.kv_put_local(NULL, NULL) IS NULL AS kv_put_local,
       pgraft.kv_delete_local(NULL) IS NULL AS kv_delete_local;

-- A node ID out of range is refused before anything else is looked at.
SELECT pgraft.transfer_leadership(0);
SELECT pgraft.transfer_leadership(1001);
