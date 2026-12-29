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

### Lag of Each Member

On the leader:

```sql
SELECT node_id, state, lag_entries, last_contact_ms FROM pgraft.peer_stats;
```

**What to monitor:**

- **lag_entries**: Raft log entries the member does not have yet
- **state**: `replicate` in normal operation
- **last_contact_ms**: Time since the leader last heard from the member

The view is empty on every other node; [below](#pgraftpeer_stats) are all
its columns.

### Applied Index

On any node, the raft index of the last entry it has applied to its
key/value store:

```sql
SELECT pgraft.get_applied_index();
```

## Cumulative Statistics

The functions above show the state of a node at one moment. The views
`pgraft.stats` and `pgraft.peer_stats` add counters that only grow, so a
monitoring system can turn them into rates, and the progress of every
member as the leader sees it. Both are readable by `PUBLIC`.

The counters belong to the node they are read on. They start at zero when
the server starts and when `pgraft.stats_reset()` is called, and they
survive a restart of the background worker. The worker brings them up to
date about twice a second, so a count can be up to half a second behind.

### `pgraft.stats`

One row.

| Column | Meaning |
|--------|---------|
| `proposals` | Entries and membership changes this node handed to raft |
| `proposals_failed` | Of those, the ones raft did not accept, for example because there was no leader |
| `entries_committed` | Log entries this node learned were committed, of every kind |
| `entries_applied` | Committed entries the worker applied to the key/value store |
| `leader_changes` | Times this node learned of a leader other than the one it knew |
| `elections` | Elections this node started |
| `snapshots_sent` | Snapshots this node sent, whole, to a member that was too far behind for the log |
| `snapshots_received` | Snapshots this node installed |
| `peer_send_failures` | Raft messages, and snapshots, that could not be sent to a peer |
| `commits_timed` | Entries whose commit this node timed, which it does only as leader |
| `commit_time` | Total time, in milliseconds, from the leader writing each of those entries to its log until a majority had it |
| `apply_time` | Total time, in milliseconds, the `entries_applied` entries waited between being committed and being applied |
| `stats_reset` | When the counters were last set to zero |

`commit_time` and `apply_time` are totals. Divide them by `commits_timed`
and `entries_applied` for an average, or take the difference between two
readings for the average over that interval.

```sql
-- Average commit and apply time since the last reset, in milliseconds
SELECT round((commit_time / nullif(commits_timed, 0))::numeric, 3) AS avg_commit_ms,
       round((apply_time / nullif(entries_applied, 0))::numeric, 3) AS avg_apply_ms
  FROM pgraft.stats;

-- Is the cluster stable?  Both should stay where they are.
SELECT leader_changes, elections, stats_reset FROM pgraft.stats;

-- Is this node having trouble reaching its peers?
SELECT peer_send_failures, proposals_failed FROM pgraft.stats;

-- Entries committed but not yet applied on this node
SELECT s.entries_committed, s.entries_applied, q.queue_depth
  FROM pgraft.stats s, pgraft.apply_queue_status q;
```

`entries_committed` counts every committed entry, including membership
changes and the empty entry a new leader writes, while `entries_applied`
counts only the entries that carry a key/value operation. The two are
therefore not expected to be equal.

### `pgraft.peer_stats`

One row for every other member, on the leader. Only the leader tracks the
progress of the other members, so the view is empty on every other node.

| Column | Meaning |
|--------|---------|
| `node_id` | The member |
| `state` | `replicate` in normal operation, `probe` while the leader is finding out what the member has, `snapshot` while it is being sent a snapshot |
| `match_index` | Last log entry known to be on the member |
| `next_index` | Next log entry the leader will send it |
| `lag_entries` | Entries in the leader's log that the member does not have yet |
| `last_contact_ms` | Milliseconds since a raft message last arrived from the member; `NULL` if none has arrived since this node started |
| `active` | Whether a message arrived within the last election timeout |
| `is_learner` | Whether the member is a non-voting learner |
| `oldest_version`, `latest_version` | The [cluster versions](best-practices.md#upgrading) that the member's release supports, as it announced when it last connected; `NULL` if it never has |

```sql
-- Replication lag of every follower, run on the leader
SELECT node_id, state, lag_entries, last_contact_ms
  FROM pgraft.peer_stats
 ORDER BY lag_entries DESC;

-- Members the leader has lost contact with or that have fallen behind
SELECT node_id, state, lag_entries, last_contact_ms
  FROM pgraft.peer_stats
 WHERE NOT active OR state <> 'replicate' OR lag_entries > 1000;
```

### Resetting

```sql
SELECT pgraft.stats_reset();
```

This sets the counters of `pgraft.stats` to zero on the node it is called
on and records the time in `stats_reset`. It does not change
`pgraft.peer_stats`, which holds no counters. Only a superuser, or a role
that has been granted `EXECUTE` on the function, can call it.

## Performance Metrics

### Key Metrics to Monitor

| Metric | SQL Query | Normal Range | Alert If |
|--------|-----------|--------------|----------|
| Term stability | `SELECT pgraft.get_term();` | Stable | Frequent changes |
| Leader stability | `SELECT pgraft.get_leader();` | Stable | Frequent changes |
| Worker state | `SELECT pgraft.get_worker_state();` | RUNNING | Not RUNNING |
| Elections | `SELECT elections, leader_changes FROM pgraft.stats;` | Not increasing | Increasing |
| Follower lag | `SELECT max(lag_entries) FROM pgraft.peer_stats;` (leader) | Near 0 | Growing |
| Send failures | `SELECT peer_send_failures FROM pgraft.stats;` | Not increasing | Increasing |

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

## Prometheus Metrics

With `pgraft.listen_client_urls` set, `GET /metrics` on the client port
returns the metrics of the node in the Prometheus text format. Scrape every
node: each one reports only what it knows itself.

```bash
curl -u monitoring http://127.0.0.1:2379/metrics
```

```yaml
# prometheus.yml
scrape_configs:
  - job_name: pgraft
    scheme: https
    tls_config:
      ca_file: /etc/prometheus/pgraft-ca.crt
    basic_auth:
      username: monitoring
      password_file: /etc/prometheus/pgraft-password
    static_configs:
      - targets: ['10.0.0.1:2379', '10.0.0.2:2379', '10.0.0.3:2379']
```

The request needs the same authentication as every other, unless
[`pgraft.client_api_metrics`](../user-guide/configuration.md#client-port) is
`public`; with `off` the metrics are not served. Give Prometheus a user of its
own in the password file, and a line in the
[access file](../user-guide/configuration.md#limiting-what-a-client-may-do)
that keeps it from changing or reading keys, for example
`monitoring:read:no-such-key`.

The endpoint answers without a leader, before the node has caught up, and
while PostgreSQL itself accepts no connections, as long as the background
worker runs. It does not wait for the worker: the figures of the store are
those the worker last reported, which it does about twice a second, and
`pgraft_worker_report_age_seconds` says how old they are. They are absent
until the first report.

All counters start at zero when the background worker starts, which
Prometheus recognizes. Unlike those in `pgraft.stats` they do not survive a
restart of the worker, and `pgraft.stats_reset()` does not change them.

### Names Shared with etcd

These have the name, type and meaning they have in etcd 3.5, so that
dashboards and alerts made for etcd can use them:

| Metric | Type | Meaning |
|--------|------|---------|
| `etcd_server_has_leader` | gauge | 1 if the node knows a leader |
| `etcd_server_is_leader` | gauge | 1 if the node is the leader |
| `etcd_server_is_learner` | gauge | 1 if the node is a learner |
| `etcd_server_leader_changes_seen_total` | counter | `leader_changes` of `pgraft.stats` |
| `etcd_server_proposals_committed_total` | gauge | Index of the last raft entry the node knows to be committed |
| `etcd_server_proposals_applied_total` | gauge | Index of the last raft entry the store reflects |
| `etcd_server_quota_backend_bytes` | gauge | Limit on the size of the store: `pgraft.quota_backend_bytes`, or the largest size pgraft allows if that is less |
| `etcd_debugging_mvcc_current_revision` | gauge | Revision of the store |

Panels that use other metrics of etcd stay empty. The size of the store is
among them: etcd reports the size of its database file, which pgraft does not
have, so its name is `pgraft_store_size_bytes`. Likewise etcd counts
proposals that timed out as failed, and pgraft only those that raft did not
accept.

### Raft

| Metric | Type | Meaning |
|--------|------|---------|
| `pgraft_info{member_id,version}` | gauge | Always 1 |
| `pgraft_raft_state{state}` | gauge | 1 for the current state, 0 for the others; `follower`, `pre_candidate`, `candidate` or `leader` |
| `pgraft_raft_leader_id` | gauge | Member ID of the leader, or 0 |
| `pgraft_raft_term` | gauge | Current term |
| `pgraft_raft_last_index` | gauge | Last entry in the node's raft log |
| `pgraft_raft_elections_total` | counter | `elections` of `pgraft.stats` |
| `pgraft_raft_proposals_total` | counter | `proposals` |
| `pgraft_raft_proposals_failed_total` | counter | `proposals_failed` |
| `pgraft_raft_entries_committed_total` | counter | `entries_committed` |
| `pgraft_raft_commits_timed_total` | counter | `commits_timed` |
| `pgraft_raft_commit_seconds_total` | counter | `commit_time`, in seconds |
| `pgraft_raft_snapshots_sent_total` | counter | `snapshots_sent` |
| `pgraft_raft_snapshots_received_total` | counter | `snapshots_received` |
| `pgraft_raft_peer_send_failures_total` | counter | `peer_send_failures` |

### Peers

Only the leader has these, one for every other member, with the member ID as
the label `peer`. They are the columns of
[`pgraft.peer_stats`](#pgraftpeer_stats).

| Metric | Type | Meaning |
|--------|------|---------|
| `pgraft_peer_state{peer,state}` | gauge | 1 for the current state, 0 for the others; `probe`, `replicate` or `snapshot` |
| `pgraft_peer_match_index{peer}` | gauge | `match_index` |
| `pgraft_peer_next_index{peer}` | gauge | `next_index` |
| `pgraft_peer_lag_entries{peer}` | gauge | `lag_entries` |
| `pgraft_peer_last_contact_seconds{peer}` | gauge | `last_contact_ms`, in seconds; absent if nothing has arrived from the member |
| `pgraft_peer_active{peer}` | gauge | `active` |
| `pgraft_peer_is_learner{peer}` | gauge | `is_learner` |

### Store

| Metric | Type | Meaning |
|--------|------|---------|
| `pgraft_worker_report_age_seconds` | gauge | Age of the other figures in this table |
| `pgraft_entries_applied_total` | counter | `entries_applied` of `pgraft.stats` |
| `pgraft_apply_seconds_total` | counter | `apply_time`, in seconds |
| `pgraft_store_size_bytes` | gauge | Size of the keys, values and leases, which is what the quota bounds |
| `pgraft_store_keys` | gauge | Number of keys |
| `pgraft_store_leases` | gauge | Number of leases |
| `pgraft_history_events` | gauge | Changes kept for watches |
| `pgraft_history_size_bytes` | gauge | Size of these changes |
| `pgraft_history_oldest_revision` | gauge | The history has every change after this revision |

### Client Port

| Metric | Type | Meaning |
|--------|------|---------|
| `pgraft_client_caught_up` | gauge | 1 once the node has caught up since its start and serves the store |
| `pgraft_client_connections` | gauge | Open connections |
| `pgraft_client_connections_limit` | gauge | `pgraft.client_api_max_connections` |
| `pgraft_client_connections_refused_total` | counter | Connections closed because of that limit |
| `pgraft_client_streams` | gauge | Open watches and streams of keepalives |
| `pgraft_client_requests_total{endpoint,code}` | counter | Requests that have ended, by HTTP status |
| `pgraft_client_request_duration_seconds{endpoint}` | summary | `_sum` and `_count` of the time requests took, without quantiles; streams are left out |

`endpoint` is the path without `/v3`, `/v3beta` or `/v3alpha`, such as
`/kv/range`. All paths that do not exist are counted as `other`. For a gRPC
call it is the method, such as `/etcdserverpb.KV/Range`, and `code` is the
HTTP status that belongs to its gRPC code, or 499 if the client gave the call
up. gRPC calls that do not exist or are over the limit are not counted. A
stream is counted when it ends, with the status it began with. No label holds a key, a
value, the name of a client or anything else a client sent.

### Example Alerts

Adjust the thresholds and durations to your cluster.

```yaml
groups:
  - name: pgraft
    rules:
      - alert: PgraftDown
        expr: up{job="pgraft"} == 0
        for: 1m
        annotations:
          summary: "{{ $labels.instance }} does not answer: the server or the background worker is down"

      - alert: PgraftNoLeader
        expr: etcd_server_has_leader{job="pgraft"} == 0
        for: 1m
        annotations:
          summary: "{{ $labels.instance }} knows no leader"

      - alert: PgraftLeaderChanges
        expr: increase(etcd_server_leader_changes_seen_total{job="pgraft"}[15m]) > 3
        annotations:
          summary: "{{ $labels.instance }} has seen the leader change repeatedly"

      - alert: PgraftMemberSilent
        expr: pgraft_peer_active == 0
        for: 1m
        annotations:
          summary: "The leader does not hear from member {{ $labels.peer }}"

      - alert: PgraftMemberLags
        expr: pgraft_peer_lag_entries > 1000
        for: 5m
        annotations:
          summary: "Member {{ $labels.peer }} is {{ $value }} raft entries behind"

      - alert: PgraftNotCaughtUp
        expr: pgraft_client_caught_up == 0
        for: 5m
        annotations:
          summary: "{{ $labels.instance }} has not caught up since its start"

      - alert: PgraftWorkerBusy
        expr: pgraft_worker_report_age_seconds > 10
        for: 1m
        annotations:
          summary: "The background worker of {{ $labels.instance }} is stuck or overloaded"

      - alert: PgraftStoreNearlyFull
        expr: pgraft_store_size_bytes / etcd_server_quota_backend_bytes > 0.8
        for: 5m
        annotations:
          summary: "The store of {{ $labels.instance }} is at {{ $value | humanizePercentage }} of its quota"

      - alert: PgraftClientErrors
        expr: sum by (instance) (rate(pgraft_client_requests_total{code=~"5.."}[5m])) > 0.1
        for: 5m
        annotations:
          summary: "{{ $labels.instance }} fails requests of clients"
```

The average time an entry took to be committed, on the leader:

```
rate(pgraft_raft_commit_seconds_total[5m]) / rate(pgraft_raft_commits_timed_total[5m])
```

## Other Monitoring Systems

Without the client port, or for a system that does not read the Prometheus
format, poll the functions and views on this page over SQL, for example
`pgraft.is_leader()`, `pgraft.get_term()`, `pgraft.get_leader()`,
`pgraft.stats` and `pgraft.peer_stats`.

## Log Files

### PostgreSQL Logs

pgraft logs to PostgreSQL's standard log:

```bash
tail -f /path/to/postgresql/log/postgresql-*.log | grep pgraft
```

### Log Levels

Enable debug logging:

```sql
ALTER SYSTEM SET pgraft.log_level = 'debug';
SELECT pg_reload_conf();
```

Disable debug logging:

```sql
ALTER SYSTEM RESET pgraft.log_level;
SELECT pg_reload_conf();
```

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
SELECT leader_changes FROM pgraft.stats;
-- Alert if it grows by more than 3 in a minute
```

### Warning Alerts

**Replication Lag:**
```sql
-- On the leader
SELECT max(lag_entries) > 100 FROM pgraft.peer_stats;
-- Alert if true
```

**Term Increasing:**
```sql
-- Monitor pgraft.get_term()
-- Warn if increases (indicates elections happening)
```

## Health Check Endpoint

With `pgraft.listen_client_urls` set, `GET /health` on the client port
answers with status 200 if the node knows a raft leader, has caught up
with the cluster since it was started, and its background worker responds,
and with 503 otherwise. With `GET /health?serializable=true` it does not
have to know a leader. Unlike etcd's, the request needs the same
authentication as every other; see
[Client Port](../user-guide/configuration.md#client-port).

```bash
curl http://127.0.0.1:2379/health
# {"health":"true","reason":""}
```

To check over SQL instead, create a function for load balancers:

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
- [ ] Check log statistics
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
\echo 'Replication (on the leader)'
\echo '==========================='
SELECT node_id, state, lag_entries, last_contact_ms FROM pgraft.peer_stats;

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

