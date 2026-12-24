--
-- A cluster keeps its last voting member: removing it is refused, and the
-- node goes on working.
--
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

-- What removing the only voter says, with the ID of this node taken out.
CREATE FUNCTION pg_temp.remove_self() RETURNS text
LANGUAGE plpgsql AS $$
DECLARE
    self int := (SELECT node_id FROM pgraft.get_cluster_status());
BEGIN
    RETURN 'returned ' || coalesce(pgraft.remove_node(self)::text, 'NULL');
EXCEPTION
    WHEN OTHERS THEN
        RETURN SQLSTATE || ': ' || replace(SQLERRM, self::text, 'SELF');
END
$$;
SELECT pg_temp.remove_self();
SELECT command_type, status, client_id IS NOT NULL AS has_client_id
  FROM pgraft.command_status
 WHERE command_type = 'remove_node'
 ORDER BY command_id DESC LIMIT 1;

SELECT pgraft.is_leader() AS leader, pgraft.kv_put('regress_member', 'v') AS put;
SELECT pgraft.kv_delete('regress_member') AS deleted;
-- Adding a node again succeeds and does not list it twice.
SELECT pgraft.add_node(node_id, '127.0.0.1', 7001) AS added
  FROM pgraft.get_cluster_status();
SELECT count(*) - count(DISTINCT node_id) AS listed_twice FROM pgraft.get_nodes();

-- The queue shows waiting commands only, so none once they are processed.
SELECT count(*) AS waiting FROM pgraft.get_queue_status();

-- What the node has applied, and the election it has won, are reported.
SELECT pgraft.get_applied_index() = last_applied_index AS applied_index_agrees
  FROM pgraft.kv_get_stats();
SELECT elections_triggered > 0 AS counted FROM pgraft.get_cluster_status();

DROP FUNCTION pg_temp.remove_self();
