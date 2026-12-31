# SQL Functions & Tables Reference

Complete reference for all SQL functions, tables, and views provided by **pgraft**.

---

## Privileges

`CREATE EXTENSION pgraft` must be run by a superuser, because the
extension's script creates C-language functions. Everything it creates
lives in the `pgraft` schema, which is owned by the role that ran
`CREATE EXTENSION`.

**Schema.** `USAGE` on the `pgraft` schema is granted to `PUBLIC`, so every
role can use the views and the functions granted to `PUBLIC` below. That
includes reading all keys and values, with `pgraft.kv_get()` and
`pgraft.kv_list_keys()`. To keep pgraft to some roles, take the schema away
from `PUBLIC` and grant it to those:

```sql
REVOKE USAGE ON SCHEMA pgraft FROM PUBLIC;
GRANT USAGE ON SCHEMA pgraft TO monitoring_role;
```

**Functions.** pgraft revokes `EXECUTE` on every function from `PUBLIC`
and grants it back only on the read-only ones. Superusers can call
everything. To let another role call a restricted function, grant it
explicitly, for example:

```sql
GRANT EXECUTE ON FUNCTION pgraft.kv_put(text, text) TO app_writer;
```

| Function | Who can execute |
|----------|-----------------|
| `pgraft.get_cluster_status()` | `PUBLIC` |
| `pgraft.get_nodes()` | `PUBLIC` |
| `pgraft.get_nodes_from_raft()` | `PUBLIC` |
| `pgraft.is_leader()` | `PUBLIC` |
| `pgraft.get_leader()` | `PUBLIC` |
| `pgraft.get_term()` | `PUBLIC` |
| `pgraft.get_worker_state()` | `PUBLIC` |
| `pgraft.get_version()` | `PUBLIC` |
| `pgraft.get_queue_status()` | `PUBLIC` |
| `pgraft.get_command_status()` | `PUBLIC` |
| `pgraft.get_apply_queue_stats()` | `PUBLIC` |
| `pgraft.get_applied_index()` | `PUBLIC` |
| `pgraft.log_get_entry(bigint)` | `PUBLIC` |
| `pgraft.log_get_stats()` | `PUBLIC` |
| `pgraft.log_get_replication_status()` | `PUBLIC` |
| `pgraft.kv_get(text)` | `PUBLIC` |
| `pgraft.kv_exists(text)` | `PUBLIC` |
| `pgraft.kv_list_keys()` | `PUBLIC` |
| `pgraft.kv_get_stats()` | `PUBLIC` |
| `pgraft.init()` | superuser, or granted roles |
| `pgraft.add_node(integer, text, integer)` | superuser, or granted roles |
| `pgraft.remove_node(integer)` | superuser, or granted roles |
| `pgraft.set_debug(boolean)` | superuser, or granted roles |
| `pgraft.test()` | superuser, or granted roles |
| `pgraft.log_append(bigint, text)` | superuser, or granted roles |
| `pgraft.log_commit(bigint)` | superuser, or granted roles |
| `pgraft.log_apply(bigint)` | superuser, or granted roles |
| `pgraft.log_sync_with_leader()` | superuser, or granted roles |
| `pgraft.replicate_entry(text)` | superuser, or granted roles |
| `pgraft.kv_put(text, text)` | superuser, or granted roles |
| `pgraft.kv_delete(text)` | superuser, or granted roles |
| `pgraft.kv_put_local(text, text)` | superuser, or granted roles |
| `pgraft.kv_delete_local(text)` | superuser, or granted roles |
| `pgraft.kv_compact()` | superuser, or granted roles |
| `pgraft.kv_reset()` | superuser, or granted roles |
| `pgraft.record_applied_index(bigint)` | superuser, or granted roles |

**Views.** `SELECT` is granted to `PUBLIC` on every view. The views
only call functions that `PUBLIC` can already execute, so this exposes
nothing more. pgraft creates no tables.

---

## Cluster Management Functions

### `pgraft.init()`
Kept for compatibility. It does **not** start or configure raft: raft
runs only in the pgraft background worker, which starts with the server
when pgraft is in `shared_preload_libraries`, and takes its initial
members from `pgraft.initial_cluster`. The function only reports
whether the worker has initialized raft.

```sql
SELECT pgraft.init();
```

**Returns:** `boolean`

Do not call it as part of setting up a cluster.

---

### `pgraft.add_node(node_id integer, address text, port integer)`
Add a member to a cluster that is already running. The initial members
are not added this way; they come from `pgraft.initial_cluster`.

```sql
-- Must be called on the leader
SELECT pgraft.add_node(4, '192.168.1.104', 7001);
```

**Parameters:**
- `node_id` - The new member's raft ID: its position in its own `pgraft.initial_cluster`
- `address` - Host of the new member's raft peer listener. An IPv6 address may be given in brackets, and is always shown in them
- `port` - The new member's raft peer port (not its PostgreSQL port)

**Returns:** `boolean` - `true` once the change has been applied, `false`
if it failed (a warning gives the reason), or `NULL` if no outcome was
reported within 30 seconds; a change that has been begun may still take effect, and
`pgraft.command_status` shows it. A change that has not been
begun when the wait ends, also because the statement is cancelled or the
session ends, is withdrawn and will not be made; after 30 seconds the
function then returns `false`. Adding a node that is already a member
returns `true`, so the call can be retried.

The new member must be started with `pgraft.initial_cluster_state =
'existing'`; see
[Adding a Node](cluster-operations.md#adding-a-node).

!!! note "Leader Only"
    This function must be called on the leader node. The background worker proposes the change, which is replicated to all cluster members, and the function waits until it has been applied. On any other node it raises an error that names the current leader. Make one membership change at a time.

---

### `pgraft.remove_node(node_id integer)`
Remove a node from the Raft cluster.

```sql
SELECT pgraft.remove_node(3);
```

**Returns:** `boolean` - as for `add_node`. Removing a node that is not a
member returns `true`.

A cluster needs a voting member, so removing the only one is refused with
an error. Add another member first. A change made while an earlier one is not committed yet
returns `false`, with a warning that says so; run it again once the earlier
one has finished.

!!! warning "Leader Only"
    Must be called on the leader node. Like `add_node`, it waits until the change has been applied.

---

### `pgraft.get_cluster_status()`
Get comprehensive cluster status information.

```sql
SELECT * FROM pgraft.get_cluster_status();
```

**Returns TABLE:**

| Column               | Type    | Description                     |
|----------------------|---------|--------------------------------|
| node_id              | integer | Current node's ID              |
| current_term         | bigint  | Current Raft term              |
| leader_id            | bigint  | Current leader's ID            |
| state                | text    | Node state (leader/follower)   |
| num_nodes            | integer | Number of cluster nodes        |
| messages_processed   | bigint  | Raft messages sent and received since the server started |
| heartbeats_sent      | bigint  | Heartbeats sent to other members since then |
| elections_triggered  | bigint  | Elections started by this node since then |

---

### `pgraft.get_nodes()`
Get list of all nodes in the cluster.

```sql
SELECT * FROM pgraft.get_nodes();
```

**Returns TABLE:**

| Column     | Type    | Description              |
|------------|---------|--------------------------|
| node_id    | integer | Node ID                  |
| address    | text    | Node address             |
| port       | integer | Raft communication port  |
| is_leader  | boolean | Is this node the leader? |

---

### `pgraft.get_nodes_from_raft()`
Get nodes directly from Raft cluster state (works on replicas).

```sql
SELECT pgraft.get_nodes_from_raft();
```

**Returns:** `text` - JSON array of nodes, one object per configured member

| Field   | Type            | Description                                      |
|---------|-----------------|--------------------------------------------------|
| id      | integer         | Raft node ID                                     |
| name    | string          | Member name from `pgraft.initial_cluster`        |
| address | string          | Raft peer address                                |
| active  | boolean or null | Whether the answering node considers it reachable |

`active` describes what the node answering the query has itself observed, so
its meaning depends on that node's role:

- **On the leader** every follower answers heartbeats, so the flag is
  authoritative: `true` if a Raft message arrived from the member within the
  last election timeout, `false` otherwise.
- **On any other node** the flag is `true` for the node itself and for a peer
  heard from within the last election timeout, `false` for a leader that has
  gone silent, and `null` for members the node cannot observe. A follower
  exchanges messages only with the leader, so the other followers are normally
  `null`.

Ask the leader when you need to know which members are up. The list is read
from a state file that the background worker refreshes about twice a second,
so it can lag the cluster by that much.

---

### `pgraft.is_leader()`
Check if current node is the Raft leader.

```sql
SELECT pgraft.is_leader();
```

**Returns:** `boolean` - `true` if leader, `false` otherwise

---

### `pgraft.get_leader()`
Get the current leader's node ID.

```sql
SELECT pgraft.get_leader();
```

**Returns:** `bigint` - Leader node ID (0 if no leader)

---

### `pgraft.get_term()`
Get the current Raft term.

```sql
SELECT pgraft.get_term();
```

**Returns:** `bigint` - Current term number

---

### `pgraft.get_worker_state()`
Get background worker status information.

```sql
SELECT pgraft.get_worker_state();
```

**Returns:** `text` - `INITIALIZING`, `RUNNING`, `STOPPING` or `STOPPED`

---

### `pgraft.get_version()`
Get pgraft extension version.

```sql
SELECT pgraft.get_version();
```

**Returns:** `text` - Version string

---

## Diagnostic & Debug Functions

### `pgraft.test()`
Kept for compatibility. It needs the raft layer, which only the background
worker loads, so in a session it always returns `false`. Use
`pgraft.get_worker_state()` to see whether pgraft runs.

```sql
SELECT pgraft.test();
```

**Returns:** `boolean` - `false`

---

### `pgraft.set_debug(enabled boolean)`
Kept for compatibility. It has no effect, because it changes only the
session that calls it, while raft runs in the background worker. For debug
messages from the worker set `log_min_messages` to `debug2` in
`postgresql.conf` and reload the server.

```sql
SELECT pgraft.set_debug(true);
```

**Returns:** `boolean`

---

## Log Functions

These functions work on a log of their own, kept in the memory of one node.
It is not the raft log: it is not replicated, it is lost at a restart, and
`pgraft.kv_put()` does not use it. To see how far a node has applied the
raft log, use `pgraft.get_applied_index()`.

`log_append`, `log_commit` and `log_apply` return `true` when the command has
been queued for the background worker. Whether it succeeded is shown by
`pgraft.command_status`.

### `pgraft.log_append(term bigint, data text)`
Append an entry to this log.

```sql
SELECT pgraft.log_append(1, 'test data');
```

**Returns:** `boolean` - `true` once the command is queued

---

### `pgraft.log_commit(index bigint)`
Mark a log entry as committed.

```sql
SELECT pgraft.log_commit(100);
```

**Returns:** `boolean` - `true` once the command is queued

---

### `pgraft.log_apply(index bigint)`
Apply a committed log entry.

```sql
SELECT pgraft.log_apply(100);
```

**Returns:** `boolean` - `true` once the command is queued

---

### `pgraft.log_get_entry(index bigint)`
Get a specific log entry.

```sql
SELECT pgraft.log_get_entry(100);
```

**Returns:** `text` - one line that describes the entry

---

### `pgraft.log_get_stats()`
Get statistics of this log.

```sql
SELECT * FROM pgraft.log_get_stats();
```

**Returns TABLE:**

| Column        | Type   | Description                              |
|---------------|--------|------------------------------------------|
| log_size      | bigint | Entries currently in the log             |
| last_index    | bigint | Index of the newest entry                |
| commit_index  | bigint | Highest index known to be committed      |
| last_applied  | bigint | Highest index marked as applied          |
| replicated    | bigint | Always 0, as this log is not replicated  |
| committed     | bigint | Entries committed                        |
| applied       | bigint | Entries applied                          |
| errors        | bigint | Errors encountered while applying        |

---

### `pgraft.log_get_replication_status()`
Returns the same row as `pgraft.log_get_stats()`. It does not show other
nodes.

```sql
SELECT * FROM pgraft.log_get_replication_status();
```

**Returns TABLE:**

| Column        | Type   | Description                              |
|---------------|--------|------------------------------------------|
| log_size      | bigint | Entries currently in the log             |
| last_index    | bigint | Index of the newest entry                |
| commit_index  | bigint | Highest index known to be committed      |
| last_applied  | bigint | Highest index marked as applied          |
| replicated    | bigint | Always 0, as this log is not replicated  |
| committed     | bigint | Entries committed                        |
| applied       | bigint | Entries applied                          |
| errors        | bigint | Errors encountered while applying        |

---

### `pgraft.log_sync_with_leader()`
Kept for compatibility. It synchronizes nothing.

```sql
SELECT pgraft.log_sync_with_leader();
```

**Returns:** `boolean`

---

## Key-Value Store Functions

### `pgraft.kv_put(key text, value text)`
Store a key-value pair (Raft-replicated).

```sql
SELECT pgraft.kv_put('config/setting', 'value123');
```

**Returns:** `true` when the operation has been committed and applied on the
leader, `false` on a known rejection, or SQL `NULL` when pgraft has not
confirmed the operation within ten seconds. A timed-out operation can still
be applied; use the client ID shown in the warning to check
`pgraft.command_status`.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_get(key text)`
Retrieve a value by key.

```sql
SELECT pgraft.kv_get('config/setting');
```

**Returns:** `text` - Value or NULL if not found

---

### `pgraft.kv_delete(key text)`
Delete a key-value pair (Raft-replicated).

```sql
SELECT pgraft.kv_delete('config/setting');
```

**Returns:** the same outcomes as `pgraft.kv_put()`. Deleting a missing
key is a successful no-op once the operation has been committed and applied.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_exists(key text)`
Check if a key exists.

```sql
SELECT pgraft.kv_exists('config/setting');
```

**Returns:** `boolean`

---

### `pgraft.kv_list_keys()`
List all keys in the store.

```sql
SELECT pgraft.kv_list_keys();
```

**Returns:** `text` — a JSON array of keys. - List of keys

---

### `pgraft.kv_get_stats()`
Get key-value store statistics.

```sql
SELECT * FROM pgraft.kv_get_stats();
```

**Returns TABLE:**

| Column             | Type    | Description                             |
|--------------------|---------|-----------------------------------------|
| num_entries        | integer | Entries in the store, live and deleted  |
| total_operations   | bigint  | Operations served since startup         |
| last_applied_index | bigint  | Raft index of the last applied write    |
| puts               | bigint  | Puts served                             |
| deletes            | bigint  | Deletes served                          |
| gets               | bigint  | Gets served                             |
| active_entries     | integer | Live entries                            |
| deleted_entries    | integer | Entries tombstoned, awaiting compaction |

---

### `pgraft.kv_compact()`
Compact the key-value store.

```sql
SELECT pgraft.kv_compact();
```

**Returns:** `boolean`

---

### `pgraft.kv_reset()`
Reset/clear the key-value store.

```sql
SELECT pgraft.kv_reset();
```

**Returns:** `boolean`

!!! danger "Destructive Operation"
    This deletes all key-value data. Use with caution.

---

## Internal Functions

### `pgraft.replicate_entry(entry_data text)`
Kept for compatibility. It needs the raft layer, which only the background
worker loads, so in a session it always fails. Use `pgraft.kv_put()` to
replicate data.

```sql
SELECT pgraft.replicate_entry('{"type":"config","data":"..."}');
```

**Returns:** `boolean`

---

### `pgraft.kv_put_local(key text, value text)`
Put key-value locally without replication (internal use).

```sql
SELECT pgraft.kv_put_local('local/cache', 'value');
```

**Returns:** `boolean`

---

### `pgraft.kv_delete_local(key text)`
Delete key locally without replication (internal use).

```sql
SELECT pgraft.kv_delete_local('local/cache');
```

**Returns:** `boolean`

---

### `pgraft.get_applied_index()`
Raft index of the last entry this node has applied to its key/value store.
The difference to the value on the leader is how far a node is behind.

```sql
SELECT pgraft.get_applied_index();
```

**Returns:** `bigint`

---

### `pgraft.record_applied_index(index bigint)`
Internal use; the background worker keeps this position itself. Do not call
it: `pgraft.get_applied_index()` then reports the given number.

```sql
SELECT pgraft.record_applied_index(100);
```

**Returns:** `void`

---

### `pgraft.get_queue_status()`
Commands that are waiting for the background worker, oldest first. The queue
is normally empty; `pgraft.command_status` also shows processed commands.

```sql
SELECT * FROM pgraft.get_queue_status();
```

**Returns TABLE:**

| Column       | Type    | Description                                  |
|--------------|---------|----------------------------------------------|
| cmd_position | integer | Position of the command in the queue          |
| command_type | integer | Command kind (add node, remove node, log)     |
| node_id      | integer | Node the command refers to, if any            |
| address      | text    | Node address, for membership commands         |
| port         | integer | Node port, for membership commands            |
| log_data     | text    | Payload, for log commands                     |

---

### `pgraft.get_command_status()`
Commands waiting in the background worker's queue and the ones it
processed most recently, with their outcome. Also available as the view
`pgraft.command_status`.

```sql
SELECT * FROM pgraft.command_status WHERE client_id = 'pg_12345_7';
```

**Returns TABLE:**

| Column        | Type    | Description |
|---------------|---------|-------------|
| command_id    | bigint  | Unique id of the command |
| command_type  | text    | `add_node`, `remove_node`, `kv_put`, `kv_delete`, ... |
| status        | text    | `pending`, `processing`, `proposed` (handed to raft), `applied` or `failed` |
| queued        | boolean | `true` while the command is still waiting in the queue |
| node_id       | integer | Node, for membership commands |
| key           | text    | Key, for key/value commands |
| client_id     | text    | Id named in the warning when `kv_put`, `kv_delete`, `add_node` or `remove_node` returns `NULL` |
| error_message | text    | Why the command failed |

---

### `pgraft.get_apply_queue_stats()`
Health of the path that applies committed raft entries on this node.
Counters are since server start. Also available as the view
`pgraft.apply_queue_status`.

```sql
SELECT queue_depth, retry_index, retry_attempts FROM pgraft.apply_queue_status;
```

**Returns:** one row with `queue_depth`, `queue_capacity`,
`entries_enqueued`, `entries_dequeued`, `dropped_queue_full`,
`dropped_too_large`, `dropped_no_worker`, `entries_rejected`,
`last_applied_index`, `retry_index`, `retry_attempts` and
`command_queue_depth`. `retry_index` is the entry the worker is retrying
after a failure (`NULL` if none); no later entry is applied until it
succeeds.

`dropped_too_large` counts committed entries that this node had to skip;
each is reported in the server log with a warning. No entry is dropped
because the queue is full: raft waits, and `dropped_queue_full` is always 0.
Up to 2.1 it counted those waits. The server log says when raft had to wait
for a full queue, as it may for a moment while a restarted node replays its
raft log.

---

## Views

Every view lives in the `pgraft` schema and is readable by `PUBLIC`; see
[Privileges](#privileges).

### etcd-compatible

These present the cluster in the shape `etcdctl` reports it, so tooling written
against etcd needs little or no translation.

| View | Corresponds to |
|---|---|
| `pgraft.member_list` | `etcdctl member list` — one row per member, marked `leader`, `follower` or `unavailable` |
| `pgraft.member_list_legacy` | the same listing, built from `pgraft.get_nodes()` rather than the Raft state file |
| `pgraft.member_details` | per-member detail: id, name, peer and client URLs, leader and learner flags |
| `pgraft.endpoint_status` | `etcdctl endpoint status` |
| `pgraft.endpoint_health` | `etcdctl endpoint health` |
| `pgraft.cluster_info` | cluster identity, member count and current leader |

`"clusterID"` in `pgraft.cluster_info` is always `(hidden)`: it was the
cluster token, which is a secret.

In `pgraft.endpoint_status` and `pgraft.cluster_info`, `"raftIndex"` is
NULL: pgraft does not expose the last entry in the Raft log to SQL. Use
`"raftAppliedIndex"` for the last entry applied locally. The `last_index`
in `pgraft.log_get_stats()` describes the separate log used by the legacy
`pgraft.log_append()` function.

```sql
SELECT * FROM pgraft.member_list;

 memberID |    peerURLs     |   clientURLs    |  status
----------+-----------------+-----------------+----------
 1        | 10.0.0.1:7001   | 10.0.0.1:7001   | follower
 2        | 10.0.0.2:7002   | 10.0.0.2:7002   | leader
 3        | 10.0.0.3:7003   | 10.0.0.3:7003   | unavailable
```

`unavailable` means the `active` flag from `pgraft.get_nodes_from_raft()` is
`false`. A member whose flag is `null` is listed as `follower`, so run this on
the leader to see which members are really down; a follower can only tell you
about itself and the leader.

### Cluster state

Built directly on the status functions above, for monitoring queries that want
a single row rather than a function call.

| View | Contents |
|---|---|
| `pgraft.cluster_state` | `pgraft.get_cluster_status()` joined with this node's address and worker state |
| `pgraft.cluster_overview` | the same, trimmed to what a dashboard needs |
| `pgraft.worker_status` | `worker_state`, `is_running` |
| `pgraft.nodes` | `pgraft.get_nodes()` plus the current term and state |
| `pgraft.log_status` | log size and the commit/applied indexes |
| `pgraft.kv_store_status` | key/value store health, derived from `pgraft.kv_get_stats()` |
| `pgraft.command_status` | `pgraft.get_command_status()`: queued commands and the outcome of recent ones |
| `pgraft.apply_queue_status` | `pgraft.get_apply_queue_stats()`: health of the path that applies committed entries |

```sql
-- Is this node healthy and following a leader?
SELECT worker_state, is_running FROM pgraft.worker_status;

-- One row summarising the cluster
SELECT * FROM pgraft.cluster_overview;
```

!!! note "Removed in 2.0"
    The 1.0 views `endpoint_hashkv`, `cluster_health`, `alarm_list`,
    `auth_status`, `kv_status`, `watch_status` and `snapshot_status`
    reported fixed values rather than the cluster's real state, and are
    gone. Use `pgraft.endpoint_health`, `pgraft.kv_store_status` and
    `pgraft.apply_queue_status` instead.

---

## Usage Examples

### Check Cluster Health

```sql
-- Quick health check
SELECT 
    node_id,
    state,
    leader_id,
    num_nodes
FROM pgraft.get_cluster_status();

-- Verify all nodes are present
SELECT * FROM pgraft.get_nodes();
```

### Store and Retrieve Data

```sql
-- On leader: Store configuration
SELECT pgraft.kv_put('app/config', '{"timeout":30,"retries":3}');

-- On any node: Retrieve configuration
SELECT pgraft.kv_get('app/config');
```

### Monitor Replication

```sql
-- On each node: raft index applied so far
SELECT pgraft.get_applied_index();

-- On each node: entries waiting to be applied, and any that failed
SELECT queue_depth, last_applied_index, retry_index FROM pgraft.apply_queue_status;

-- On the leader: which members it can reach
SELECT "memberID", status FROM pgraft.member_list;
```

---

## Function Categories

| Category             | Functions                                                              |
|----------------------|------------------------------------------------------------------------|
| Cluster Management   | `pgraft.add_node`, `pgraft.remove_node` (`pgraft.init` is compatibility only) |
| Status & Monitoring  | `pgraft.get_cluster_status`, `pgraft.get_nodes`, `pgraft.is_leader`    |
| Separate log         | `pgraft.log_*` functions; not the raft log                             |
| Key-Value Store      | `pgraft.kv_*` functions                                                |
| Diagnostics          | `pgraft.get_command_status`, `pgraft.get_queue_status`, `pgraft.get_apply_queue_stats` |

---

## Best Practices

1. **Leader-Only Operations**: Always check `pgraft.is_leader()` before calling functions that modify cluster state
2. **Read Operations**: Can be performed on any node (leader or follower)
3. **Error Handling**: Wrap cluster operations in exception handlers
4. **Monitoring**: Regularly check `pgraft.get_cluster_status()`, and compare `pgraft.get_applied_index()` between the nodes

```sql
-- Example: Safe node addition
DO $$
BEGIN
    IF pgraft.is_leader() THEN
        PERFORM pgraft.add_node(4, '192.168.1.104', 7001);
        RAISE NOTICE 'Node added successfully';
    ELSE
        RAISE EXCEPTION 'Must run on leader node';
    END IF;
END $$;
```
