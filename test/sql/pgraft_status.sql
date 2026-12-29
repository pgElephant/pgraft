--
-- The status functions and views on a healthy single-node cluster: what they
-- report, and that those that report the same fact agree.
--
-- Wait for the node to be leader and for the worker, which refreshes shared
-- memory and the state file about twice a second, to have published it.
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.is_leader()
              AND (SELECT count(*) FROM pgraft.get_nodes()
                    WHERE match_index IS NOT NULL) = 1
              AND (SELECT count(*) FROM pgraft.member_list
                    WHERE "status" = 'leader') = 1;
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT pgraft.is_leader() THEN
        RAISE EXCEPTION 'the node did not become leader';
    END IF;
END
$$;
SELECT pgraft.init() AS init,
       pgraft.is_leader() AS is_leader,
       pgraft.get_worker_state() AS worker_state;
SELECT node_id > 0 AS has_id, leader_id = node_id AS leads,
       current_term > 0 AS has_term, state, num_nodes
  FROM pgraft.get_cluster_status();
SELECT pgraft.get_leader() = leader_id AS leader,
       pgraft.get_term() = current_term AS term
  FROM pgraft.get_cluster_status();
-- The one member is this node, at the address pgraft.initial_cluster gives.
SELECT n.node_id = c.node_id AS self, n.is_leader, n.role,
       n.match_index > 0 AS has_progress,
       strpos(current_setting('pgraft.initial_cluster'),
              '//' || n.address || ':' || n.port) > 0 AS configured_address
  FROM pgraft.get_nodes() n, pgraft.get_cluster_status() c;
SELECT v.node_id = n.node_id AS node_id, v.address = n.address AS address,
       v.port = n.port AS port, v.is_leader = n.is_leader AS is_leader,
       v.role = n.role AS role, v.current_term = pgraft.get_term() AS term,
       v.state
  FROM pgraft.nodes v, pgraft.get_nodes() n;
-- The list from the state file has the same member, and its name.
SELECT string_agg(k, ',' ORDER BY k) AS fields
  FROM json_array_elements(pgraft.get_nodes_from_raft()::json) AS node,
       json_object_keys(node) AS k;
SELECT (node->>'id')::int = n.node_id AS id,
       node->>'address' = n.address || ':' || n.port AS address,
       node->>'name' = current_setting('pgraft.name') AS name,
       node->>'role' AS role, node->>'active' AS active,
       (node->>'match')::bigint > 0 AS has_progress
  FROM json_array_elements(pgraft.get_nodes_from_raft()::json) AS node,
       pgraft.get_nodes() n;
-- The views built on the cluster status.
SELECT s.node_id = c.node_id AS node_id, s.leader_id = c.leader_id AS leader_id,
       s.current_term = c.current_term AS term, s.state = c.state AS state,
       s.num_nodes = c.num_nodes AS num_nodes,
       s.address = n.address AND s.port = n.port AS address,
       s.worker_status, s.initialized, s.is_leader
  FROM pgraft.cluster_state s, pgraft.get_cluster_status() c, pgraft.get_nodes() n;
SELECT o.worker_state, o.state, o.is_leader, o.num_nodes,
       o.leader_id = s.leader_id AS leader_id, o.current_term = s.current_term AS term
  FROM pgraft.cluster_overview o, pgraft.cluster_state s;
SELECT * FROM pgraft.worker_status;
-- The views in the shape of etcdctl.
SELECT "memberID" = pgraft.get_leader()::text AS id,
       "clientURLs" = current_setting('pgraft.advertise_client_urls') AS client_urls,
       "status", "isLearner"
  FROM pgraft.member_list;
SELECT l."memberID" = m."memberID" AS id, l."peerURLs" = m."peerURLs" AS peer_urls,
       l."clientURLs" = m."clientURLs" AS client_urls, l."status" = m."status" AS status,
       l."isLearner" = m."isLearner" AS learner
  FROM pgraft.member_list_legacy l, pgraft.member_list m;
SELECT d."ID" = m."memberID" AS id, d."Name" = current_setting('pgraft.name') AS name,
       d."PeerURLs" = m."peerURLs" AS peer_urls,
       d."ClientURLs" = m."clientURLs" AS client_urls,
       d."IsLeader", d."IsLearner"
  FROM pgraft.member_details d, pgraft.member_list m;
-- The applied index is recorded just after the write is reported as applied,
-- so give it a moment to agree with the store's.
SELECT coalesce(max(command_id), 0) AS cmd0 FROM pgraft.command_status \gset
SELECT pgraft.kv_put('regress_status', 'value') AS put;
DO $$
DECLARE
    agree boolean := false;
BEGIN
    FOR i IN 1..100 LOOP
        SELECT pgraft.get_applied_index() = last_applied_index INTO agree
          FROM pgraft.kv_get_stats();
        EXIT WHEN agree;
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT agree THEN
        RAISE EXCEPTION 'the applied index differs from the store''s';
    END IF;
END
$$;
SELECT e."endpoint" = current_setting('pgraft.advertise_client_urls') AS endpoint,
       e."isLeader", e."raftTerm" = pgraft.get_term()::text AS term,
       e."raftAppliedIndex" = pgraft.get_applied_index()::text AS applied,
       e."leader" = pgraft.get_leader()::text AS leader
  FROM pgraft.endpoint_status e;
SELECT "endpoint" = current_setting('pgraft.advertise_client_urls') AS endpoint,
       "health"
  FROM pgraft.endpoint_health;
SELECT i."memberCount", i."leader" = e."leader" AS leader,
       i."raftTerm" = e."raftTerm" AS term,
       i."raftAppliedIndex" = e."raftAppliedIndex" AS applied
  FROM pgraft.cluster_info i, pgraft.endpoint_status e;
-- Nothing is waiting, dropped, rejected or retried on an idle healthy node.
SELECT queue_depth, entries_enqueued > 0 AS enqueued,
       entries_enqueued = entries_dequeued AS drained,
       dropped_queue_full + dropped_too_large + dropped_no_worker AS dropped,
       entries_rejected, last_applied_index = pgraft.get_applied_index() AS applied,
       retry_index, retry_attempts, command_queue_depth
  FROM pgraft.get_apply_queue_stats();
SELECT v::text = f::text AS same
  FROM pgraft.apply_queue_status v, pgraft.get_apply_queue_stats() f;
-- Each write leaves its outcome behind, to be found by its client ID.
SELECT pgraft.kv_delete('regress_status') AS deleted;
SELECT command_type, status, queued, node_id, key,
       client_id LIKE format('pg\_%s\_%%', pg_backend_pid()) AS own_client_id,
       error_message
  FROM pgraft.command_status
 WHERE command_id > :cmd0
 ORDER BY command_id;
SELECT count(*) = count(DISTINCT command_id) AS distinct_ids,
       count(*) <= 100 AS bounded,
       count(*) = (SELECT count(*) FROM pgraft.get_command_status()) AS same_as_function
  FROM pgraft.command_status;
-- None of these commands is waiting any more.
SELECT count(*) AS waiting FROM pgraft.get_queue_status();
-- The counters of the key/value store, and the view on them.
CREATE TEMP TABLE kv_before AS SELECT * FROM pgraft.kv_get_stats();
SELECT pgraft.kv_put('regress_status', 'value') AS put;
SELECT pgraft.kv_put('regress_status', 'v2') AS put;
SELECT pgraft.kv_get('regress_status') AS value;
SELECT value FROM pgraft.kv_get_entry('regress_status');
-- One key of 14 bytes with a value of 2, and 64 bytes on top for each key.
SELECT s.num_entries - b.num_entries AS entries,
       s.active_entries = s.num_entries AS all_active, s.deleted_entries,
       s.total_bytes - b.total_bytes AS bytes,
       s.puts - b.puts AS puts, s.gets - b.gets AS gets, s.deletes - b.deletes AS deletes,
       s.last_applied_index > b.last_applied_index AS applied
  FROM pgraft.kv_get_stats() s, kv_before b;
SELECT v.status,
       (v.num_entries, v.active_entries, v.deleted_entries, v.total_operations)
       = (s.num_entries, s.active_entries, s.deleted_entries, s.total_operations) AS entries,
       (v.puts, v.gets, v.deletes) = (s.puts, s.gets, s.deletes) AS operations,
       (v.last_applied_index, v.total_bytes)
       = (s.last_applied_index, s.total_bytes) AS size
  FROM pgraft.kv_store_status v, pgraft.kv_get_stats() s;
SELECT pgraft.kv_delete('regress_status') AS deleted;
SELECT s.num_entries - b.num_entries AS entries, s.total_bytes - b.total_bytes AS bytes,
       s.deletes - b.deletes AS deletes,
       s.total_operations - b.total_operations AS operations,
       s.total_operations = s.puts + s.gets + s.deletes AS adds_up
  FROM pgraft.kv_get_stats() s, kv_before b;
SELECT status = CASE WHEN num_entries = 0 THEN 'EMPTY' ELSE 'HEALTHY' END AS status
  FROM pgraft.kv_store_status;
DROP TABLE kv_before;
-- A single node has no peers, and its cumulative counters are never negative.
SELECT count(*) AS peers FROM pgraft.get_peer_stats();
SELECT least(proposals, proposals_failed, entries_committed, entries_applied,
             leader_changes, elections, snapshots_sent, snapshots_received,
             peer_send_failures, commits_timed) >= 0 AS counters,
       commit_time >= 0 AND apply_time >= 0 AS times,
       stats_reset <= clock_timestamp() AS reset_time
  FROM pgraft.get_stats();
-- Functions that change only this node's store are refused while raft runs.
SELECT pgraft.kv_put_local('regress_status', 'v');
SELECT pgraft.kv_delete_local('regress_status');
SELECT pgraft.kv_reset();
SELECT pgraft.kv_exists('regress_status') AS written;
-- An election made this node the leader.  It counts the messages it exchanges
-- with other members, heartbeats among them, and has nobody to send any to.
SELECT elections_triggered > 0 AS elections, messages_processed AS messages,
       heartbeats_sent AS heartbeats
  FROM pgraft.get_cluster_status();

-- The leader raises the cluster version once every member supports a higher
-- one.  A node by itself does so right after it has given the cluster its ID.
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.get_cluster_version() > 1;
        PERFORM pg_sleep(0.1);
    END LOOP;
END
$$;
SELECT pgraft.get_cluster_version() > 1 AS raised;
