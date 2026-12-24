# Monitoring

This page describes how to monitor your pgraft cluster for health, performance, and troubleshooting.

## Quick Health Check

Run this query on any node to get a quick overview:

```sql
SELECT 
    pgraft.is_leader() as is_leader,
    pgraft.get_term() as term,
    pgraft.get_leader() as leader_id,
    pgraft.get_worker_state() as worker;
```

**Expected output:**
```
 is_leader | term | leader_id | worker  
-----------+------+-----------+---------
 f         |   42 |         1 | RUNNING
```

## Cluster Status

### Get Detailed Cluster Status

```sql
SELECT * FROM pgraft.get_cluster_status();
```

**Output includes:**
- Current term
- Leader ID
- Node state (Leader/Follower/Candidate)
- Number of nodes in cluster

### List All Nodes

```sql
SELECT * FROM pgraft.get_nodes();
```

**Sample output:**
```
 node_id |   address   | port | is_leader 
---------+-------------+------+-----------
       1 | 127.0.0.1   | 7001 | t
       2 | 127.0.0.1   | 7002 | f
       3 | 127.0.0.1   | 7003 | f
```

## Worker Status

### Check Background Worker

The background worker is responsible for driving the Raft consensus:

```sql
SELECT pgraft.get_worker_state();
```

**Possible states:**
- `RUNNING`: Normal operation
- `STOPPED`: Worker not running
- `ERROR`: Worker encountered error

### Troubleshoot Worker Issues

If worker is not running:

```sql
-- 1. Check if extension is loaded
SELECT * FROM pg_extension WHERE extname = 'pgraft';

-- 2. Check shared_preload_libraries
SHOW shared_preload_libraries;

-- Should include 'pgraft'
```

## Replication Monitoring

### Applied Index

Every node reports the raft index of the last entry it has applied to its
key/value store:

```sql
SELECT pgraft.get_applied_index();
```

Run it on the leader and on each follower, at about the same time. The
difference is the number of raft entries the follower is behind. No function
shows the progress of all followers in one place in this release.

!!! note "Not the `log_*` functions"
    `pgraft.log_get_stats()` and `pgraft.log_get_replication_status()`
    describe a separate log in the memory of one node. They say nothing
    about raft replication.

### Apply Queue

```sql
SELECT queue_depth, last_applied_index, retry_index, retry_attempts
  FROM pgraft.apply_queue_status;
```

**What to monitor:**

- **queue_depth**: Entries waiting to be applied; normally 0 or close to it
- **retry_index**: Entry that the worker is retrying after a failure,
  normally `NULL`. No later entry is applied until it succeeds

### Reachable Members

On the leader:

```sql
SELECT "memberID", "peerURLs", status FROM pgraft.member_list;
```

`unavailable` marks a member the leader has not heard from within the last
election timeout.

## Performance Metrics

### Key Metrics to Monitor

| Metric | SQL Query | Normal Range | Alert If |
|--------|-----------|--------------|----------|
| Term stability | `SELECT pgraft.get_term();` | Stable | Frequent changes |
| Leader stability | `SELECT pgraft.get_leader();` | Stable | Frequent changes |
| Worker state | `SELECT pgraft.get_worker_state();` | RUNNING | Not RUNNING |
| Replication lag | `SELECT pgraft.get_applied_index();` | About the same on every node | Large or growing difference to the leader |

### Monitoring Script

Create a monitoring script that runs periodically:

```sql
-- monitoring.sql
\set QUIET on
\pset format unaligned
\pset fieldsep ','
\pset tuples_only on

SELECT 
    now() as timestamp,
    pgraft.is_leader() as is_leader,
    pgraft.get_term() as term,
    pgraft.get_leader() as leader_id,
    pgraft.get_worker_state() as worker_state;

\pset tuples_only off
```

Run it:
```bash
psql -f monitoring.sql >> pgraft_metrics.csv
```

## External Monitoring Systems

pgraft does not expose a Prometheus (or any other HTTP) metrics
endpoint, and `pgraft.listen_metrics_urls` and `pgraft.metrics` are
accepted but ignored. To monitor pgraft from Prometheus or a similar
system, have a SQL exporter poll the functions and views on this page,
for example `pgraft.is_leader()`, `pgraft.get_term()`,
`pgraft.get_leader()` and `pgraft.get_applied_index()`.

## Log Files

### PostgreSQL Logs

pgraft logs to PostgreSQL's standard log:

```bash
tail -f /path/to/postgresql/log/postgresql-*.log | grep pgraft
```

### Log Levels

For debug messages from the background worker, raise the server's log level:

```sql
ALTER SYSTEM SET log_min_messages = 'debug2';
SELECT pg_reload_conf();
```

This affects every process of the server. To go back:

```sql
ALTER SYSTEM RESET log_min_messages;
SELECT pg_reload_conf();
```

`pgraft.set_debug()` and `pgraft.log_level` have no effect.

### Important Log Messages

**Normal operation:**
```
pgraft: Background worker started
pgraft: Raft node initialized, node_id=1
pgraft: Elected as leader in term 5
pgraft: Heartbeat sent to node 2
```

**Warning signs:**
```
pgraft: Election timeout, starting election
pgraft: Lost leadership, stepping down
pgraft: Failed to replicate to majority
```

**Errors:**
```
pgraft: Cannot add node - this node is not the leader
pgraft: Failed to persist HardState
pgraft: Network connection failed to node 2
```

## Alerting

### Critical Alerts

Set up alerts for these conditions:

**No Leader:**
```sql
SELECT pgraft.get_leader() = 0;
-- Alert if true for > 10 seconds
```

**Worker Not Running:**
```sql
SELECT pgraft.get_worker_state() != 'RUNNING';
-- Alert immediately
```

**Frequent Leader Changes:**
```sql
-- Monitor pgraft.get_term()
-- Alert if changes > 3 times per minute
```

### Warning Alerts

**Replication Lag:**
```sql
-- Compare pgraft.get_applied_index() on each follower with the leader
-- Warn if a follower stays more than 100 entries behind
```

**Entry That Cannot Be Applied:**
```sql
SELECT retry_index IS NOT NULL FROM pgraft.apply_queue_status;
-- Alert if true for > 1 minute
```

**Term Increasing:**
```sql
-- Monitor pgraft.get_term()
-- Warn if increases (indicates elections happening)
```

## Health Check Endpoint

Create a health check function for load balancers:

```sql
CREATE OR REPLACE FUNCTION pgraft_health_check()
RETURNS json AS $$
DECLARE
    result json;
BEGIN
    SELECT json_build_object(
        'healthy', pgraft.get_worker_state() = 'RUNNING',
        'is_leader', pgraft.is_leader(),
        'leader_id', pgraft.get_leader(),
        'term', pgraft.get_term()
    ) INTO result;
    
    RETURN result;
END;
$$ LANGUAGE plpgsql;

-- Usage
SELECT pgraft_health_check();
```

**Output:**
```json
{
  "healthy": true,
  "is_leader": false,
  "leader_id": 1,
  "term": 42
}
```

## Monitoring Checklist

Daily:
- [ ] Check worker state on all nodes
- [ ] Verify leader is elected
- [ ] Check for errors in logs

Weekly:
- [ ] Review term changes (should be stable)
- [ ] Compare the applied index of all nodes
- [ ] Verify all nodes are in cluster

Monthly:
- [ ] Review performance metrics
- [ ] Check disk usage for log storage
- [ ] Test failover scenarios

## Example Monitoring Dashboard

Here's a sample SQL script for a monitoring dashboard:

```sql
-- pgraft_dashboard.sql

\echo 'Cluster Overview'
\echo '================'
SELECT 
    'Leader ID' as metric, 
    pgraft.get_leader()::text as value
UNION ALL
SELECT 
    'Current Term', 
    pgraft.get_term()::text
UNION ALL
SELECT 
    'Worker State', 
    pgraft.get_worker_state();

\echo ''
\echo 'Cluster Nodes'
\echo '============='
SELECT * FROM pgraft.get_nodes();

\echo ''
\echo 'Applied Entries'
\echo '==============='
SELECT queue_depth, last_applied_index, retry_index
  FROM pgraft.apply_queue_status;

\echo ''
\echo 'Node Status'
\echo '==========='
SELECT 
    CASE WHEN pgraft.is_leader() THEN 'LEADER' ELSE 'FOLLOWER' END as role,
    pgraft.get_worker_state() as worker;
```

Run it:
```bash
psql -f pgraft_dashboard.sql
```

