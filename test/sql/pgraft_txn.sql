--
-- Conditional writes and transactions: revision arithmetic, every compare,
-- the limits, and documents that are not valid.  Revisions are shown relative
-- to where the test starts.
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
SELECT pgraft.kv_revision() AS rev0 \gset
-- Writing the value a key already has is a revision all the same.
SELECT pgraft.kv_put('regress_txn/a', 'x') AS put;
SELECT pgraft.kv_put('regress_txn/a', 'x') AS put;
SELECT create_revision - :rev0 AS created, mod_revision - :rev0 AS modified,
       version, revision - :rev0 AS revision
  FROM pgraft.kv_get_entry('regress_txn/a');
-- Only deleting a missing key at revision 0 succeeds here, and that changes
-- nothing either.
SELECT what, succeeded, revision - :rev0 AS revision
  FROM (
    SELECT 1 AS n, 'put missing at 5' AS what, * FROM pgraft.kv_put_if('regress_txn/none', 'v', 5)
    UNION ALL SELECT 2, 'put existing at 0', * FROM pgraft.kv_put_if('regress_txn/a', 'v', 0)
    UNION ALL SELECT 3, 'put at the largest', * FROM pgraft.kv_put_if('regress_txn/a', 'v', 9223372036854775807)
    UNION ALL SELECT 4, 'delete missing at 0', * FROM pgraft.kv_delete_if('regress_txn/none', 0)
    UNION ALL SELECT 5, 'delete missing at 5', * FROM pgraft.kv_delete_if('regress_txn/none', 5)
    UNION ALL SELECT 6, 'delete existing at 0', * FROM pgraft.kv_delete_if('regress_txn/a', 0)) AS writes
 ORDER BY n;
SELECT pgraft.kv_delete_if('regress_txn/a', -1);
-- A transaction with nothing in it succeeds.
SELECT r - 'revision' AS result, (r->>'revision')::bigint - :rev0 AS revision
  FROM pgraft.kv_txn('{}') AS r;
-- Every compare, against the key as it is now: value "x", version 2.  Values
-- compare byte by byte, a prefix before what it starts.
SELECT n, target, cmp, value,
       pgraft.kv_txn(jsonb_build_object('compare', jsonb_build_array(
           jsonb_build_object('key', 'regress_txn/a', 'target', target,
                              'cmp', cmp, 'value', value)))) -> 'succeeded' AS holds
  FROM (VALUES
    (1, 'value', '<', '"y"'::jsonb),
    (2, 'value', '<', '"x"'::jsonb),
    (3, 'value', '<', '"xx"'::jsonb),
    (4, 'value', '>', '"X"'::jsonb),
    (5, 'value', '>', '""'::jsonb),
    (6, 'value', '=', '"x"'::jsonb),
    (7, 'value', '!=', '"x"'::jsonb),
    (8, 'version', '=', '2'::jsonb),
    (9, 'version', '!=', '2'::jsonb),
    (10, 'version', '<', '3'::jsonb),
    (11, 'version', '<', '2'::jsonb),
    (12, 'version', '>', '1'::jsonb),
    (13, 'version', '>', '2'::jsonb)) AS c(n, target, cmp, value)
 ORDER BY n;
SELECT target,
       pgraft.kv_txn(jsonb_build_object('compare', jsonb_build_array(
           jsonb_build_object('key', 'regress_txn/a', 'target', target,
                              'cmp', '=', 'value', revision)))) -> 'succeeded' AS holds
  FROM (VALUES ('create_revision', :rev0 + 1), ('mod_revision', :rev0 + 2))
       AS c(target, revision)
 ORDER BY target;
-- A missing key compares as 0.
SELECT cmp, value,
       pgraft.kv_txn(jsonb_build_object('compare', jsonb_build_array(
           jsonb_build_object('key', 'regress_txn/none', 'target', 'mod_revision',
                              'cmp', cmp, 'value', value)))) -> 'succeeded' AS holds
  FROM (VALUES ('<', 1), ('=', 0), ('>', 0)) AS c(cmp, value)
 ORDER BY cmp COLLATE "C";
-- One compare that does not hold is enough for the failure branch.  A key may
-- be written in both branches, and read again after it is written.
SELECT r->'succeeded' AS succeeded, (r->>'revision')::bigint - :rev0 AS revision,
       r #>> '{responses,1,kvs,0,value}' AS value
  FROM pgraft.kv_txn('{
    "compare": [{"key": "regress_txn/a", "target": "value", "cmp": "=", "value": "x"},
                {"key": "regress_txn/a", "target": "version", "cmp": "=", "value": 1}],
    "success": [{"op": "put", "key": "regress_txn/a", "value": "success"}],
    "failure": [{"op": "put", "key": "regress_txn/a", "value": "failure"},
                {"op": "range", "key": "regress_txn/a"}]}') AS r;
SELECT value, create_revision - :rev0 AS created, mod_revision - :rev0 AS modified, version
  FROM pgraft.kv_get_entry('regress_txn/a');
-- A read before the delete sees the key, one after it does not.
SELECT r #> '{responses,0,count}' AS before, r #> '{responses,1,deleted}' AS deleted,
       r #> '{responses,2,count}' AS after, (r->>'revision')::bigint - :rev0 AS revision
  FROM pgraft.kv_txn('{"success": [{"op": "range", "key": "regress_txn/a"},
                                   {"op": "delete", "key": "regress_txn/a"},
                                   {"op": "range", "key": "regress_txn/a"}]}') AS r;
-- At most 128 operations in a branch, all of them one revision.
SELECT jsonb_array_length(r->'responses') AS responses,
       (r->>'revision')::bigint - :rev0 AS revision
  FROM (SELECT jsonb_agg(jsonb_build_object('op', 'put', 'key', 'regress_txn/m' || i,
                                            'value', i::text)) AS ops
          FROM generate_series(1, 128) AS i) AS o,
       pgraft.kv_txn(jsonb_build_object('success', ops)) AS r;
SELECT count(*) AS keys, count(DISTINCT mod_revision) AS revisions,
       bool_and(value = i::text) AS values
  FROM generate_series(1, 128) AS i,
       pgraft.kv_get_entry('regress_txn/m' || i);
SELECT pgraft.kv_txn(jsonb_build_object('success', jsonb_agg(
           jsonb_build_object('op', 'delete', 'key', 'regress_txn/m' || i))))
  FROM generate_series(1, 129) AS i;
SELECT pgraft.kv_txn(jsonb_build_object('failure', jsonb_agg(
           jsonb_build_object('op', 'range', 'key', 'regress_txn/m' || i))))
  FROM generate_series(1, 129) AS i;
SELECT pgraft.kv_txn(jsonb_build_object('compare', jsonb_agg(
           jsonb_build_object('key', 'regress_txn/m' || i, 'target', 'version',
                              'cmp', '=', 'value', 1)))) -> 'succeeded' AS succeeded
  FROM generate_series(1, 128) AS i;
SELECT pgraft.kv_txn(jsonb_build_object('compare', jsonb_agg(
           jsonb_build_object('key', 'regress_txn/m' || i, 'target', 'version',
                              'cmp', '=', 'value', 1))))
  FROM generate_series(1, 129) AS i;
SELECT sum((response->>'deleted')::int) AS deleted
  FROM (SELECT pgraft.kv_txn(jsonb_build_object('success', jsonb_agg(
                   jsonb_build_object('op', 'delete', 'key', 'regress_txn/m' || i)))) AS r
          FROM generate_series(1, 128) AS i) AS txn,
       jsonb_array_elements(r->'responses') AS response;
SELECT pgraft.kv_revision() - :rev0 AS revision;
-- Documents that are not valid, and what is said about them.
CREATE FUNCTION pg_temp.complaint(txn jsonb) RETURNS text
LANGUAGE plpgsql AS $$
BEGIN
    RETURN 'accepted: ' || pgraft.kv_txn(txn)::text;
EXCEPTION
    WHEN invalid_parameter_value THEN
        RETURN replace(SQLERRM, 'pgraft_kv: invalid transaction: ', '');
END
$$;
SELECT n, pg_temp.complaint(txn::jsonb) AS complaint
  FROM (VALUES
    (1, 'null'),
    (2, '"put"'),
    (3, '1'),
    (4, '{"success": {}}'),
    (5, '{"compare": "x"}'),
    (6, '{"success": [], "lease": 1}'),
    (7, '{"success": [1]}'),
    (8, '{"success": [null]}'),
    (9, '{"success": [{"key": "k"}]}'),
    (10, '{"success": [{"op": "incr", "key": "k"}]}'),
    (11, '{"success": [{"op": "range"}]}'),
    (12, '{"success": [{"op": "delete", "key": 1}]}'),
    (13, '{"success": [{"op": "put", "key": "k"}]}'),
    (14, '{"success": [{"op": "put", "key": "k", "value": 1}]}'),
    (15, '{"success": [{"op": "delete", "key": "k", "value": "v"}]}'),
    (16, '{"success": [{"op": "put", "key": "k", "value": "v", "ttl": 1}]}'),
    (17, '{"failure": [{"op": "range", "key": "k"}, {"op": "PUT", "key": "k"}]}'),
    (18, '{"failure": [{"op": "put", "key": "k", "value": "v"}, {"op": "delete", "key": "k"}]}'),
    (19, '{"compare": [[]]}'),
    (20, '{"compare": [{"target": "version", "cmp": "=", "value": 1}]}'),
    (21, '{"compare": [{"key": "k", "cmp": "=", "value": 1}]}'),
    (22, '{"compare": [{"key": "k", "target": "version", "cmp": ">=", "value": 1}]}'),
    (23, '{"compare": [{"key": "k", "target": "version", "value": 1}]}'),
    (24, '{"compare": [{"key": "k", "target": "version", "cmp": "="}]}'),
    (25, '{"compare": [{"key": "k", "target": "value", "cmp": "=", "value": null}]}'),
    (26, '{"compare": [{"key": "k", "target": "value", "cmp": "=", "value": 1}]}'),
    (27, '{"compare": [{"key": "k", "target": "mod_revision", "cmp": "=", "value": 1.5}]}'),
    (28, '{"compare": [{"key": "k", "target": "version", "cmp": "=", "value": -1}]}'),
    (29, '{"compare": [{"key": "k", "target": "version", "cmp": "=", "value": 1, "range_end": "z"}]}'),
    (30, '{"compare": [{"key": "", "target": "version", "cmp": "=", "value": 1}]}')) AS d(n, txn)
 ORDER BY n;
SELECT pg_temp.complaint(jsonb_build_object('compare', jsonb_build_array(
           jsonb_build_object('key', repeat('k', 65537), 'target', 'version',
                              'cmp', '=', 'value', 0)))) AS complaint;
-- None of them was applied in part, and nothing is left behind.
SELECT pgraft.kv_revision() - :rev0 AS revision, count(k) AS keys
  FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k
 WHERE k = 'k' OR k LIKE 'regress\_txn/%';
DROP FUNCTION pg_temp.complaint(jsonb);
-- Reads that return more than 128 MB: the transaction is applied, but there is
-- no result.  A smaller one after it is not affected.
SELECT pgraft.kv_put('regress_txn/large', repeat('x', 1100000));
SELECT pgraft.kv_txn(jsonb_build_object('success',
           jsonb_build_array(jsonb_build_object('op', 'put', 'key', 'regress_txn/marker', 'value', 'applied')) ||
           (SELECT jsonb_agg(jsonb_build_object('op', 'range', 'key', 'regress_txn/large'))
              FROM generate_series(1, 127)))) IS NULL AS no_result;
SELECT pgraft.kv_get('regress_txn/marker') AS marker;
SELECT length(pgraft.kv_txn(jsonb_build_object('success',
           (SELECT jsonb_agg(jsonb_build_object('op', 'range', 'key', 'regress_txn/large'))
              FROM generate_series(1, 2))))::text) > 2200000 AS has_result;
SELECT deleted FROM pgraft.kv_delete_prefix('regress_txn/');
