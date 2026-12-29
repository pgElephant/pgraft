# Operations Guide

Production operations, monitoring, and maintenance for pgraft clusters.

## Overview

This section covers everything you need to know to operate pgraft clusters in production, from monitoring to troubleshooting to best practices.

## Contents

### Monitoring

Learn how to monitor cluster health, performance, and replication status.

[Monitoring Guide](monitoring.md){ .md-button .md-button--primary }

### Troubleshooting

Solutions for common issues and debugging techniques.

[Troubleshooting Guide](troubleshooting.md){ .md-button }

### Best Practices

Production-tested recommendations for configuration, deployment, and maintenance.

[Best Practices](best-practices.md){ .md-button }

### Benchmarks

How to measure throughput, latency, failover and catch-up, and to compare them
with etcd.

[Benchmarks](benchmarks.md){ .md-button }

### Behaviour and Limits

What operators must plan for: mandatory preloading, how node IDs are
assigned, where raft state lives, timing, worker restarts, network
security, and the key/value store's limits.

[Behaviour and Limits](limits.md){ .md-button }

## Quick Reference

### Health Checks

**Quick health check:**
```sql
SELECT 
    pgraft.is_leader() as is_leader,
    pgraft.get_term() as term,
    pgraft.get_leader() as leader_id,
    pgraft.get_worker_state() as worker;
```

**Detailed status:**
```sql
SELECT * FROM pgraft.get_cluster_status();
SELECT * FROM pgraft.get_nodes();
SELECT * FROM pgraft.peer_stats;  -- has rows on the leader only
```

### Common Issues

| Issue | Quick Check | Solution |
|-------|-------------|----------|
| Worker not running | `SELECT pgraft.get_worker_state();` | Check `shared_preload_libraries`, restart PostgreSQL |
| No leader elected | `SELECT pgraft.get_leader();` | Wait 10 seconds, check network connectivity |
| Cannot add node | `SELECT pgraft.is_leader();` | Run on leader node only |
| Frequent elections | `SELECT pgraft.get_term();` | Increase election timeout, check network |

### Key Metrics to Monitor

**Critical (alert if failing):**
- Leader exists: `pgraft.get_leader() > 0`
- Worker running: `pgraft.get_worker_state() = 'RUNNING'`
- Node reachable: Network connectivity

**Important (monitor trends):**
- Term number (should be stable)
- Log replication lag
- Election frequency
- Disk usage for log storage

### Emergency Procedures

**Lost quorum (majority of nodes failed):**
1. Cluster becomes read-only
2. Bring the failed nodes back, with their raft state intact
3. Once quorum restored, leader will be elected
4. Cluster resumes normal operation

New nodes cannot be added while there is no quorum, because adding a
member is itself a change the majority has to commit. If the failed
nodes cannot be brought back, see
[Recovering from the Loss of a Majority](#recovering-from-the-loss-of-a-majority).

**Complete cluster failure:**
1. Restore nodes from backup
2. Start all PostgreSQL instances
3. Wait 10 seconds for election
4. Verify leader elected: `SELECT pgraft.get_leader();`

## Production Checklist

### Before Deployment

- [ ] `shared_preload_libraries = 'pgraft'` on every node
- [ ] `pgraft.data_dir` set to an absolute path outside the PostgreSQL data directory, owned by postgres, on durable storage
- [ ] `pgraft.initial_cluster` and `pgraft.initial_cluster_token` identical on every node
- [ ] Raft peer port reachable only from the cluster's nodes
- [ ] Cluster size is odd (3, 5, or 7 nodes; at most 10)
- [ ] Nodes distributed across availability zones
- [ ] Election timeout tuned for network latency
- [ ] Monitoring and alerting configured
- [ ] Backup strategy in place
- [ ] Disaster recovery plan documented
- [ ] Failover scenarios tested
- [ ] Network security configured
- [ ] Performance baselines established
- [ ] Team trained on operations

### Daily Operations

- [ ] Check cluster status
- [ ] Verify leader exists
- [ ] Check worker state on all nodes
- [ ] Review error logs

### Weekly Maintenance

- [ ] Review monitoring metrics
- [ ] Check log file sizes and disk usage
- [ ] Verify backups are running
- [ ] Review and analyze any alerts

### Monthly Tasks

- [ ] Test disaster recovery procedures
- [ ] Review and optimize configuration
- [ ] Update documentation
- [ ] Performance review and tuning

## Monitoring Tools

### Built-in Functions

pgraft provides SQL functions for monitoring:

- `pgraft.get_cluster_status()` - Overall cluster state
- `pgraft.get_nodes()` - All cluster members
- `pgraft.peer_stats` - On the leader, the progress and lag of every other member
- `pgraft.get_worker_state()` - Background worker status
- `pgraft.is_leader()` - Leadership status

### External Monitoring

With `pgraft.listen_client_urls` set, every node answers `GET /metrics` in
the Prometheus text format; see
[Prometheus Metrics](monitoring.md#prometheus-metrics). Other systems can poll
the SQL functions and views above. `pgraft.stats` holds cumulative counters and
`pgraft.peer_stats` the lag of every follower; see
[Monitoring](monitoring.md#cumulative-statistics).

**PostgreSQL Logs:**
```bash
tail -f $PGDATA/log/postgresql-*.log | grep pgraft:
```

**Custom Monitoring Script:**
```bash
#!/bin/bash
# Check cluster health every 60 seconds
while true; do
    psql -c "SELECT * FROM pgraft.get_cluster_status();"
    sleep 60
done
```

## Performance Tuning

### Network Latency

**Low latency (<10ms):**
```ini
pgraft.election_timeout = 1000  # 1 second
pgraft.heartbeat_interval = 100 # 100ms
```

**Medium latency (10-50ms):**
```ini
pgraft.election_timeout = 2000  # 2 seconds
pgraft.heartbeat_interval = 200 # 200ms
```

**High latency (>50ms):**
```ini
pgraft.election_timeout = 5000  # 5 seconds
pgraft.heartbeat_interval = 500 # 500ms
```

### Snapshot Frequency

```ini
# More frequent snapshots keep the raft log shorter (takes effect at restart)
pgraft.snapshot_count = 5000
```

## Security

### Network Security

- Use private networks or VPN for inter-node communication
- Configure firewalls to allow only necessary ports
- Raft traffic is unencrypted unless TLS is configured with
  `pgraft.cert_file` and `pgraft.key_file`; add
  `pgraft.client_cert_auth` for mutual certificate authentication

### Access Control

- Functions and views that show the state of the cluster are granted to
  `PUBLIC`; reading keys and values, and changing the cluster or the
  store, needs a grant (see
  [Privileges](../user-guide/sql-functions.md#privileges))
- Don't grant superuser to application users
- Use connection limits and pg_hba.conf appropriately

### Audit Logging

Enable PostgreSQL logging for pgraft operations:
```ini
log_statement = 'all'
log_line_prefix = '%t [%p]: [%l-1] user=%u,db=%d,app=%a,client=%h '
```

## Backup and Recovery

### What to Backup

1. **PostgreSQL data directory** - All database data
2. **pgraft data directory** (`pgraft.data_dir`) - Raft state and logs; restore it only to the node it came from (see [Behaviour and Limits](limits.md#raft-state-and-pgraftdata_dir))
3. **Configuration files** - postgresql.conf
4. **A snapshot of the key/value store** - a file from which a new cluster can be started, on any nodes

### Backup Strategy

```bash
# PostgreSQL data
pg_basebackup -D /backup/pgdata -Ft -z -P

# pgraft state
tar -czf /backup/pgraft-$(date +%Y%m%d).tar.gz $PGRAFT_DATA_DIR

# Configuration
cp $PGDATA/postgresql.conf /backup/

# Key/value store, from one running node
psql -c "SELECT * FROM pgraft.snapshot_export('/backup/kv-$(date +%Y%m%d).snap', consistent => true)"
```

The copy of `pgraft.data_dir` belongs to one node of one cluster. The
snapshot file belongs to none: use it to undo a mistake in the store, to
start again after every node was lost, or to copy the store to another
cluster. `pgraft.snapshot_verify()` checks a file and shows its revision and
number of keys. See
[Snapshot Files](../user-guide/sql-functions.md#snapshot-files) for both
functions and who may call them. The file holds every key and value,
unencrypted, and a salted hash of `pgraft.initial_cluster_token`; keep it as
private as the store.

### Recovery Procedure

1. Stop PostgreSQL
2. Restore data from backup
3. Restore pgraft state
4. Restore configuration
5. Start PostgreSQL
6. Verify cluster rejoins

### Starting a New Cluster from a Snapshot

The new cluster has the keys, revisions, leases, history, and the
[client users and roles](../user-guide/configuration.md#users-and-roles-in-the-store)
of the snapshot, and nothing else of the old one: another cluster ID, a raft log
that begins at the snapshot, and the members its own
`pgraft.initial_cluster` lists. There can be more or fewer of them than
before.

1. Check the file and note its checksum:

    ```sql
    SELECT revision, keys, checksum FROM pgraft.snapshot_verify('/backup/kv.snap');
    ```

2. If the new cluster replaces the old one, stop the old members, and the
   clients that use them.
3. Copy the file to every node of the new cluster, readable by the operating
   system user that runs PostgreSQL. Compare the checksums.
4. On every node, stop PostgreSQL, move the contents of `pgraft.data_dir`
   away so that it is empty, and set:

    ```ini
    pgraft.initial_snapshot = '/backup/kv.snap'
    pgraft.initial_cluster = 'node1=http://10.0.0.1:7001,...'  # the same on every node
    pgraft.initial_cluster_state = 'new'
    pgraft.initial_cluster_token = 'A-NEW-RANDOM-TOKEN'        # the same on every node
    ```

5. Start PostgreSQL on every node. A leader is elected once a majority runs.
6. Check that every node returns the same `pgraft.get_cluster_id()` and
   `pgraft.kv_revision()`, and look for errors in the server logs.
7. Remove `pgraft.initial_snapshot` from the configuration. It can wait for
   the next restart: a node that has started from the file ignores the
   setting, with a warning, also if the file is gone.

**Client users.** If the users in the store were enabled when the snapshot was
taken, they are in the new cluster too: clients log in with the same passwords,
and tokens of the old cluster are refused. If nobody knows a password that
works, set one with `pgraft.auth_user_password()` on the leader.

**The old cluster.** The token of the old cluster is refused, so that a
member of it that still runs, or comes back, fails authentication and cannot
mix with the new cluster.

**Refusals.** A node with raft state or a key/value store in
`pgraft.data_dir` is not restored: raft does not start on it, the server log
says why, and its state is left as it is. The same holds for a file that is
damaged or was written by a machine with another byte order.

**Every member needs the same file.** Each one starts from its own copy, and
tells the others which file and which `pgraft.initial_cluster` it started
with. Members that differ in either exchange no raft messages, and both log
an error that names the other. The same goes for a member that was started
without the file. If a majority agrees, it forms the cluster and the others
stay out of it; if no majority agrees there is no leader. Empty
`pgraft.data_dir` on the nodes that are wrong and start them again with the
right file and list. The path of the file may differ between nodes. A node
added to the cluster later with `pgraft.initial_cluster_state = 'existing'`
needs no file.

**Leases.** Leases are restored with their keys, whatever time has passed
since the snapshot. The new leader gives each its full time to live again. A
lease that no client keeps alive expires after that, and its keys are
deleted. A lock held under a lease when the snapshot was taken is therefore
held again for that long.

**Revisions and clients.** Revisions go on from that of the snapshot. If the
old cluster made writes after it, the new cluster uses their revisions again
for other writes. A client of the old cluster must therefore forget what it
knows, read the store anew and start its watches from the revision it then
finds. The raft term starts over too.

## Recovering from the Loss of a Majority

If a majority of the members is lost for good, for example two nodes of
three with their disks, the members that are left can never elect a
leader or commit anything again, and they cannot add or remove members
either. `pgraft.force_new_cluster` is the way out: it restarts one
surviving node as a cluster of one, from its own raft state, and the
other members are then added back as new members.

Use it only when the lost members will never run again with their old
raft state. It overrides raft's safety rules, and nothing but the
operator stands between it and a split cluster.

### Procedure

1. Make sure every other member is stopped for good. Stop PostgreSQL on
   any that still runs, and remove or move away its `pgraft.data_dir`
   so that it cannot come back by accident.
2. Choose the survivor. If more than one node is left, take the one
   that has applied the most, by comparing `"raftAppliedIndex"` in
   `pgraft.endpoint_status` on each, and stop the others like the lost
   ones; they will be added back as new members.
3. On the survivor, set `pgraft.force_new_cluster = on` in
   `postgresql.conf` and restart PostgreSQL. Leave its
   `pgraft.data_dir` and the other settings as they are.
4. Check the server log. The node reports that it is now the only
   member and which members it removed, and
   `SELECT pgraft.is_leader();` returns `t` within a few election
   timeouts. The key/value store holds what it held before.
5. Add the other members back one at a time, each as a new member with
   an empty `pgraft.data_dir` and
   `pgraft.initial_cluster_state = 'existing'`, as described in
   [Adding a Node](../user-guide/cluster-operations.md#adding-a-node).
   A new member may take the ID and address of a lost one. Wait for
   each to catch up before adding the next: once the second member is
   added, nothing commits until it is running.
6. Set `pgraft.force_new_cluster = off`, or remove the line, and restart
   the survivor at a convenient time.

### What the Setting Does

At startup the node appends one configuration change per other member
to its own raft log, removing it, and marks its whole log as committed.
Raft then starts normally, applies those changes, and the node elects
itself. Nothing is taken out of the log or the key/value store.

The recovery runs once. The node records it in `pgraft_recovery.json`
in `pgraft.data_dir`, and while that file exists the setting is ignored,
so a later restart with the setting still on does not drop the members
added since. Starting the node with the setting off removes the file,
after which the setting can be used for another recovery.

The server log carries a warning when the worker starts and about once
a minute for as long as the setting is on.

The recovery is refused, and the worker does not start raft, when:

- anything accepts a TCP connection at the peer address of another
  member, whether from the stored membership or from
  `pgraft.initial_cluster`. The check does not ask what is listening:
  free the address, or turn the setting off. PostgreSQL restarts the
  worker after `pgraft.worker_restart_delay` (default 5 seconds), which
  repeats the check.
- the node has no raft state, or its own log does not list it as a
  voting member.

### Risks

- **Split cluster.** The check for live members only sees members that
  are reachable at that moment. A member that is merely partitioned
  away, or powered off, still has the old membership. If two such
  members of a three-node cluster meet again they form a majority of
  the old cluster, elect a leader and accept writes that the recovered
  cluster never sees, under the same cluster token. Never start a lost
  member again with its old `pgraft.data_dir`.
- **Lost writes.** The survivor keeps everything in its own log, but a
  write that the lost majority committed and the survivor never
  received is gone. Choosing the survivor that has applied the most
  keeps this as small as it can be.
- **Writes that were never acknowledged may appear.** Entries at the
  end of the survivor's log that were not yet committed are committed
  by the recovery, as they would be if the node had won an ordinary
  election. A client that saw such a write time out may find it
  applied.
- **Single point of failure.** Until the second member has joined and
  caught up, the survivor is the only copy of the cluster's state.

## Resources

- **Detailed monitoring**: [Monitoring Guide](monitoring.md)
- **Problem solving**: [Troubleshooting Guide](troubleshooting.md)
- **Production tips**: [Best Practices](best-practices.md)
- **Understanding internals**: [Architecture](../concepts/architecture.md)

