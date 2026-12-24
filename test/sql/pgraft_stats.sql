--
-- Cumulative statistics: their shape, that a write moves them, and reset.
--
SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.stats'::regclass AND attnum > 0
 ORDER BY attnum;

SELECT attname, format_type(atttypid, atttypmod)
  FROM pg_attribute
 WHERE attrelid = 'pgraft.peer_stats'::regclass AND attnum > 0
 ORDER BY attnum;

SELECT count(*) AS rows FROM pgraft.stats;

-- A single node has no peers to report on.
SELECT count(*) AS rows FROM pgraft.peer_stats;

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

CREATE TEMP TABLE stats_before AS SELECT * FROM pgraft.stats;

SELECT pgraft.kv_put('regress_stats', 'v') AS put;
SELECT pgraft.kv_delete('regress_stats') AS deleted;

-- The worker adds new counts to the totals about twice a second, so wait
-- for both writes to show in full.
DO $$
DECLARE
    moved boolean := false;
BEGIN
    FOR i IN 1..300 LOOP
        SELECT s.proposals >= b.proposals + 2
               AND s.entries_committed >= b.entries_committed + 2
               AND s.entries_applied >= b.entries_applied + 2
               AND s.commits_timed >= b.commits_timed + 2
               AND s.commit_time >= b.commit_time
               AND s.apply_time >= b.apply_time
               AND s.proposals_failed = b.proposals_failed
          INTO moved
          FROM pgraft.stats s, stats_before b;
        EXIT WHEN moved;
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT moved THEN
        RAISE EXCEPTION 'the counters did not move after two writes';
    END IF;
END
$$;

SELECT pgraft.stats_reset();

SELECT s.stats_reset > b.stats_reset AS reset_time_moved,
       s.proposals = 0 AND s.proposals_failed = 0 AS proposals_zero,
       s.entries_committed = 0 AND s.entries_applied = 0 AS entries_zero,
       s.commits_timed = 0 AND s.commit_time = 0 AND s.apply_time = 0 AS times_zero
  FROM pgraft.stats s, stats_before b;

DROP TABLE stats_before;
