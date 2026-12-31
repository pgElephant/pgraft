
# Cluster Operations

This guide covers common cluster operations and management tasks for **pgraft**.

## Forming the Initial Cluster

The initial members are not added with SQL. Every node lists all the
initial members in `pgraft.initial_cluster` and sets
`pgraft.initial_cluster_state = 'new'`; when the servers start, the
pgraft background workers form the cluster and elect a leader. See the
[Quick Start](../getting-started/quick-start.md).

`shared_preload_libraries = 'pgraft'` is mandatory. Raft runs only in
the background worker. `pgraft.init()` is kept for compatibility: it
does not start raft, and only reports whether the worker has
initialized it.

## Adding a Node

Use this procedure to add a member to a cluster that is already
running.

### Prerequisites

1. The new node has pgraft [installed](../getting-started/installation.md).
2. It uses the same `pgraft.initial_cluster_token` as the cluster.
3. The leader and the new node can reach each other's raft peer ports.
4. The cluster has a leader, and you can connect to it.

### Step-by-Step

**1. Configure the new node** (node4 at 192.168.1.14 in this example).
Its `pgraft.initial_cluster` lists the current members in their
existing order followed by the new member at the end, and
`pgraft.initial_cluster_state` is `existing`:

```ini
shared_preload_libraries = 'pgraft'
pgraft.name = 'node4'
pgraft.initial_cluster = 'node1=http://192.168.1.11:7001,node2=http://192.168.1.12:7001,node3=http://192.168.1.13:7001,node4=http://192.168.1.14:7001'
pgraft.listen_peer_urls = 'http://192.168.1.14:7001'
pgraft.initial_cluster_state = 'existing'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # The token the cluster has
pgraft.data_dir = '/var/lib/pgraft'                   # Must be empty
```

The new node's raft ID is taken from its name. `pgraft.member_id()`
returns it, on any node; the order of the list does not matter. To use
an ID of your own choice instead, write the new member as `node4:4=...`
in the list, on every node that lists it, and pass that ID below.

**2. Add the node on the leader as a learner:**

```sql
-- Confirm this node is the leader
SELECT pgraft.is_leader();
-- Should return: t

-- Raft ID, host and raft peer port of the new node
-- (the peer port, not the PostgreSQL port)
SELECT pgraft.add_learner(pgraft.member_id('node4'), '192.168.1.14', 7001);
-- Should return: t
```

A learner receives the raft log but does not vote and is not counted
towards the quorum. Add new members this way, and promote them once they
have caught up. A member added directly as a voter with
`pgraft.add_node()` counts towards the quorum at once, before it holds
any of the log: in a three-node cluster with one node down, adding a
fourth voter raises the quorum to three while only two members can
acknowledge anything, and the cluster stops committing until the new
node has caught up.

`pgraft.add_learner()` waits until the membership change has been
applied before it returns. If that takes longer than `pgraft.write_timeout`
(ten seconds by default) it returns `NULL`, or `false` if the change was not
begun and has been withdrawn; check
`pgraft.command_status` and retry, which is safe because adding an
existing learner succeeds.

**3. Start PostgreSQL on the new node**, and create the extension there
if its database does not have it yet:

```bash
pg_ctl start -D $PGDATA
psql -c "CREATE EXTENSION IF NOT EXISTS pgraft;"
```

The new node receives the raft log from the leader, or a snapshot
followed by the log.

**4. Wait for the learner to catch up, then promote it.** On the leader,
`match_index` is the last log entry each member is known to hold:

```sql
SELECT node_id, role, match_index FROM pgraft.get_nodes();

SELECT pgraft.promote_learner(pgraft.member_id('node4'));
-- Should return: t
```

`pgraft.promote_learner()` returns `false`, with a warning, while the
learner has not caught up: it has to be connected, receiving entries as
they are written, and within a few entries of the end of the leader's
log. Run it again a little later. A learner can stay a learner for as
long as you like; it never votes and never becomes the leader.

**5. Verify on all nodes:**

```bash
for host in 192.168.1.11 192.168.1.12 192.168.1.13 192.168.1.14; do
    echo "Node $host:"
    psql -h $host -c "SELECT * FROM pgraft.get_nodes();"
done
```

**6. Keep the configuration consistent.** On the existing nodes, add
the new member to `pgraft.initial_cluster` so that every node lists the
same members. Its place in the list does not matter, and adding it
changes no member's ID. The change is read at the next restart; the
running cluster already knows the new member from the membership change.

### Important Notes

!!! warning "Leader only, one at a time"
    Run `pgraft.add_learner()`, `pgraft.promote_learner()`,
    `pgraft.add_node()` and `pgraft.remove_node()` on the leader only;
    on a follower they fail. Make one membership change at a time, and
    wait for each to complete before starting the next.

!!! info "Automatic Replication"
    The membership change is replicated to all nodes by raft. You do not
    need to run the command on each node.

## Removing Nodes

### When to Remove

- Node is permanently decommissioned
- Downsizing cluster
- Replacing failed hardware

### Step-by-Step

**1. Identify the node to remove:**

```sql
SELECT * FROM pgraft.get_nodes();
```

**2. Remove from cluster (on leader):**

```sql
-- Verify you are the leader
SELECT pgraft.is_leader();

-- Remove the node
SELECT pgraft.remove_node(pgraft.member_id('node4'));
-- Should return: t
```

In a cluster created by 2.0, or for a member written `name:id` in
`pgraft.initial_cluster`, `pgraft.member_id()` does not give the member's
ID. Take the ID from `pgraft.get_nodes()` instead.

**3. Shutdown the removed node:**

```bash
# On the removed node
pg_ctl stop -D $PGDATA
```

**4. Verify removal:**

```sql
-- On any remaining node
SELECT * FROM pgraft.get_nodes();
-- Node 4 should not appear
```

### Important Notes

!!! warning "Quorum Impact"
    Removing nodes reduces fault tolerance. A 5-node cluster tolerates 2 failures, but after removing 2 nodes, the 3-node cluster only tolerates 1 failure.

## Leader Election

### Understanding Elections

Elections occur when:

- Cluster starts (initial election)
- Current leader fails
- Network partition isolates leader (the isolated leader steps down by itself after one election timeout without contact with a majority)
- Leader explicitly steps down (future feature)

### Monitoring Elections

```sql
-- Check current term (increases on each election)
SELECT pgraft.get_term();

-- Check who is leader
SELECT pgraft.get_leader();

-- Check if this node is leader
SELECT pgraft.is_leader();
```

### Election Timeline

After the leader fails:

1. The followers get no more heartbeats.
2. Each follower waits for a random time between one and two election timeouts
   (`pgraft.election_timeout`) since the last one. The first whose time is up
   asks the others for their votes.
3. With the votes of a majority it is the new leader, and tells the others.
   If no candidate gets a majority, step 2 starts again.

[Benchmarks](../operations/benchmarks.md) describes how to measure the time this
takes on your hardware.

### Troubleshooting Elections

**Problem: No leader elected**

```sql
-- Check worker status on all nodes
SELECT pgraft.get_worker_state();

-- Check network connectivity
-- Ensure majority of nodes can communicate
```

**Problem: Frequent elections**

```sql
-- Check term (if increasing rapidly)
SELECT pgraft.get_term();

-- Possible causes:
-- 1. Network instability
-- 2. Election timeout too low
-- 3. System overload
```

## Configuration Changes

### Updating GUC Parameters

Almost every pgraft parameter has context `postmaster` and takes effect
only after a restart:

```bash
# Edit postgresql.conf, then
pg_ctl restart -D $PGDATA
```

`pgraft.election_timeout`, `pgraft.heartbeat_interval`,
`pgraft.tick_interval` and `pgraft.snapshot_count` take effect on a
reload:

```bash
# Edit postgresql.conf, then
pg_ctl reload -D $PGDATA
```

The server log shows each value that changed, or a warning if the new
timing settings do not go together, in which case the old ones stay in
force. Change raft timing on every node, one node at a time; a reload
on the leader moves leadership to a follower. See
[Changing the Timing with a Reload](configuration.md#changing-the-timing-with-a-reload)
for the order to follow, and the [Configuration](configuration.md)
reference for the context of each parameter.

### Changing the Cluster Token

`pgraft.initial_cluster_token` is read when the server starts, and nodes
with different tokens do not exchange raft messages. It can still be
changed one node at a time, without stopping all of them at once. There
is no leader from the moment the running nodes with the old token are no
longer a majority until those with the new one are. In a cluster of
three or five that is while one node restarts, and an election.

On each node in turn, followers first and the leader last:

1. Stop PostgreSQL.
2. Set the new token, such as the output of `openssl rand -hex 32`, in
   `postgresql.conf`, the same on every node. `ALTER SYSTEM` would leave it
   in the server log if statements are logged.
3. Remove `pgraft_identity.json` from `pgraft.data_dir`, and nothing
   else. The file records the token the raft state was written under, and
   the node refuses to start raft with another one. In a cluster created
   by 2.0 the file also holds the members' IDs: before removing it, write
   every member in `pgraft.initial_cluster` as `name:id=URL`, with the IDs
   that `pgraft.get_nodes()` shows.
4. Start PostgreSQL, and go on with the next node at once.

Finally check that every node reports the same leader. Do not add or
remove members in the meantime.

## Cluster Maintenance

### Planned Downtime

For maintenance requiring node restarts:

**1. Start with followers:**

```bash
# Identify followers
psql -c "SELECT node_id, pgraft.is_leader() FROM pgraft.get_nodes();"

# Restart followers one at a time
# Wait for each to rejoin before restarting next
```

**2. Hand leadership over, then restart the old leader:**

Stopping the leader outright leaves the cluster without one until an
election timeout has passed, and writes fail for that long. Move
leadership first with `pgraft.transfer_leadership()`, run on the leader:

```sql
-- To the follower whose log is the most up to date
SELECT pgraft.transfer_leadership();
-- Returns the ID of the new leader, for example: 2

-- Or to a member of your choice
SELECT pgraft.transfer_leadership(pgraft.member_id('node3'));
```

The function returns once the new leader has taken over, which normally
takes a few heartbeats. Writes sent to the old leader in that moment
fail and can be retried on the new one; nothing that was acknowledged is
lost. From then on, send writes to the new leader.

```bash
# The old leader is now a follower
psql -c "SELECT pgraft.is_leader(), pgraft.get_leader();"

# Restart it like any other follower
pg_ctl restart -D $PGDATA
```

If the transfer is refused or fails, the function raises an error that
says why and the leader stays as it is:

- the named node is not a voting member, or is not reachable (the leader
  has not heard from it within the last election timeout)
- no follower is reachable, when no node is named
- the target did not take over within one election timeout, for example
  because it was too far behind to catch up in that time; try again, or
  name another node

Leadership may move again later if the new leader fails; pgraft does not
pin it. To keep it away from a node for longer, leave that node stopped
or remove it.

### Backup and Restore

**Backup:**

```bash
# 1. Backup PostgreSQL data
pg_basebackup -D /backup/pgdata

# 2. Backup pgraft state
tar -czf /backup/pgraft.tar.gz $PGRAFT_DATA_DIR

# 3. Backup configuration
cp $PGDATA/postgresql.conf /backup/

# 4. Write the key/value store to a snapshot file
psql -c "SELECT * FROM pgraft.snapshot_export('/backup/kv.snap', consistent => true)"
```

**Restore a node** to its own earlier state:

```bash
# 1. Stop PostgreSQL
pg_ctl stop -D $PGDATA

# 2. Restore PostgreSQL data
rm -rf $PGDATA
tar -xzf /backup/pgdata.tar.gz -C $PGDATA

# 3. Restore pgraft state
rm -rf $PGRAFT_DATA_DIR
tar -xzf /backup/pgraft.tar.gz -C /

# 4. Restore configuration
cp /backup/postgresql.conf $PGDATA/

# 5. Start PostgreSQL
pg_ctl start -D $PGDATA
```

**Restore the key/value store** by starting a new cluster from the snapshot
file. See
[Starting a New Cluster from a Snapshot](../operations/index.md#starting-a-new-cluster-from-a-snapshot).

## Cluster Expansion

### Growing from 3 to 5 nodes

**Current: 3 nodes** (tolerates 1 failure)  
**Target: 5 nodes** (tolerates 2 failures)

**Steps:**

```bash
# 1. Configure nodes 4 and 5 with initial_cluster_state = 'existing'
#    (see "Adding a Node" above)

# 2. From the leader, add node 4 as a learner, then start it
psql -c "SELECT pgraft.add_learner(pgraft.member_id('node4'), '192.168.1.14', 7001);"

# 3. Promote node 4 once it has caught up; repeat while this returns f
psql -c "SELECT pgraft.promote_learner(pgraft.member_id('node4'));"

# 4. Add node 5 as a learner, start it, and promote it the same way
psql -c "SELECT pgraft.add_learner(pgraft.member_id('node5'), '192.168.1.15', 7001);"
psql -c "SELECT pgraft.promote_learner(pgraft.member_id('node5'));"

# 5. Verify all 5 nodes
psql -c "SELECT * FROM pgraft.get_nodes();"
```

## Cluster Reduction

### Shrinking from 5 to 3 nodes

**Current: 5 nodes** (tolerates 2 failures)  
**Target: 3 nodes** (tolerates 1 failure)

**Steps:**

```bash
# 1. From leader, remove node 5
psql -c "SELECT pgraft.remove_node(pgraft.member_id('node5'));"

# 2. Shutdown node 5
ssh node5 "pg_ctl stop -D $PGDATA"

# 3. Remove node 4
psql -c "SELECT pgraft.remove_node(pgraft.member_id('node4'));"

# 4. Shutdown node 4
ssh node4 "pg_ctl stop -D $PGDATA"

# 5. Verify 3 nodes remain
psql -c "SELECT * FROM pgraft.get_nodes();"
```

## Log Management

### Log Compaction

pgraft takes a snapshot and compacts the raft log automatically every
`pgraft.snapshot_count` applied entries (default 10000), keeping the
most recent `pgraft.max_log_entries` entries (default 1000) so that a
follower that is slightly behind can catch up without a full snapshot:

```ini
pgraft.snapshot_count = 10000
pgraft.max_log_entries = 1000
```

### Manual Snapshot

The snapshots that compact the raft log are taken automatically only. To
write the key/value store to a file, as a backup, use
[`pgraft.snapshot_export()`](sql-functions.md#snapshot-files).

### Viewing Replication Progress

On the leader:

```sql
SELECT node_id, match_index, lag_entries FROM pgraft.peer_stats;
```

`match_index` is the last raft log entry known to be on the member. The
size of the raft log is not shown by any function.

## Monitoring During Operations

### During Node Addition

```sql
-- On the leader: the new node has caught up when its lag is near 0
SELECT node_id, state, lag_entries FROM pgraft.peer_stats;
```

### During Maintenance

```sql
-- Monitor cluster health
SELECT 
    pgraft.get_leader() as leader,
    pgraft.get_term() as term,
    COUNT(*) as num_nodes
FROM pgraft.get_nodes();
```

## Best Practices

### Adding Nodes

1. Add one node at a time
2. Wait for node to sync before adding next
3. Verify node appears on all members
4. Monitor replication status

### Removing Nodes

1. Ensure cluster will still have quorum after removal
2. Remove from cluster first, then shutdown
3. Verify removal propagated to all nodes
4. Update external documentation/configs

### During Maintenance

1. Start with followers, end with leader, and move leadership away with
   `pgraft.transfer_leadership()` before stopping it
2. Wait for each node to rejoin before proceeding
3. Monitor term changes (should be minimal)
4. Keep majority online at all times

## Emergency Procedures

### Lost Quorum

If majority of nodes fail:

1. **Do not panic** - remaining nodes are read-only
2. **Bring the failed nodes back** with their raft state
3. **Once quorum restored**, leader will be elected
4. **Cluster resumes** normal operations

Nodes cannot be added or removed without a quorum. If the failed nodes
are lost for good, one surviving node can recover the cluster alone
with `pgraft.force_new_cluster`; the procedure and its risks are in
[Recovering from the Loss of a Majority](../operations/index.md#recovering-from-the-loss-of-a-majority).

### Split Brain Verification

pgraft prevents split-brain, but you can verify:

```bash
# During partition, check both sides
# Only one side will have a leader
psql -h partition1_node -c "SELECT pgraft.is_leader();"
psql -h partition2_node -c "SELECT pgraft.is_leader();"

# Only one will return 't'
```

A leader cut off on the minority side does not keep calling itself leader. Once
an election timeout (`pgraft.election_timeout`) passes without contact with a
majority it steps down, and from then on `pgraft.is_leader()` returns `f` there
and `pgraft.get_leader()` reports no leader. Allow for that delay when checking
straight after creating the partition.

### Complete Cluster Failure

If all nodes crash:

1. **Restore nodes** from backup
2. **Start all nodes**
3. **Wait for election** (10 seconds)
4. **Verify leader elected**

```sql
SELECT pgraft.get_leader();
```

If the raft state of the nodes is lost, start a new cluster
[from a snapshot file](../operations/index.md#starting-a-new-cluster-from-a-snapshot).

## Summary

Key operations:

- **Form the cluster**: `pgraft.initial_cluster` in `postgresql.conf` on every node
- **Add node to a running cluster**: `pgraft.add_learner()` on leader, then `pgraft.promote_learner()` once it has caught up
- **Remove node**: `pgraft.remove_node()` on leader
- **Move leadership before maintenance**: `pgraft.transfer_leadership()` on leader
- **Monitor**: `pgraft.get_cluster_status()`, `pgraft.get_nodes()`
- **Verify leader**: `pgraft.is_leader()`, `pgraft.get_leader()`

Remember: membership changes after the initial setup happen on the leader and are replicated to the followers automatically.

