--
-- Membership functions on a single-node cluster: the arguments they refuse,
-- repeated and pointless calls, and a learner that never answers, which must
-- not get in the way of commits.
--
-- wait_members() waits until every source lists exactly that many members;
-- the worker refreshes them about twice a second.
CREATE FUNCTION pg_temp.wait_members(expected int) RETURNS boolean
LANGUAGE plpgsql AS $$
BEGIN
    FOR i IN 1..300 LOOP
        IF (SELECT count(*) FROM pgraft.get_nodes()) = expected
           AND (SELECT num_nodes FROM pgraft.get_cluster_status()) = expected
           AND (SELECT count(*) FROM pgraft.member_list) = expected
           AND (SELECT count(*) FROM pgraft.peer_stats) = expected - 1 THEN
            RETURN true;
        END IF;
        PERFORM pg_sleep(0.1);
    END LOOP;
    RETURN false;
END
$$;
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
SELECT pg_temp.wait_members(1) AS one_member;
SELECT node_id AS self, address, port FROM pgraft.get_nodes() \gset
SELECT coalesce(max(command_id), 0) AS cmd0 FROM pgraft.command_status \gset
-- Arguments out of range.
SELECT pgraft.add_learner(0, '127.0.0.1', 7001);
SELECT pgraft.add_learner(-1, '127.0.0.1', 7001);
SELECT pgraft.add_node(-1, '127.0.0.1', 7001);
SELECT pgraft.remove_node(-1);
SELECT pgraft.promote_learner(-1);
SELECT pgraft.add_node(9001, '', 7001);
SELECT pgraft.add_learner(9001, '', 7001);
SELECT pgraft.add_node(9001, repeat('a', 256), 7001);
SELECT pgraft.add_node(9001, '127.0.0.1', -1);
SELECT pgraft.add_node(9001, '127.0.0.1', 0);
SELECT pgraft.add_node(9001, '127.0.0.1', 1023);
SELECT pgraft.add_node(9001, '127.0.0.1', 65536);
SELECT pgraft.add_learner(9001, '127.0.0.1', 1023);
SELECT pgraft.add_learner(9001, '127.0.0.1', 65536);
-- An address is a host name or an IP address, and nothing else.
SELECT pgraft.add_node(9001, '127.0.0.1:7001', 7001);
SELECT pgraft.add_learner(9001, 'http://127.0.0.1', 7001);
SELECT pgraft.add_node(9001, '127.0.0.1/24', 7001);
SELECT pgraft.add_learner(9001, '127.0.0', 7001);
SELECT pgraft.add_node(9001, '256.0.0.1', 7001);
SELECT pgraft.add_learner(9001, 'node 4', 7001);
SELECT pgraft.add_node(9001, 'node4;', 7001);
SELECT pgraft.add_learner(9001, '-node4', 7001);
SELECT pgraft.add_node(9001, 'node4-', 7001);
SELECT pgraft.add_learner(9001, 'node..4', 7001);
SELECT pgraft.add_node(9001, '::1::', 7001);
SELECT pgraft.add_learner(9001, '[::1', 7001);
SELECT pgraft.add_node(9001, '[127.0.0.1]', 7001);
SELECT pgraft.add_learner(9001, 'fe80::1%', 7001);
-- None of these reached the worker.
SELECT count(*) AS commands FROM pgraft.command_status WHERE command_id > :cmd0;
-- Nobody else can lead, and naming the leader changes nothing.
SELECT pgraft.transfer_leadership();
SELECT pgraft.transfer_leadership(9001);
SELECT pgraft.transfer_leadership(:self) = :self AS self, pgraft.is_leader() AS still_leader;
-- Repeating a change that is already in effect succeeds; asking for the
-- other role does not.
SELECT pgraft.add_node(:self, :'address', :port) AS add_self;
SELECT count(*) AS listed, min(role) AS role FROM pgraft.get_nodes();
SELECT pg_temp.wait_members(1) AS one_member;
SELECT pgraft.promote_learner(:self) AS promote_self;
-- The warning names the ID of this node.
SET client_min_messages = error;
SELECT pgraft.add_learner(:self, :'address', :port) AS demote_self;
RESET client_min_messages;
SELECT pgraft.remove_node(9001) AS remove_missing;
SELECT pgraft.promote_learner(9001) AS promote_missing;
-- The only voter stays, whether or not there is a learner.
-- What removing the only voter says, with the ID of this node taken out.
CREATE FUNCTION pg_temp.remove_self() RETURNS text
LANGUAGE plpgsql AS $$
DECLARE
    self int := (SELECT node_id FROM pgraft.get_cluster_status());
BEGIN
    RETURN 'returned ' || coalesce(pgraft.remove_node(self)::text, 'NULL');
EXCEPTION
    WHEN OTHERS THEN
        RETURN SQLSTATE || ': ' || replace(SQLERRM, self::text, 'SELF');
END
$$;
SELECT pg_temp.remove_self();
SELECT pgraft.is_leader() AS leader, pgraft.kv_put('regress_member', 'v') AS put;
SELECT pgraft.kv_delete('regress_member') AS deleted;

-- A learner at an address where nothing answers.
SELECT pgraft.add_learner(9001, '127.0.0.1', 1024) AS add_learner;
-- It is listed at once, and once only, as a learner; so it is when the change
-- is repeated.
SELECT count(*) AS listed, min(role) AS role FROM pgraft.get_nodes() WHERE node_id = 9001;
SELECT pg_temp.wait_members(2) AS two_members;
SELECT pgraft.add_learner(9001, '127.0.0.1', 1024) AS again;
SELECT count(*) AS listed, min(role) AS role FROM pgraft.get_nodes() WHERE node_id = 9001;
SELECT pg_temp.wait_members(2) AS two_members;
SELECT node_id = :self AS self, role, is_leader, match_index IS NOT NULL AS tracked
  FROM pgraft.get_nodes()
 ORDER BY 1;
SELECT m."memberID" = :'self' AS self, m."status", m."isLearner",
       l."isLearner" AS legacy, d."IsLearner" AS details, d."IsLeader"
  FROM pgraft.member_list m
  JOIN pgraft.member_list_legacy l USING ("memberID")
  JOIN pgraft.member_details d ON d."ID" = m."memberID"
 ORDER BY 1;
SELECT node_id, active, is_learner, last_contact_ms, lag_entries > 0 AS behind
  FROM pgraft.peer_stats;
SELECT i."memberCount", o.num_nodes
  FROM pgraft.cluster_info i, pgraft.cluster_overview o;
-- It does not count for a commit, cannot lead, and is not made a voter.
SELECT pgraft.kv_put('regress_member', 'v') AS put;
SELECT pgraft.kv_delete('regress_member') AS deleted;
SELECT pgraft.transfer_leadership();
SELECT pgraft.transfer_leadership(9001);
SELECT pgraft.add_node(9001, '127.0.0.1', 1024) AS add_node;
SELECT pgraft.promote_learner(9001) AS promote;
SELECT pg_temp.remove_self();
SELECT pgraft.remove_node(9001) AS removed;
SELECT pg_temp.wait_members(1) AS one_member;
-- An IPv6 address is shown in brackets, given with them or without.
SELECT pgraft.add_learner(9002, '::1', 1024) AS add_learner;
SELECT address, port FROM pgraft.get_nodes() WHERE node_id = 9002;
SELECT pg_temp.wait_members(2) AS two_members;
SELECT pgraft.add_learner(9002, '[::1]', 1024) AS again;
SELECT address, port FROM pgraft.get_nodes() WHERE node_id = 9002;
SELECT m."peerURLs", l."peerURLs" AS legacy
  FROM pgraft.member_list m JOIN pgraft.member_list_legacy l USING ("memberID")
 WHERE "memberID" = '9002';
SELECT pgraft.remove_node(9002) AS removed;
SELECT pg_temp.wait_members(1) AS one_member;
-- The outcome of each command can be looked up afterwards.
SELECT command_type, status, client_id IS NOT NULL AS has_client_id, error_message
  FROM pgraft.command_status
 WHERE command_id > :cmd0 AND node_id = 9001
 ORDER BY command_id;
-- A transfer that names no node shows none, and one that was done its target.
SELECT node_id IS NULL AS no_node, node_id = :self AS self, status,
       client_id IS NOT NULL AS has_client_id
  FROM pgraft.command_status
 WHERE command_id > :cmd0 AND command_type = 'transfer_leadership'
   AND node_id IS DISTINCT FROM 9001
 ORDER BY command_id;
SELECT pgraft.is_leader() AS leader, "health" FROM pgraft.endpoint_health;
DROP FUNCTION pg_temp.wait_members(int);
DROP FUNCTION pg_temp.remove_self();
