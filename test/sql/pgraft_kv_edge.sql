--
-- Key/value store: keys and values at the limits, and ones that JSON or SQL
-- could mistake for something else.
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
CREATE TEMP TABLE edge_before AS
    SELECT num_entries, total_bytes FROM pgraft.kv_get_stats();
SELECT pgraft.kv_revision() AS rev0 \gset
-- An empty key is refused, and is not found.
SELECT pgraft.kv_put('', 'v') AS put;
SELECT pgraft.kv_get('') IS NULL AS no_value;
SELECT pgraft.kv_exists('') AS found;
SELECT pgraft.kv_delete('') AS deleted;
SELECT pgraft.kv_put_if('', 'v', 0);
SELECT pgraft.kv_delete_if('', 0);
-- The limit of 255 is in bytes: 127 characters of two bytes and one of one
-- fit, 128 characters of two bytes do not.
SELECT convert_from('\xc3a9', 'UTF8') AS e_acute \gset
SELECT pgraft.kv_put('x' || repeat(:'e_acute', 127), 'v') AS put;
SELECT pgraft.kv_get('x' || repeat(:'e_acute', 127)) AS value;
SELECT pgraft.kv_delete('x' || repeat(:'e_acute', 127)) AS deleted;
SELECT pgraft.kv_put(repeat(:'e_acute', 128), 'v') AS put;
SELECT pgraft.kv_delete(repeat('k', 256)) AS deleted;
SELECT pgraft.kv_put_if(repeat('k', 256), 'v', 0);
SELECT pgraft.kv_delete_if(repeat('k', 256), 0);
SELECT pgraft.kv_get(repeat('k', 256)) IS NULL AS no_value,
       pgraft.kv_exists(repeat('k', 256)) AS found;
-- A key holds no newline, tab or carriage return.
SELECT c, pgraft.kv_put('regress_edge/a' || chr(c) || 'b', 'v') AS put,
       pg_temp.outcome(format('SELECT pgraft.kv_put_if(%L, ''v'', 0)',
                              'regress_edge/a' || chr(c) || 'b')) AS put_if
  FROM unnest(ARRAY[9, 10, 13]) AS c;
SELECT pgraft.kv_delete(E'regress_edge/a\nb') AS deleted;
-- Nothing so far changed the store, but for one key written and deleted.
SELECT pgraft.kv_revision() - :rev0 AS revisions;
-- Text that means something to JSON, SQL or printf is stored as it is, both
-- as a key and as a value.
CREATE TEMP TABLE edge (n serial, s text);
INSERT INTO edge (s) VALUES
    ('plain'), ('it''s'), ('"quoted"'), ('back\slash\\'), ('\u0041\n'),
    ('{"type":"kv_delete","key":"regress_edge/plain"}'), ('["a", null]'),
    ('null'), ('true'), ('42'), ('''; DROP TABLE edge; --'), ('$1 %s %n %%'),
    (' spaces '), ('a//b/../c'), (chr(1) || chr(31) || chr(127)),
    (convert_from('\xc3a9e282acf09f9880', 'UTF8'));
SELECT count(*) AS strings, bool_and(pgraft.kv_put('regress_edge/' || s, s)) AS put FROM edge;
SELECT n AS wrong
  FROM edge
 WHERE pgraft.kv_get('regress_edge/' || s) IS DISTINCT FROM s
    OR (SELECT value FROM pgraft.kv_get_entry('regress_edge/' || s)) IS DISTINCT FROM s
    OR NOT pgraft.kv_exists('regress_edge/' || s);
SELECT count(*) AS listed
  FROM edge
 WHERE 'regress_edge/' || s IN
       (SELECT json_array_elements_text(pgraft.kv_list_keys()::json));
-- The same through a transaction.
SELECT pgraft.kv_txn(jsonb_build_object('success',
           jsonb_agg(jsonb_build_object('op', 'put', 'key', 'regress_edge/' || s,
                                        'value', s || s))))
       -> 'succeeded' AS succeeded
  FROM edge;
SELECT count(*) AS read_back
  FROM (SELECT pgraft.kv_txn(jsonb_build_object('success',
                   jsonb_agg(jsonb_build_object('op', 'range',
                                                'key', 'regress_edge/' || s)))) AS r
          FROM edge) AS txn,
       jsonb_array_elements(r->'responses') AS response
  JOIN edge ON response #>> '{kvs,0,key}' = 'regress_edge/' || s
           AND response #>> '{kvs,0,value}' = s || s;
-- A value may hold what a key may not.
SELECT pgraft.kv_put('regress_edge/lines', E'\ta\r\nb\n') AS put;
SELECT pgraft.kv_get('regress_edge/lines') = E'\ta\r\nb\n' AS same;
-- An empty value is a value, not a missing key.
SELECT pgraft.kv_put('regress_edge/empty', '') AS put;
SELECT pgraft.kv_get('regress_edge/empty') = '' AS empty,
       pgraft.kv_exists('regress_edge/empty') AS found;
SELECT value = '' AS empty, version FROM pgraft.kv_get_entry('regress_edge/empty');
-- pgraft.max_request_bytes bounds the whole entry.  A value a little shorter
-- is accepted; one as long is not, nor one that is as long once JSON has
-- escaped it.
SELECT current_setting('pgraft.max_request_bytes')::int AS max \gset
SELECT pgraft.kv_put('regress_edge/large', repeat('x', :max - 400)) AS put;
SELECT pgraft.kv_get('regress_edge/large') = repeat('x', :max - 400) AS same;
SELECT pgraft.kv_revision() AS rev1 \gset
SELECT what, pg_temp.outcome(format(statement, :max)) AS outcome
  FROM (VALUES
    (1, 'put', $$SELECT pgraft.kv_put('regress_edge/over', repeat('x', %s))$$),
    (2, 'escaped', $$SELECT pgraft.kv_put('regress_edge/over', repeat('"', %s / 2))$$),
    (3, 'put_if', $$SELECT pgraft.kv_put_if('regress_edge/over', repeat('x', %s), 0)$$),
    (4, 'txn', $$SELECT pgraft.kv_txn(jsonb_build_object('success', jsonb_build_array(jsonb_build_object('op', 'put', 'key', 'regress_edge/over', 'value', repeat('x', %s)))))$$)) AS v(n, what, statement)
 ORDER BY n;
SELECT pgraft.kv_exists('regress_edge/over') AS written,
       pgraft.kv_revision() - :rev1 AS revisions;
-- When pgraft.write_timeout expires the write is not withdrawn.  The warning
-- names a client ID, and the write may just make it in time.
SET client_min_messages = error;
SET pgraft.write_timeout = '1ms';
SELECT pgraft.kv_put('regress_edge/slow', 'late') IS NOT FALSE AS not_refused;
RESET pgraft.write_timeout;
RESET client_min_messages;
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.kv_exists('regress_edge/slow');
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF pgraft.kv_get('regress_edge/slow') IS DISTINCT FROM 'late' THEN
        RAISE EXCEPTION 'the write that timed out was lost';
    END IF;
END
$$;
SELECT bool_and(pgraft.kv_delete(k)) AS deleted
  FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k
 WHERE k LIKE 'regress\_edge/%';
SELECT s.num_entries - b.num_entries AS entries, s.total_bytes - b.total_bytes AS bytes
  FROM pgraft.kv_get_stats() s, edge_before b;
DROP TABLE edge, edge_before;
DROP FUNCTION pg_temp.outcome(text);
