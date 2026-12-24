--
-- pgraft.initial_cluster_token is the secret with which the members
-- authenticate each other.  An ordinary role cannot get at it, and the cluster
-- ID that the views show in its place has nothing to do with it.
--
-- \gset keeps the token out of the output.  A setting nobody has defined is
-- not listed in pg_settings, so the checks below can take it from there.
SELECT current_setting('pgraft.initial_cluster_token') AS token \gset
SELECT set_config('regress.token', :'token', false) AS token \gset
SELECT current_setting('regress.token') <> '' AS token_is_set;

-- The first leader gives the cluster its ID soon after it is elected.
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.get_cluster_id() IS NOT NULL;
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF pgraft.get_cluster_id() IS NULL THEN
        RAISE EXCEPTION 'the cluster has no ID';
    END IF;
END
$$;

CREATE ROLE regress_pgraft_token;
SET ROLE regress_pgraft_token;

-- The setting itself.  The wording of the error depends on the server's
-- version, so only its code is looked at.
DO $$
DECLARE
    query text;
    r record;
BEGIN
    FOREACH query IN ARRAY ARRAY[
        'SHOW pgraft.initial_cluster_token',
        'SELECT current_setting(''pgraft.initial_cluster_token'')',
        'SELECT current_setting(''pgraft.initial_cluster_token'', true)']
    LOOP
        BEGIN
            EXECUTE query INTO r;
        EXCEPTION
            WHEN insufficient_privilege THEN
                CONTINUE;
        END;
        RAISE EXCEPTION 'an ordinary role can run %', query;
    END LOOP;

    FOR r IN EXECUTE 'SHOW ALL' LOOP
        IF r.name = 'pgraft.initial_cluster_token' THEN
            RAISE EXCEPTION 'SHOW ALL lists the token';
        END IF;
    END LOOP;
END
$$;
SELECT count(*) AS listed FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token'
    OR strpos(pg_settings::text, current_setting('regress.token')) > 0;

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

-- The view works, and identifies the cluster.
SELECT "clusterID" ~ '^[1-9][0-9]*$' AS is_number,
       "clusterID" = pgraft.get_cluster_id()::text AS same_id,
       "memberCount"
  FROM pgraft.cluster_info;

RESET ROLE;
DROP ROLE regress_pgraft_token;

-- A superuser can still look the token up.
SELECT count(*) AS listed FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token'
   AND setting = current_setting('regress.token');
-- There is no default that a cluster could be left with.
SELECT quote_literal(boot_val) AS boot_val FROM pg_settings
 WHERE name = 'pgraft.initial_cluster_token';
RESET regress.token;
