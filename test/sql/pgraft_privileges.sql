--
-- PUBLIC may read every view and call the functions that show the state of the
-- cluster.  Nothing that shows a key or a value, and nothing that changes the
-- cluster or the key/value store, is open to it.
--
SELECT public_function
  FROM (SELECT p.oid::regprocedure::text AS public_function
          FROM pg_proc p
         WHERE p.pronamespace = 'pgraft'::regnamespace
           AND has_function_privilege('public', p.oid, 'EXECUTE')) AS functions
 ORDER BY public_function COLLATE "C";

-- Of the consistent reads PUBLIC has only the one of the revision.
SELECT count(*) AS consistent_reads,
       bool_and(has_function_privilege('public', p.oid, 'EXECUTE')) AS public
  FROM pg_proc p
 WHERE p.pronamespace = 'pgraft'::regnamespace
   AND 'consistent' = ANY (p.proargnames);

-- All variants of a function have the same privileges.
SELECT p.proname AS differs
  FROM pg_proc p
 WHERE p.pronamespace = 'pgraft'::regnamespace
 GROUP BY p.proname
HAVING count(DISTINCT has_function_privilege('public', p.oid, 'EXECUTE')) > 1
 ORDER BY 1;

SELECT c.relname AS not_public_view
  FROM pg_class c
 WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
   AND NOT has_table_privilege('public', c.oid, 'SELECT')
 ORDER BY 1;

-- A key that only roles with a grant may see.
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.is_leader();
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT pgraft.is_leader() THEN
        RAISE EXCEPTION 'the node did not become leader';
    END IF;
END
$$;
SELECT pgraft.kv_put('regress_secret', 'regress_value') AS put;

CREATE ROLE regress_pgraft_reader;
SET ROLE regress_pgraft_reader;

-- Every view can be read by an ordinary role, and none shows the key.
DO $$
DECLARE
    v text;
    n bigint;
BEGIN
    FOR v IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
              ORDER BY 1
    LOOP
        EXECUTE format('SELECT count(*) FROM pgraft.%I AS x WHERE x::text ~ ''regress_(secret|value)''', v)
           INTO n;
        IF n > 0 THEN
            RAISE EXCEPTION 'view % shows a key or a value', v;
        END IF;
    END LOOP;
END
$$;

-- The commands are listed without their keys.
SELECT count(*) > 0 AS commands, count(key) AS keys
  FROM pgraft.command_status WHERE command_type = 'kv_put';
SELECT count(*) > 0 AS commands, count(key) AS keys
  FROM pgraft.get_command_status() WHERE command_type = 'kv_put';

-- Reads of the key/value store are refused.
SELECT pgraft.kv_get('regress_secret');
SELECT pgraft.kv_get('regress_secret', true);
SELECT pgraft.kv_exists('regress_secret');
SELECT pgraft.kv_exists('regress_secret', true);
SELECT pgraft.kv_list_keys();
SELECT pgraft.kv_list_keys(true);
SELECT * FROM pgraft.kv_get_entry('regress_secret');
SELECT * FROM pgraft.kv_get_entry('regress_secret', true);
SELECT * FROM pgraft.kv_range('regress_secret', 'regress_secreu');
SELECT * FROM pgraft.kv_get_prefix('regress_secret');
SELECT * FROM pgraft.kv_count_range('regress_secret', 'regress_secreu');
SELECT * FROM pgraft.kv_count_prefix('regress_secret');
SELECT * FROM pgraft.kv_watch('regress_secret', 0);
SELECT * FROM pgraft.kv_watch_range('regress_secret', 'regress_secreu', 0);
SELECT * FROM pgraft.kv_watch_prefix('regress_secret', 0);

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
SELECT pgraft.stats_reset();
SELECT pgraft.snapshot_export('/nonexistent/snapshot');
SELECT pgraft.snapshot_verify('/nonexistent/snapshot');

-- So is everything about the client users.
SELECT pgraft.auth_enable();
SELECT pgraft.auth_disable();
SELECT * FROM pgraft.auth_status();
SELECT pgraft.auth_user_add('u');
SELECT pgraft.auth_user_add('u', 'p');
SELECT pgraft.auth_user_password('u', 'p');
SELECT pgraft.auth_user_delete('u');
SELECT pgraft.auth_user_grant('u', 'r');
SELECT pgraft.auth_user_revoke('u', 'r');
SELECT * FROM pgraft.auth_user_list();
SELECT pgraft.auth_role_add('r');
SELECT pgraft.auth_role_delete('r');
SELECT pgraft.auth_role_grant('r', 'read', 'k');
SELECT pgraft.auth_role_grant('r', 'read', 'k', 'l');
SELECT pgraft.auth_role_revoke('r', 'k');
SELECT pgraft.auth_role_revoke('r', 'k', 'l');
SELECT * FROM pgraft.auth_role_list();

RESET ROLE;

-- What a grant to a role opens, to that role only.
GRANT EXECUTE ON FUNCTION pgraft.kv_get(text) TO regress_pgraft_reader;
CREATE ROLE regress_pgraft_other;
SET ROLE regress_pgraft_reader;
SELECT pgraft.kv_get('regress_secret') AS value;
SELECT count(*) > 0 AS shown FROM pgraft.command_status WHERE key = 'regress_secret';
SELECT pgraft.kv_list_keys();
SET ROLE regress_pgraft_other;
SELECT pgraft.kv_get('regress_secret') AS value;
SELECT count(key) AS keys FROM pgraft.command_status;
RESET ROLE;

SELECT pgraft.kv_delete('regress_secret') AS deleted;
REVOKE EXECUTE ON FUNCTION pgraft.kv_get(text) FROM regress_pgraft_reader;
DROP ROLE regress_pgraft_reader, regress_pgraft_other;
