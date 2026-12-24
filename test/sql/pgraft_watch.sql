--
-- Watches: the changes after a revision, resuming from one, reads at a past
-- revision, and compaction of the history.  The store's revision depends on
-- what ran before, so revisions are shown relative to it.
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

SELECT pgraft.kv_revision() AS w0 \gset

-- Six revisions.  The third is of a key outside the prefix, the fourth of a
-- transaction that changes three keys, the last of a delete of two.  The
-- delete of a key that does not exist is none.
SELECT pgraft.kv_put('regress_watch/a', 'a1') AS put;

SELECT pgraft.kv_put('regress_watch/a', 'a2') AS put;

SELECT pgraft.kv_put('regress_watch2', 'outside') AS put;

SELECT r->'succeeded' AS succeeded, (r->>'revision')::bigint - :w0 AS revision
  FROM pgraft.kv_txn('{"success": [
    {"op": "put", "key": "regress_watch/b", "value": "b1"},
    {"op": "put", "key": "regress_watch/c", "value": "c1"},
    {"op": "delete", "key": "regress_watch/a"}]}') AS r;

SELECT pgraft.kv_delete('regress_watch/none') AS deleted;

SELECT pgraft.kv_put('regress_watch/b', 'b2') AS put;

SELECT deleted, revision - :w0 AS revision FROM pgraft.kv_delete_prefix('regress_watch/');

-- Every change of the prefix and nothing else, in revision order, with the
-- value before it.  A delete has 0 for create_revision and version, and
-- prev_revision is 0 if the key did not exist.
SELECT revision - :w0 AS revision, type, right(key, 1) AS key, value,
       nullif(create_revision, 0) - :w0 AS created,
       mod_revision - :w0 AS modified, version, prev_value,
       nullif(prev_revision, 0) - :w0 AS prev
  FROM pgraft.kv_watch_prefix('regress_watch/', :w0);

-- One key.
SELECT revision - :w0 AS revision, type, value
  FROM pgraft.kv_watch('regress_watch/a', :w0);

-- A key does not stand for the ones that start with it.
SELECT count(*) FROM pgraft.kv_watch('regress_watch', :w0);

-- A range, without its end, and one whose end is open.
SELECT revision - :w0 AS revision, type, value
  FROM pgraft.kv_watch_range('regress_watch/b', 'regress_watch/c', :w0);

SELECT revision - :w0 AS revision, type, value
  FROM pgraft.kv_watch_range('regress_watch2', '', :w0);

-- Resuming from a revision returns what came after it.
SELECT revision - :w0 AS revision, type, key
  FROM pgraft.kv_watch_prefix('regress_watch/', :w0 + 4);

-- A limit does not split a revision, and the progress row tells where to go
-- on, also past revisions that did not touch the prefix.
SELECT revision - :w0 AS revision, type, key
  FROM pgraft.kv_watch_prefix('regress_watch/', :w0 + 2, 1, progress => true);

SELECT revision - :w0 AS revision, type, key
  FROM pgraft.kv_watch_prefix('regress_watch/', :w0 + 4, 1, progress => true);

SELECT revision - :w0 AS revision, type, key
  FROM pgraft.kv_watch('regress_watch/none', :w0, progress => true);

-- Nothing has happened after the current revision, nor after a later one.
SELECT (SELECT count(*) FROM pgraft.kv_watch_range('', '', :w0 + 6)) AS current,
       (SELECT count(*) FROM pgraft.kv_watch_range('', '', :w0 + 100)) AS later;

-- With wait_ms the function waits for a change, but only if there is none.
DO $$
DECLARE
    started timestamptz := clock_timestamp();
    events bigint;
BEGIN
    SELECT count(*) INTO events
      FROM pgraft.kv_watch('regress_watch/a', pgraft.kv_revision(), wait_ms => 200);
    RAISE NOTICE 'events: %, waited: %', events,
        clock_timestamp() - started >= interval '200 ms';
END
$$;

SELECT count(*) FROM pgraft.kv_watch('regress_watch/a', :w0, wait_ms => -1);

SET statement_timeout = '200ms';

SELECT * FROM pgraft.kv_watch('regress_watch/a', :w0 + 6, wait_ms => -1);

RESET statement_timeout;

-- The store as it was at each of the revisions.
SELECT n AS at, r.key, r.value, r.version, r.count, r.revision - :w0 AS revision
  FROM generate_series(1, 6) AS n,
       LATERAL pgraft.kv_get_prefix('regress_watch/', at_revision => :w0 + n) AS r
 ORDER BY n, r.key COLLATE "C";

SELECT key, value, more, count
  FROM pgraft.kv_get_prefix('regress_watch/', 1, at_revision => :w0 + 5);

-- The history reaches back to before these changes, one event for each key
-- that a write changed.
SELECT oldest_revision <= :w0 + 1 AS complete, revision - :w0 AS revision,
       num_events >= 9 AS events, total_bytes > 0 AS bytes
  FROM pgraft.kv_history();

-- Compaction drops the changes before a revision and is no revision itself.
SELECT pgraft.kv_compact(:w0 + 5) AS compacted;

SELECT oldest_revision - :w0 AS oldest, revision - :w0 AS revision, num_events
  FROM pgraft.kv_history();

SELECT revision - :w0 AS revision, type, key
  FROM pgraft.kv_watch_range('', '', :w0 + 4);

SELECT count, revision - :w0 AS revision
  FROM pgraft.kv_count_prefix('regress_watch/', :w0 + 5);

-- What was dropped is refused with an SQLSTATE of its own, and names the
-- oldest revision that is left.
DO $$
DECLARE
    h record;
    query text;
    detail text;
BEGIN
    SELECT * INTO h FROM pgraft.kv_history();
    FOREACH query IN ARRAY ARRAY[
        format('SELECT * FROM pgraft.kv_watch(''k'', %s)', h.oldest_revision - 2),
        format('SELECT * FROM pgraft.kv_range('''', '''', at_revision => %s)', h.oldest_revision - 1),
        format('SELECT pgraft.kv_compact(%s)', h.oldest_revision),
        format('SELECT pgraft.kv_compact(%s)', h.revision + 1)]
    LOOP
        BEGIN
            EXECUTE query;
            RAISE NOTICE 'not refused: %', query;
        EXCEPTION
            WHEN OTHERS THEN
                GET STACKED DIAGNOSTICS detail = PG_EXCEPTION_DETAIL;
                RAISE NOTICE '% %, names the oldest: %', SQLSTATE,
                    regexp_replace(SQLERRM, '[0-9]+', 'N'),
                    SQLERRM || detail ~ ('\m' || h.oldest_revision || '\M');
        END;
    END LOOP;
END
$$;

-- Arguments out of range.
SELECT * FROM pgraft.kv_watch('k', -1);

SELECT * FROM pgraft.kv_watch('k', :w0 + 6, -1);

SELECT * FROM pgraft.kv_watch('k', :w0 + 6, wait_ms => -2);

SELECT pgraft.kv_delete('regress_watch2') AS deleted;
