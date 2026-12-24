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

-- The last entry in the Raft log is not the legacy log's last index.
DO $$
BEGIN
    IF EXISTS (SELECT FROM pgraft.endpoint_status WHERE "raftIndex" IS NOT NULL)
       OR EXISTS (SELECT FROM pgraft.cluster_info WHERE "raftIndex" IS NOT NULL) THEN
        RAISE EXCEPTION 'legacy index reported as the Raft log index';
    END IF;
END
$$;

-- Column shape of the command and apply-queue views.
SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.command_status'::regclass AND attnum > 0
 ORDER BY attnum;

-- Each member is reported with its role and, on the leader, its progress.
SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.nodes'::regclass AND attnum > 0
 ORDER BY attnum;
SELECT count(*) AS bad_roles FROM pgraft.get_nodes()
 WHERE role NOT IN ('voter', 'learner');
SELECT count(*) AS learners FROM pgraft.member_details WHERE "IsLearner" <> 'false';
SELECT count(*) AS learners FROM pgraft.member_list_legacy WHERE "isLearner" <> 'false';

DROP EXTENSION pgraft;
