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

pgraft does not expose a metrics endpoint. To feed an external system
such as Prometheus, poll the SQL functions and views above, for example
with a SQL exporter. `pgraft.stats` holds cumulative counters and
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

- Read-only pgraft functions and the etcd-compatible views are granted
  to `PUBLIC`; functions that change cluster or key/value state are
  revoked from `PUBLIC` and can be granted to chosen roles (see
  [Privileges](../user-guide/sql-functions.md#privileges))
- Other roles also need `USAGE` on the `pgraft` schema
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

### Backup Strategy

```bash
# PostgreSQL data
pg_basebackup -D /backup/pgdata -Ft -z -P

# pgraft state
tar -czf /backup/pgraft-$(date +%Y%m%d).tar.gz $PGRAFT_DATA_DIR

# Configuration
cp $PGDATA/postgresql.conf /backup/
```

### Recovery Procedure

1. Stop PostgreSQL
2. Restore data from backup
3. Restore pgraft state
4. Restore configuration
5. Start PostgreSQL
6. Verify cluster rejoins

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

