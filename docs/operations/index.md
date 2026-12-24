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
SELECT * FROM pgraft.apply_queue_status;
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
2. Restore failed nodes or add new ones
3. Once quorum restored, leader will be elected
4. Cluster resumes normal operation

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
- `pgraft.get_applied_index()` - Raft index this node has applied
- `pgraft.apply_queue_status` - Entries waiting to be applied
- `pgraft.get_worker_state()` - Background worker status
- `pgraft.is_leader()` - Leadership status

### External Monitoring

pgraft does not expose a metrics endpoint. To feed an external system
such as Prometheus, poll the SQL functions and views above, for example
with a SQL exporter.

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
- pgraft does not implement TLS; raft traffic is unencrypted, and the
  `pgraft.*` TLS settings are accepted but ignored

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

## Resources

- **Detailed monitoring**: [Monitoring Guide](monitoring.md)
- **Problem solving**: [Troubleshooting Guide](troubleshooting.md)
- **Production tips**: [Best Practices](best-practices.md)
- **Understanding internals**: [Architecture](../concepts/architecture.md)

