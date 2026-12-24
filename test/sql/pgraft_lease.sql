--
-- Leases: granting, keys attached to them, keepalive, revoke and expiry.
-- Revisions are shown relative to where the test starts.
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
SELECT total_bytes AS bytes0 FROM pgraft.kv_get_stats() \gset
-- An ID may be given or left to pgraft.  Granting is no revision, but takes
-- room in the store.
SELECT pgraft.lease_grant(600, 101) AS lease;
SELECT pgraft.kv_revision() - :rev0 AS revision, total_bytes - :bytes0 AS bytes
  FROM pgraft.kv_get_stats();
SELECT pgraft.lease_grant(600, 101);
SELECT pgraft.lease_grant(600) AS chosen \gset
SELECT :chosen > 0 AS positive, :chosen <> 101 AS different;
-- Shorter than one and a half election timeouts is not granted.
SELECT pgraft.lease_grant(1, 102) AS lease;
SELECT pgraft.lease_revoke(102) AS revoke;
-- Keys attached to a lease.
SELECT pgraft.kv_put('regress_lease/' || k, 'v', 101) AS put
  FROM unnest(ARRAY['b', 'a', 'c']) AS k;
SELECT granted_ttl, remaining_ttl BETWEEN 500 AND 600 AS remaining, keys
  FROM pgraft.lease_time_to_live(101);
SELECT * FROM pgraft.lease_list() WHERE lease_id = 101;
-- A put replaces the lease, too: with another one, or with none.
SELECT pgraft.kv_put('regress_lease/a', 'v2', :chosen) AS other,
       pgraft.kv_put('regress_lease/b', 'v2') AS none,
       pgraft.kv_put('regress_lease/c', 'v2', 0) AS zero;
SELECT lease_id = 101 AS first, keys FROM pgraft.lease_list()
 WHERE lease_id IN (101, :chosen) ORDER BY 1 DESC;
-- A lease that does not exist, or no longer does, fails the put.
SELECT pgraft.kv_put('regress_lease/a', 'v3', 999) AS put;
SELECT value, version, pgraft.kv_revision() - :rev0 AS revision
  FROM pgraft.kv_get_entry('regress_lease/a');
-- Transactions attach keys, compare the lease of a key and show it.  A key
-- without a lease, or that does not exist, compares as 0.
SELECT r->'succeeded' AS succeeded, r #> '{responses,2,kvs,0,lease}' AS lease,
       r #> '{responses,3,kvs,0}' ? 'lease' AS has_lease,
       (r->>'revision')::bigint - :rev0 AS revision
  FROM pgraft.kv_txn('{
    "compare": [{"key": "regress_lease/b", "target": "lease", "cmp": "=", "value": 0},
                {"key": "regress_lease/none", "target": "lease", "cmp": "=", "value": 0},
                {"key": "regress_lease/a", "target": "lease", "cmp": ">", "value": 0}],
    "success": [{"op": "put", "key": "regress_lease/b", "value": "v3", "lease": 101},
                {"op": "put", "key": "regress_lease/d", "value": "v", "lease": 101},
                {"op": "range", "key": "regress_lease/b"},
                {"op": "range", "key": "regress_lease/c"}]}') AS r;
SELECT pgraft.kv_txn('{"compare": [{"key": "regress_lease/b", "target": "lease", "cmp": "=", "value": 101}]}')
       -> 'succeeded' AS holds;
-- One put that names a missing lease fails all of the transaction.
SELECT pgraft.kv_txn('{"success": [
    {"op": "put", "key": "regress_lease/c", "value": "lost"},
    {"op": "put", "key": "regress_lease/e", "value": "lost", "lease": 999}]}');
SELECT pgraft.kv_get('regress_lease/c') AS c, pgraft.kv_exists('regress_lease/e') AS e,
       pgraft.kv_revision() - :rev0 AS revision;
SELECT pgraft.kv_txn('{"success": [{"op": "put", "key": "k", "value": "v", "lease": -1}]}');
SELECT pgraft.kv_txn('{"success": [{"op": "range", "key": "k", "lease": 1}]}');
-- Deleting a key takes it off its lease.
SELECT pgraft.kv_delete('regress_lease/d') AS delete;
SELECT keys FROM pgraft.lease_time_to_live(101);
-- Revoking deletes the attached keys in one revision, and only those.
SELECT pgraft.kv_put('regress_lease/f', 'v', 101) AS put;
SELECT pgraft.lease_revoke(101) AS revoke;
SELECT key, version FROM pgraft.kv_get_prefix('regress_lease/');
SELECT pgraft.kv_revision() - :rev0 AS revision;
-- A watch sees the deletes as events of that revision.
SELECT revision - :rev0 AS revision, type, key, value, prev_value
  FROM pgraft.kv_watch_prefix('regress_lease/', :rev0 + 9);
-- What is said about a lease that is not there.
SELECT pgraft.lease_revoke(101) AS revoke;
SELECT pgraft.lease_keepalive(101) AS keepalive;
SELECT granted_ttl IS NULL AS granted, remaining_ttl IS NULL AS remaining, keys IS NULL AS keys
  FROM pgraft.lease_time_to_live(101);
-- The ID can be used again.  A lease without keys ends without a revision.
SELECT pgraft.lease_grant(600, 101) AS lease;
-- Its keys are not those of the lease that had the ID before, which the
-- history still knows.
SELECT keys FROM pgraft.lease_time_to_live(101);
SELECT pgraft.lease_keepalive(101) AS keepalive;
SELECT pgraft.lease_revoke(101) AS revoke, pgraft.lease_revoke(:chosen) AS chosen;
SELECT pgraft.kv_revision() - :rev0 AS revision, pgraft.kv_exists('regress_lease/a') AS a;
-- A lease lasts for as long as it is kept alive, here twice its time to live,
-- and then expires, but not before its time to live is over.
SELECT pgraft.lease_grant(4, 103) AS lease;
SELECT pgraft.kv_put('regress_lease/short', 'v', 103) AS put;
DO $$
DECLARE
    sent timestamptz;
    lasted interval;
BEGIN
    FOR i IN 1..8 LOOP
        PERFORM pg_sleep(1);
        sent := clock_timestamp();
        IF pgraft.lease_keepalive(103) <> 4 OR NOT pgraft.kv_exists('regress_lease/short') THEN
            RAISE EXCEPTION 'the lease expired although it was kept alive';
        END IF;
    END LOOP;
    FOR i IN 1..600 LOOP
        EXIT WHEN NOT pgraft.kv_exists('regress_lease/short');
        PERFORM pg_sleep(0.05);
    END LOOP;
    lasted := clock_timestamp() - sent;
    IF pgraft.kv_exists('regress_lease/short') THEN
        RAISE EXCEPTION 'the lease did not expire';
    END IF;
    IF lasted < interval '4 seconds' THEN
        RAISE EXCEPTION 'the lease lasted only %', lasted;
    END IF;
END
$$;
SELECT count(*) AS leases FROM pgraft.lease_list() WHERE lease_id = 103;
SELECT pgraft.lease_keepalive(103) AS keepalive, pgraft.kv_revision() - :rev0 AS revision;
SELECT revision - :rev0 AS revision, type, key FROM pgraft.kv_watch('regress_lease/short', :rev0 + 11);
-- Arguments out of range.
SELECT pgraft.lease_grant(0);
SELECT pgraft.lease_grant(9000000001);
SELECT pgraft.lease_grant(60, -1);
SELECT pgraft.lease_keepalive(0);
SELECT pgraft.lease_revoke(0);
SELECT * FROM pgraft.lease_time_to_live(-1);
SELECT pgraft.kv_put('regress_lease/a', 'v', -1);
-- Nothing is left behind.
SELECT pgraft.kv_delete('regress_lease/c') AS delete;
SELECT total_bytes - :bytes0 AS bytes FROM pgraft.kv_get_stats();
