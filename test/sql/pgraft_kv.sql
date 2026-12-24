--
-- The key/value store: values longer than a fixed slot, keys in byte order,
-- and space given back when a key is deleted.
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

SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.kv_store_status'::regclass AND attnum > 0
 ORDER BY attnum;

CREATE TEMP TABLE kv_before AS
    SELECT num_entries, total_bytes FROM pgraft.kv_get_stats();

-- A value of 120000 bytes, full of characters that JSON has to escape.
SELECT pgraft.kv_put('regress_kv/big', repeat(E'x"\\\n\t/', 20000)) AS put;
SELECT length(pgraft.kv_get('regress_kv/big')) AS length,
       pgraft.kv_get('regress_kv/big') = repeat(E'x"\\\n\t/', 20000) AS same;

-- Overwriting replaces the value.
SELECT pgraft.kv_put('regress_kv/big', 'small') AS put;
SELECT pgraft.kv_get('regress_kv/big') AS value;

-- Keys are listed in byte order, whatever order they were written in.
SELECT bool_and(pgraft.kv_put('regress_kv/' || k, repeat(k, 300))) AS put
  FROM unnest(ARRAY['m', 'b', 'z', 'a', 'B', 'ab', 'a0']) AS k;
SELECT k AS key
  FROM json_array_elements_text(pgraft.kv_list_keys()::json)
       WITH ORDINALITY AS t(k, n)
 WHERE k LIKE 'regress\_kv/%'
 ORDER BY n;
SELECT pgraft.kv_get('regress_kv/ab') = repeat('ab', 300) AS same,
       pgraft.kv_exists('regress_kv/a0') AS a0_exists,
       pgraft.kv_exists('regress_kv/a1') AS a1_exists;

SELECT s.num_entries - b.num_entries AS entries,
       s.total_bytes - b.total_bytes > 2700 AS bytes_counted
  FROM pgraft.kv_get_stats() s, kv_before b;

-- The longest key is 255 bytes.
SELECT pgraft.kv_put('regress_kv/' || repeat('k', 244), 'v') AS put;
SELECT pgraft.kv_get('regress_kv/' || repeat('k', 244)) AS value;
SELECT pgraft.kv_put('regress_kv/' || repeat('k', 245), 'v') AS put;

-- An entry larger than pgraft.max_request_bytes is refused, not truncated.
DO $$
BEGIN
    PERFORM pgraft.kv_put('regress_kv/huge', repeat('x', 2000000));
    RAISE EXCEPTION 'a value larger than pgraft.max_request_bytes was accepted';
EXCEPTION
    WHEN program_limit_exceeded THEN
        RAISE NOTICE 'refused: larger than pgraft.max_request_bytes';
END
$$;
SELECT pgraft.kv_exists('regress_kv/huge') AS huge_exists;

-- Deleting a key gives its space back at once; there is nothing to compact.
SELECT bool_and(pgraft.kv_delete(k)) AS deleted
  FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k
 WHERE k LIKE 'regress\_kv/%';
SELECT s.num_entries - b.num_entries AS entries,
       s.total_bytes - b.total_bytes AS bytes,
       s.deleted_entries
  FROM pgraft.kv_get_stats() s, kv_before b;
SELECT pgraft.kv_compact() AS compact;

DROP TABLE kv_before;
