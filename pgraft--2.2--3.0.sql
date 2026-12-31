/*
 * pgraft--2.2--3.0.sql
 *
 * Upgrade from pgraft 2.2 to 3.0.  The SQL objects of 2.2 are those of 2.0.
 * 3.0 is in development; changes to the SQL objects are added here as they
 * are made.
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
    OUT is_learner boolean,
    OUT oldest_version integer,
    OUT latest_version integer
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

-- Revisions and conditional writes.
--
-- The store has a revision, which starts at 1 and grows by one with every
-- write that changes the store.  Each key has the revision that created it
-- (create_revision), the revision that last changed it (mod_revision) and
-- the number of writes to it since it was created (version).  They are the
-- same on every node, and have the meaning etcd gives them.

-- GET ENTRY operation - read a key with its revisions.  Always one row:
-- revision is the store revision the read saw, and the other columns are
-- NULL if the key does not exist.
CREATE OR REPLACE FUNCTION pgraft.kv_get_entry(
    key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_get_entry_sql';

-- REVISION operation - the store revision
CREATE OR REPLACE FUNCTION pgraft.kv_revision()
RETURNS bigint
LANGUAGE C
AS 'pgraft', 'pgraft_kv_revision_sql';

-- PUT IF operation - store a value only if the key's mod_revision is
-- expected_revision; 0 means the key must not exist.  One raft entry.
-- succeeded says whether the value was stored, revision is the store
-- revision afterwards.  Both are NULL (with a WARNING) if the outcome was
-- not confirmed within pgraft.write_timeout.
CREATE OR REPLACE FUNCTION pgraft.kv_put_if(
    key text,
    value text,
    expected_revision bigint,
    OUT succeeded boolean,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_put_if_sql';

-- DELETE IF operation - delete a key only if its mod_revision is
-- expected_revision.  Returns like pgraft.kv_put_if().
CREATE OR REPLACE FUNCTION pgraft.kv_delete_if(
    key text,
    expected_revision bigint,
    OUT succeeded boolean,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_delete_if_sql';

-- TXN operation - a transaction: {"compare": [...], "success": [...],
-- "failure": [...]}.  If every compare holds the operations in "success"
-- are applied, otherwise those in "failure"; all of it is one raft entry.
-- Returns {"succeeded": ..., "revision": ..., "responses": [...]}, or NULL
-- (with a WARNING) if the outcome was not confirmed within
-- pgraft.write_timeout.
CREATE OR REPLACE FUNCTION pgraft.kv_txn(txn jsonb)
RETURNS jsonb
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_txn_sql';

REVOKE ALL ON FUNCTION pgraft.kv_put_if(text, text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_delete_if(text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_txn(jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_get_entry(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_revision() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_revision() TO PUBLIC;

-- Consistent reads.
--
-- With consistent => true a read returns the latest committed state of the
-- cluster, on whichever node it runs: it gets the leader's commit index,
-- confirmed by a majority of the voting members, and waits until this node
-- has applied the log up to it.  It raises an error if that cannot be done
-- within pgraft.write_timeout.  With false these are the functions of the
-- same name without the argument, which return what this node has applied.
CREATE OR REPLACE FUNCTION pgraft.kv_get(key text, consistent boolean)
RETURNS text
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_get_sql';

CREATE OR REPLACE FUNCTION pgraft.kv_exists(key text, consistent boolean)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_exists_sql';

CREATE OR REPLACE FUNCTION pgraft.kv_list_keys(consistent boolean)
RETURNS text
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_list_keys_sql';

CREATE OR REPLACE FUNCTION pgraft.kv_get_entry(
    key text,
    consistent boolean,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_get_entry_sql';

CREATE OR REPLACE FUNCTION pgraft.kv_revision(consistent boolean)
RETURNS bigint
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_revision_sql';

REVOKE ALL ON FUNCTION pgraft.kv_get(text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_exists(text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_list_keys(boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_get_entry(text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_revision(boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_revision(boolean) TO PUBLIC;

-- Range operations.
--
-- A range is every key from start_key up to, but not including, end_key, in
-- byte order; an empty start_key or end_key leaves that end open.  A prefix
-- is the range of the keys that start with it.  Each read is taken from one
-- state of the store on this node.

-- RANGE operation - read the keys of a range, in byte order, one row each.
-- max_keys limits the number of rows (0: no limit), keys_only leaves value
-- NULL, and start_after skips the keys up to and including the one given,
-- to read the next page.  at_revision is the store revision to read at (0:
-- the current one), which may be a past one that the history reaches back
-- to.  On every row, count is the number of keys in the range from
-- start_after on, whatever max_keys says, more says whether max_keys left
-- some of them out, and revision is the store revision of the read.
CREATE OR REPLACE FUNCTION pgraft.kv_range(
    start_key text,
    end_key text,
    max_keys bigint DEFAULT 0,
    keys_only boolean DEFAULT false,
    start_after text DEFAULT '',
    at_revision bigint DEFAULT 0,
    consistent boolean DEFAULT false,
    OUT key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT more boolean,
    OUT count bigint,
    OUT revision bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_range_sql';

-- GET PREFIX operation - the same for the keys that start with prefix
CREATE OR REPLACE FUNCTION pgraft.kv_get_prefix(
    prefix text,
    max_keys bigint DEFAULT 0,
    keys_only boolean DEFAULT false,
    start_after text DEFAULT '',
    at_revision bigint DEFAULT 0,
    consistent boolean DEFAULT false,
    OUT key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT more boolean,
    OUT count bigint,
    OUT revision bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_get_prefix_sql';

-- COUNT operations - the number of keys in a range, without reading them,
-- and the store revision of the read.  Always one row.
CREATE OR REPLACE FUNCTION pgraft.kv_count_range(
    start_key text,
    end_key text,
    at_revision bigint DEFAULT 0,
    consistent boolean DEFAULT false,
    OUT count bigint,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_count_range_sql';

CREATE OR REPLACE FUNCTION pgraft.kv_count_prefix(
    prefix text,
    at_revision bigint DEFAULT 0,
    consistent boolean DEFAULT false,
    OUT count bigint,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_count_prefix_sql';

-- DELETE PREFIX operation - delete every key that starts with prefix, as
-- one raft entry and one store revision.  deleted is the number of keys
-- deleted, revision the store revision afterwards.  Both are NULL (with a
-- WARNING) if the outcome was not confirmed within pgraft.write_timeout.
CREATE OR REPLACE FUNCTION pgraft.kv_delete_prefix(
    prefix text,
    OUT deleted bigint,
    OUT revision bigint)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_delete_prefix_sql';

REVOKE ALL ON FUNCTION pgraft.kv_delete_prefix(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_range(text, text, bigint, boolean, text, bigint, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_get_prefix(text, bigint, boolean, text, bigint, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_count_range(text, text, bigint, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_count_prefix(text, bigint, boolean) FROM PUBLIC;

-- Watches.
--
-- The store keeps a history of its recent changes, the same on every node.
-- A watch function returns the changes to a key, a range or a prefix that
-- were made after after_revision, one row each, in revision order: pass the
-- revision of a read, or the last one seen, and nothing is missed or
-- repeated, on whichever node it runs.

-- WATCH operation - the changes of one key.  type is "put" or "delete"; a
-- delete has no value, and 0 for create_revision and version.  prev_value
-- and prev_revision are the key's value and mod_revision before the change,
-- NULL and 0 if it did not exist.  max_events limits the rows (0: no limit)
-- but never splits a revision.  wait_ms is how long to wait for the first
-- change if there is none yet (0: do not wait, -1: no limit).  With
-- progress a last row of type "progress" gives the revision up to which
-- everything has been returned.  It is an error (SQLSTATE PR001) if changes
-- after after_revision are no longer kept.
CREATE OR REPLACE FUNCTION pgraft.kv_watch(
    watch_key text,
    after_revision bigint,
    max_events bigint DEFAULT 0,
    wait_ms integer DEFAULT 0,
    progress boolean DEFAULT false,
    OUT revision bigint,
    OUT type text,
    OUT key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT prev_value text,
    OUT prev_revision bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_watch_sql';

-- The same for the keys from start_key up to, but not including, end_key
CREATE OR REPLACE FUNCTION pgraft.kv_watch_range(
    start_key text,
    end_key text,
    after_revision bigint,
    max_events bigint DEFAULT 0,
    wait_ms integer DEFAULT 0,
    progress boolean DEFAULT false,
    OUT revision bigint,
    OUT type text,
    OUT key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT prev_value text,
    OUT prev_revision bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_watch_range_sql';

-- The same for the keys that start with prefix
CREATE OR REPLACE FUNCTION pgraft.kv_watch_prefix(
    prefix text,
    after_revision bigint,
    max_events bigint DEFAULT 0,
    wait_ms integer DEFAULT 0,
    progress boolean DEFAULT false,
    OUT revision bigint,
    OUT type text,
    OUT key text,
    OUT value text,
    OUT create_revision bigint,
    OUT mod_revision bigint,
    OUT version bigint,
    OUT prev_value text,
    OUT prev_revision bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_watch_prefix_sql';

-- HISTORY operation - what this node's history holds: every change from
-- oldest_revision on, up to the store revision.  Always one row.
CREATE OR REPLACE FUNCTION pgraft.kv_history(
    OUT oldest_revision bigint,
    OUT revision bigint,
    OUT num_events bigint,
    OUT total_bytes bigint)
RETURNS record
LANGUAGE C
AS 'pgraft', 'pgraft_kv_history_sql';

-- COMPACT operation - drop the changes before revision from the history of
-- every node, as one raft entry.  NULL (with a WARNING) if the outcome was
-- not confirmed within pgraft.write_timeout.
CREATE OR REPLACE FUNCTION pgraft.kv_compact(revision bigint)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_compact_revision_sql';

REVOKE ALL ON FUNCTION pgraft.kv_compact(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_watch(text, bigint, bigint, integer, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_watch_range(text, text, bigint, bigint, integer, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_watch_prefix(text, bigint, bigint, integer, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_history() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.kv_history() TO PUBLIC;

-- ============================================================================
-- LEASES
-- ============================================================================
-- A lease is granted for a time to live, in seconds.  Unless it is kept
-- alive, it expires when that is over, and the keys attached to it are
-- deleted on every node.  Granting, keeping alive and revoking a lease work
-- on the leader only.

-- LEASE GRANT operation - returns the ID of the lease, chosen at random if
-- lease_id is 0.  A time to live below one and a half election timeouts is
-- raised to that.  Raises an ERROR if the lease was not granted.
CREATE OR REPLACE FUNCTION pgraft.lease_grant(ttl bigint, lease_id bigint DEFAULT 0)
RETURNS bigint
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_lease_grant_sql';

-- LEASE KEEPALIVE operation - start the lease's time to live again.  Returns
-- the time to live, or 0 if the lease does not exist or has expired.  Raises
-- an ERROR if a majority of the voting members did not confirm it.
CREATE OR REPLACE FUNCTION pgraft.lease_keepalive(lease_id bigint)
RETURNS bigint
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_lease_keepalive_sql';

-- LEASE REVOKE operation - end the lease and delete the keys attached to it.
-- Returns false, with a WARNING, if there is no such lease, and NULL if the
-- outcome was not confirmed within pgraft.write_timeout.
CREATE OR REPLACE FUNCTION pgraft.lease_revoke(lease_id bigint)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_lease_revoke_sql';

-- LEASE TIME TO LIVE operation - the time to live a lease was granted, the
-- whole seconds left of it and the keys attached to it.  remaining_ttl is
-- NULL on a node that is not the leader; everything is NULL if this node has
-- no such lease.
CREATE OR REPLACE FUNCTION pgraft.lease_time_to_live(
    lease_id bigint,
    OUT granted_ttl bigint,
    OUT remaining_ttl bigint,
    OUT keys text[])
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_lease_time_to_live_sql';

-- LEASE LIST operation - the leases this node has, with the number of keys
-- attached to each.
CREATE OR REPLACE FUNCTION pgraft.lease_list(
    OUT lease_id bigint,
    OUT granted_ttl bigint,
    OUT keys bigint)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_lease_list_sql';

-- PUT operation with a lease - store a key/value pair and attach the key to
-- a lease.  With 0 the key is attached to none, as with kv_put(key, value).
-- Returns false, with a WARNING, if there is no such lease.
CREATE OR REPLACE FUNCTION pgraft.kv_put(key text, value text, lease_id bigint)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_kv_put_sql';

REVOKE ALL ON FUNCTION pgraft.lease_grant(bigint, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.lease_keepalive(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.lease_revoke(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_put(text, text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.lease_time_to_live(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.lease_list() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.lease_list() TO PUBLIC;

-- ============================================================================
-- SNAPSHOT FILES
-- ============================================================================
-- EXPORT operation - write this node's store, with its revisions, leases and
-- history, to a new file on the server.  Writes go on meanwhile.  With
-- consistent the file has every write committed anywhere in the cluster before
-- the call.  An existing file is never replaced.  The caller also needs the
-- privileges of pg_write_server_files.  A new cluster can be started from the
-- file; see pgraft.initial_snapshot.
CREATE OR REPLACE FUNCTION pgraft.snapshot_export(
    path text,
    consistent boolean DEFAULT false,
    OUT revision bigint,
    OUT keys bigint,
    OUT leases bigint,
    OUT bytes bigint,
    OUT checksum text)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_snapshot_export_sql';

-- VERIFY operation - read such a file from end to end and show what is in it.
-- Raises an error if it is not a valid snapshot.  The caller also needs the
-- privileges of pg_read_server_files.
CREATE OR REPLACE FUNCTION pgraft.snapshot_verify(
    path text,
    OUT format_version integer,
    OUT created_at timestamp with time zone,
    OUT cluster_id bigint,
    OUT applied_index bigint,
    OUT revision bigint,
    OUT oldest_revision bigint,
    OUT keys bigint,
    OUT leases bigint,
    OUT events bigint,
    OUT bytes bigint,
    OUT checksum text)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_snapshot_verify_sql';

REVOKE ALL ON FUNCTION pgraft.snapshot_export(text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.snapshot_verify(text) FROM PUBLIC;

-- ============================================================================
-- CLIENT USERS AND ROLES
-- ============================================================================
-- The users and roles of clients of the etcd API, which have nothing to do
-- with the roles of PostgreSQL.  They are part of the replicated store, and a
-- change takes effect on a member as soon as the member has applied it.  Only
-- the leader accepts changes.  A change that is refused raises an ERROR.

-- Have every member check its clients against the users and roles.  Needs a
-- user root that has the role root.
CREATE OR REPLACE FUNCTION pgraft.auth_enable()
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_enable_sql';

-- Go back to the password and access files of each member.
CREATE OR REPLACE FUNCTION pgraft.auth_disable()
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_disable_sql';

-- What this node has.  revision counts the changes.
CREATE OR REPLACE FUNCTION pgraft.auth_status(
    OUT enabled boolean,
    OUT revision bigint,
    OUT users integer,
    OUT roles integer)
RETURNS record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_status_sql';

-- Add a user without a password, who can only use a certificate.
CREATE OR REPLACE FUNCTION pgraft.auth_user_add(name text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_add_sql';

-- Add a user with a password, given in clear text or hashed.
CREATE OR REPLACE FUNCTION pgraft.auth_user_add(name text, password text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_add_sql';

-- Change a password, which ends the user's tokens, watches and keepalives.
CREATE OR REPLACE FUNCTION pgraft.auth_user_password(name text, password text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_password_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_user_delete(name text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_delete_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_user_grant(name text, role text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_grant_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_user_revoke(name text, role text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_revoke_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_user_list(
    OUT name text,
    OUT has_password boolean,
    OUT roles text[])
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_user_list_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_role_add(role text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_add_sql';

-- Delete a role, also from the users that have it.
CREATE OR REPLACE FUNCTION pgraft.auth_role_delete(role text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_delete_sql';

-- Let a role read, write or readwrite a key or, with prefix, every key that
-- starts with it.
CREATE OR REPLACE FUNCTION pgraft.auth_role_grant(
    role text,
    permission text,
    key text,
    prefix boolean DEFAULT false)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_grant_sql';

-- The same for the keys from key on and before range_end.
CREATE OR REPLACE FUNCTION pgraft.auth_role_grant(
    role text,
    permission text,
    key text,
    range_end text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_grant_range_sql';

-- Take away the permission for exactly the same keys.
CREATE OR REPLACE FUNCTION pgraft.auth_role_revoke(
    role text,
    key text,
    prefix boolean DEFAULT false)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_revoke_sql';

CREATE OR REPLACE FUNCTION pgraft.auth_role_revoke(
    role text,
    key text,
    range_end text)
RETURNS boolean
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_revoke_range_sql';

-- One row for each permission, and one for a role that has none.  range_end
-- is NULL for a single key, and with open_end, which stands for every key
-- from key on.
CREATE OR REPLACE FUNCTION pgraft.auth_role_list(
    OUT role text,
    OUT permission text,
    OUT key text,
    OUT range_end text,
    OUT open_end boolean)
RETURNS SETOF record
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_auth_role_list_sql';

REVOKE ALL ON FUNCTION pgraft.auth_enable() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_disable() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_add(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_add(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_password(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_delete(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_grant(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_revoke(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_user_list() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_add(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_delete(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_grant(text, text, text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_grant(text, text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_revoke(text, text, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_revoke(text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.auth_role_list() FROM PUBLIC;

-- ---------------------------------------------------------------------------
-- Removed functions
--
-- test(), set_debug() and replicate_entry() called into the raft layer, which
-- only the background worker loads, so they never did anything in a session.
-- pgraft.log_level replaces set_debug().  record_applied_index() overwrote a
-- position that the worker keeps.
-- ---------------------------------------------------------------------------
DROP FUNCTION pgraft.test();
DROP FUNCTION pgraft.set_debug(boolean);
DROP FUNCTION pgraft.replicate_entry(text);
DROP FUNCTION pgraft.record_applied_index(bigint);

-- The log_*() functions worked on a log in the memory of one node, which raft
-- does not use.  The rows of the command queue lose the column that only
-- log_append() filled.
DROP VIEW pgraft.log_status;
DROP FUNCTION pgraft.log_append(bigint, text);
DROP FUNCTION pgraft.log_commit(bigint);
DROP FUNCTION pgraft.log_apply(bigint);
DROP FUNCTION pgraft.log_get_entry(bigint);
DROP FUNCTION pgraft.log_get_stats();
DROP FUNCTION pgraft.log_get_replication_status();
DROP FUNCTION pgraft.log_sync_with_leader();

DROP FUNCTION pgraft.get_queue_status();
CREATE FUNCTION pgraft.get_queue_status()
RETURNS TABLE(
    cmd_position integer,
    command_type integer,
    node_id integer,
    address text,
    port integer
)
LANGUAGE C
AS 'pgraft', 'pgraft_get_queue_status';

REVOKE ALL ON FUNCTION pgraft.get_queue_status() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_queue_status() TO PUBLIC;

-- ---------------------------------------------------------------------------
-- Reading keys and values needs a grant.  2.0 granted these to PUBLIC; grants
-- to roles by name stay as they are.
-- ---------------------------------------------------------------------------
REVOKE ALL ON FUNCTION pgraft.kv_get(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_exists(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.kv_list_keys() FROM PUBLIC;

-- The ID of the cluster: a random number the cluster gave itself, the same on
-- every member.  NULL until the first leader has announced it.
CREATE OR REPLACE FUNCTION pgraft.get_cluster_id()
RETURNS bigint
LANGUAGE C
AS 'pgraft', 'pgraft_get_cluster_id';

-- The cluster version this node knows of.  It decides which features may be
-- used, and goes up once every member supports a higher one.
CREATE FUNCTION pgraft.get_cluster_version()
RETURNS integer
LANGUAGE C
AS 'pgraft', 'pgraft_get_cluster_version';

REVOKE ALL ON FUNCTION pgraft.get_cluster_id() FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.get_cluster_version() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_cluster_id() TO PUBLIC;
GRANT EXECUTE ON FUNCTION pgraft.get_cluster_version() TO PUBLIC;

-- "clusterID" was pgraft.initial_cluster_token, the secret with which the
-- members authenticate each other.
CREATE OR REPLACE VIEW pgraft.cluster_info AS
SELECT
    pgraft.get_cluster_id()::text AS "clusterID",
    cs.num_nodes::text AS "memberCount",
    NULLIF(cs.leader_id, 0)::text AS "leader",
    cs.current_term::text AS "raftTerm",
    NULL::text AS "raftIndex",
    pgraft.get_applied_index()::text AS "raftAppliedIndex"
FROM pgraft.get_cluster_status() cs;
