--
-- pgraft.initial_cluster_token is the secret with which the members
-- authenticate each other.  Its value is shown to nobody, and the view that
-- reads the setting still works for an ordinary role.
--
-- The token is taken from the configuration file.  \gset keeps it out of the
-- output.  A setting nobody has defined is not listed in pg_settings, so the
-- checks below can take it from there.
SELECT setting AS token FROM pg_file_settings
 WHERE name = 'pgraft.initial_cluster_token'
 ORDER BY seqno DESC LIMIT 1 \gset
SELECT set_config('regress.token', :'token', false) AS token \gset
SELECT current_setting('regress.token') <> '' AS token_is_set;

CREATE ROLE regress_pgraft_token;
SET ROLE regress_pgraft_token;

-- The setting itself, in every form.
SHOW pgraft.initial_cluster_token;
SELECT current_setting('pgraft.initial_cluster_token') AS current_setting;
SELECT setting, reset_val, boot_val FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token';
SELECT count(*) AS leaks FROM pg_settings
 WHERE strpos(pg_settings::text, current_setting('regress.token')) > 0;

-- Every view, and every function that needs no arguments.
DO $$
DECLARE
    source text;
    found_in bigint;
BEGIN
    FOR source IN
        SELECT format('pgraft.%I', c.relname) FROM pg_class c
         WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
        UNION ALL
        SELECT format('pgraft.%I()', p.proname) FROM pg_proc p
         WHERE p.pronamespace = 'pgraft'::regnamespace AND p.pronargs = 0
           AND has_function_privilege(p.oid, 'EXECUTE')
    LOOP
        EXECUTE format('SELECT count(*) FROM %s AS s WHERE strpos(s::text, $1) > 0',
                       source)
           INTO found_in USING current_setting('regress.token');
        IF found_in > 0 THEN
            RAISE EXCEPTION '% shows the token', source;
        END IF;
    END LOOP;
END
$$;

-- The view works.
SELECT "clusterID", "memberCount" IS NOT NULL AS member_count
  FROM pgraft.cluster_info;

-- A token cannot be guessed by trying to set it.
SET pgraft.initial_cluster_token = 'guess';

RESET ROLE;
DROP ROLE regress_pgraft_token;

-- A changed token is still noticed by a reload, and needs a restart.
ALTER SYSTEM SET pgraft.initial_cluster_token = 'changed';
SELECT pg_reload_conf();
SELECT pg_sleep(1);
SELECT setting, pending_restart FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token';
ALTER SYSTEM RESET pgraft.initial_cluster_token;
SELECT pg_reload_conf();
SELECT pg_sleep(1);
SELECT setting, pending_restart FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token';
RESET regress.token;
