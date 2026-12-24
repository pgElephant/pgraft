--
-- The key/value functions on one node, and the limits on a key and a value.
-- That the store holds 1000 keys is tested with a cluster, because filling it
-- one write at a time takes minutes.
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
SELECT num_entries AS keys_before FROM pgraft.kv_get_stats() \gset

-- Write, read, overwrite, delete.
SELECT pgraft.kv_get('regress_kv/a') IS NULL AS missing;
SELECT pgraft.kv_exists('regress_kv/a') AS found;
SELECT pgraft.kv_put('regress_kv/a', 'one') AS put;
SELECT pgraft.kv_get('regress_kv/a') AS value;
SELECT pgraft.kv_exists('regress_kv/a') AS found;
SELECT pgraft.kv_put('regress_kv/a', 'two') AS put;
SELECT pgraft.kv_get('regress_kv/a') AS value;
SELECT pgraft.kv_put('regress_kv/b', '') AS put;
SELECT pgraft.kv_get('regress_kv/b') = '' AS empty_value;
SELECT key FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS key
 WHERE key LIKE 'regress\_kv/%' ORDER BY key COLLATE "C";
SELECT num_entries - :keys_before AS added FROM pgraft.kv_get_stats();
SELECT pgraft.kv_delete('regress_kv/a') AS deleted;
SELECT pgraft.kv_get('regress_kv/a') IS NULL AS missing;
SELECT pgraft.kv_exists('regress_kv/a') AS found;
-- Deleting a key that is not there succeeds and changes nothing.
SELECT pgraft.kv_delete('regress_kv/a') AS deleted;

-- Characters that mean something in SQL, in JSON or in a pattern.
SELECT pgraft.kv_put('regress_kv/ "q" \ %', E'a "b" ''c'' \\ {"d": [1]}\n\te') AS put;
SELECT pgraft.kv_get('regress_kv/ "q" \ %') = E'a "b" ''c'' \\ {"d": [1]}\n\te' AS same_value;
SELECT pgraft.kv_delete('regress_kv/ "q" \ %') AS deleted;

-- A key of 255 bytes and a value of 1023 are the longest.
SELECT pgraft.kv_put(rpad('regress_kv/', 255, 'k'), rpad('', 1023, 'v')) AS put;
SELECT pgraft.kv_get(rpad('regress_kv/', 255, 'k')) = rpad('', 1023, 'v') AS same_value;
SELECT pgraft.kv_put(rpad('regress_kv/', 255, 'k'), rpad('', 1024, 'w')) AS put;
SELECT pgraft.kv_get(rpad('regress_kv/', 255, 'k')) = rpad('', 1023, 'v') AS same_value;
SELECT pgraft.kv_put(rpad('regress_kv/', 256, 'k'), 'x') AS put;
SELECT pgraft.kv_get(rpad('regress_kv/', 256, 'k')) IS NULL AS missing;
SELECT pgraft.kv_delete(rpad('regress_kv/', 256, 'k')) AS deleted;
SELECT pgraft.kv_delete(rpad('regress_kv/', 255, 'k')) AS deleted;

-- Nor does it matter if every character has to be escaped in JSON.
SELECT pgraft.kv_put('regress_kv/escaped', rpad('', 1023, '"\/')) AS put;
SELECT pgraft.kv_get('regress_kv/escaped') = rpad('', 1023, '"\/') AS same_value;
SELECT pgraft.kv_delete('regress_kv/escaped') AS deleted;

-- Keys that are refused.
SELECT pgraft.kv_put('', 'x') AS put;
SELECT pgraft.kv_get('') IS NULL AS missing;
SELECT pgraft.kv_exists('') AS found;
SELECT pgraft.kv_delete('') AS deleted;
SELECT pgraft.kv_put(E'regress_kv/\t', 'x') AS put;
SELECT pgraft.kv_put(E'regress_kv/\n', 'x') AS put;
SELECT pgraft.kv_delete(E'regress_kv/\r') AS deleted;

-- A deleted key does not take up room.
SELECT pgraft.kv_delete('regress_kv/b') AS deleted;
SELECT num_entries - :keys_before AS added, deleted_entries
  FROM pgraft.kv_get_stats();
SELECT pgraft.kv_compact() AS compacted;

-- Emptying the store of one node would make it differ from the others.
SELECT pgraft.kv_reset();
