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

-- Learners: members that receive the log but do not vote.
CREATE OR REPLACE FUNCTION pgraft.add_learner(node_id integer, address text, port integer)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_add_learner';

CREATE OR REPLACE FUNCTION pgraft.promote_learner(node_id integer)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_promote_learner';

REVOKE ALL ON FUNCTION pgraft.add_learner(integer, text, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.promote_learner(integer) FROM PUBLIC;

-- The member ID that a member with this name has when pgraft.initial_cluster
-- gives it no explicit one; pass it to add_node() or add_learner().
CREATE OR REPLACE FUNCTION pgraft.member_id(name text)
RETURNS integer
LANGUAGE C
STRICT IMMUTABLE PARALLEL SAFE
AS 'pgraft', 'pgraft_member_id';

REVOKE ALL ON FUNCTION pgraft.member_id(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.member_id(text) TO PUBLIC;

-- pgraft.get_nodes() gains the role and match_index columns.  A function's
-- result columns cannot be changed in place, so it is dropped and created
-- again, together with the views that read it.
DROP VIEW pgraft.cluster_overview;
DROP VIEW pgraft.cluster_state;
DROP VIEW pgraft.nodes;
DROP VIEW pgraft.member_list_legacy;
DROP FUNCTION pgraft.get_nodes();

CREATE OR REPLACE FUNCTION pgraft.get_nodes()
RETURNS TABLE(
    node_id integer,
    address text,
    port integer,
    is_leader boolean,
    role text,
    match_index bigint
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_nodes_table';

REVOKE ALL ON FUNCTION pgraft.get_nodes() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_nodes() TO PUBLIC;

CREATE OR REPLACE VIEW pgraft.cluster_state AS
SELECT
    c.leader_id,
    c.current_term,
    c.state,
    c.num_nodes,
    c.messages_processed,
    c.heartbeats_sent,
    c.elections_triggered,
    NULLIF(c.node_id, 0) AS node_id,
    n.address,
    n.port,
    w.worker_status,
    (w.worker_status = 'RUNNING') AS initialized,
    pgraft.is_leader() AS is_leader
FROM pgraft.get_cluster_status() c
CROSS JOIN LATERAL (SELECT pgraft.get_worker_state() AS worker_status) w
LEFT JOIN pgraft.get_nodes() n ON n.node_id = c.node_id;

CREATE OR REPLACE VIEW pgraft.cluster_overview AS
SELECT
    c.worker_status AS worker_state,
    c.leader_id,
    c.current_term,
    c.state,
    c.is_leader,
    c.num_nodes,
    c.messages_processed
FROM pgraft.cluster_state c;

CREATE OR REPLACE VIEW pgraft.nodes AS
SELECT
    n.node_id,
    n.address,
    n.port,
    n.is_leader,
    c.current_term,
    c.state,
    n.role,
    n.match_index
FROM pgraft.get_nodes() n
CROSS JOIN pgraft.get_cluster_status() c;

CREATE OR REPLACE VIEW pgraft.member_list_legacy AS
SELECT
    n.node_id::text AS "memberID",
    n.address || ':' || n.port::text AS "peerURLs",
    CASE
        WHEN n.node_id = c.node_id
        THEN current_setting('pgraft.advertise_client_urls', true)
    END AS "clientURLs",
    CASE WHEN n.is_leader THEN 'leader' ELSE 'follower' END AS "status",
    CASE WHEN n.role = 'learner' THEN 'true' ELSE 'false' END AS "isLearner"
FROM pgraft.get_nodes() n
CROSS JOIN pgraft.get_cluster_status() c
ORDER BY n.node_id;

GRANT SELECT ON pgraft.cluster_state TO PUBLIC;
GRANT SELECT ON pgraft.cluster_overview TO PUBLIC;
GRANT SELECT ON pgraft.nodes TO PUBLIC;
GRANT SELECT ON pgraft.member_list_legacy TO PUBLIC;

-- The member views report learners.
CREATE OR REPLACE VIEW pgraft.member_list AS
SELECT
    (node->>'id')::text AS "memberID",
    (node->>'address')::text AS "peerURLs",
    CASE
        WHEN (node->>'id')::int = (SELECT node_id FROM pgraft.get_cluster_status())
        THEN current_setting('pgraft.advertise_client_urls', true)
    END AS "clientURLs",
    CASE
        WHEN (node->>'active')::boolean = false THEN 'unavailable'
        WHEN (node->>'id')::int = pgraft.get_leader() THEN 'leader'
        WHEN node->>'active' IS NULL THEN 'unknown'
        ELSE 'follower'
    END AS "status",
    CASE WHEN node->>'role' = 'learner' THEN 'true' ELSE 'false' END AS "isLearner"
FROM json_array_elements(pgraft.get_nodes_from_raft()::json) AS node
ORDER BY (node->>'id')::int;

CREATE OR REPLACE VIEW pgraft.member_details AS
SELECT
    m."memberID" AS "ID",
    (node->>'name')::text AS "Name",
    m."peerURLs" AS "PeerURLs",
    m."clientURLs" AS "ClientURLs",
    CASE WHEN m.status = 'leader' THEN 'true' ELSE 'false' END AS "IsLeader",
    m."isLearner" AS "IsLearner"
FROM pgraft.member_list m
JOIN json_array_elements(pgraft.get_nodes_from_raft()::json) AS node
  ON (node->>'id')::text = m."memberID"
ORDER BY m."memberID"::int;

-- pgraft.kv_get_stats() reports the size of the store, so its result type
-- changes, and with it the view built on it.
DROP VIEW pgraft.kv_store_status;
DROP FUNCTION pgraft.kv_get_stats();

-- Get key/value store statistics
CREATE OR REPLACE FUNCTION pgraft.kv_get_stats()
RETURNS TABLE(
    num_entries integer,
    total_operations bigint,
    last_applied_index bigint,
    puts bigint,
    deletes bigint,
    gets bigint,
    active_entries integer,
    deleted_entries integer,
    total_bytes bigint
)
LANGUAGE C
AS 'pgraft', 'pgraft_kv_get_stats_table';

-- Key/Value store status view
CREATE OR REPLACE VIEW pgraft.kv_store_status AS
SELECT 
    s.num_entries,
    s.active_entries,
    s.deleted_entries,
    s.total_operations,
    s.puts,
    s.gets,
    s.deletes,
    s.last_applied_index,
    s.total_bytes,
    CASE 
        WHEN s.num_entries = 0 THEN 'EMPTY'
        WHEN s.deleted_entries > s.active_entries THEN 'NEEDS_COMPACTION'
        ELSE 'HEALTHY'
    END as status
FROM pgraft.kv_get_stats() s;

REVOKE ALL ON FUNCTION pgraft.kv_get_stats() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_get_stats() TO PUBLIC;
GRANT SELECT ON pgraft.kv_store_status TO PUBLIC;
