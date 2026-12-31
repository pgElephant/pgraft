# Best Practices

Follow these best practices for running pgraft in production.

## Cluster Size

### Use Odd Number of Nodes

Always use an odd number of nodes (3, 5, 7) for better fault tolerance:

| Nodes | Fault Tolerance | Recommended For |
|-------|-----------------|-----------------|
| **3** | 1 node failure | Development, small production |
| **5** | 2 node failures | **Production (recommended)** |
| **7** | 3 node failures | High-availability critical systems |

!!! warning "Don't Use Even Numbers"
    4 nodes tolerates only 1 failure (same as 3)  
    6 nodes tolerates only 2 failures (same as 5)  
    Even numbers waste resources!

### Don't Go Too Large

**Avoid >7 nodes:**
- More nodes = more replication overhead
- Diminishing returns on availability
- Slower consensus

If you need more than 7 nodes, consider:
- Multiple independent clusters
- Read replicas (outside Raft cluster)
- Sharding

## Geographic Distribution

### Multi-Zone Deployment

For disaster recovery, distribute nodes across zones:

**5-node example:**
```
Zone A (2 nodes): Primary data center
Zone B (2 nodes): Secondary data center  
Zone C (1 node): Tiebreaker/DR site
```

**Benefits:**
- Survives zone failure
- Tiebreaker prevents split votes
- Geographic disaster recovery

### Network Considerations

- **Low latency required**: <50ms between nodes
- **Stable network**: Packet loss <0.1%
- **Sufficient bandwidth**: For log replication

!!! warning "High Latency"
    If latency >50ms between zones, increase election timeout:
    ```ini
    pgraft.election_timeout = 2000  # 2 seconds for WAN
    ```

## Configuration

### Election Timeout

**Rules of thumb:**

```ini
# LAN deployment (low latency <10ms)
pgraft.election_timeout = 1000  # 1 second

# WAN deployment (medium latency 10-50ms)
pgraft.election_timeout = 2000  # 2 seconds

# High latency (>50ms)
pgraft.election_timeout = 5000  # 5 seconds
```

**Key relationship:**
```
election_timeout >= 10 × heartbeat_interval
```

### Heartbeat Interval

```ini
# Default (recommended)
pgraft.heartbeat_interval = 100  # 100ms

# Higher-latency networks
pgraft.heartbeat_interval = 200  # 200ms (less overhead)
```

Raft counts time in ticks of `pgraft.tick_interval`, 100 ms by default,
and both values must be multiples of it. Lower the tick interval to use
a heartbeat interval below 100 ms. Both settings take effect on a
reload; pgraft refuses values that break these rules.

### Snapshot Configuration

```ini
# Frequent snapshots (faster recovery, more I/O)
pgraft.snapshot_count = 5000

# Infrequent snapshots (less I/O, slower recovery)
pgraft.snapshot_count = 100000
```

**Trade-offs:**
- **Frequent snapshots**: Faster crash recovery, more I/O
- **Infrequent snapshots**: Less I/O, slower recovery

## Operations

### Adding Nodes

**Always add nodes on the leader:**

```sql
-- 1. Check if leader
SELECT pgraft.is_leader();

-- 2. If not leader, find and connect to leader
SELECT pgraft.get_leader();

-- 3. Add node 4 as a learner, after starting it with
--    pgraft.initial_cluster_state = 'existing' (see Cluster Operations)
SELECT pgraft.add_learner(pgraft.member_id('node4'), '192.168.1.14', 7001);

-- 4. Promote it once it has caught up; false means not yet
SELECT pgraft.promote_learner(pgraft.member_id('node4'));
```

**Best practice:** Add one node at a time as a learner, and promote it before adding the next.
See [Cluster Operations](../user-guide/cluster-operations.md#adding-a-node).

### Removing Nodes

**Graceful removal:**

```sql
-- 1. Verify cluster health
SELECT * FROM pgraft.get_cluster_status();

-- 2. Remove node (on leader)
SELECT pgraft.remove_node(pgraft.member_id('node4'));

-- 3. Shutdown removed node's PostgreSQL
-- On node 4:
pg_ctl stop -D /data/node4
```

**Never** remove nodes during:
- Active elections
- Network partitions
- While already removing another node

### Upgrading

After the libraries of 3.0 are in place on every node, run
`ALTER EXTENSION pgraft UPDATE` in each database that has the extension.
Until then the view `pgraft.cluster_info` fails for ordinary roles,
because its old definition reads `pgraft.initial_cluster_token`, which
they can no longer read.

Before upgrading to 3.0, check `SHOW pgraft.initial_cluster_token` as
well. From 3.0 raft does not start with `etcd-cluster`, the default of
earlier releases, whether it is written in `postgresql.conf` or the
setting is left out. A 2.x release that shows `(hidden)` logs a warning
at every start if the token is the default. A cluster that uses it has to
change it before the upgrade, while every node still runs 2.x. On each
node in turn, followers first and the leader last:

1. Stop PostgreSQL.
2. Set the new token in `postgresql.conf`, the same on every node, for
   example the output of `openssl rand -hex 32`.
3. Remove `pgraft_identity.json` from `pgraft.data_dir`, if it is there,
   and nothing else. Release 2.0 did not write it.
4. Start PostgreSQL, and go on with the next node at once.

Nodes with different tokens do not exchange raft messages, so there is no
leader, and writes fail, from the moment the running nodes with the old
token are no longer a majority until those with the new one are. Start
the upgrade when every node reports the same leader again.

Also check `SHOW pgraft.data_dir` on every node.
From 3.0 it must be an absolute path outside the PostgreSQL data
directory. A node where it is `default.etcd`, another relative path, or
a path inside the data directory has to have that directory moved while
its server is stopped for the upgrade; see
[Behaviour and Limits](limits.md#raft-state-and-pgraftdata_dir).

**Which versions can run together**

What the members of a cluster share, which is the raft entries, the messages
between them and the contents of snapshots and of `kv_store.dat`, is numbered
by a *cluster version*. Each release supports a range of them and announces it
in the handshake of every peer connection. The cluster runs at one version,
which `pgraft.get_cluster_version()` returns.

| Release | Cluster versions |
|---|---|
| 2.x | none: it cannot run together with any other release |
| 3.0 (not released yet) | 1 to 4 |
| 4.0 (in development) | 1 to 4 |

| Cluster version | What it adds |
|---|---|
| 1 | the store, leases, watches and client port of 3.0 |
| 2 | keys longer than 255 bytes |
| 3 | users and roles in the replicated store |
| 4 | snapshots sent in chunks |

Two releases can run together if both support the version the cluster runs
at. A node that does not is refused by the others, and the log on both sides
names the cluster version and the versions the older release supports.

The leader raises the version by itself, to the highest that every member
supports, learners included. It never goes down. For that the leader has to
be connected to all members: one that is stopped, or that was added and has
never started, holds the version back, because nobody knows which release it
will come with. Start it, or remove it from the cluster. Until the version has
been raised, what a later version adds to the store is refused, with an error
that says that not every member supports it; everything else works. How a
snapshot is sent depends only on the two members concerned.

```sql
SELECT pgraft.get_cluster_version();

-- On the leader: what every other member supports
SELECT node_id, oldest_version, latest_version FROM pgraft.peer_stats;
```

**Upgrading from 3.0 to a later release**

Nodes from 3.0 on are upgraded one at a time, and the cluster takes writes
meanwhile. The followers come first and the leader last. On each node:

1. Check that every other node is up and that `pgraft.peer_stats` on the
   leader shows no lag: while a node is down, a cluster of three cannot lose
   another one.
2. On the leader, hand over with `SELECT pgraft.transfer_leadership();`.
3. Stop PostgreSQL, install the new release and start PostgreSQL.
4. Wait until the node has caught up, and go on with the next one.

When the last node has been upgraded the cluster version goes up. Then run
`ALTER EXTENSION pgraft UPDATE` in each database that has the extension.

**A downgrade is possible until the cluster version goes up**, that is, as
long as one member still runs the old release. Stop the node, install the old
release and start it again. So upgrade the last node only once you are sure
that you want to stay with the new release. After that an older release that
does not support the version does not start raft on the node's
`pgraft.data_dir`, changes nothing there, and logs:

```
pgraft: the key/value store has cluster version 4, which this release of pgraft does not support
```

Install the newer release again and the node goes on. The only way back is
then to stop all nodes and restore a backup of `pgraft.data_dir`, taken before
the upgrade, on every one of them, which loses what was written since. If two
releases support the same latest version, the way back stays open.

**Upgrading from 2.x to 3.0**

All nodes have to be stopped at the same time. A node of 2.x and a node of
3.0 refuse each other's connections, because 2.x would drop the raft
entries it does not know and its key/value store would silently fall
behind. PostgreSQL itself, and streaming replication, do not depend on
this; only pgraft is without a leader in the meantime.

1. Check the token and `pgraft.data_dir` as above, and that every node
   reports the same leader.
2. Stop PostgreSQL on every node:
```bash
pg_ctl stop -D /data/node1    # and on every other node
```
3. Back up `pgraft.data_dir` of every node. The backups are the only way
   back to 2.x.
4. Install 3.0 on every node, and remove the settings that 3.0 no longer has.
   Leave `pgraft.data_dir` as it is, or move it as a whole.
5. Start PostgreSQL on every node:
```bash
pg_ctl start -D /data/node1   # and on every other node
```
6. When `pgraft.get_leader()` returns a leader, run
   `ALTER EXTENSION pgraft UPDATE` in each database, on the server that
   accepts writes.
7. Compare the nodes. Each one that took over its own data logs a line like
   this, and the revision, the number of keys and the checksum have to be the
   same:
```
pgraft: the key/value store of the earlier release has been taken over at revision 5217: 340 keys, checksum 5D0C41E2
```

A different checksum means that the stores already differed under 2.x. The
upgrade does not repair that. Stop the server of the node that is wrong,
remove it from the cluster and add it again with an empty `pgraft.data_dir`.

3.0 reads what 2.x left: `kv_store.dat`, the raft snapshot and the raft log.
A node whose `kv_store.dat` is missing or damaged says so in the log and
rebuilds its store from the snapshot and the log. 2.x had no revisions, so
all keys start with the one revision in that log line, as if a single
write had made them, and the history starts after it. Writes wait until
the leader has done this, which takes a moment after the first election.

If the nodes are upgraded one after the other all the same, no
acknowledged write is lost, but the cluster has no leader while neither
release has a majority. Once 3.0 has it, the nodes of 2.x stay cut off
until they are upgraded too. Both sides log that they refuse each other.

**Do not go back to 2.x** on a `pgraft.data_dir` that 3.0 has used. 2.x cannot
read what 3.0 writes, and passes over raft entries it does not know. To
go back, stop all nodes, restore the backup of step 3 on every one of them,
and start them with 2.x. What was written since is lost.

## Monitoring

### Critical Metrics

Monitor these continuously:

```sql
-- Leader exists (should always be true)
SELECT pgraft.get_leader() > 0;

-- Worker running (should always be RUNNING)
SELECT pgraft.get_worker_state() = 'RUNNING';

-- Term stable (should not increase frequently)
SELECT pgraft.get_term();
```

### Set Up Alerts

**Critical alerts:**
- No leader for >10 seconds
- Worker not running
- Node unreachable

**Warning alerts:**
- Term increased (election occurred)
- Log lag >1000 entries
- Replication to follower slow

See [Monitoring](monitoring.md) for details.

## Backup and Recovery

### Backup Strategy

**1. Backup PostgreSQL data:**
```bash
pg_basebackup -D /backup/node1 -Ft -z -P
```

**2. Backup pgraft state:**
```bash
# Backup pgraft data directory
tar -czf pgraft-backup.tar.gz $PGRAFT_DATA_DIR
```

**3. Backup configuration:**
```bash
cp $PGDATA/postgresql.conf /backup/
```

**4. Export the key/value store**, from one node, and check the file:
```sql
SELECT * FROM pgraft.snapshot_export('/backup/kv.snap', consistent => true);
SELECT revision, keys FROM pgraft.snapshot_verify('/backup/kv.snap');
```

### Disaster Recovery

**Scenario: Total cluster loss**

1. **Restore PostgreSQL** on each node from backup.
2. **Start a fresh raft cluster:** stop PostgreSQL on every node, empty
   `pgraft.data_dir` on every node, and make sure every node has the
   same `pgraft.initial_cluster` and `pgraft.initial_cluster_state = 'new'`.
3. **Start PostgreSQL on all nodes.** The nodes form a new cluster from
   `pgraft.initial_cluster` and elect a leader; no SQL step is needed.

The key/value store of that cluster is empty. To get its contents back, start
the cluster
[from a snapshot file](index.md#starting-a-new-cluster-from-a-snapshot)
instead.

Do not restart a single node with an empty `pgraft.data_dir` while the
rest of the cluster keeps its raft state: as in etcd, a member that has
lost its state should be removed with `pgraft.remove_node()` and then
added back as a new member with `pgraft.initial_cluster_state =
'existing'` and `pgraft.add_node()`.

## Security

### Network Security

Raft traffic between nodes is not encrypted unless TLS is configured.
Give every node a certificate and turn on client certificate
authentication, so that peers are encrypted and authenticated in both
directions:

```ini
pgraft.cert_file = '/etc/pgraft/tls/node1.crt'
pgraft.key_file = '/etc/pgraft/tls/node1.key'
pgraft.trusted_ca_file = '/etc/pgraft/tls/ca.crt'
pgraft.client_cert_auth = on
```

Use a certificate authority that signs only this cluster's nodes, keep
each key readable only by the operating system user that runs
PostgreSQL, and see
[TLS for the Peer Transport](../user-guide/configuration.md#tls-for-the-peer-transport)
for what the certificates must contain. Peers also authenticate each
other with an HMAC handshake keyed by `pgraft.initial_cluster_token`,
with or without TLS, so use a long, random token and keep it the same
on every node.

**Firewall rules:** accept the raft peer port only from the other
members.

```bash
# On each node, with the raft peer port 7001
iptables -A INPUT -p tcp --dport 7001 -s node1_ip -j ACCEPT
iptables -A INPUT -p tcp --dport 7001 -s node2_ip -j ACCEPT
iptables -A INPUT -p tcp --dport 7001 -s node3_ip -j ACCEPT
iptables -A INPUT -p tcp --dport 7001 -j DROP
```

**Best practice:** Use VPN or private network for inter-node communication.

### Access Control

Functions and views that show the state of the cluster are granted to
`PUBLIC`. Reading keys and values, and changing the cluster or the store,
needs a grant. Grant these functions only to the roles that need them,
rather than making application users superusers:

```sql
GRANT EXECUTE ON FUNCTION pgraft.kv_put(text, text) TO app_writer;
GRANT EXECUTE ON FUNCTION pgraft.kv_delete(text) TO app_writer;
GRANT EXECUTE ON FUNCTION pgraft.kv_get(text) TO app_writer;
```

See [Privileges](../user-guide/sql-functions.md#privileges) for the
privilege on every function and view.

See also [Operational Behaviour and Limits](limits.md).

## Performance

[Benchmarks](benchmarks.md) describes how to measure pgraft on your hardware.

### Hardware Recommendations

**Minimum (per node):**
- CPU: 2 cores
- RAM: 4GB
- Disk: SSD with >100 IOPS
- Network: 100 Mbps

**Production (per node):**
- CPU: 4+ cores
- RAM: 16GB+
- Disk: NVMe SSD with >1000 IOPS
- Network: 1 Gbps+

### Disk I/O

**Recommendations:**
- Use SSD or NVMe for pgraft data directory
- Separate disk from PostgreSQL data if possible
- Monitor disk I/O wait time

### Network

**Recommendations:**
- Dedicated network for Raft traffic (if possible)
- Monitor network latency continuously
- Use quality of service (QoS) for Raft ports

## Testing

### Test Failover Scenarios

**Test 1: Leader failure**
```bash
# Kill leader process
pg_ctl stop -D /data/leader -m immediate

# Verify new leader elected
psql -h follower1 -c "SELECT pgraft.get_leader();"

# Restart failed node
pg_ctl start -D /data/leader
```

**Test 2: Network partition**
```bash
# Simulate partition using iptables
iptables -A INPUT -s node2_ip -j DROP
iptables -A OUTPUT -d node2_ip -j DROP

# Verify majority partition continues
# Restore network
iptables -D INPUT -s node2_ip -j DROP
iptables -D OUTPUT -d node2_ip -j DROP
```

**Test 3: Slow follower**
```bash
# Simulate slow disk
# On follower, use cgroup or tc to throttle I/O
tc qdisc add dev sda root tbf rate 1mbit burst 32kbit latency 400ms

# Verify leader continues operating
# Remove throttle
tc qdisc del dev sda root
```

## Checklist

### Before Going to Production

- [ ] Cluster size is odd (3, 5, or 7 nodes)
- [ ] Nodes distributed across availability zones
- [ ] Election timeout tuned for network latency
- [ ] Monitoring and alerting configured
- [ ] Backup strategy in place
- [ ] Disaster recovery plan documented
- [ ] Failover scenarios tested
- [ ] Network security configured
- [ ] Performance baselines established
- [ ] Team trained on operations

### Regular Maintenance

Daily:
- [ ] Check cluster status
- [ ] Verify leader exists
- [ ] Check worker state

Weekly:
- [ ] Review monitoring metrics
- [ ] Check log file sizes
- [ ] Verify backups

Monthly:
- [ ] Test disaster recovery
- [ ] Review and optimize configuration
- [ ] Update documentation

## Common Pitfalls

### Don't

1. **Use even number of nodes** - Waste of resources
2. **Add nodes during elections** - Wait for stable leader
3. **Ignore monitoring** - Set up alerts!
4. **Run on slow disks** - Use SSD/NVMe
5. **Deploy across high-latency links** without tuning timeouts
6. **Add multiple nodes simultaneously** - Add one at a time
7. **Forget to backup pgraft state** - Backup both PostgreSQL and pgraft data

### Do

1. **Use 3, 5, or 7 nodes** for optimal fault tolerance
2. **Monitor continuously** - Leader, worker, term, logs
3. **Test failover scenarios** regularly
4. **Use fast storage** - SSD or better
5. **Distribute geographically** for disaster recovery
6. **Tune for your network** - Adjust timeouts based on latency
7. **Document your setup** - Configuration, topology, procedures
8. **Train your team** - Everyone should know how to operate pgraft

## Production Deployment Example

Here's a complete production configuration:

```ini
# postgresql.conf - Production Node 1

# PostgreSQL basics
port = 5432
max_connections = 200
shared_buffers = 4GB

# pgraft extension
shared_preload_libraries = 'pgraft'

# Core cluster configuration
pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://10.0.1.11:7001,node2=http://10.0.1.12:7001,node3=http://10.0.1.13:7001,node4=http://10.0.1.14:7001,node5=http://10.0.1.15:7001'
pgraft.listen_peer_urls = 'http://10.0.1.11:7001'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node
pgraft.data_dir = '/var/lib/pgraft'

# Consensus settings (tuned for datacenter LAN)
pgraft.election_timeout = 1000
pgraft.heartbeat_interval = 100
pgraft.snapshot_count = 10000
```

Repeat for nodes 2 to 5, changing `pgraft.name` and the node's own
address in the four `*_urls` settings. `pgraft.initial_cluster` and
`pgraft.initial_cluster_token` stay identical on every node.

