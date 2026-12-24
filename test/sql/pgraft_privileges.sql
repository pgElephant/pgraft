--
-- PUBLIC may read every view and call the read-only functions, and nothing
-- that changes the cluster or the key/value store.
--
SELECT public_function
  FROM (SELECT p.oid::regprocedure::text AS public_function
          FROM pg_proc p
         WHERE p.pronamespace = 'pgraft'::regnamespace
           AND has_function_privilege('public', p.oid, 'EXECUTE')) AS functions
 ORDER BY public_function COLLATE "C";

-- The consistent reads are as public as the plain ones.
SELECT count(*) AS consistent_reads,
       bool_and(has_function_privilege('public', p.oid, 'EXECUTE')) AS public
  FROM pg_proc p
 WHERE p.pronamespace = 'pgraft'::regnamespace
   AND 'consistent' = ANY (p.proargnames);

SELECT c.relname AS not_public_view
  FROM pg_class c
 WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
   AND NOT has_table_privilege('public', c.oid, 'SELECT')
 ORDER BY 1;

CREATE ROLE regress_pgraft_reader;
SET ROLE regress_pgraft_reader;

-- Every view can be read by an ordinary role.
DO $$
DECLARE
    v text;
BEGIN
    FOR v IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
              ORDER BY 1
    LOOP
        EXECUTE format('SELECT count(*) FROM pgraft.%I', v);
    END LOOP;
END
$$;

-- Writes and membership changes are refused.
SELECT pgraft.kv_put('k', 'v');
SELECT pgraft.kv_delete('k');
SELECT pgraft.kv_put_if('k', 'v', 0);
SELECT pgraft.kv_delete_if('k', 0);
SELECT pgraft.kv_txn('{}');
SELECT pgraft.kv_delete_prefix('k');
SELECT pgraft.kv_compact(1);
SELECT pgraft.kv_put('k', 'v', 1);
SELECT pgraft.lease_grant(60);
SELECT pgraft.lease_keepalive(1);
SELECT pgraft.lease_revoke(1);
SELECT * FROM pgraft.lease_time_to_live(1);
SELECT pgraft.kv_reset();
SELECT pgraft.add_node(4, '127.0.0.1', 7004);
SELECT pgraft.remove_node(4);
SELECT pgraft.transfer_leadership(2);
SELECT pgraft.transfer_leadership();
SELECT pgraft.add_learner(4, '127.0.0.1', 7004);
SELECT pgraft.promote_learner(4);
SELECT pgraft.log_append(1, 'x');
SELECT pgraft.stats_reset();

RESET ROLE;
DROP ROLE regress_pgraft_reader;
