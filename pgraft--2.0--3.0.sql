/*
 * pgraft--2.0--3.0.sql
 *
 * Upgrade from pgraft 2.0 to 3.0.  3.0 is in development; changes to the
 * SQL objects are added here as they are made.
 */

\echo Use "ALTER EXTENSION pgraft UPDATE TO '3.0'" to load this file. \quit

-- Hand leadership to another voting member before maintenance on the
-- leader.  Run on the leader; returns the new leader's ID.  Without an
-- argument the follower with the most up to date log takes over.
CREATE OR REPLACE FUNCTION pgraft.transfer_leadership(node_id integer)
RETURNS integer
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_transfer_leadership';

CREATE OR REPLACE FUNCTION pgraft.transfer_leadership()
RETURNS integer
LANGUAGE C
AS 'pgraft', 'pgraft_transfer_leadership';

REVOKE ALL ON FUNCTION pgraft.transfer_leadership(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.transfer_leadership() FROM PUBLIC;

-- ---------------------------------------------------------------------------
-- Cumulative statistics
--
-- Totals for this node since the last pgraft.stats_reset(), or since the
-- server started.  The background worker brings them up to date about twice
-- a second.  commit_time is in milliseconds and covers the commits_timed
-- entries this node committed as leader; apply_time is in milliseconds and
-- covers entries_applied.
-- ---------------------------------------------------------------------------
CREATE FUNCTION pgraft.get_stats(
    OUT proposals bigint,
    OUT proposals_failed bigint,
    OUT entries_committed bigint,
    OUT entries_applied bigint,
    OUT leader_changes bigint,
    OUT elections bigint,
    OUT snapshots_sent bigint,
    OUT snapshots_received bigint,
    OUT peer_send_failures bigint,
    OUT commits_timed bigint,
    OUT commit_time double precision,
    OUT apply_time double precision,
    OUT stats_reset timestamp with time zone
)
RETURNS record
LANGUAGE C
AS 'pgraft', 'pgraft_get_stats';

-- The other members as the leader sees them; no rows on any other node.
CREATE FUNCTION pgraft.get_peer_stats(
    OUT node_id bigint,
    OUT state text,
    OUT match_index bigint,
    OUT next_index bigint,
    OUT lag_entries bigint,
    OUT last_contact_ms bigint,
    OUT active boolean,
    OUT is_learner boolean
)
RETURNS SETOF record
LANGUAGE C
AS 'pgraft', 'pgraft_get_peer_stats';

CREATE FUNCTION pgraft.stats_reset()
RETURNS void
LANGUAGE C
AS 'pgraft', 'pgraft_stats_reset';

CREATE VIEW pgraft.stats AS
SELECT * FROM pgraft.get_stats();

CREATE VIEW pgraft.peer_stats AS
SELECT * FROM pgraft.get_peer_stats();

REVOKE ALL ON FUNCTION pgraft.stats_reset() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_stats() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_peer_stats() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_stats() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_peer_stats() TO PUBLIC;
GRANT SELECT ON pgraft.stats TO PUBLIC;
GRANT SELECT ON pgraft.peer_stats TO PUBLIC;
