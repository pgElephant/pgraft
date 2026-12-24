--
-- pgraft.max_request_bytes and pgraft.quota_backend_bytes, lowered to their
-- minimum with a reload and put back at the end.
--
-- A write needs a leader; the node elects itself shortly after it starts.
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
-- What a statement does: the SQLSTATE it fails with, or "ok".
CREATE FUNCTION pg_temp.outcome(statement text) RETURNS text
LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE statement;
    RETURN 'ok';
EXCEPTION
    WHEN OTHERS THEN
        RETURN SQLSTATE;
END
$$;
ALTER SYSTEM SET pgraft.max_request_bytes = 1024;
-- The new configuration is read between two statements.
DO $$ BEGIN PERFORM pg_reload_conf(); PERFORM pg_sleep(1); END $$;
SHOW pgraft.max_request_bytes;
SELECT what, pg_temp.outcome(statement) AS outcome
  FROM (VALUES
    (1, 'put 500', $$SELECT pgraft.kv_put('regress_limit', repeat('x', 500))$$),
    (2, 'put 1024', $$SELECT pgraft.kv_put('regress_limit', repeat('x', 1024))$$),
    (3, 'put_if 1024', $$SELECT pgraft.kv_put_if('regress_limit', repeat('x', 1024), 0)$$)) AS v(n, what, statement)
 ORDER BY n;
SELECT length(pgraft.kv_get('regress_limit')) AS length;
-- A store of at most 1 MB.  A write that would grow it beyond that is
-- refused; replacing a value by a shorter one and deleting are not.
ALTER SYSTEM RESET pgraft.max_request_bytes;
ALTER SYSTEM SET pgraft.quota_backend_bytes = 1048576;
DO $$ BEGIN PERFORM pg_reload_conf(); PERFORM pg_sleep(1); END $$;
SHOW pgraft.max_request_bytes;
SHOW pgraft.quota_backend_bytes;
SELECT what, pg_temp.outcome(statement) AS outcome
  FROM (VALUES
    (1, 'more than fits', $$SELECT pgraft.kv_put('regress_limit', repeat('x', 1048576))$$),
    (2, 'most of it', $$SELECT pgraft.kv_put('regress_limit', repeat('x', 900000))$$),
    (3, 'too much for the rest', $$SELECT pgraft.kv_put('regress_limit/b', repeat('x', 200000))$$),
    (4, 'put_if', $$SELECT pgraft.kv_put_if('regress_limit/b', repeat('x', 200000), 0)$$),
    (5, 'failure branch', $$SELECT pgraft.kv_txn(jsonb_build_object('failure', jsonb_build_array(jsonb_build_object('op', 'put', 'key', 'regress_limit/b', 'value', repeat('x', 200000)))))$$),
    (6, 'shorter', $$SELECT pgraft.kv_put('regress_limit', repeat('x', 10))$$),
    (7, 'now there is room', $$SELECT pgraft.kv_put('regress_limit/b', repeat('x', 200000))$$),
    (8, 'delete', $$SELECT pgraft.kv_delete('regress_limit/b')$$)) AS v(n, what, statement)
 ORDER BY n;
SELECT length(pgraft.kv_get('regress_limit')) AS length,
       pgraft.kv_exists('regress_limit/b') AS b_exists;
SELECT pgraft.kv_delete('regress_limit') AS deleted;
ALTER SYSTEM RESET pgraft.quota_backend_bytes;
DO $$ BEGIN PERFORM pg_reload_conf(); PERFORM pg_sleep(1); END $$;
SHOW pgraft.quota_backend_bytes;
DROP FUNCTION pg_temp.outcome(text);
