# SQL Functions and Views Reference

Complete reference for all SQL functions and views provided by **pgraft**.

---

## Privileges

`CREATE EXTENSION pgraft` must be run by a superuser, because the
extension's script creates C-language functions. Everything it creates
lives in the `pgraft` schema, which is owned by the role that ran
`CREATE EXTENSION`.

**Schema.** `USAGE` on the `pgraft` schema is granted to `PUBLIC`, so every
role can use the views and the functions granted to `PUBLIC` below. They
show the state of the cluster, but no key and no value. To keep pgraft to some roles, take it away and grant it to those:

```sql
REVOKE USAGE ON SCHEMA pgraft FROM PUBLIC;
GRANT USAGE ON SCHEMA pgraft TO monitoring_role;
```

**Functions.** pgraft revokes `EXECUTE` on every function from `PUBLIC` and
grants it back on those that show the state of the cluster. Superusers can
call everything; other roles need a grant for the rest.

Open to every role:

- `pgraft.get_cluster_status()`
- `pgraft.get_nodes()`
- `pgraft.get_nodes_from_raft()`
- `pgraft.is_leader()`
- `pgraft.get_leader()`
- `pgraft.get_term()`
- `pgraft.get_worker_state()`
- `pgraft.get_version()`
- `pgraft.get_cluster_id()`
- `pgraft.get_cluster_version()`
- `pgraft.member_id(text)`
- `pgraft.get_queue_status()`
- `pgraft.get_command_status()`
- `pgraft.get_apply_queue_stats()`
- `pgraft.get_stats()`
- `pgraft.get_peer_stats()`
- `pgraft.get_applied_index()`
- `pgraft.kv_get_stats()`
- `pgraft.kv_revision()`
- `pgraft.kv_revision(boolean)`
- `pgraft.kv_history()`
- `pgraft.lease_list()`

`pgraft.kv_get_stats()`, `pgraft.kv_history()` and `pgraft.kv_revision()`
count the entries, bytes and changes of the whole store, and
`pgraft.lease_list()` counts the keys of each lease. They name no key.

Reading keys and values, for superusers and roles with a grant:

- `pgraft.kv_get(text)`
- `pgraft.kv_get(text, boolean)`
- `pgraft.kv_exists(text)`
- `pgraft.kv_exists(text, boolean)`
- `pgraft.kv_list_keys()`
- `pgraft.kv_list_keys(boolean)`
- `pgraft.kv_get_entry(text)`
- `pgraft.kv_get_entry(text, boolean)`
- `pgraft.kv_range(text, text, bigint, boolean, text, bigint, boolean)`
- `pgraft.kv_get_prefix(text, bigint, boolean, text, bigint, boolean)`
- `pgraft.kv_count_range(text, text, bigint, boolean)`
- `pgraft.kv_count_prefix(text, bigint, boolean)`
- `pgraft.kv_watch(text, bigint, bigint, integer, boolean)`
- `pgraft.kv_watch_range(text, text, bigint, bigint, integer, boolean)`
- `pgraft.kv_watch_prefix(text, bigint, bigint, integer, boolean)`
- `pgraft.lease_time_to_live(bigint)`

Users and roles of [clients of the etcd API](#client-users-and-roles), for
superusers and roles with a grant. A role that may call these can give itself
full access over the client port:

- `pgraft.auth_enable()`
- `pgraft.auth_disable()`
- `pgraft.auth_status()`
- `pgraft.auth_user_add(text)`
- `pgraft.auth_user_add(text, text)`
- `pgraft.auth_user_password(text, text)`
- `pgraft.auth_user_delete(text)`
- `pgraft.auth_user_grant(text, text)`
- `pgraft.auth_user_revoke(text, text)`
- `pgraft.auth_user_list()`
- `pgraft.auth_role_add(text)`
- `pgraft.auth_role_delete(text)`
- `pgraft.auth_role_grant(text, text, text, boolean)`
- `pgraft.auth_role_grant(text, text, text, text)`
- `pgraft.auth_role_revoke(text, text, boolean)`
- `pgraft.auth_role_revoke(text, text, text)`
- `pgraft.auth_role_list()`

Changing the cluster or the store, for superusers and roles with a grant:

- `pgraft.init()`
- `pgraft.add_node(integer, text, integer)`
- `pgraft.remove_node(integer)`
- `pgraft.transfer_leadership(integer)`
- `pgraft.transfer_leadership()`
- `pgraft.add_learner(integer, text, integer)`
- `pgraft.promote_learner(integer)`
- `pgraft.kv_put(text, text)`
- `pgraft.kv_put(text, text, bigint)`
- `pgraft.kv_delete(text)`
- `pgraft.kv_put_if(text, text, bigint)`
- `pgraft.kv_delete_if(text, bigint)`
- `pgraft.kv_txn(jsonb)`
- `pgraft.kv_delete_prefix(text)`
- `pgraft.kv_put_local(text, text)`
- `pgraft.kv_delete_local(text)`
- `pgraft.kv_compact()`
- `pgraft.kv_compact(bigint)`
- `pgraft.kv_reset()`
- `pgraft.lease_grant(bigint, bigint)`
- `pgraft.lease_keepalive(bigint)`
- `pgraft.lease_revoke(bigint)`
- `pgraft.stats_reset()`

Writing and checking snapshot files, for superusers and roles with a grant
that also have the privileges of the predefined role named here:

- `pgraft.snapshot_export(text, boolean)`: `pg_write_server_files`
- `pgraft.snapshot_verify(text)`: `pg_read_server_files`

A role that reads the whole store and changes nothing needs:

```sql
GRANT EXECUTE ON FUNCTION
    pgraft.kv_get(text),
    pgraft.kv_get(text, boolean),
    pgraft.kv_exists(text),
    pgraft.kv_exists(text, boolean),
    pgraft.kv_list_keys(),
    pgraft.kv_list_keys(boolean),
    pgraft.kv_get_entry(text),
    pgraft.kv_get_entry(text, boolean),
    pgraft.kv_range(text, text, bigint, boolean, text, bigint, boolean),
    pgraft.kv_get_prefix(text, bigint, boolean, text, bigint, boolean),
    pgraft.kv_count_range(text, text, bigint, boolean),
    pgraft.kv_count_prefix(text, bigint, boolean),
    pgraft.kv_watch(text, bigint, bigint, integer, boolean),
    pgraft.kv_watch_range(text, text, bigint, bigint, integer, boolean),
    pgraft.kv_watch_prefix(text, bigint, bigint, integer, boolean),
    pgraft.lease_time_to_live(bigint)
TO app_reader;
```

Grant only some of them for less, but there is no privilege on single keys:
each of these functions reaches the whole store. `pgraft.kv_txn()` is among
the functions that change the store, and its `range` operations and
comparisons can read it too.

**Views.** `SELECT` is granted to `PUBLIC` on every view. A view runs its
functions with the privileges of the role that queries it. The only one with
keys is `pgraft.command_status`: it lists every command, but `key` is `NULL`
for a role that may not execute `pgraft.kv_get(text)`. pgraft creates no
tables.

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
SELECT pgraft.add_node(pgraft.member_id('node4'), '192.168.1.104', 7001);
```

**Parameters:**
- `node_id` - The new member's raft ID, between 1 and 2147483647: `pgraft.member_id()` of its name, or the ID given for it in the `name:id` form of `pgraft.initial_cluster`
- `address` - Host of the new member's raft peer listener: a host name, an IPv4 address or an IPv6 address, without a URL scheme or a port. Anything else is an error. An IPv6 address may be given in brackets, and is always shown in them
- `port` - The new member's raft peer port (not its PostgreSQL port)

**Returns:** `boolean` - `true` once the change has been applied, `false`
if it failed (a warning gives the reason), or `NULL` if no outcome was
reported within `pgraft.write_timeout`; the change may still take effect,
and `pgraft.command_status` shows it. A change that had not been begun by then
is withdrawn, and the result is `false`. See
[Waiting for a commit](#waiting-for-a-commit). Adding a node that is already a voter
returns `true`, so the call can be retried. A node that is a learner is
refused with `false`; promote it with `pgraft.promote_learner()`.

The new member must be started with `pgraft.initial_cluster_state =
'existing'`; see
[Adding a Node](cluster-operations.md#adding-a-node).

The member is a voter at once and counts towards the quorum before it
holds any of the log. Prefer `pgraft.add_learner()` followed by
`pgraft.promote_learner()`.

!!! note "Leader Only"
    This function must be called on the leader node. The background worker proposes the change, which is replicated to all cluster members, and the function waits until it has been applied. On any other node it raises an error that names the current leader. Make one membership change at a time.

---

### `pgraft.member_id(name text)`
The raft ID that a member with this name has when
`pgraft.initial_cluster` gives it no explicit one.

```sql
SELECT pgraft.member_id('node4');
```

**Returns:** `integer` - between 1073741824 and 2147483647. It depends
on the name alone, so it is the same on every node and needs no running
cluster. It is not the ID of a member that is written `name:id` in
`pgraft.initial_cluster`, nor of a member of a cluster created by 2.0,
which keeps the ID it had; `pgraft.get_nodes()` shows the IDs in use.

Any role may call it.

---

### `pgraft.add_learner(node_id integer, address text, port integer)`
Add a non-voting member to a cluster that is already running. A learner
receives the raft log and applies it, but it does not vote, cannot become
the leader, and is not counted towards the quorum for commits or
elections, so it can catch up without affecting the cluster's
availability.

```sql
-- Must be called on the leader
SELECT pgraft.add_learner(pgraft.member_id('node4'), '192.168.1.104', 7001);
```

**Parameters:** as for `add_node`.

**Returns:** `boolean` - as for `add_node`. Adding a node that is already
a learner returns `true`. A node that is already a voter is refused with
`false`; a voter is not turned into a learner.

The new member is configured and started exactly as for `add_node`.
Leader only, like `add_node`.

---

### `pgraft.promote_learner(node_id integer)`
Turn a learner into a voter.

```sql
-- Must be called on the leader
SELECT pgraft.promote_learner(pgraft.member_id('node4'));
```

**Returns:** `boolean` - `true` once the change has been applied; `false`,
with a warning, if the learner has not caught up or the node is not a
member; `NULL` if no outcome was reported within `pgraft.write_timeout`.
Promoting a node that is already a voter returns `true`.

A learner has caught up when the leader has heard from it within the
last election timeout, is sending it entries as they are written rather
than probing it or sending it a snapshot, and it is at most 16 entries
behind the end of the leader's log. The `match_index` column of
`pgraft.get_nodes()` on the leader shows how far each member has got.

Leader only, like `add_node`.

---

### `pgraft.remove_node(node_id integer)`
Remove a node from the Raft cluster, voter or learner.

```sql
SELECT pgraft.remove_node(pgraft.member_id('node3'));
```

**Returns:** `boolean` - as for `add_node`. Removing a node that is not a
member returns `true`.

A cluster needs a voting member, so removing the only one is refused with
an error, also when there are learners. Add another voting member or promote
a learner first. A change made while an earlier one is not committed yet
returns `false`, with a warning that says so; run it again once the earlier
one has finished.

!!! warning "Leader Only"
    Must be called on the leader node. Like `add_node`, it waits until the change has been applied, for at most `pgraft.write_timeout`.

---

### `pgraft.transfer_leadership([node_id integer])`
Hand leadership to another member without waiting for an election
timeout, for example before maintenance on the leader.

```sql
-- Must be called on the leader
SELECT pgraft.transfer_leadership(pgraft.member_id('node2'));   -- to node 2
SELECT pgraft.transfer_leadership();    -- to the most up to date follower
```

**Parameters:**
- `node_id` - The raft ID of the member that is to become the leader.
  Without it, pgraft picks the reachable voting follower whose log is the
  most up to date, the one with the lowest ID if several are level.

**Returns:** `integer` - the ID of the new leader, once this node has
seen it take over. Naming the node that is already the leader returns
its ID and changes nothing. `NULL` if no outcome was reported within 30
seconds; `pgraft.get_leader()` and `pgraft.command_status` then show
what happened. A transfer that has not been begun when the wait ends, also
because the statement is cancelled, is withdrawn.

The leader first brings the target's log up to date and then tells it to
start an election at once, which it wins. Until the new leader is known,
the old leader accepts no writes: `pgraft.kv_put()` and the other
writing functions fail during that time and can be retried on the new
leader. Writes that were acknowledged before the transfer are kept.

The function raises an error, and the leader stays as it is, when:

- it is not called on the leader; the error names the current leader
- the node lost the leadership while the function was called; see
  [When a Silent Leader Returns](../concepts/split-brain.md#when-a-silent-leader-returns)
- the target is not a voting member of the cluster
- the target is not reachable: the leader has had no message from it
  within the last election timeout
- no argument is given and no voting follower is reachable
- the target does not take over within one election timeout
  (`pgraft.election_timeout`), after which raft abandons the transfer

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
| messages_processed   | bigint  | Raft messages exchanged with other members, sent and received |
| heartbeats_sent      | bigint  | Heartbeats sent as the leader; part of `messages_processed` |
| elections_triggered  | bigint  | Elections this node has started |

The three counters start at zero with the server, are brought up to date
about twice a second and are not affected by `pgraft.stats_reset()`. A
node that is the only member exchanges no messages.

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
| address    | text    | Node address, an IPv6 address in brackets |
| port       | integer | Raft communication port  |
| is_leader  | boolean | Is this node the leader? |
| role       | text    | `voter` or `learner`     |
| match_index | bigint | Last log index the member is known to hold; reported by the leader only, `NULL` on other nodes |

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
| role    | string          | `voter` or `learner`                             |
| match   | integer or null | Last log index the member is known to hold; `null` unless the answering node is the leader |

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
Get the state of the background worker on this node.

```sql
SELECT pgraft.get_worker_state();
```

**Returns:** `text` - `INITIALIZING`, `RUNNING`, `STOPPING` or `STOPPED`

---

### `pgraft.get_cluster_id()`
Get the ID of the cluster this node belongs to.

```sql
SELECT pgraft.get_cluster_id();
```

**Returns:** `bigint` - a positive number, the same on every member

The ID is a random number that the first leader gives the cluster. It
stays the same when members come and go, when the cluster token changes
and after a recovery with `pgraft.force_new_cluster`, and it says nothing
about the token. It is `NULL` until the first leader has been elected.

A cluster upgraded from 2.x gets its ID from the first leader that runs
3.0. The raft entry with the ID also gives the keys taken over from 2.x
their revision, which is the same on every member. Writes wait for the ID,
for at most `pgraft.write_timeout`.

---

### `pgraft.get_cluster_version()`
Get the version the cluster runs at, as far as this node knows.

```sql
SELECT pgraft.get_cluster_version();
```

**Returns:** `integer`

It decides which features may be used while members run different releases.
A new cluster is at version 1. The leader raises the version once every member
is connected and supports a higher one, and it never goes down. It is part of
the replicated store, so a node that lags behind may show an earlier one. See
[Upgrading](../operations/best-practices.md#upgrading). It is not the version
of the extension, which `pgraft.get_version()` returns.

---

### `pgraft.get_version()`
Get pgraft extension version.

```sql
SELECT pgraft.get_version();
```

**Returns:** `text` - Version string

---

## Key-Value Store Functions

Programs that write through the [etcd API](etcd-api.md) may use any bytes
as keys and values. Where a key or value is not valid text in the
database's encoding, the functions below show it as `\x` followed by its
bytes as hexadecimal digits. Such a key cannot be named in a call.

### `pgraft.kv_put(key text, value text [, lease_id bigint])`
Store a key-value pair (Raft-replicated).

```sql
SELECT pgraft.kv_put('config/setting', 'value123');
```

**Returns:** `true` when the operation has been committed and applied on the
leader, `false` on a known rejection, or SQL `NULL` when pgraft has not
confirmed the operation within `pgraft.write_timeout`. A timed-out operation
can still be applied; use the client ID shown in the warning to check
`pgraft.command_status`. See [Waiting for a commit](#waiting-for-a-commit).

The key is 1 to 65536 bytes long; one longer than 255 bytes needs the
[support of every member](../operations/limits.md#keyvalue-store). The value may be as large as fits, with
the key, in a raft entry of `pgraft.max_request_bytes`, and the store may
grow to `pgraft.quota_backend_bytes`; a write beyond either limit raises an
error and changes nothing. See
[Limits](../operations/limits.md#keyvalue-store).

With `lease_id` the key is attached to that [lease](#leases) and is deleted
when the lease ends. If there is no such lease the result is `false`, with a
warning, and nothing is changed. A put without a lease, or with `0`, detaches
the key from the lease it had.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_get(key text [, consistent boolean])`
Retrieve a value by key.

```sql
SELECT pgraft.kv_get('config/setting');
SELECT pgraft.kv_get('config/setting', consistent => true);
```

**Returns:** `text` - Value or NULL if not found

Without `consistent => true` the value is the one this node has applied,
which on a follower can be out of date. See
[Consistent reads](#consistent-reads).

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

### Revisions

The store has a **revision**, a number that starts at 1 and grows by one
with every write that changes the store. A put is such a write even when
it stores the value the key already has. A delete of a key that does not
exist is not, and neither is a transaction that changes nothing. A
transaction that changes several keys is one write and produces one
revision.

Each key carries three numbers:

| Name              | Meaning |
|-------------------|---------|
| `create_revision` | Store revision of the write that created the key |
| `mod_revision`    | Store revision of the write that last changed the key |
| `version`         | Writes to the key since it was created; 1 for a new key |

A key that is deleted and written again starts over: it gets a new
`create_revision` and `version` 1. A key that does not exist has
`create_revision`, `mod_revision` and `version` 0 wherever one is compared.

These numbers have the meaning etcd gives them. Every node applies the
same writes in the same order, so they are the same on every node, and they
are part of the saved store and of snapshots: a node reports the same
revisions after a restart, and after catching up from a snapshot, as the
others.

The revisions are what makes a write safe to base on a read. Read a key,
keep its `mod_revision`, and pass it to `pgraft.kv_put_if()`: the write
takes effect only if nobody changed the key in between.

`pgraft.kv_put()` and `pgraft.kv_delete()` report only whether they were
applied. To learn the revision a write produced, make it with
`pgraft.kv_put_if()`, `pgraft.kv_delete_if()` or `pgraft.kv_txn()`.

---

### `pgraft.kv_get_entry(key text [, consistent boolean])`
Read a key with its revisions.

```sql
SELECT * FROM pgraft.kv_get_entry('config/setting');
--   value   | create_revision | mod_revision | version | revision
-- ----------+-----------------+--------------+---------+----------
--  value123 |               4 |            9 |       3 |       12
```

**Returns:** always one row.

| Column          | Type   | Description |
|-----------------|--------|-------------|
| value           | text   | The value, or `NULL` if the key does not exist |
| create_revision | bigint | See [Revisions](#revisions); `NULL` if the key does not exist |
| mod_revision    | bigint | Likewise |
| version         | bigint | Likewise |
| revision        | bigint | Store revision the read saw; never `NULL` |

The row is one state of the store: the key's columns and `revision` belong
together. Like the other reads it shows what this node has applied, which
on a follower can be a little behind the leader, unless it is called with
`consistent => true`; see [Consistent reads](#consistent-reads).

---

### `pgraft.kv_revision([consistent boolean])`
The store revision of this node, or with `consistent => true` a revision
that covers every write committed before the call; see
[Consistent reads](#consistent-reads).

```sql
SELECT pgraft.kv_revision();
```

**Returns:** `bigint`

---

### `pgraft.kv_range(start_key text, end_key text, ...)`
### `pgraft.kv_get_prefix(prefix text, ...)`
Read many keys at once: those from `start_key` up to, but not including,
`end_key`, or those that start with `prefix`.

```sql
SELECT key, value, mod_revision, revision FROM pgraft.kv_get_prefix('members/');
--     key     |    value    | mod_revision | revision
-- ------------+-------------+--------------+----------
--  members/n1 | 10.0.0.1    |           14 |       31
--  members/n2 | 10.0.0.2    |           27 |       31

SELECT key, value FROM pgraft.kv_range('config/a', 'config/m');
```

An empty `start_key` begins at the first key and an empty `end_key` goes on
to the last, so `pgraft.kv_range('k', '')` reads `k` and every key after
it. An empty `prefix` covers every key. A range that ends before it starts
is empty. Keys compare byte by byte, whatever the collation of the
database.

Both functions take the same optional arguments:

| Argument      | Default | Description |
|---------------|---------|-------------|
| `max_keys`    | `0`     | Most rows to return; `0` for no limit |
| `keys_only`   | `false` | Leave `value` `NULL`, for when only the keys are wanted |
| `start_after` | `''`    | Skip every key up to and including this one |
| `at_revision` | `0`     | Store revision to read at, a past one included; `0` for the current one |
| `consistent`  | `false` | See [Consistent reads](#consistent-reads) |

**Returns:** one row for each key, in byte order.

| Column          | Type    | Description |
|-----------------|---------|-------------|
| key             | text    | The key |
| value           | text    | The value; `NULL` with `keys_only` |
| create_revision | bigint  | See [Revisions](#revisions) |
| mod_revision    | bigint  | Likewise |
| version         | bigint  | Likewise |
| more            | boolean | Whether `max_keys` left keys out; the same on every row |
| count           | bigint  | Keys in the range, after `start_after`, whatever `max_keys` says; the same on every row |
| revision        | bigint  | Store revision the read saw; the same on every row |

The rows are one state of the store: no write falls between two of them,
and all of them belong to `revision`. A range without keys gives no rows,
and so no revision; `pgraft.kv_count_range()` and
`pgraft.kv_count_prefix()` always report it. Like the other reads these
functions show what this node has applied, which on a follower can be a
little behind the leader.

To read a large prefix in pages, pass the last key of one page as the
`start_after` of the next, until `more` is false:

```sql
SELECT key, more, revision FROM pgraft.kv_get_prefix('members/', 100);
SELECT key, more, revision
  FROM pgraft.kv_get_prefix('members/', 100, start_after => 'members/n100');
```

Each page is a read of its own, and writes may come between them. Pass the
`revision` of the first page as `at_revision` to the others, and all of them
show the store as it was at that revision.

A past revision can be read as far back as the
[history of changes](configuration.md#history-of-changes) goes. An older one
fails with SQLSTATE `PR001`, and the error names the oldest that can still
be read. A revision that this node has not reached is an error too. Reading
a past revision takes longer the more changes were made since.

A negative `max_keys` or `at_revision` is an error.

---

### `pgraft.kv_count_range(start_key text, end_key text, at_revision bigint, consistent boolean)`
### `pgraft.kv_count_prefix(prefix text, at_revision bigint, consistent boolean)`
Count the keys of a range or a prefix without reading them. `at_revision`
and `consistent` are optional; the arguments are those of `pgraft.kv_range()` and
`pgraft.kv_get_prefix()`.

```sql
SELECT * FROM pgraft.kv_count_prefix('members/');
--  count | revision
-- -------+----------
--      2 |       31
```

**Returns:** always one row.

| Column   | Type   | Description |
|----------|--------|-------------|
| count    | bigint | Keys in the range; `0` if there are none |
| revision | bigint | Store revision the read saw |

---

### `pgraft.kv_delete_prefix(prefix text)`
Delete every key that starts with `prefix` (Raft-replicated).

```sql
SELECT * FROM pgraft.kv_delete_prefix('members/');
--  deleted | revision
-- ---------+----------
--        2 |       32
```

**Returns:** one row.

| Column   | Type   | Description |
|----------|--------|-------------|
| deleted  | bigint | Keys deleted; `0` if none started with `prefix` |
| revision | bigint | Store revision afterwards. It is one more than before if any key was deleted, however many, and unchanged otherwise |

The delete is one raft entry that names the prefix, not the keys, so its
size does not depend on how many there are. Every node removes the same
keys at the same point of the log, and a reader sees all of them or none.

An empty prefix is refused, because it is more often a mistake than a wish
to delete everything. To do that, or to delete a range that is not a
prefix, use a delete in [`pgraft.kv_txn()`](#pgraftkv_txntxn-jsonb).

Both columns are `NULL`, with a warning, when the outcome was not confirmed
within `pgraft.write_timeout`; the delete may still take effect. See
[Waiting for a commit](#waiting-for-a-commit).

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_put_if(key text, value text, expected_revision bigint)`
Store a value only if the key's `mod_revision` is `expected_revision`
(Raft-replicated). An `expected_revision` of `0` means that the key must
not exist, which gives "create if absent".

```sql
-- Create the key unless somebody else already has.
SELECT * FROM pgraft.kv_put_if('locks/job', 'worker-1', 0);
--  succeeded | revision
-- -----------+----------
--  t         |       13

-- Change it only if it is still as it was read.
SELECT mod_revision FROM pgraft.kv_get_entry('locks/job');   -- 13
SELECT * FROM pgraft.kv_put_if('locks/job', 'worker-1 renewed', 13);
```

**Returns:** one row.

| Column    | Type    | Description |
|-----------|---------|-------------|
| succeeded | boolean | `true` if the value was stored; `false` if the key was not at `expected_revision`, in which case nothing changed |
| revision  | bigint  | Store revision after the write. After a successful write it is the key's new `mod_revision` |

The check and the write are one raft entry. Every node makes the same
decision at the same point of the log, and no other write can fall between
the check and the write. When two sessions pass the same
`expected_revision` for the same key, exactly one gets `succeeded = true`.

Both columns are `NULL`, with a warning, when the outcome was not confirmed
within `pgraft.write_timeout`; the write may still take effect, so read the
key before retrying. See [Waiting for a commit](#waiting-for-a-commit). An
invalid key, a negative `expected_revision` and a write that could not be
proposed raise an error. The limits of `pgraft.kv_put()` apply.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_delete_if(key text, expected_revision bigint)`
Delete a key only if its `mod_revision` is `expected_revision`
(Raft-replicated).

```sql
SELECT * FROM pgraft.kv_delete_if('locks/job', 14);
```

**Returns:** like `pgraft.kv_put_if()`. With an `expected_revision` of `0`
it succeeds, and changes nothing, if the key does not exist.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_txn(txn jsonb)`
Run a transaction: compare some keys, then apply one of two lists of
operations (Raft-replicated). It has the shape of an etcd transaction.

```sql
SELECT pgraft.kv_txn('{
    "compare": [
        {"key": "leader",        "target": "value",        "cmp": "=", "value": "node1"},
        {"key": "config/epoch",  "target": "mod_revision", "cmp": "=", "value": 21}
    ],
    "success": [
        {"op": "put",    "key": "config/epoch", "value": "8"},
        {"op": "delete", "key": "config/pending"}
    ],
    "failure": [
        {"op": "range", "key": "leader"}
    ]
}');
```

The argument is an object with three members, each an array that may be
left out:

- **`compare`**: conditions, each on one key. The transaction succeeds if
  all of them hold, and also if there are none.

    | Member   | Value |
    |----------|-------|
    | `key`    | The key |
    | `target` | What to compare: `"value"`, `"version"`, `"create_revision"`, `"mod_revision"` or `"lease"`, the ID of the lease the key is attached to |
    | `cmp`    | `"="`, `"!="`, `"<"` or `">"`. `"<"` holds when the key's is less than `value` |
    | `value`  | A string for target `"value"`, compared byte by byte; a whole number for the others |

    A key that does not exist has version, revisions and lease 0, so
    `{"key": "k", "target": "create_revision", "cmp": "=", "value": 0}`
    holds exactly when `k` does not exist. No compare of the value of a key
    that does not exist holds, `"!="` included.

- **`success`**: operations applied if every compare holds.
- **`failure`**: operations applied otherwise.

    | Operation | Members | Effect |
    |-----------|---------|--------|
    | `{"op": "put", "key": ..., "value": ...}` | `value` is a string; `lease`, the ID of a lease, may be left out | Stores the value, and attaches the key to the lease |
    | `{"op": "delete", "key": ...}` | A range of keys, below | Deletes the key or the range, if there is anything to delete |
    | `{"op": "range", "key": ...}` | A range of keys, `limit`, `keys_only`, `count_only` | Reads the key or the range |

    A delete or a range covers `key` alone, or a range of keys if it has
    one of these members:

    | Member | Keys covered |
    |--------|--------------|
    | `"range_end": "k"` | From `key` up to, but not including, `k` |
    | `"prefix": true`   | Those that start with `key` |
    | `"from_key": true` | `key` and every key after it |

    `key` may be empty with `range_end` and `from_key`, to begin at the
    first key. In a range, `"limit": n` returns at most `n` keys,
    `"keys_only": true` leaves out the values, and `"count_only": true`
    returns only the number of keys.

    Operations run in the order given, and each sees the ones before it.
    A branch may not put the same key twice, nor put a key that it also
    deletes, alone or in a range. Deletes may overlap.

A member that is not listed here is an error, so that a misspelt name is
not taken for an empty list.

**Returns:** `jsonb`.

```json
{"succeeded": false,
 "revision": 21,
 "responses": [
     {"op": "range", "count": 1, "more": false,
      "kvs": [{"key": "leader", "value": "node2",
               "create_revision": 5, "mod_revision": 17, "version": 3}]}
 ]}
```

| Member      | Description |
|-------------|-------------|
| `succeeded` | Whether every compare held, that is which branch was applied |
| `revision`  | Store revision after the transaction. It is one more than before if the transaction changed anything, and unchanged otherwise. Every key the transaction wrote has it as its `mod_revision` |
| `responses` | One element for each operation of the branch applied, in order. A put reports `{"op": "put"}`, a delete `{"op": "delete", "deleted": n}` with the number of keys deleted, and a range `{"op": "range", "count": n, "more": false, "kvs": [...]}` with the keys it read, in byte order. `count` is the number of keys in the range whatever the limit, and `more` whether the limit left some out. A key that is attached to a lease has a member `lease` with its ID |

The whole transaction is one raft entry and is applied in one step. Every
node takes the same branch at the same point of the log, no other write
falls between the compares and the operations, and a reader sees the store
either before the transaction or after it, never part of it. It is applied
fully or not at all.

The result is `NULL`, with a warning, when the outcome was not confirmed
within `pgraft.write_timeout`; the transaction may still take effect. See
[Waiting for a commit](#waiting-for-a-commit). A transaction that is not
valid, that could not be proposed, or that puts a key with a lease that does
not exist, raises an error and changes nothing.

A transaction takes at most 128 compares and 128 operations in each
branch. Its raft entry is bounded by `pgraft.max_request_bytes`, and the
store must have room under `pgraft.quota_backend_bytes` for the puts of
either branch. If its reads find more than 128 MB together, the transaction
still takes effect, and the result is `NULL` with a warning that says which
branch was taken. See [Limits](../operations/limits.md#keyvalue-store).

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_exists(key text [, consistent boolean])`
Check if a key exists, on this node or with `consistent => true` in the
latest committed state; see [Consistent reads](#consistent-reads).

```sql
SELECT pgraft.kv_exists('config/setting');
```

**Returns:** `boolean`

---

### `pgraft.kv_list_keys([consistent boolean])`
List all keys in the store, as this node has it or with
`consistent => true` in the latest committed state; see
[Consistent reads](#consistent-reads).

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
| num_entries        | integer | Keys in the store                       |
| total_operations   | bigint  | Operations served since startup         |
| last_applied_index | bigint  | Raft index of the last applied write    |
| puts               | bigint  | Puts served                             |
| deletes            | bigint  | Deletes served                          |
| gets               | bigint  | Gets served                             |
| active_entries     | integer | Same as `num_entries`                   |
| deleted_entries    | integer | Always 0; deleted keys leave nothing    |
| total_bytes        | bigint  | Size of the store: keys, values, 64 bytes for each key and 24 for each lease, and 16 more with the prefix for a lease [granted under one](configuration.md#limiting-what-a-client-may-do); bounded by `pgraft.quota_backend_bytes` |

---

### `pgraft.kv_watch(key text, after_revision bigint, ...)`
### `pgraft.kv_watch_range(start_key text, end_key text, after_revision bigint, ...)`
### `pgraft.kv_watch_prefix(prefix text, after_revision bigint, ...)`
Return the changes made after a revision to one key, to a range of keys or
to every key that starts with a prefix. See [Watches](#watches) for how to
follow the store with them.

```sql
SELECT revision, type, key, value, prev_value
  FROM pgraft.kv_watch_prefix('members/', 27);
--  revision |  type  |    key     |  value   | prev_value
-- ----------+--------+------------+----------+------------
--        29 | put    | members/n2 | 10.0.0.9 | 10.0.0.2
--        31 | delete | members/n1 |          | 10.0.0.1
```

The bounds of a range are those of
`pgraft.kv_range()`. The three functions take the same optional arguments:

| Argument     | Default | Description |
|--------------|---------|-------------|
| `max_events` | `0`     | Stop after this many changes; `0` for no limit. The changes of one revision are never split, so there can be more |
| `wait_ms`    | `0`     | If there is no change yet, wait this many milliseconds for one; `0` does not wait, `-1` waits without limit |
| `progress`   | `false` | Add a last row that tells how far the call has read |

**Returns:** one row for each key that a write changed, in the order of the
revisions.

| Column          | Type   | Description |
|-----------------|--------|-------------|
| revision        | bigint | Store revision of the change. The changes of one transaction or prefix delete share it |
| type            | text   | `put`, `delete`, or `progress` for the row that `progress` adds |
| key             | text   | The key |
| value           | text   | The new value; `NULL` for a delete |
| create_revision | bigint | The key's, see [Revisions](#revisions); `0` for a delete |
| mod_revision    | bigint | Same as `revision` |
| version         | bigint | The key's; `0` for a delete |
| prev_value      | text   | The value before the change; `NULL` if the key did not exist |
| prev_revision   | bigint | The key's `mod_revision` before the change; `0` if it did not exist |

In a `progress` row `revision` is the one up to which every change has been
returned, and the other columns are `NULL`.

An `after_revision` that this node has not reached yet is not an error;
there are just no changes after it. If changes after `after_revision` are no
longer kept, the call fails with SQLSTATE `PR001`:

```text
ERROR:  pgraft_kv: the changes after revision 27 have been compacted
DETAIL:  The oldest revision whose changes are still available is 1201.
HINT:  Read the current state, and watch from the revision that read reports.
```

---

### `pgraft.kv_history()`
Report what this node's history of changes holds.

```sql
SELECT * FROM pgraft.kv_history();
```

**Returns:** always one row.

| Column          | Type   | Description |
|-----------------|--------|-------------|
| oldest_revision | bigint | Oldest revision whose changes are kept; one more than `revision` if none are |
| revision        | bigint | The store revision |
| num_events      | bigint | Changes kept, one for each key a write changed |
| total_bytes     | bigint | Size of the history; bounded by `pgraft.history_max_bytes` |

The oldest `after_revision` a watch can use is `oldest_revision - 1`, and
the oldest `at_revision` a read can use is `oldest_revision`.

---

### `pgraft.kv_compact(revision bigint)`
Drop the changes before `revision` from the history of every node
(Raft-replicated). The leader does this by itself as the history outgrows
its [settings](configuration.md#history-of-changes), so there is rarely a
reason to call it. The current value of every key stays, and the store
revision does not change.

```sql
SELECT pgraft.kv_compact(1200);
```

**Returns:** `true` when the compaction has been applied on the leader, or
SQL `NULL` when it was not confirmed within `pgraft.write_timeout`. See
[Waiting for a commit](#waiting-for-a-commit). A revision that the store has
not reached is an error, and so is one that the history no longer reaches
back to (SQLSTATE `PR001`).

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.kv_compact()`
Without a revision, does nothing and returns `true`. It is kept so that
callers written for earlier releases keep working.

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

## Watches

A watch follows the changes of the key/value store without reading it again
and again. Every node keeps a history of the recent changes, and it is the
same on all of them, so a watch works on any member, learners included, and
can move from one to another.

A client that follows a prefix does this:

1. Read the prefix and note the store revision of the read.
2. Ask for the changes after that revision, waiting for some to arrive.
3. Apply them, note the revision of the `progress` row, and go back to
   step 2 with it.

```sql
SELECT count, revision FROM pgraft.kv_count_prefix('members/');     -- 31
SELECT * FROM pgraft.kv_get_prefix('members/', at_revision => 31);
SELECT * FROM pgraft.kv_watch_prefix('members/', 31,
                                     wait_ms => 10000, progress => true);
```

The count comes first because it reports the revision also when the prefix
has no keys.

- **Resuming.** The revision is all a client has to remember. After a lost
  connection or a restart, also on another node, the call with the last
  revision returns exactly what was missed, in order and once. A node that
  lags behind returns the rest once it has applied it.
- **Too late.** If the changes after that revision are no longer kept, the
  call fails with SQLSTATE `PR001` instead of leaving something out. The
  client then starts again with step 1. How far back the history goes is set
  with `pgraft.history_revisions` and `pgraft.history_max_bytes`; see
  [History of changes](configuration.md#history-of-changes).
- **Progress.** The `progress` row also moves on when other keys change.
  Without it, a client whose prefix is seldom written would keep an old
  revision until it is no longer available.
- **Waiting.** With `wait_ms` the call returns as soon as there is a change,
  or without rows when the time is over. A cancel request or
  `statement_timeout` ends the wait. The session is busy while it waits,
  and like any long query it holds back vacuum in its database, so prefer
  waits of some seconds in a loop to `-1`.
- **Restart and snapshots.** The history is saved with the store and is part
  of a raft snapshot. A node that restarts, crashes or catches up from a
  snapshot therefore serves a watch as before.
- **Reset.** `pgraft.kv_reset()` clears this node's history with its store,
  and revisions start again from 1. A call that is waiting then fails. After
  a reset a revision noted earlier means nothing on that node until it has
  caught up.
- **Out of memory.** A node that runs out of shared memory drops its own
  history rather than fail to apply a write, and says so in the server log.
  Watches that need it fail there with `PR001`, and can go on with another
  node.

### Notifications

A session can also be told that something has changed, with PostgreSQL's
`LISTEN`, and need not wait in a query. Set
[`pgraft.notify_database`](configuration.md#history-of-changes) on the nodes
where this is wanted; a background worker then sends a notification on the
channel `pgraft_kv` in that database for each revision:

```sql
LISTEN pgraft_kv;
-- Asynchronous notification "pgraft_kv" with payload
-- "{"revision": 32, "changes": 1}"
```

| Member     | Description |
|------------|-------------|
| `revision` | Store revision of the write |
| `changes`  | Number of keys it changed |

Any role that may connect to that database can `LISTEN`, because PostgreSQL
has no privilege for it. The payload therefore does not name the key: a
listener learns only that the store has changed, and needs a grant on a
watch function to see what.

A payload with `revision` alone means that changes may have gone
unannounced, for instance because the worker has just started. PostgreSQL
does not keep notifications for a session that is not connected. So take a
notification as a hint to call a watch function with the last revision seen,
not as the change itself, and call it once after `LISTEN` too. Notifications
are sent on every node that has the setting, followers included, but not on
a PostgreSQL standby.

---

## Leases

A lease is a time to live that keys can be attached to. A client that holds
something, such as a leader key, keeps its lease alive. If the client fails,
the lease expires and its keys are deleted on every node, so that another
client can take over. Leases work as in etcd.

```sql
SELECT pgraft.lease_grant(30);                        -- 5577006791947779410
SELECT pgraft.kv_txn('{
    "compare": [{"key": "leader", "target": "create_revision", "cmp": "=", "value": 0}],
    "success": [{"op": "put", "key": "leader", "value": "node1",
                 "lease": 5577006791947779410}]
}');
SELECT pgraft.lease_keepalive(5577006791947779410);   -- 30, every ten seconds
SELECT pgraft.lease_revoke(5577006791947779410);      -- when done
```

**What a client may rely on.** A lease lasts at least its time to live from
the moment the client *sent* its last keepalive that succeeded, or the grant.
Count from there, not from when the answer came, and stop using what the lease
protects when that time is over. A keepalive that fails with an error promises
nothing; try again, on the current leader.

**How time is kept.** Only the leader measures it, with a clock that runs on
when the system's time is set, and no node compares its clock with
another's. When a lease has run out, the leader removes it with a raft entry,
so every node deletes the keys at the same place in the log, in one revision,
which a [watch](#watches) reports like any other delete.

- A new leader gives every lease its full time to live again, counted from
  its election, and one election timeout on top. After a failover a lease
  therefore lasts longer than its time to live, never less.
- While there is no majority no lease expires, and none can be kept alive.
  Once there is a leader again, the full time to live counts from its
  election.
- An old leader that does not know yet that it has been replaced can neither
  answer a keepalive nor expire a lease, since both need a majority.

The leases, the time to live each was granted and the keys attached to them
are saved with the store and are part of snapshots. What is left of the time is
not: a restart is a change of leader.

A lease ends a little later than its time to live, because the leader looks
for expired leases ten times a second and the entry has to be committed.

### `pgraft.lease_grant(ttl bigint [, lease_id bigint])`
Grant a lease for `ttl` seconds.

```sql
SELECT pgraft.lease_grant(30);
SELECT pgraft.lease_grant(30, 1234);
```

**Returns:** `bigint` - the ID of the lease. Without `lease_id`, or with `0`,
a random one is chosen.

It is an error if a lease with that ID exists, if `ttl` is not between 1 and
9000000000, or if the grant was not confirmed within `pgraft.write_timeout`.
In the last case the lease may still be granted later, and expires if nobody
keeps it alive.

A `ttl` below one and a half times `pgraft.election_timeout` is raised to
that, with a notice: a shorter lease could not be kept alive over a change of
leader. Keep a lease alive about three times in its time to live.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.lease_keepalive(lease_id bigint)`
Start the lease's time to live again.

```sql
SELECT pgraft.lease_keepalive(1234);
```

**Returns:** `bigint` - the time to live in seconds, or `0` if there is no
such lease: it has expired or was revoked, and its keys are gone.

A keepalive writes nothing to the log. The leader asks a majority of the
voting members whether it still leads, and keepalives and
[consistent reads](#consistent-reads) that arrive together share one round of
messages. If that takes longer than `pgraft.write_timeout`, or the leader
changes meanwhile, the function raises an error.

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.lease_revoke(lease_id bigint)`
End a lease and delete the keys attached to it (Raft-replicated).

```sql
SELECT pgraft.lease_revoke(1234);
```

**Returns:** `true` when the lease is gone from the leader, `false`, with a
warning, if there was none, or `NULL` when the outcome was not confirmed
within `pgraft.write_timeout`. See
[Waiting for a commit](#waiting-for-a-commit).

!!! note "Leader Only"
    Must be called on the leader node.

---

### `pgraft.lease_time_to_live(lease_id bigint)`
Describe a lease. Only roles it is granted to can call it, because it shows
keys.

```sql
SELECT * FROM pgraft.lease_time_to_live(1234);
```

**Returns:** one row, all `NULL` if this node has no such lease.

| Column        | Type   | Description |
|---------------|--------|-------------|
| granted_ttl   | bigint | Time to live in seconds, as granted |
| remaining_ttl | bigint | Whole seconds left; `NULL` on a node that is not the leader |
| keys          | text[] | Keys attached to the lease, in byte order |

`remaining_ttl` is what the leader believes, without asking the others. Use
`pgraft.lease_keepalive()` to be sure of a lease.

---

### `pgraft.lease_list()`
List the leases this node has.

```sql
SELECT * FROM pgraft.lease_list();
```

| Column      | Type   | Description |
|-------------|--------|-------------|
| lease_id    | bigint | ID of the lease |
| granted_ttl | bigint | Time to live in seconds, as granted |
| keys        | bigint | Number of keys attached to it |

---

## Snapshot Files

A snapshot file holds the whole key/value store of a node at one revision:
the keys with their revisions, the leases, the history, and the
[client users and roles](#client-users-and-roles) with their hashed passwords.
It is a backup of the store, from which a new cluster can be started; see
[Starting a New Cluster from a Snapshot](../operations/index.md#starting-a-new-cluster-from-a-snapshot).

### `pgraft.snapshot_export(path, consistent)`
Write the store of this node to a new file on the server.

```sql
SELECT * FROM pgraft.snapshot_export('/backup/kv-20250101.snap', consistent => true);
```

**Parameters:**

- `path` (text): Absolute path of the file. Its directory must exist
- `consistent` (boolean, default `false`): wait until this node has every
  write confirmed before the call, as described under
  [Consistent Reads](#consistent-reads). Without it the snapshot has what
  this node has applied, which on a follower can be behind

| Column   | Type   | Description |
|----------|--------|-------------|
| revision | bigint | Revision of the store in the file |
| keys     | bigint | Number of keys |
| leases   | bigint | Number of leases |
| bytes    | bigint | Size of the file |
| checksum | text   | SHA-256 checksum, in hexadecimal digits |

**Notes:**

- Runs on any node, the leader or not
- Writes to the store wait only while it is copied in memory, not while the
  file is written
- The file is written under a temporary name in the same directory, flushed
  to disk and then renamed. An existing file is never replaced: the function
  fails instead. A crash can leave a file whose name has `.tmp.` in it
  behind, or an empty one with the final name; `pgraft.snapshot_verify()`
  refuses both
- The file is readable by the operating system user of the server only. It
  is not encrypted, and holds every key and value, and the hashed
  passwords of the client users, which can be used to guess weak ones
- The store with its history can have at most 1 GB less 64 kB.
  `pgraft.kv_compact()` drops history
- Fails on a node that does not know the ID of its cluster yet

### `pgraft.snapshot_verify(path)`
Read a snapshot file from end to end, check it, and show what is in it.

```sql
SELECT revision, keys, created_at
FROM pgraft.snapshot_verify('/backup/kv-20250101.snap');
```

| Column          | Type        | Description |
|-----------------|-------------|-------------|
| format_version  | integer     | Version of the file format |
| created_at      | timestamptz | When the snapshot was taken, by the clock of that server |
| cluster_id      | bigint      | ID of the cluster it was taken in |
| applied_index   | bigint      | Raft index of the last entry in it |
| revision        | bigint      | Revision of the store |
| oldest_revision | bigint      | Oldest revision whose changes are in it; one more than `revision` if none are |
| keys            | bigint      | Number of keys |
| leases          | bigint      | Number of leases |
| events          | bigint      | Number of changes in the history |
| bytes           | bigint      | Size of the file |
| checksum        | text        | SHA-256 checksum, the same that the export returned |

**Notes:**

- Raises an error if the file is incomplete, was changed, or has a format
  version this release does not know
- The checksum finds damage. It does not show who wrote the file

---

## Client Users and Roles

Users and roles of clients of the [etcd API](etcd-api.md). They have nothing
to do with the roles of PostgreSQL, and do not limit what SQL can do.
[Users and Roles in the Store](configuration.md#users-and-roles-in-the-store)
describes what they mean, how they go together with the password and access
files, and how to keep a password out of the server log.

Changes are made on the leader and are raft entries. A function returns `true`
once this node has applied the change, and raises an error if the change is
refused, or not confirmed within `pgraft.write_timeout`; in that case it may
still take effect.

| Function | Description |
|----------|-------------|
| `pgraft.auth_enable()` | Check clients against the users, on every member. Needs a user `root` with the role `root` |
| `pgraft.auth_disable()` | Go back to the files of each member. The users are kept |
| `pgraft.auth_user_add(name [, password])` | Add a user; without a password it can only use a certificate |
| `pgraft.auth_user_password(name, password)` | Set another password, which ends the user's tokens, watches and keepalives |
| `pgraft.auth_user_delete(name)` | Delete a user |
| `pgraft.auth_user_grant(name, role)` | Give a user a role |
| `pgraft.auth_user_revoke(name, role)` | Take it away |
| `pgraft.auth_role_add(role)` | Add a role |
| `pgraft.auth_role_delete(role)` | Delete a role, and take it from the users that have it |
| `pgraft.auth_role_grant(role, permission, key [, prefix boolean])` | Allow a role to `read`, `write` or `readwrite` a key or, with `prefix`, every key that starts with it. An empty prefix is every key. Replaces the permission the role has for the same keys |
| `pgraft.auth_role_grant(role, permission, key, range_end text)` | The same for the keys from `key` on and before `range_end` |
| `pgraft.auth_role_revoke(role, key [, prefix boolean])`, `pgraft.auth_role_revoke(role, key, range_end text)` | Take away the permission that was granted for exactly these keys |

A password may be given in clear text or hashed, in the form
`pbkdf2-sha256$iterations$salt$hash`.

These show what this node has:

| Function | Columns |
|----------|---------|
| `pgraft.auth_status()` | `enabled`, `revision` (the number of changes so far), `users`, `roles` |
| `pgraft.auth_user_list()` | `name`, `has_password`, `roles` |
| `pgraft.auth_role_list()` | `role`, `permission`, `key`, `range_end` (`NULL` for a single key), `open_end` (every key from `key` on). A role without permissions has one row |

---

## Consistent Reads

A read of the key/value store returns what the node it runs on has
applied. It needs no other node and always answers, but a follower can be
behind the leader, and a node cut off from the cluster does not notice
that others have moved on.

`pgraft.kv_get()`, `pgraft.kv_exists()`, `pgraft.kv_list_keys()`,
`pgraft.kv_get_entry()` and `pgraft.kv_revision()` take an optional last
argument, `consistent`. With `true`, the result includes every write that
was committed anywhere in the cluster before the call:

```sql
SELECT pgraft.kv_get('config/setting', consistent => true);
```

The node asks the leader for a read index: the position up to which the
log is committed, which the leader gives only after a majority of the
voting members has confirmed that it still leads. The node then waits
until it has applied the log up to that position, and reads its own store.
Nothing is written to the raft log, and writes are not held up. It relies
on messages, not on clocks.

- **Where.** On any member: the leader, a follower or a learner. A learner
  gets the same guarantee, though its own confirmation does not count
  towards the majority. It also works in a read-only transaction.
- **Errors.** If no leader confirms the read, or the node does not catch
  up, within `pgraft.write_timeout` (10 seconds by default, `0` for no
  limit), the function raises an error. It never falls back to a value
  that may be out of date. While a new leader is being elected the read
  keeps trying, so it succeeds if the election ends in time. A cancel
  request or `statement_timeout` ends the wait too.
- **Cost.** At least one message to the leader and from the leader to a
  majority, and on a follower the wait for the log to be applied, which
  can take around a tenth of a second while writes arrive. All reads that
  are waiting on a node share the messages. A query that calls the
  function for many rows waits for each of them; read once with
  `consistent => true` and then use plain reads, which are at least as
  recent on the same node.
- **Ranges.** `kv_range()`, `kv_get_prefix()`, `kv_count_range()` and
  `kv_count_prefix()` take the same argument and wait once for the whole
  read.
- **`NULL`.** With `consistent => NULL` the functions return `NULL`, or no
  rows, as they do for a `NULL` key. `false` is the same as leaving it out.

```text
ERROR:  pgraft: consistent read failed: no leader confirmed it within 10000 ms
DETAIL:  This node knows of no leader.
HINT:  A read that is not consistent returns what this node has applied, which may be out of date.
```

---

## Waiting for a Commit

`pgraft.kv_put()`, `pgraft.kv_delete()`, `pgraft.kv_put_if()`,
`pgraft.kv_delete_if()`, `pgraft.kv_delete_prefix()`, `pgraft.kv_txn()`,
`pgraft.kv_compact(revision)`, `pgraft.lease_grant()`,
`pgraft.lease_revoke()`, `pgraft.add_node()` and `pgraft.remove_node()` hand their change to the
background worker and wait until it has been committed and applied on the
leader. The wait is the same for all of them:

- **Timeout.** `pgraft.write_timeout` is the longest the function waits,
  in milliseconds. The default is `10000`, any role can change it, and `0`
  waits without limit. When it expires the function returns `NULL` with a
  warning that names the command's client ID. `pgraft.lease_grant()`
  raises an error instead.
- **Cancel.** `pg_cancel_backend()`, `statement_timeout`, Ctrl-C in `psql`
  and `pg_terminate_backend()` end the wait at once with the usual error.
  The `CONTEXT` line of the error names the client ID.

The queue has room for 100 commands. If it is full, the function first waits
for its turn, also for at most `pgraft.write_timeout`. If that time runs out, or
the wait is cancelled, the change was not queued and is not made: the error
then has no `CONTEXT` line with a client ID.

A write returns `false`, or raises an error in the case of a conditional
write or a transaction, only if it cannot take effect any more. If the
leader loses the majority while a write waits, the outcome is not known and
the function goes on waiting until its time is over. With a timeout of `0`
it then waits until the write is applied or the wait is cancelled, which can
be for ever, because another leader may have discarded the write.

Neither a timeout nor a cancel withdraws a write: it stays queued and
may still be committed. Look it up before retrying. A change of the membership
is withdrawn if the background worker has not begun it, because it could do harm
later, when the member may be needed again. After a timeout the function then
returns `false`, and `pgraft.command_status` shows the command as `failed`.
One that has been begun may still take effect.

```sql
SET pgraft.write_timeout = '2s';
SELECT pgraft.kv_put('config/setting', 'value123');
-- WARNING:  pgraft_kv: operation on key "config/setting" was not confirmed within 2000 ms
-- HINT:  Check pgraft.command_status for client_id "pg_12345_7".

SELECT status, error_message
  FROM pgraft.command_status
 WHERE client_id = 'pg_12345_7';
```

A status of `applied` means the change took effect and `failed` that it
did not. `proposed` means that a write was handed to raft and its outcome is
not known yet. For a conditional write or a transaction, `applied` means that the
entry was applied, not which branch was taken: read the keys to find out. `pgraft.command_status` keeps only the most recent commands of
the node the function was called on, and is emptied by a restart.

---

## Internal Functions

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
Get the raft index of the last key/value entry applied on this node, the
same as `last_applied_index` of `pgraft.kv_get_stats()`. After a restart
it starts from what the saved store holds.

```sql
SELECT pgraft.get_applied_index();
```

**Returns:** `bigint`

---

### `pgraft.get_queue_status()`
The commands waiting for the background worker, the next one first. It is
empty most of the time. `pgraft.command_status` also shows the commands
that have been processed, with their outcome.

```sql
SELECT * FROM pgraft.get_queue_status();
```

**Returns TABLE:**

| Column       | Type    | Description                                  |
|--------------|---------|----------------------------------------------|
| cmd_position | integer | Position of the command in the queue          |
| command_type | integer | Command kind, as a number; `pgraft.command_status` shows names |
| node_id      | integer | Node the command refers to, or 0              |
| address      | text    | Node address, for membership commands         |
| port         | integer | Node port, for membership commands            |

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
| command_type  | text    | `add_node`, `remove_node`, `add_learner`, `promote_learner`, `transfer_leadership`, `kv_put`, `kv_delete`, `kv_txn` (also for `kv_put_if`, `kv_delete_if` and `kv_delete_prefix`), `lease_grant`, `lease_revoke`, `auth`, ... |
| status        | text    | `pending`, `processing`, `proposed` (handed to raft), `applied` or `failed` |
| queued        | boolean | `true` while the command is still waiting in the queue |
| node_id       | integer | Node, for membership commands and leadership transfers (the new leader, once applied; `NULL` before that if none was named) |
| key           | text    | Key, for key/value commands; for a transaction, the first key it names. A key longer than 255 bytes is cut off and ends in `...`. `NULL` for a role that may not execute `pgraft.kv_get(text)` |
| client_id     | text    | Id of the call, named in the warning when a function that waits for its command returns `NULL` |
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
because the queue is full or because the worker is not ready yet: raft
waits, and `dropped_queue_full` and `dropped_no_worker` are always 0. They
are there for queries written for 2.x, where a wait for a full queue was
counted as a drop. The server log says when raft had to wait for a full
queue, as it may for a moment while a restarted node replays its raft log.

---

### `pgraft.get_stats()`
Cumulative counters for this node since the last `pgraft.stats_reset()`,
or since the server started. Also available as the view `pgraft.stats`.
[Monitoring](../operations/monitoring.md#cumulative-statistics) describes
every column and has example queries.

```sql
SELECT proposals, entries_committed, entries_applied, elections FROM pgraft.stats;
```

**Returns:** one row with `proposals`, `proposals_failed`,
`entries_committed`, `entries_applied`, `leader_changes`, `elections`,
`snapshots_sent`, `snapshots_received`, `peer_send_failures`,
`commits_timed`, `commit_time`, `apply_time` and `stats_reset`. The two
times are totals in milliseconds. The counters are brought up to date
about twice a second.

---

### `pgraft.get_peer_stats()`
The other members as the leader sees them. Also available as the view
`pgraft.peer_stats`. It returns no rows on a node that is not the leader.

```sql
SELECT node_id, state, lag_entries, last_contact_ms FROM pgraft.peer_stats;
```

**Returns:** one row per other member with `node_id`, `state` (`probe`,
`replicate` or `snapshot`), `match_index`, `next_index`, `lag_entries`,
`last_contact_ms`, `active`, `is_learner`, and `oldest_version` and
`latest_version`, the range of cluster versions the member supports.

---

### `pgraft.stats_reset()`
Sets the counters of `pgraft.stats` to zero on this node and records the
time in its `stats_reset` column.

```sql
SELECT pgraft.stats_reset();
```

**Returns:** `void`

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

`"clusterID"` in `pgraft.cluster_info` is the value of
`pgraft.get_cluster_id()`.

In `pgraft.endpoint_status` and `pgraft.cluster_info`, `"raftIndex"` is
NULL: pgraft does not expose the last entry in the Raft log to SQL. Use
`"raftAppliedIndex"` for the last entry applied locally. On
the leader, `match_index` of `pgraft.peer_stats` shows what every other
member has.

```sql
SELECT * FROM pgraft.member_list;

 memberID |    peerURLs     | clientURLs |  status
----------+-----------------+------------+-------------
 1        | 10.0.0.1:7001   |            | follower
 2        | 10.0.0.2:7002   |            | leader
 3        | 10.0.0.3:7003   |            | unavailable
```

`"clientURLs"`, and `"endpoint"` in `pgraft.endpoint_status` and
`pgraft.endpoint_health`, show `pgraft.advertise_client_urls` for the
node the query runs on. The setting is empty by default; see
[Client Port](configuration.md#client-port).

`unavailable` means the `active` flag from `pgraft.get_nodes_from_raft()` is
`false`. A member whose flag is `null` is listed as `follower`, so run this on
the leader to see which members are really down; a follower can only tell you
about itself and the leader.

`pgraft.member_list` and `pgraft.member_list_legacy` have a last column,
`"isLearner"`, that is `true` for a non-voting member, and
`pgraft.member_details` reports the same as `"IsLearner"`.

### Cluster state

Built directly on the status functions above, for monitoring queries that want
a single row rather than a function call.

| View | Contents |
|---|---|
| `pgraft.cluster_state` | `pgraft.get_cluster_status()` joined with this node's address and worker state |
| `pgraft.cluster_overview` | the same, trimmed to what a dashboard needs |
| `pgraft.worker_status` | `worker_state`, `is_running` |
| `pgraft.nodes` | `pgraft.get_nodes()`, each member's role and progress included, plus the current term and state |
| `pgraft.kv_store_status` | key/value store health, derived from `pgraft.kv_get_stats()` |
| `pgraft.command_status` | `pgraft.get_command_status()`: queued commands and the outcome of recent ones |
| `pgraft.apply_queue_status` | `pgraft.get_apply_queue_stats()`: health of the path that applies committed entries |
| `pgraft.stats` | `pgraft.get_stats()`: cumulative counters for proposals, commits, applied entries, elections, snapshots and send failures, with commit and apply time totals |
| `pgraft.peer_stats` | `pgraft.get_peer_stats()`: on the leader, the progress, lag and last contact of every other member |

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

-- On any node: the latest committed value, or an error
SELECT pgraft.kv_get('app/config', consistent => true);
```

### Monitor Replication

```sql
-- On the leader: how far behind each member is
SELECT node_id, state, lag_entries FROM pgraft.peer_stats;

-- On any node: the last entry applied
SELECT pgraft.get_applied_index();
```

---

## Function Categories

| Category             | Functions                                                              |
|----------------------|------------------------------------------------------------------------|
| Cluster Management   | `pgraft.add_learner`, `pgraft.promote_learner`, `pgraft.add_node`, `pgraft.remove_node`, `pgraft.transfer_leadership` (`pgraft.init` is compatibility only) |
| Status & Monitoring  | `pgraft.get_cluster_status`, `pgraft.get_nodes`, `pgraft.is_leader`    |
| Key-Value Store      | `pgraft.kv_*` functions                                                |
| Leases               | `pgraft.lease_*` functions                                             |
| Snapshot Files       | `pgraft.snapshot_export`, `pgraft.snapshot_verify`                     |
| Client Users         | `pgraft.auth_*` functions                                              |
| Diagnostics          | `pgraft.get_command_status`, `pgraft.get_queue_status`, `pgraft.get_stats` |

---

## Best Practices

1. **Leader-Only Operations**: Always check `pgraft.is_leader()` before calling functions that modify cluster state
2. **Read Operations**: Can be performed on any node (leader or follower); pass `consistent => true` where an old value would be wrong
3. **Error Handling**: Wrap cluster operations in exception handlers
4. **Monitoring**: Regularly check `pgraft.get_cluster_status()` and, on the leader, `pgraft.peer_stats`

```sql
-- Example: Safe node addition
DO $$
BEGIN
    IF pgraft.is_leader() THEN
        PERFORM pgraft.add_node(pgraft.member_id('node4'), '192.168.1.104', 7001);
        RAISE NOTICE 'Node added successfully';
    ELSE
        RAISE EXCEPTION 'Must run on leader node';
    END IF;
END $$;
```
