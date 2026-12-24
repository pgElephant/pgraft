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

--
-- Revisions, conditional writes and transactions.  The store's revision
-- depends on what ran before, so revisions are shown relative to it.
--
SELECT pgraft.kv_revision() AS rev0 \gset

-- A new key is created and modified at the next revision, with version 1.
SELECT pgraft.kv_put('regress_rev/a', 'one') AS put;

SELECT value, create_revision - :rev0 AS created, mod_revision - :rev0 AS modified,
       version, revision - :rev0 AS revision
  FROM pgraft.kv_get_entry('regress_rev/a');

-- Writing it again moves mod_revision and version, not create_revision.
SELECT pgraft.kv_put('regress_rev/a', 'two') AS put;

SELECT value, create_revision - :rev0 AS created, mod_revision - :rev0 AS modified,
       version, revision - :rev0 AS revision
  FROM pgraft.kv_get_entry('regress_rev/a');

-- A key that does not exist has no revisions; the read still reports the
-- store's.
SELECT value IS NULL AS no_value, mod_revision IS NULL AS no_revision,
       revision - :rev0 AS revision
  FROM pgraft.kv_get_entry('regress_rev/none');

-- Deleting a key that does not exist changes nothing, so it is no revision.
SELECT pgraft.kv_delete('regress_rev/none') AS deleted;

SELECT pgraft.kv_revision() - :rev0 AS revision;

-- With revision 0, kv_put_if creates a key only if it does not exist.
SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_put_if('regress_rev/lock', 'me', 0);

SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_put_if('regress_rev/lock', 'you', 0);

SELECT pgraft.kv_get('regress_rev/lock') AS holder;

-- With the revision that was read it replaces the value, but only once.
SELECT mod_revision AS lock_rev FROM pgraft.kv_get_entry('regress_rev/lock') \gset

SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_put_if('regress_rev/lock', 'me again', :lock_rev);

SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_put_if('regress_rev/lock', 'stale', :lock_rev);

SELECT value, version, mod_revision - :rev0 AS modified
  FROM pgraft.kv_get_entry('regress_rev/lock');

-- kv_delete_if likewise.
SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_delete_if('regress_rev/lock', :lock_rev);

SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_delete_if('regress_rev/lock', :lock_rev + 1);

SELECT pgraft.kv_exists('regress_rev/lock') AS lock_exists;

-- A key written again after it was deleted starts over.
SELECT succeeded, revision - :rev0 AS revision
  FROM pgraft.kv_put_if('regress_rev/lock', 'new', 0);

SELECT version, create_revision = mod_revision AS fresh,
       create_revision - :rev0 AS created
  FROM pgraft.kv_get_entry('regress_rev/lock');

SELECT pgraft.kv_put_if('regress_rev/lock', 'x', -1);

-- A transaction whose compares hold applies its success branch, as one
-- revision.
SELECT r->'succeeded' AS succeeded, (r->>'revision')::bigint - :rev0 AS revision,
       r->'responses' AS responses
  FROM pgraft.kv_txn('{
    "compare": [{"key": "regress_rev/a", "target": "value", "cmp": "=", "value": "two"},
                {"key": "regress_rev/lock", "target": "version", "cmp": "=", "value": 1}],
    "success": [{"op": "put", "key": "regress_rev/b", "value": "from txn"},
                {"op": "put", "key": "regress_rev/c", "value": "also"},
                {"op": "delete", "key": "regress_rev/lock"},
                {"op": "delete", "key": "regress_rev/none"}],
    "failure": [{"op": "put", "key": "regress_rev/b", "value": "wrong branch"}]}') AS r;

SELECT count(DISTINCT e.mod_revision) AS revisions,
       min(e.mod_revision) - :rev0 AS revision,
       pgraft.kv_exists('regress_rev/lock') AS lock_exists
  FROM (VALUES ('regress_rev/b'), ('regress_rev/c')) AS k(key),
       pgraft.kv_get_entry(k.key) AS e;

-- When a compare does not hold the failure branch is applied.  This one only
-- reads, so it is no revision.
SELECT r->'succeeded' AS succeeded, (r->>'revision')::bigint - :rev0 AS revision,
       r #>> '{responses,0,kvs,0,value}' AS value,
       (r #>> '{responses,0,kvs,0,mod_revision}')::bigint - :rev0 AS modified,
       r #> '{responses,1}' AS missing
  FROM pgraft.kv_txn('{
    "compare": [{"key": "regress_rev/a", "target": "mod_revision", "cmp": ">", "value": 1000000000000}],
    "success": [{"op": "put", "key": "regress_rev/b", "value": "wrong branch"}],
    "failure": [{"op": "range", "key": "regress_rev/b"},
                {"op": "range", "key": "regress_rev/none"}]}') AS r;

-- A key that does not exist compares as revision 0, and no compare of its
-- value holds.
SELECT pgraft.kv_txn('{"compare": [{"key": "regress_rev/none", "target": "create_revision", "cmp": "=", "value": 0}]}')
       -> 'succeeded' AS absent,
       pgraft.kv_txn('{"compare": [{"key": "regress_rev/none", "target": "value", "cmp": "!=", "value": "x"}]}')
       -> 'succeeded' AS value_differs;

-- An operation sees the ones before it in the same transaction.
SELECT r #>> '{responses,1,kvs,0,value}' AS value,
       r #>> '{responses,1,kvs,0,version}' AS version,
       (r->>'revision')::bigint - :rev0 AS revision
  FROM pgraft.kv_txn('{"success": [{"op": "put", "key": "regress_rev/c", "value": "seen"},
                                   {"op": "range", "key": "regress_rev/c"}]}') AS r;

-- A transaction that is not valid is refused whole.
SELECT pgraft.kv_txn('{"sucess": []}');

SELECT pgraft.kv_txn('[]');

SELECT pgraft.kv_txn('{"success": [{"op": "put", "key": "regress_rev/x", "value": "1"},
                                   {"op": "delete", "key": "regress_rev/x"}]}');

SELECT pgraft.kv_txn('{"compare": [{"key": "k", "target": "lease", "cmp": "=", "value": 1}]}');

SELECT pgraft.kv_txn('{"compare": [{"key": "k", "target": "version", "cmp": "=", "value": "1"}]}');

SELECT pgraft.kv_txn('{"success": [{"op": "range", "key": "a", "range_end": "b"}]}');

SELECT pgraft.kv_txn('{"failure": [{"op": "put", "key": "", "value": "v"}]}');

SELECT pgraft.kv_exists('regress_rev/x') AS x_exists,
       pgraft.kv_revision() - :rev0 AS revision;

SELECT bool_and(pgraft.kv_delete(k)) AS deleted
  FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k
 WHERE k LIKE 'regress\_rev/%';
