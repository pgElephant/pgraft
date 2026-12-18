/* pgraft--1.0--2.0.sql */
-- Upgrade pgraft from 1.0 to 2.0
--
-- 2.0 makes two changes that this script has to carry out:
--   * every object moves into the pgraft schema and loses the redundant
--     pgraft_ prefix, so the old unqualified objects are dropped and the new
--     ones created, and
--   * the privilege model changes.
--
-- The privilege change is the substantive one: in 1.0 every function was
-- executable by PUBLIC because that is PostgreSQL's default for a new
-- function, which let any logged-in role rewrite cluster membership, push
-- entries into the replicated log, or reset the key/value store.  2.0
-- revokes those and grants back only read-only introspection.

\echo Use "ALTER EXTENSION pgraft UPDATE TO '2.0'" to load this file. \quit

-- ---------------------------------------------------------------------------
-- 2.0 moves every object into the pgraft schema and drops the redundant
-- pgraft_ prefix, so everything 1.0 created has to go first.
--
-- The views come down in reverse creation order, so a view is always dropped
-- before the one it selects from, and the functions follow.  No CASCADE
-- anywhere: an object of yours that depends on a pgraft function should stop
-- the upgrade, not disappear with it.
-- ---------------------------------------------------------------------------

DROP VIEW IF EXISTS pgraft_kv_status;
DROP VIEW IF EXISTS pgraft_log_status;
DROP VIEW IF EXISTS pgraft_nodes;
DROP VIEW IF EXISTS pgraft_cluster_overview;
DROP VIEW IF EXISTS pgraft_worker_status;
DROP VIEW IF EXISTS pgraft_cluster_state;
DROP VIEW IF EXISTS pgraft.snapshot_status;
DROP VIEW IF EXISTS pgraft.alarm_list;
DROP VIEW IF EXISTS pgraft.auth_status;
DROP VIEW IF EXISTS pgraft.member_details;
DROP VIEW IF EXISTS pgraft.watch_status;
DROP VIEW IF EXISTS pgraft.endpoint_hashkv;
DROP VIEW IF EXISTS pgraft.kv_status;
DROP VIEW IF EXISTS pgraft.cluster_info;
DROP VIEW IF EXISTS pgraft.cluster_health;
DROP VIEW IF EXISTS pgraft.endpoint_health;
DROP VIEW IF EXISTS pgraft.endpoint_status;
DROP VIEW IF EXISTS pgraft.member_list_legacy;
DROP VIEW IF EXISTS pgraft.member_list;

DROP FUNCTION IF EXISTS pgraft_init();
DROP FUNCTION IF EXISTS pgraft_add_node(integer, text, integer);
DROP FUNCTION IF EXISTS pgraft_remove_node(integer);
DROP FUNCTION IF EXISTS pgraft_get_cluster_status();
DROP FUNCTION IF EXISTS pgraft_get_nodes();
DROP FUNCTION IF EXISTS pgraft_get_nodes_from_raft();
DROP FUNCTION IF EXISTS pgraft_is_leader();
DROP FUNCTION IF EXISTS pgraft_get_worker_state();
DROP FUNCTION IF EXISTS pgraft_get_version();
DROP FUNCTION IF EXISTS pgraft_test();
DROP FUNCTION IF EXISTS pgraft_set_debug(boolean);
DROP FUNCTION IF EXISTS pgraft_log_append(bigint, text);
DROP FUNCTION IF EXISTS pgraft_log_commit(bigint);
DROP FUNCTION IF EXISTS pgraft_log_apply(bigint);
DROP FUNCTION IF EXISTS pgraft_log_get_entry(bigint);
DROP FUNCTION IF EXISTS pgraft_log_get_stats();
DROP FUNCTION IF EXISTS pgraft_log_get_replication_status();
DROP FUNCTION IF EXISTS pgraft_log_sync_with_leader();
DROP FUNCTION IF EXISTS pgraft_get_leader();
DROP FUNCTION IF EXISTS pgraft_get_term();
DROP FUNCTION IF EXISTS pgraft_get_queue_status();
DROP FUNCTION IF EXISTS pgraft_kv_put(text, text);
DROP FUNCTION IF EXISTS pgraft_kv_get(text);
DROP FUNCTION IF EXISTS pgraft_kv_delete(text);
DROP FUNCTION IF EXISTS pgraft_kv_exists(text);
DROP FUNCTION IF EXISTS pgraft_kv_list_keys();
DROP FUNCTION IF EXISTS pgraft_kv_get_stats();
DROP FUNCTION IF EXISTS pgraft_kv_compact();
DROP FUNCTION IF EXISTS pgraft_kv_reset();
DROP FUNCTION IF EXISTS pgraft_replicate_entry(text);
DROP FUNCTION IF EXISTS pgraft_kv_put_local(text, text);
DROP FUNCTION IF EXISTS pgraft_kv_delete_local(text);
DROP FUNCTION IF EXISTS pgraft_get_applied_index();
DROP FUNCTION IF EXISTS pgraft_record_applied_index(bigint);

-- 1.0 created three tables that pgraft never reads or writes.  2.0 does
-- not have them, so drop them (without CASCADE: anything of yours that
-- depends on them stops the upgrade).
DROP TABLE IF EXISTS pgraft.log_index_mapping;
DROP TABLE IF EXISTS pgraft.applied_entries;
DROP TABLE IF EXISTS pgraft.kv;

-- In 2.0 the pgraft schema is named in pgraft.control and created by
-- CREATE EXTENSION, so it is not a member of the extension.  1.0 created it
-- from its script, which made it one; release it so both paths agree.
ALTER EXTENSION pgraft DROP SCHEMA pgraft;

-- 1.0 was installed into whatever schema CREATE EXTENSION chose, usually
-- public, and recorded that as the extension's schema.  A fresh 2.0
-- install records pgraft, which is what pg_dump uses for WITH SCHEMA and
-- what @extschema@ resolves to.  The extension is not relocatable, so
-- ALTER EXTENSION SET SCHEMA is not available; record the schema directly,
-- along with the extension's dependency on it, as CREATE EXTENSION would.
UPDATE pg_catalog.pg_depend
   SET refobjid = 'pgraft'::regnamespace
 WHERE classid = 'pg_catalog.pg_extension'::regclass
   AND objid = (SELECT oid FROM pg_catalog.pg_extension WHERE extname = 'pgraft')
   AND refclassid = 'pg_catalog.pg_namespace'::regclass
   AND deptype = 'n';
UPDATE pg_catalog.pg_extension
   SET extnamespace = 'pgraft'::regnamespace
 WHERE extname = 'pgraft';

-- CREATE EXTENSION takes the comment from the control file, but an update
-- does not, so set the 2.0 one here.
COMMENT ON EXTENSION pgraft IS 'PostgreSQL extension with etcd-io/raft integration for distributed consensus';

-- ============================================================================
-- Core Raft Functions
-- ============================================================================

-- Every function below that takes arguments is declared STRICT: called with
-- a NULL argument it returns NULL without running, instead of handing a null
-- pointer to the C code.

-- Report whether the background worker has initialized raft on this node.
-- Raft is started only by the pgraft background worker; this function never
-- starts it and is kept for compatibility with earlier releases.
CREATE OR REPLACE FUNCTION pgraft.init()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_init';


-- Add a node to the cluster
CREATE OR REPLACE FUNCTION pgraft.add_node(node_id integer, address text, port integer)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_add_node';

-- Remove a node from the cluster
CREATE OR REPLACE FUNCTION pgraft.remove_node(node_id integer)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_remove_node';

-- Get cluster status as table with individual columns
CREATE OR REPLACE FUNCTION pgraft.get_cluster_status()
RETURNS TABLE(
    node_id integer,
    current_term bigint,
    leader_id bigint,
    state text,
    num_nodes integer,
    messages_processed bigint,
    heartbeats_sent bigint,
    elections_triggered bigint
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_cluster_status_table';

-- Get nodes information
CREATE OR REPLACE FUNCTION pgraft.get_nodes()
RETURNS TABLE(
    node_id integer,
    address text,
    port integer,
    is_leader boolean
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_nodes_table';

-- Get nodes directly from Raft cluster (works on replicas)
CREATE OR REPLACE FUNCTION pgraft.get_nodes_from_raft()
RETURNS text
LANGUAGE C
AS 'pgraft', 'pgraft_get_nodes_from_raft';

-- Check if current node is leader
CREATE OR REPLACE FUNCTION pgraft.is_leader()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_is_leader';

-- Get background worker state
CREATE OR REPLACE FUNCTION pgraft.get_worker_state()
RETURNS text
LANGUAGE C
AS 'pgraft', 'pgraft_get_worker_state';


-- Get version information
CREATE OR REPLACE FUNCTION pgraft.get_version()
RETURNS text
LANGUAGE C
AS 'pgraft', 'pgraft_get_version';

-- Test pgraft functionality
CREATE OR REPLACE FUNCTION pgraft.test()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_test';

-- Set debug mode
CREATE OR REPLACE FUNCTION pgraft.set_debug(enabled boolean)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_set_debug';

-- ============================================================================
-- Log Replication Functions
-- ============================================================================

-- Append log entry
CREATE OR REPLACE FUNCTION pgraft.log_append(term bigint, data text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_log_append';

-- Commit log entry
CREATE OR REPLACE FUNCTION pgraft.log_commit(index bigint)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_log_commit';

-- Apply log entry
CREATE OR REPLACE FUNCTION pgraft.log_apply(index bigint)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_log_apply';

-- Get log entry
CREATE OR REPLACE FUNCTION pgraft.log_get_entry(index bigint)
RETURNS text
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_log_get_entry_sql';

-- Get log statistics as table with individual columns
CREATE OR REPLACE FUNCTION pgraft.log_get_stats()
RETURNS TABLE(
    log_size bigint,
    last_index bigint,
    commit_index bigint,
    last_applied bigint,
    replicated bigint,
    committed bigint,
    applied bigint,
    errors bigint
)
LANGUAGE C
AS 'pgraft', 'pgraft_log_get_stats_table';

-- Get replication status as table with individual columns
CREATE OR REPLACE FUNCTION pgraft.log_get_replication_status()
RETURNS TABLE(
    log_size bigint,
    last_index bigint,
    commit_index bigint,
    last_applied bigint,
    replicated bigint,
    committed bigint,
    applied bigint,
    errors bigint
)
LANGUAGE C
AS 'pgraft', 'pgraft_log_get_replication_status_table';

-- Sync with leader
CREATE OR REPLACE FUNCTION pgraft.log_sync_with_leader()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_log_sync_with_leader_sql';

-- Get current leader ID
CREATE OR REPLACE FUNCTION pgraft.get_leader()
RETURNS bigint
LANGUAGE C
AS 'pgraft', 'pgraft_get_leader';

-- Get current term
CREATE OR REPLACE FUNCTION pgraft.get_term()
RETURNS bigint
LANGUAGE C
AS 'pgraft', 'pgraft_get_term';

-- Command queue inspection function
CREATE OR REPLACE FUNCTION pgraft.get_queue_status()
RETURNS TABLE(
    cmd_position integer,
    command_type integer,
    node_id integer,
    address text,
    port integer,
    log_data text
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_queue_status';

-- Commands waiting in the worker's queue (queued = true) and the commands it
-- processed most recently, with their outcome.  status is one of pending,
-- processing, proposed (handed to raft), applied (committed and applied on
-- this node) or failed.  key and client_id are set for kv_put and kv_delete.
CREATE OR REPLACE FUNCTION pgraft.get_command_status()
RETURNS TABLE(
    command_id bigint,
    command_type text,
    status text,
    queued boolean,
    node_id integer,
    key text,
    client_id text,
    error_message text
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_command_status_sql';

-- Health of the path that applies committed raft entries on this node.
-- Counters are since server start.  retry_index is the entry the worker is
-- retrying after a failure (NULL if none); no later entry is applied until it
-- succeeds.
CREATE OR REPLACE FUNCTION pgraft.get_apply_queue_stats(
    OUT queue_depth bigint,
    OUT queue_capacity integer,
    OUT entries_enqueued bigint,
    OUT entries_dequeued bigint,
    OUT dropped_queue_full bigint,
    OUT dropped_too_large bigint,
    OUT dropped_no_worker bigint,
    OUT entries_rejected bigint,
    OUT last_applied_index bigint,
    OUT retry_index bigint,
    OUT retry_attempts bigint,
    OUT command_queue_depth integer
)
RETURNS record
LANGUAGE C
AS 'pgraft', 'pgraft_get_apply_queue_stats';

-- ============================================================================
-- Key/Value Store Functions (etcd-like interface)
-- ============================================================================

-- PUT operation - store a key/value pair, replicated through raft.  Waits
-- for the write to be committed and applied on this node: returns true once
-- it has been, false if it failed, and NULL (with a WARNING) if it was not
-- confirmed within 10 seconds; see pgraft.command_status.
CREATE OR REPLACE FUNCTION pgraft.kv_put(key text, value text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_put_sql';

-- GET operation - retrieve value for a key
CREATE OR REPLACE FUNCTION pgraft.kv_get(key text)
RETURNS text
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_get_sql';

-- DELETE operation - delete a key, replicated through raft.  Returns like
-- pgraft.kv_put().
CREATE OR REPLACE FUNCTION pgraft.kv_delete(key text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_delete_sql';

-- EXISTS operation - check if key exists
CREATE OR REPLACE FUNCTION pgraft.kv_exists(key text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_exists_sql';

-- LIST_KEYS operation - list all keys as JSON array
CREATE OR REPLACE FUNCTION pgraft.kv_list_keys()
RETURNS text
LANGUAGE C
AS 'pgraft', 'pgraft_kv_list_keys_sql';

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
    deleted_entries integer
)
LANGUAGE C
AS 'pgraft', 'pgraft_kv_get_stats_table';

-- COMPACT operation - reclaim deleted entries left by older releases.  Does
-- not change the store's contents.
CREATE OR REPLACE FUNCTION pgraft.kv_compact()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_kv_compact_sql';

-- RESET operation - clear this node's copy of the store and its applied
-- index, so that raft re-applies its retained log.  Local only, and refused
-- while raft is running on this node.
CREATE OR REPLACE FUNCTION pgraft.kv_reset()
RETURNS boolean
LANGUAGE C
AS 'pgraft', 'pgraft_kv_reset_sql';

-- ============================================================================
-- Key/Value Store Views
-- ============================================================================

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
    CASE 
        WHEN s.num_entries = 0 THEN 'EMPTY'
        WHEN s.deleted_entries > s.active_entries THEN 'NEEDS_COMPACTION'
        ELSE 'HEALTHY'
    END as status
FROM pgraft.kv_get_stats() s;



-- Replicate a log entry via the Raft leader
CREATE OR REPLACE FUNCTION pgraft.replicate_entry(entry_data text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_replicate_entry_func';

-- Local KV operations: change only this node's store, bypassing raft.  For
-- offline repair only; refused while raft is running on this node.
CREATE OR REPLACE FUNCTION pgraft.kv_put_local(key text, value text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_put_local_func';

CREATE OR REPLACE FUNCTION pgraft.kv_delete_local(key text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_delete_local_func';

-- Applied index tracking functions
CREATE OR REPLACE FUNCTION pgraft.get_applied_index()
RETURNS bigint
LANGUAGE C
AS 'pgraft', 'pgraft_get_applied_index_func';

CREATE OR REPLACE FUNCTION pgraft.record_applied_index(index bigint)
RETURNS void
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_record_applied_index_func';

-- ============================================================================
-- Status Views
--
-- Every column is computed from the status functions above.  Where pgraft has
-- no way of knowing a value (another member's client URL, a database size it
-- does not keep), the column is NULL rather than a made-up value.
-- ============================================================================

-- Core cluster state for this node (reads from shared memory)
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

-- Background worker status view
CREATE OR REPLACE VIEW pgraft.worker_status AS
SELECT
    w.worker_state,
    (w.worker_state = 'RUNNING') AS is_running
FROM (SELECT pgraft.get_worker_state() AS worker_state) w;

-- Cluster overview view combining worker and node status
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

-- Node information view
CREATE OR REPLACE VIEW pgraft.nodes AS
SELECT
    n.node_id,
    n.address,
    n.port,
    n.is_leader,
    c.current_term,
    c.state
FROM pgraft.get_nodes() n
CROSS JOIN pgraft.get_cluster_status() c;

-- Log replication status view
CREATE OR REPLACE VIEW pgraft.log_status AS
SELECT
    NULLIF(c.node_id, 0) AS node_id,
    l.log_size,
    l.last_index,
    l.commit_index,
    l.last_applied,
    l.replicated,
    l.committed,
    l.applied,
    l.errors
FROM pgraft.log_get_stats() l
CROSS JOIN pgraft.get_cluster_status() c;

-- Command outcomes; see pgraft.get_command_status().
CREATE OR REPLACE VIEW pgraft.command_status AS
SELECT * FROM pgraft.get_command_status();

-- Apply path health; see pgraft.get_apply_queue_stats().
CREATE OR REPLACE VIEW pgraft.apply_queue_status AS
SELECT * FROM pgraft.get_apply_queue_stats();

-- ============================================================================
-- etcd-compatible Views
-- ============================================================================

-- View that matches 'etcdctl member list' output format.  A member's
-- reachability is "unavailable" when this node knows it is down and
-- "unknown" when this node cannot observe it.  Client URLs are known only for
-- this node.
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
    END AS "status"
FROM json_array_elements(pgraft.get_nodes_from_raft()::json) AS node
ORDER BY (node->>'id')::int;

-- Same information from the shared-memory node list (deprecated, kept for
-- compatibility)
CREATE OR REPLACE VIEW pgraft.member_list_legacy AS
SELECT
    n.node_id::text AS "memberID",
    n.address || ':' || n.port::text AS "peerURLs",
    CASE
        WHEN n.node_id = c.node_id
        THEN current_setting('pgraft.advertise_client_urls', true)
    END AS "clientURLs",
    CASE WHEN n.is_leader THEN 'leader' ELSE 'follower' END AS "status"
FROM pgraft.get_nodes() n
CROSS JOIN pgraft.get_cluster_status() c
ORDER BY n.node_id;

-- View that matches 'etcdctl endpoint status' output format, for this node.
-- pgraft does not track a database size or its own uptime.
CREATE OR REPLACE VIEW pgraft.endpoint_status AS
SELECT
    current_setting('pgraft.advertise_client_urls', true) AS "endpoint",
    CASE WHEN pgraft.is_leader() THEN 'true' ELSE 'false' END AS "isLeader",
    c.current_term::text AS "raftTerm",
    l.last_index::text AS "raftIndex",
    pgraft.get_applied_index()::text AS "raftAppliedIndex",
    NULL::text AS "dbSize",
    NULLIF(c.leader_id, 0)::text AS "leader",
    NULL::text AS "leaderIndex",
    NULL::text AS "uptime"
FROM pgraft.get_cluster_status() c
CROSS JOIN pgraft.log_get_stats() l;

-- View that matches 'etcdctl endpoint health' output format, for this node:
-- healthy when its worker is running and it knows a leader.
CREATE OR REPLACE VIEW pgraft.endpoint_health AS
SELECT
    current_setting('pgraft.advertise_client_urls', true) AS "endpoint",
    CASE
        WHEN pgraft.get_worker_state() = 'RUNNING' AND pgraft.get_leader() > 0
        THEN 'true' ELSE 'false'
    END AS "health",
    NULL::text AS "took";

-- View that provides etcd-style cluster information
CREATE OR REPLACE VIEW pgraft.cluster_info AS
SELECT
    current_setting('pgraft.initial_cluster_token', true) AS "clusterID",
    cs.num_nodes::text AS "memberCount",
    NULLIF(cs.leader_id, 0)::text AS "leader",
    cs.current_term::text AS "raftTerm",
    l.last_index::text AS "raftIndex",
    pgraft.get_applied_index()::text AS "raftAppliedIndex"
FROM pgraft.get_cluster_status() cs
CROSS JOIN pgraft.log_get_stats() l;

-- View that matches etcd cluster member details
CREATE OR REPLACE VIEW pgraft.member_details AS
SELECT
    m."memberID" AS "ID",
    (node->>'name')::text AS "Name",
    m."peerURLs" AS "PeerURLs",
    m."clientURLs" AS "ClientURLs",
    CASE WHEN m.status = 'leader' THEN 'true' ELSE 'false' END AS "IsLeader",
    'false'::text AS "IsLearner"
FROM pgraft.member_list m
JOIN json_array_elements(pgraft.get_nodes_from_raft()::json) AS node
  ON (node->>'id')::text = m."memberID"
ORDER BY m."memberID"::int;

-- ---------------------------------------------------------------------------
-- Privileges
--
-- PostgreSQL grants EXECUTE on a new function to PUBLIC by default, which left
-- every one of these callable by any logged-in role: cluster membership could
-- be rewritten with pgraft.remove_node(), arbitrary payloads pushed into the
-- replicated log with pgraft.replicate_entry(), and the key/value store
-- rewritten at will.  Revoke the lot, then grant back only the read-only
-- introspection functions.
-- ---------------------------------------------------------------------------

REVOKE ALL ON FUNCTION pgraft.init() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.add_node(integer, text, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.remove_node(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.set_debug(boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.test() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_append(bigint, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_commit(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_apply(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_sync_with_leader() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.replicate_entry(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_put(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_delete(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_put_local(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_delete_local(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_compact() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_reset() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.record_applied_index(bigint) FROM PUBLIC;

-- Read-only introspection: revoke the default grant, then hand it back
-- explicitly so the intent is recorded rather than inherited.
REVOKE ALL ON FUNCTION pgraft.get_cluster_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_nodes() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_nodes_from_raft() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.is_leader() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_worker_state() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_version() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_leader() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_term() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_queue_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_command_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_apply_queue_stats() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_applied_index() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_get_entry(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_get_stats() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.log_get_replication_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_get(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_exists(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_list_keys() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_get_stats() FROM PUBLIC;

GRANT EXECUTE ON FUNCTION pgraft.get_cluster_status() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_nodes() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_nodes_from_raft() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.is_leader() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_worker_state() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_version() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_leader() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_term() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_queue_status() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_command_status() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_apply_queue_stats() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_applied_index() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.log_get_entry(bigint) TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.log_get_stats() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.log_get_replication_status() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_get(text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_exists(text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_list_keys() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_get_stats() TO PUBLIC;

-- The schema itself must be usable for any of the grants below to matter.
-- CREATE EXTENSION creates it from the control file with no privileges for
-- PUBLIC, so without this an ordinary role could reach nothing in it.
GRANT USAGE ON SCHEMA pgraft TO PUBLIC;

-- Every view is readable by everyone.  The views only call the functions
-- granted above, so this exposes nothing those functions do not.
GRANT SELECT ON pgraft.kv_store_status TO PUBLIC;
GRANT SELECT ON pgraft.cluster_state TO PUBLIC;
GRANT SELECT ON pgraft.worker_status TO PUBLIC;
GRANT SELECT ON pgraft.cluster_overview TO PUBLIC;
GRANT SELECT ON pgraft.nodes TO PUBLIC;
GRANT SELECT ON pgraft.log_status TO PUBLIC;
GRANT SELECT ON pgraft.member_list TO PUBLIC;
GRANT SELECT ON pgraft.member_list_legacy TO PUBLIC;
GRANT SELECT ON pgraft.endpoint_status TO PUBLIC;
GRANT SELECT ON pgraft.endpoint_health TO PUBLIC;
GRANT SELECT ON pgraft.cluster_info TO PUBLIC;
GRANT SELECT ON pgraft.member_details TO PUBLIC;
GRANT SELECT ON pgraft.command_status TO PUBLIC;
GRANT SELECT ON pgraft.apply_queue_status TO PUBLIC;

