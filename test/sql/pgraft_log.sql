--
-- The legacy log of pgraft.log_append(), which is separate from the raft log.
-- It cannot be emptied from SQL, so indexes are relative to where it starts.
--
-- The functions queue a command for the background worker.  run_log() waits
-- for the command to be done and says whether it failed.
CREATE FUNCTION pg_temp.run_log(command text) RETURNS text
LANGUAGE plpgsql AS $$
DECLARE
    before bigint;
    outcome text;
BEGIN
    SELECT coalesce(max(command_id), 0) INTO before FROM pgraft.command_status;
    EXECUTE 'SELECT pgraft.' || command;
    FOR i IN 1..300 LOOP
        SELECT status INTO outcome FROM pgraft.command_status
         WHERE command_id > before AND command_type LIKE 'log\_%'
           AND NOT queued AND status NOT IN ('pending', 'processing');
        IF FOUND THEN
            RETURN CASE outcome WHEN 'failed' THEN 'failed' ELSE 'done' END;
        END IF;
        PERFORM pg_sleep(0.1);
    END LOOP;
    RAISE EXCEPTION 'the worker did not process %', command;
END
$$;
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
SELECT last_index AS idx0, log_size AS size0, committed AS committed0, applied AS applied0
  FROM pgraft.log_get_stats() \gset
SELECT pgraft.kv_revision() AS rev0, pgraft.get_applied_index() AS raft0 \gset
SELECT pg_temp.run_log($$log_append(7, 'regress log one')$$) AS one,
       pg_temp.run_log($$log_append(8, 'regress log two')$$) AS two;
-- Two entries more, unless the log was full: it keeps the last 1000.
SELECT last_index - :idx0 AS appended, log_size = least(:size0 + 2, 1000) AS log_size,
       committed - :committed0 AS committed, applied - :applied0 AS applied, errors
  FROM pgraft.log_get_stats();
SELECT n, entry ~ ('regress log ' || CASE n WHEN 1 THEN 'one' ELSE 'two' END) AS data,
       entry ~* ('term\W+' || n + 6 || '\M') AS term,
       entry ~* 'committed\W+(yes|true)' AS committed,
       entry ~* 'applied\W+(yes|true)' AS applied
  FROM generate_series(1, 2) AS n, pgraft.log_get_entry(:idx0 + n) AS entry
 ORDER BY n;
-- An entry is applied only once it has been committed.
SELECT pg_temp.run_log(format('log_apply(%s)', :idx0 + 1)) AS apply;
SELECT pg_temp.run_log(format('log_commit(%s)', :idx0 + 1)) AS commit;
SELECT pg_temp.run_log(format('log_apply(%s)', :idx0 + 1)) AS apply;
SELECT n, entry ~ ('regress log ' || CASE n WHEN 1 THEN 'one' ELSE 'two' END) AS data,
       entry ~* ('term\W+' || n + 6 || '\M') AS term,
       entry ~* 'committed\W+(yes|true)' AS committed,
       entry ~* 'applied\W+(yes|true)' AS applied
  FROM generate_series(1, 2) AS n, pgraft.log_get_entry(:idx0 + n) AS entry
 ORDER BY n;
SELECT commit_index - :idx0 AS commit_index, last_applied - :idx0 AS last_applied,
       committed - :committed0 AS committed, applied - :applied0 AS applied
  FROM pgraft.log_get_stats();
-- An index that is not in the log.
SELECT pg_temp.run_log('log_commit(0)') AS commit,
       pg_temp.run_log('log_apply(0)') AS apply;
SELECT pgraft.log_get_entry(0);
SELECT pgraft.log_get_entry(-1);
-- An entry holds 1023 bytes; more is refused, not cut short.
SELECT pg_temp.run_log($$log_append(7, repeat('x', 1023))$$) AS longest;
SELECT strpos(pgraft.log_get_entry(:idx0 + 3), repeat('x', 1023)) > 0 AS whole;
SELECT pgraft.log_append(7, repeat('x', 1024));
-- The functions and the view on this log agree.
SELECT r::text = s::text AS replication_status,
       (v.log_size, v.last_index, v.commit_index, v.last_applied)
       = (s.log_size, s.last_index, s.commit_index, s.last_applied) AS indexes,
       (v.replicated, v.committed, v.applied, v.errors)
       = (s.replicated, s.committed, s.applied, s.errors) AS counters,
       v.node_id = c.node_id AS node_id, s.last_index - :idx0 AS appended
  FROM pgraft.log_get_stats() s, pgraft.log_get_replication_status() r,
       pgraft.log_status v, pgraft.get_cluster_status() c;
-- None of it goes through raft or touches the key/value store.
SELECT pgraft.log_sync_with_leader() AS sync;
SELECT pgraft.kv_revision() = :rev0 AS same_revision,
       pgraft.get_applied_index() = :raft0 AS same_applied_index;
DROP FUNCTION pg_temp.run_log(text);
