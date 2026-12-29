--
-- Keys longer than 255 bytes, which was the limit before: the limit itself,
-- keys that differ only beyond that length, prefixes, ranges, transactions,
-- leases and watches.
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
-- 65536 bytes fit, one more does not, in whatever place a key is given.
SELECT pgraft.kv_put('regress_long/' || repeat('a', 65523), 'longest') AS put;
SELECT pgraft.kv_get('regress_long/' || repeat('a', 65523)) AS value;
SELECT pgraft.kv_put('regress_long/' || repeat('a', 65524), 'v') AS put;
SELECT pgraft.kv_exists('regress_long/' || repeat('a', 65524)) AS found;
SELECT pgraft.kv_txn(jsonb_build_object('success', jsonb_build_array(
    jsonb_build_object('op', 'delete', 'key', 'regress_long/',
                       'range_end', repeat('z', 65537)))));
SELECT pgraft.kv_delete_prefix(repeat('z', 65537));
-- Keys of 255 bytes and more that start alike.
SELECT 'regress_long/' || repeat('b', 242) AS base \gset
SELECT count(*) AS keys, bool_and(pgraft.kv_put(:'base' || s, 'v' || s)) AS put
  FROM unnest(ARRAY['b/2', '', 'b/10', 'b', 'b/1']) AS s;
SELECT length(key), substr(key, 256) AS rest, value
  FROM pgraft.kv_get_prefix(:'base');
SELECT substr(key, 256) AS rest, more, count
  FROM pgraft.kv_get_prefix(:'base', 2, start_after => :'base' || 'b');
SELECT substr(key, 256) AS rest
  FROM pgraft.kv_range(:'base' || 'b/1', :'base' || 'b/2');
SELECT (pgraft.kv_count_prefix(:'base' || 'b/')).count AS prefix,
       (pgraft.kv_count_range(:'base', :'base' || 'b/')).count AS range;
-- A transaction that compares, puts and deletes a range of them.
SELECT pgraft.kv_revision() AS rev0 \gset
SELECT r->'succeeded' AS succeeded, r #> '{responses,1,deleted}' AS deleted
  FROM pgraft.kv_txn(jsonb_build_object(
    'compare', jsonb_build_array(
        jsonb_build_object('key', :'base' || 'b/1', 'target', 'value',
                           'cmp', '=', 'value', 'vb/1')),
    'success', jsonb_build_array(
        jsonb_build_object('op', 'put', 'key', :'base' || 'b/1', 'value', 'new'),
        jsonb_build_object('op', 'delete', 'key', :'base' || 'b/10',
                           'range_end', :'base' || 'b/3')))) AS r;
-- Keys attached to a lease, and what a watch says when it ends.
SELECT pgraft.lease_grant(600, 117) AS lease;
SELECT pgraft.kv_put(:'base' || 'b/l' || i, 'leased', 117) AS put
  FROM generate_series(1, 2) AS i;
SELECT length(k), right(k, 3) AS rest
  FROM unnest((SELECT keys FROM pgraft.lease_time_to_live(117))) AS k;
SELECT pgraft.lease_revoke(117) AS revoked;
SELECT revision - :rev0 AS revision, type, length(key), substr(key, 256) AS rest,
       value, prev_value
  FROM pgraft.kv_watch_prefix(:'base' || 'b/', :rev0);
-- The status of a command shows the beginning of the key, cut between two
-- characters.  SQL_ASCII knows only bytes, so one more fits.
SELECT convert_from('\xc3a9', 'UTF8') AS e_acute \gset
SELECT pgraft.kv_put('regress_long/' || repeat(:'e_acute', 200), 'v') AS put;
SELECT octet_length(key) - (getdatabaseencoding() = 'SQL_ASCII')::int AS bytes,
       key LIKE 'regress_long/' || repeat(:'e_acute', 119) || '%...' AS shortened
  FROM pgraft.command_status ORDER BY command_id DESC LIMIT 1;
SELECT deleted FROM pgraft.kv_delete_prefix('regress_long/');
