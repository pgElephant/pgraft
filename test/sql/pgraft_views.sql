--
-- Every view returns without error, and the ones that describe this node
-- return exactly one row.
--
DO $$
DECLARE
    v text;
BEGIN
    FOR v IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
              ORDER BY 1
    LOOP
        EXECUTE format('SELECT * FROM pgraft.%I', v);
    END LOOP;
END
$$;

SELECT c.relname AS view
  FROM pg_class c
 WHERE c.relnamespace = 'pgraft'::regnamespace AND c.relkind = 'v'
 ORDER BY 1;

SELECT count(*) AS rows FROM pgraft.worker_status;
SELECT count(*) AS rows FROM pgraft.cluster_overview;
SELECT count(*) AS rows FROM pgraft.apply_queue_status;
SELECT queue_capacity > 0 AS has_capacity FROM pgraft.apply_queue_status;

-- Column shape of the command and apply-queue views.
SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.command_status'::regclass AND attnum > 0
 ORDER BY attnum;

DROP EXTENSION pgraft;
