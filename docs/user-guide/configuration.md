
# Configuration

This page lists every configuration parameter pgraft defines. The list
is taken from the `DefineCustom*Variable` calls in `src/pgraft_guc.c`.
Any `pgraft.*` setting not listed here does not exist. PostgreSQL
refuses to set one in a session or with `ALTER SYSTEM`, and discards
one it finds in `postgresql.conf` with a warning in the server log. A
setting that pgraft once had and has removed stops the server from
starting: see [Settings Removed in 3.0](#settings-removed-in-30).

All parameters are set in `postgresql.conf` (or with `ALTER SYSTEM`).
pgraft must be loaded at server start:

```ini
shared_preload_libraries = 'pgraft'
```

This is mandatory. Raft runs only in the pgraft background worker,
which can be registered only while the server starts; pgraft refuses to
load any other way.

The **Context** column uses PostgreSQL's names:

- **postmaster**: takes effect only when the server is restarted.
- **sighup**: can be changed with a configuration reload
  (`pg_ctl reload` or `SELECT pg_reload_conf()`). Some sighup parameters
  are nevertheless read only when the worker starts; this is noted for
  each one.

For a minimal working configuration, see the
[Quick Start](../getting-started/quick-start.md).

## Cluster Membership and Networking

These parameters are used by pgraft and, except for
`pgraft.force_new_cluster` and `pgraft.initial_snapshot`, must be set on
every node.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.name` | string | `default` | postmaster |
| `pgraft.initial_cluster` | string | `default=http://localhost:2380` | postmaster |
| `pgraft.initial_cluster_state` | string | `new` | postmaster |
| `pgraft.initial_cluster_token` | string | none; must be set | postmaster |
| `pgraft.listen_peer_urls` | string | `http://localhost:2380` | postmaster |
| `pgraft.data_dir` | string | none; must be set | postmaster |
| `pgraft.force_new_cluster` | boolean | `off` | postmaster |
| `pgraft.initial_snapshot` | string | empty | postmaster |

`pgraft.name`
:   This member's name. It must appear in `pgraft.initial_cluster` and be
    unique within the cluster.

`pgraft.initial_cluster`
:   Comma-separated list of `name=URL` or `name:id=URL` pairs, one per
    member, for example
    `node1=http://10.0.0.1:7001,node2=http://10.0.0.2:7001,node3=http://10.0.0.3:7001`.
    Each URL must start with `http://` or `https://` and include a port;
    the URL gives the host and port of that member's raft peer listener.
    An IPv6 address is written in brackets, as in `http://[fd00::1]:7001`.
    The scheme does not turn TLS on or off: see
    [TLS for the Peer Transport](#tls-for-the-peer-transport).
    Every node must list the same members, with the same names and
    URLs; the order does not matter. A member's raft ID is taken from
    its name, and `pgraft.member_id('node1')` shows it. To choose the ID
    yourself write the member as `name:id=URL`, for example
    `node1:1=http://10.0.0.1:7001`, with an ID between 1 and 2147483647,
    the same on every node. A name that ends in a colon and digits is
    always read this way. A member's ID cannot be changed once the
    member has started: a node whose list gives it another ID than its
    raft state has refuses to start. A cluster created by 2.0 keeps the
    IDs its members had, which came from their position in the list; see
    [Membership and Node IDs](../operations/limits.md#membership-and-node-ids).
    At most 64 members are supported.

`pgraft.initial_cluster_state`
:   `new` when the node is one of the members that bootstrap a new
    cluster; `existing` when the node is joining a cluster that is
    already running (see
    [Adding a Node](cluster-operations.md#adding-a-node)). Any other
    value is an error.

`pgraft.initial_cluster_token`
:   Shared secret for the cluster. It must not be empty and must be the
    same on every node. Peers authenticate each other with an HMAC
    handshake keyed by this token, so a node configured with a different
    token cannot exchange raft messages with the cluster. The token does
    not encrypt traffic; for that, see
    [TLS for the Peer Transport](#tls-for-the-peer-transport).
    Set a long random value, for example the output of
    `openssl rand -hex 32`; a short token can be guessed. There is no
    default, and raft does not start until a token is set. It does not
    start with `etcd-cluster` either, which was the default up to 2.0 and
    is known to everyone; see
    [Upgrading](../operations/best-practices.md#upgrading).
    Only superusers and roles with the privileges of
    `pg_read_all_settings`, which `pg_monitor` has, can read the setting.
    Do not give it on the server's command line, where every user of the
    machine can see it. To replace it, see
    [Changing the Cluster Token](cluster-operations.md#changing-the-cluster-token).

`pgraft.listen_peer_urls`
:   The URL whose host and port the raft peer listener binds to, for
    example `http://10.0.0.1:7001`. Required. Use a single URL. The port
    carries raft traffic only and is not the PostgreSQL port. An
    `https://` URL is accepted only when TLS is configured.

`pgraft.data_dir`
:   Directory for this node's raft state (the raft log and snapshots) and
    the key/value store file. Required: there is no default. Set an
    absolute path outside the PostgreSQL data directory (for example
    `/var/lib/pgraft`), owned by the operating system user that runs
    PostgreSQL; each node needs its own. Raft does not start, and the
    server log says why, when the setting is empty, is a relative path,
    or names a directory inside the data directory, where tools such as
    `pg_basebackup` would copy one node's raft state to another. See
    [Operational Behaviour and Limits](../operations/limits.md#raft-state-and-pgraftdata_dir).

`pgraft.force_new_cluster`
:   Disaster recovery only; leave it `off`. When it is `on`, the node
    removes every other member from the cluster at its next start and
    carries on as a cluster of one, from its own raft state. It is for
    a cluster that has lost a majority of its members for good, and it
    can split the cluster if another member is still alive. The
    recovery is refused while another member answers at its peer
    address, it runs once however long the setting stays on, and the
    server log warns for as long as it is on. See
    [Recovering from the Loss of a Majority](../operations/index.md#recovering-from-the-loss-of-a-majority).

`pgraft.initial_snapshot`
:   Absolute path of a file written by `pgraft.snapshot_export()`, from
    which a new cluster starts. Set it on every member of the new cluster,
    to copies of the same file, with an empty `pgraft.data_dir`,
    `pgraft.initial_cluster_state = 'new'` and another
    `pgraft.initial_cluster_token` than the old cluster had. It is refused
    on a node that already has raft state. Remove it once the cluster runs;
    until then it is ignored, with a warning at every start. See
    [Starting a New Cluster from a Snapshot](../operations/index.md#starting-a-new-cluster-from-a-snapshot).

## Raft Timing and Snapshots

| Parameter | Type | Default | Range | Context |
|-----------|------|---------|-------|---------|
| `pgraft.election_timeout` | integer (ms) | `1000` | 100 to 30000 | sighup |
| `pgraft.heartbeat_interval` | integer (ms) | `100` | 10 to 10000 | sighup |
| `pgraft.tick_interval` | integer (ms) | `100` | 10 to 1000 | sighup |
| `pgraft.snapshot_count` | integer | `10000` | 100 to 1000000 | sighup |
| `pgraft.max_log_entries` | integer | `1000` | 0 to 1000000 | sighup |
| `pgraft.worker_restart_delay` | integer (s) | `5` | 1 to 3600 | postmaster |

`pgraft.election_timeout`
:   How long a follower waits without hearing from a leader before it
    starts an election, in milliseconds.

`pgraft.heartbeat_interval`
:   How often the leader sends heartbeats, in milliseconds.

`pgraft.tick_interval`
:   Length of a raft tick, in milliseconds. Raft counts time in ticks,
    so this is the finest step in which the two settings above can be
    given.

`pgraft.snapshot_count`
:   Number of applied raft entries after which pgraft takes a snapshot
    and compacts the raft log.

`pgraft.max_log_entries`
:   Number of raft log entries kept behind a snapshot when the log is
    compacted. A follower that is behind by no more than this is caught
    up from the log; one that is further behind receives the whole
    snapshot, which carries the entire key/value store. A larger value
    spares lagging followers a snapshot at the cost of a longer log on
    disk and in memory: between snapshots the log holds up to
    `pgraft.snapshot_count` entries more than this. `0` keeps nothing
    behind the snapshot. A change takes effect with a reload, at the
    next snapshot.

`pgraft.worker_restart_delay`
:   How long PostgreSQL waits before it starts the pgraft background
    worker again after the worker has exited with an error, in seconds.
    The node is out of the cluster until then.

The three timing settings must go together:

- `election_timeout` and `heartbeat_interval` are each a multiple of
  `tick_interval`.
- `election_timeout` is at least ten times `heartbeat_interval`.

The shortest time to live of a [lease](sql-functions.md#leases) is one and a
half times `election_timeout`. Leases granted before a change keep theirs.

A server whose settings break either rule does not start raft, and the
server log says which rule is broken.

### Changing the Timing with a Reload

`election_timeout`, `heartbeat_interval`, `tick_interval` and
`snapshot_count` take effect on a reload (`pg_ctl reload` or
`SELECT pg_reload_conf()`), without a restart. The background worker
logs each value it changed, and the old one.

The timing settings are checked together, as at startup. If the new
values break a rule, none of them is applied: the worker logs a warning
that names the rule and the values that remain in force, and raft
carries on with those until a reload brings settings that go together.
`SHOW` reports the values in `postgresql.conf`, which in that case are
not the ones in use.

To change the election timeout or the heartbeat interval, pgraft
replaces the raft node inside the worker with one that has the new
timing and the same term, vote, log and membership. Nothing that was
committed is lost, and the node does not vote before the election
timeout it was running with has passed. A leader first hands leadership
to the most up to date follower it can reach, as
`pgraft.transfer_leadership()` does, so a reload on the leader moves
the leader. If no follower can take over, the leader is replaced
anyway, and the cluster has no leader until the others elect one, after
an election timeout. A write waiting on a node at that moment may fail
with a timeout and can be repeated.

Give every node the same timing, and reload one node at a time. When
raising the values, reload the followers first and the leader last;
when lowering them, reload the leader first. Otherwise a follower with
a short election timeout may wait on a leader whose heartbeats are
further apart than that, and start elections.

## Key/Value Store

Both limits are applied by the leader when a write is proposed, so set
them to the same values on every node. A node applies every committed
entry whatever its own settings say.

| Parameter | Type | Default | Range | Context |
|-----------|------|---------|-------|---------|
| `pgraft.max_request_bytes` | integer (bytes) | `1572864` | 1024 to 67108864 | sighup |
| `pgraft.quota_backend_bytes` | integer (bytes) | `2147483647` | 1048576 to 2147483647 | sighup |

`pgraft.max_request_bytes`
:   Largest raft entry a node proposes, and so the bound on the value
    `pgraft.kv_put()` accepts. The entry holds the key, the value with
    JSON escaping (a quote, a backslash or a control character takes two
    to six bytes), and about 100 bytes more. A larger write fails with an
    error and changes nothing. A transaction (`pgraft.kv_txn()`) is one
    entry, with all its compares and both its branches.

`pgraft.quota_backend_bytes`
:   Largest size of the key/value store, as `total_bytes` in
    `pgraft.kv_store_status` reports it: the keys, the values and 64
    bytes for each key. A `pgraft.kv_put()` that would grow the store
    beyond it fails with an error; deletes and writes that do not grow
    the store are still accepted. A transaction needs room for the puts
    of whichever of its branches adds more. The store lives in shared memory, is
    saved as one file and travels to a lagging node as one snapshot, so
    choose a value the nodes have memory for. Whatever the setting, the
    store is kept below 2 GB, the most a snapshot can carry.

## History of Changes

Every node keeps the recent changes of the key/value store, for
[watches](sql-functions.md#watches) and for reads at a past revision.

| Parameter | Type | Default | Range | Context |
|-----------|------|---------|-------|---------|
| `pgraft.history_revisions` | integer | `10000` | 100 to 1073741823 | sighup |
| `pgraft.history_max_bytes` | integer (bytes) | `67108864` | 65536 to 1073741824 | sighup |
| `pgraft.notify_database` | string | empty | | postmaster |

`pgraft.history_revisions`
:   Number of store revisions whose changes are kept. The leader compacts
    the history back to this number once it holds a tenth more, and every
    node does so at the same point of the raft log. The leader's setting
    is the one that counts, so give every node the same.

`pgraft.history_max_bytes`
:   Largest size of the history, as `total_bytes` in `pgraft.kv_history()`
    reports it. A larger one is compacted to nine tenths of this, even if
    fewer than `pgraft.history_revisions` revisions remain. The latest
    revision is always kept, whatever its size. The leader's setting counts
    here too.

`pgraft.notify_database`
:   Name of a database in which changes are announced with `NOTIFY`; see
    [Notifications](sql-functions.md#notifications). It starts one more
    background worker, which needs a slot of `max_worker_processes` and
    stays connected to that database, so the database cannot be dropped
    meanwhile. Every role that may connect to it can listen, and learns
    when the store changes, but no key and no value. When empty, nothing is
    announced. It acts on the node it is
    set on, and a change needs a restart.

The history does not count towards `pgraft.quota_backend_bytes`, so it can
never cause a write to be refused. It takes memory of its own on every
node, up to about `pgraft.history_max_bytes` and what is written between
two compactions, and as much again in `kv_store.dat` and in a snapshot. If
the store and its history would together exceed the 2 GB that a snapshot can
carry, the history is compacted further.

A replaced or deleted value stays in the history until it is compacted.

The store and the history are in dynamic shared memory, `/dev/shm` on Linux,
of which a container has only 64 MB by default. See
[Dynamic Shared Memory](../operations/limits.md#dynamic-shared-memory) for
how much a node needs.

## Library Location

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.go_library_path` | string | empty | postmaster |

`pgraft.go_library_path`
:   Full path of the Go raft library. When empty, pgraft loads
    `pgraft_go.so` (`pgraft_go.dylib` on macOS) from PostgreSQL's
    package library directory (`pg_config --pkglibdir`), where
    `make install` puts it. Set this only if the library lives elsewhere.

## Waiting for a Commit

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.write_timeout` | integer (ms) | `10000` (0 or more) | user |

`pgraft.write_timeout` is how long `pgraft.kv_put()`, `pgraft.kv_delete()`,
`pgraft.add_node()` and `pgraft.remove_node()` wait for their change to be
committed and applied before they return `NULL`. Any role can set it for
its session or transaction, and `0` waits without limit, also for a write
that is lost in a change of leader. See
[Waiting for a commit](sql-functions.md#waiting-for-a-commit).

Before that, a session waits for room if 100 commands are queued already, for
at most the same time again. When that expires the function raises an error,
and nothing has been changed. See
[Limits](../operations/limits.md#keyvalue-store).

It also bounds the wait of a read with `consistent => true`, of
`pgraft.lease_grant()` and of `pgraft.lease_keepalive()`, which raise
an error when it expires. See
[Consistent reads](sql-functions.md#consistent-reads).

## Logging

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.log_level` | enum | `info` | sighup |

`pgraft.log_level`
:   The lowest level of message that pgraft's raft layer writes to the
    server log: `debug`, `info`, `warn` or `error`. The raft layer is
    the part written in Go: raft itself, the peer transport and the raft
    log. Its messages go straight to the server's standard error and so
    into the server log, where `log_min_messages` does not filter them.
    `warn` leaves out the routine messages about elections, connections
    and snapshots; `error` leaves out warnings too. `debug` adds a
    message for nearly every raft message sent and received, which is a
    great deal of output. A change takes effect with a reload.
    Any other value is an error.

Messages from the rest of pgraft, which start with `pgraft:`, are
ordinary PostgreSQL log messages. Use the server's own settings
(`log_min_messages` and so on) for them.

## Client Port

pgraft can answer HTTP and gRPC requests from programs that are not
PostgreSQL sessions. The port is off by default. It is opened by the background
worker, once raft is up, when `pgraft.listen_client_urls` is set.

It serves the API of etcd v3, as JSON and over gRPC on the same address, with
which Patroni, etcd's own clients and other programs can use the key/value
store, its leases and watches; see [etcd API](etcd-api.md). `GET /health` answers
`{"health":"true","reason":""}` with status 200 if the node knows a raft
leader, has caught up with the cluster since it was started, and its
background worker responds, and status 503 with `"health":"false"` and a
reason otherwise. `GET /metrics` returns
[metrics for Prometheus](../operations/monitoring.md#prometheus-metrics).

Set it on every member: a write that reaches a follower is passed on to the
leader over the peer connections, so clients may use any of them.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.listen_client_urls` | string | empty | postmaster |
| `pgraft.advertise_client_urls` | string | empty | postmaster |
| `pgraft.client_api_cert_file` | string | empty | postmaster |
| `pgraft.client_api_key_file` | string | empty | postmaster |
| `pgraft.client_api_trusted_ca_file` | string | empty | postmaster |
| `pgraft.client_api_cert_auth` | boolean | `off` | postmaster |
| `pgraft.client_api_password_file` | string | empty | postmaster |
| `pgraft.client_api_access_file` | string | empty | postmaster |
| `pgraft.client_api_max_connections` | integer | `200` (1 to 10000) | postmaster |
| `pgraft.client_api_request_timeout` | integer (ms) | `10000` (100 to 3600000) | postmaster |
| `pgraft.client_api_metrics` | enum | `authenticated` | postmaster |

`pgraft.listen_client_urls`
:   Comma-separated list of URLs to listen on, for example
    `https://10.0.0.1:2379,http://127.0.0.1:2379`. Each has a host and a
    port and nothing after them. `https://` URLs use TLS and `http://`
    URLs do not. `0.0.0.0` and `[::]` stand for every address of the
    host.

`pgraft.advertise_client_urls`
:   Comma-separated list of the URLs under which clients reach this
    member, for when they differ from the listen URLs. Empty means the
    listen URLs that name an address. The views `pgraft.member_list`,
    `pgraft.member_list_legacy`, `pgraft.endpoint_status` and
    `pgraft.endpoint_health` show the value of this setting as this
    node's client URL. It does not open a port by itself, and a warning
    in the server log says so if it is set without
    `pgraft.listen_client_urls`.

`pgraft.client_api_cert_file`, `pgraft.client_api_key_file`
:   The certificate of the client port and its private key, as PEM files.
    Needed for an `https://` URL. TLS 1.2 or later is used.

`pgraft.client_api_trusted_ca_file`, `pgraft.client_api_cert_auth`
:   With `pgraft.client_api_cert_auth = on`, a client is authenticated by
    a certificate signed by an authority in
    `pgraft.client_api_trusted_ca_file`.

`pgraft.client_api_password_file`
:   File with the names and passwords of clients; see below.

`pgraft.client_api_access_file`
:   File that limits what single clients may do; see
    [below](#limiting-what-a-client-may-do).

`pgraft.client_api_max_connections`
:   Most connections open at a time, over all listen URLs. A connection
    beyond that is closed at once. Connections on which no client has
    authenticated yet can take at most three quarters of them, and are
    closed after ten seconds without a request. Every watch, and every lease that a
    client keeps alive over an open stream, takes one. A gRPC connection
    carries many requests and streams at once, so these have a limit of
    their own of the same size, over all connections; one more is refused
    with `etcdserver: too many requests`. Those without authentication can
    take a quarter of it.

`pgraft.client_api_request_timeout`
:   Longest time a request may take. The request header, the request body
    and the answer each have to be transferred within this time as well. A
    watch lasts until the client closes it. On a gRPC stream the first
    message has to arrive within this time, and the client has to take each
    message sent to it.

`pgraft.client_api_metrics`
:   Who may request `GET /metrics`. `authenticated` is every client that
    may make other requests, whatever its line in the access file says;
    if clients need not authenticate, that is everyone. `public` is
    everyone who can connect. With client certificates and no password
    file, a client without a certificate still cannot connect to an
    `https://` URL. `off` is nobody: the request is answered with
    status 404. The metrics hold no keys, values or names of clients.

The names with `client_api` belong to this port only.
`pgraft.client_cert_file`, `pgraft.client_key_file`,
`pgraft.client_cert_auth`, `pgraft.cert_file`, `pgraft.key_file` and
`pgraft.trusted_ca_file` configure the
[peer transport](#tls-for-the-peer-transport) and have no effect here.

### Client Authentication

Without `pgraft.client_api_cert_auth`, `pgraft.client_api_password_file`
and [users in the store](#users-and-roles-in-the-store), everyone who can
connect to the port is served, and may do everything. The server log warns
about that for every address that is not a loopback address.

The files described here belong to one member and are read when it starts.
Users in the store are the same on every member and can be changed at any
time.

With `pgraft.client_api_cert_auth` alone, every client must present a
valid certificate, and all listen URLs must be `https://`. With
`pgraft.client_api_password_file` alone, every client must send a valid
user name and password, or a token. With both, a client needs one of the
two: a certificate, **or** a password or token. Every authenticated
client may read and write the whole store, unless
[`pgraft.client_api_access_file`](#limiting-what-a-client-may-do) limits
it. The name of a client with a certificate is the certificate's common
name. The grants on the SQL functions do not apply to this port.

The password file has one user on each line, as `name:password`. The
password is everything after the first colon. Empty lines and lines that
start with `#` are ignored. The file must belong to the operating system
user that runs PostgreSQL and be inaccessible to others (mode 0600); if
root owns it, its group may read it (0640). Use the same file on every
node.

```bash
install -m 600 /dev/null /etc/pgraft/client_passwords
echo 'patroni:a long random password' > /etc/pgraft/client_passwords
```

A client sends the name and password with HTTP basic authentication, or
a token, which is the name and an expiry time signed with a key made of
the password and `pgraft.initial_cluster_token`. A token is valid for one
hour on every node that has the same password for the user, and ends when
the password is changed.

Neither these users nor those in the store are PostgreSQL roles. The background
worker has no connection to a database in which to look up a role, and a
program that manages failover needs the port while no primary is running
on which roles could be changed. The file keeps the passwords out of
`postgresql.conf` and `SHOW`.

Passwords and tokens can be read on the network unless TLS is used. The
server log warns about an `http://` URL that is not on a loopback address
when a password file is set.

Requests that a browser sends for a web page, which carry an `Origin`
header, are refused.

### Limiting What a Client May Do

`pgraft.client_api_access_file` names a file with a line for each client
that is not to have the whole store:

```
# name:access[:prefix]
monitoring:read
patroni:full:/service/
*:read:public/
```

The access is `read` or `full`. A prefix has at most 65536 bytes, and the file
at most 1 MB. With a prefix, the client may use only keys
that start with it: a range, a comparison, a delete or a watch that could
touch any other key is refused as a whole, with
`etcdserver: permission denied` (status 403). The prefix is everything
after the second colon. `*` stands for every client without a line of its
own. A client that is not listed, when there is no line for `*`, has no
limit.

- A client with `read` may not put or delete, also not in a branch of a
  transaction that is not carried out, and may not grant, revoke or keep
  alive a lease.
- A lease granted to a client with a prefix belongs to that prefix. A client
  with a prefix may use, that is attach keys to, keep alive, revoke, ask
  about and list, only leases that belong to its own prefix or to a longer
  one that starts with it. Clients with the same prefix can share a lease.
  Leases granted to a client without a prefix, or with SQL, belong to no
  prefix and cannot be used by a client that has one.
- Clients without a prefix, and SQL, may use every lease. If one of them, or
  a client with a shorter prefix, has attached a key outside the prefix of a
  client, that client can still keep the lease alive, but not attach keys to
  it, revoke it or see its keys.
- A client with a prefix can see the members, the size and revision of
  the store, and the metrics.

The file needs a password file or client certificates, must be private in
the same way as the password file, and is read when the server starts. A
name that is not in the password file is an error, unless clients may have
a certificate. The limits are applied by the member that has the client's
connection, so use the same file on every member.

### Users and Roles in the Store

Users, roles and permissions can be kept in the replicated store, as in
etcd. They are managed on any member with etcd's
[`/v3/auth` calls](etcd-api.md#authentication), or on the leader with
[SQL functions](sql-functions.md#client-users-and-roles), and a change takes
effect on a member as soon as the member has applied it. No restart is needed.

A user has a password, or none if it uses a certificate, and any number of
roles. A role has permissions, each to `read`, `write` or `readwrite` one key,
the keys with a prefix or a range of keys. With `write` alone a client cannot
have a write return what it replaced or deleted (`prev_kv`). The role `root`
may do everything and need not be added.

```sql
SELECT pgraft.auth_user_add('root', 'a long random password');
SELECT pgraft.auth_user_grant('root', 'root');

SELECT pgraft.auth_role_add('patroni');
SELECT pgraft.auth_role_grant('patroni', 'readwrite', '/service/', prefix => true);
SELECT pgraft.auth_user_add('patroni', 'another long random password');
SELECT pgraft.auth_user_grant('patroni', 'patroni');

SELECT pgraft.auth_enable();
```

They have no effect until they are enabled. Enabling needs a user `root` that
has the role `root`.

**With the files.** While the users in the store are not enabled, only the
files count. Without files either, clients are not authenticated. Once the
users are enabled:

- Every member asks for authentication, also one that has no password file.
- A name that is in the store is decided by the store alone: its password,
  and its roles. The lines for the same name in the password file and the
  access file have no effect.
- A name that is only in the password file of a member can still use that
  member, within the limits of the access file.
- A client with a certificate is accepted if the common name is a user in the
  store, or has a line of its own in the access file. The line for `*` lets
  nobody in, and neither does a line in the password file: a client with any
  other certificate needs a password or a token.
- Everyone else is refused.

To move to users in the store, add those the clients use, enable them, and
then remove the files. A member whose only authentication is
`pgraft.client_api_cert_auth` still accepts no connection without a
certificate that its authority has signed.

**Who may manage them.** Users in the store with the role `root`, clients of
the files without a limit, and, while clients are not authenticated,
everyone who can connect. Every user can ask for its own roles and their
permissions.

**Not being locked out.** While the users are enabled, `root` cannot be
deleted and cannot lose the role `root`. The SQL functions do not depend on
the client users: if the password of `root` is lost, a superuser sets another
on the leader with `pgraft.auth_user_password()`, or goes back to the files
with `pgraft.auth_disable()`. A client in the password file without a limit
has the same power on its member, so remove it if it should not.

**When something changes.** A request is checked against the users and roles
the member has. A write names their state in its raft entry; if another
change came first in the log, no node applies the write, and the member checks
the client again. So no write is carried out with a right that was taken away
before it. A watch the client may no longer have is canceled with the reason
`PermissionDenied`. Changing a password, deleting a user, and deleting and
adding it again end the user's tokens, and its watches and streams of
keepalives fail with `etcdserver: invalid auth token`. A member that is behind,
or cut off from the others, goes on with the users it has until it learns of
the change; reads that are not `serializable` do not succeed there.

A member that has joined and not caught up yet does not know the users. It
serves no keys, but until then `/health`, `/v3/cluster/member/list` and
`/v3/maintenance/status` ask only for the authentication its files call for.

**Passwords.** The node that receives a password hashes it with PBKDF2
(HMAC-SHA-256, 600000 iterations) and a random salt before anything is sent to
the other members. The raft log, the saved store, snapshots and the messages
between members have the hash only, and no view, function or log message of
pgraft shows even that. Protect the raft directory all the same: a weak
password can be guessed from its hash. What remains is how the password gets
to the server:

- As with `ALTER ROLE ... PASSWORD`, the text of an SQL statement can be seen
  in the server log with `log_statement` or `log_min_duration_statement`, or
  if it fails (`log_min_error_statement`), in `pg_stat_activity` while it
  runs, and in the history file of `psql`. pgraft leaves the statement out of
  the log for the errors it raises about a change, but not for others, such as
  a missing privilege.
- To keep it out altogether, give the functions the hashed password, which
  they recognize. This prints one:

    ```bash
    python3 -c 'import getpass, hashlib, os
    s = os.urandom(16)
    h = hashlib.pbkdf2_hmac("sha256", getpass.getpass().encode(), s, 600000)
    print("pbkdf2-sha256$600000$%s$%s" % (s.hex(), h.hex()))'
    ```

- Over the client port it is in the request, so use TLS. The API takes every
  password as clear text, never as a hash.

A wrong password takes as long to refuse as an unknown name and gets the same
answer. A password that a client sends with every request is hashed for the
first one only; the member remembers a keyed digest of it in memory until the
password changes. A member hashes at most two passwords from the client port
at a time, on threads apart from the one that applies raft entries. Others wait
their turn, up to `pgraft.client_api_request_timeout`. Someone who can connect
and sends many wrong passwords can therefore delay logins, but not clients that
have logged in.

**Limits.** The name of a user or role has at most 255 bytes, and all of them
together take up at most 4 MB. They do not count towards
`pgraft.quota_backend_bytes`.

**Older members.** Users and roles need
[cluster version](../operations/best-practices.md#upgrading) 3. Until every
member supports it and has connected to the leader, also in a new cluster,
changes to them are refused.

**Snapshot files.** The [snapshot files](sql-functions.md#snapshot-files) of
the store have the users and roles in them, and a cluster started from one has
them as well, enabled if they were. The passwords stay the same, but tokens of
the old cluster are not valid in the new one.

### When the Port Cannot Be Opened

Settings that cannot take effect stop raft from starting; see
[Startup Checks](#startup-checks). An address that cannot be bound, for
example because another process uses it, does not: the node takes part in
the cluster, the server log has a warning that starts with
`pgraft: could not open the client port`, and the worker tries again every
five seconds. The warning is repeated about once a minute.

The files are read when the worker starts. Restart the server to load a
renewed certificate or a changed password or access file.

Example:

```ini
pgraft.listen_client_urls = 'https://10.0.0.1:2379'
pgraft.client_api_cert_file = '/etc/pgraft/tls/node1.crt'
pgraft.client_api_key_file = '/etc/pgraft/tls/node1.key'
pgraft.client_api_password_file = '/etc/pgraft/client_passwords'
```

```bash
curl --cacert /etc/pgraft/tls/ca.crt -u patroni https://10.0.0.1:2379/health
```

## Settings Removed in 3.0

Earlier versions defined the following parameters, most of them under
names taken from etcd, and never acted on them. pgraft 3.0 does not
have them. Remove them from `postgresql.conf` and from
`postgresql.auto.conf` (`ALTER SYSTEM RESET`) before you start a server
with pgraft 3.0: a server whose configuration sets any of them does not
start, and the message in the server log names each one. Removing them
changes nothing else, because they had no effect.

| Removed parameter | Instead |
|-------------------|---------|
| `pgraft.initial_advertise_peer_urls` | A member's peer address is its URL in `pgraft.initial_cluster`. |
| `pgraft.listen_metrics_urls`, `pgraft.metrics` | There is no separate metrics listener. The client port answers `GET /metrics`, which `pgraft.client_api_metrics` controls; see [Monitoring](../operations/monitoring.md#prometheus-metrics). |
| `pgraft.log_outputs`, `pgraft.log_package_levels` | Messages go to the PostgreSQL server log. `pgraft.log_level` sets their level. |
| `pgraft.max_snapshots`, `pgraft.max_wals` | The raft log and its latest snapshot are one file, so there are no files to retain. `pgraft.max_log_entries` sets how much of the log is kept. |
| `pgraft.auto_compaction_mode`, `pgraft.auto_compaction_retention`, `pgraft.compaction_batch_limit` | `pgraft.history_revisions` and `pgraft.history_max_bytes` bound the [history](#history-of-changes) of the key/value store. `pgraft.snapshot_count` controls compaction of the raft log. |
| `pgraft.batch_size`, `pgraft.max_batch_delay` | None. |
| `pgraft.peer_cert_allowed_cn`, `pgraft.peer_cert_allowed_hostname` | None. A peer is accepted if its certificate is signed by `pgraft.trusted_ca_file`. |
| `pgraft.cipher_suites` | None. The peer transport uses TLS 1.3, whose cipher suites are not configurable. |
| `pgraft.cors`, `pgraft.host_whitelist` | None. The client port refuses requests from web pages. |

Four settings that used to do nothing now act: `pgraft.log_level` (see
[Logging](#logging)), `pgraft.max_log_entries` (see
[Raft Timing and Snapshots](#raft-timing-and-snapshots)), whose default
changed from 10000 to 1000 to match what pgraft did before, and
`pgraft.max_request_bytes` and `pgraft.quota_backend_bytes` (see
[Key/Value Store](#keyvalue-store)). If your configuration sets one of
them, check that the value is what you want before upgrading.
`pgraft.log_level` now accepts only `debug`, `info`, `warn` and
`error`, and a configuration with another value, such as `panic` or
`fatal`, is not accepted.

`pgraft.listen_client_urls` and `pgraft.advertise_client_urls` used to
default to `http://localhost:2379` and did nothing. They are now empty by
default, and no client port is opened unless you set the first. If your
configuration sets `pgraft.listen_client_urls`, the port is opened after
the upgrade: remove the setting if you do not want that, or see
[Client Port](#client-port) for how to protect it.

## TLS for the Peer Transport

Raft traffic between nodes is unencrypted unless TLS is configured.
Setting `pgraft.cert_file` and `pgraft.key_file` turns TLS on for the
node: the peer listener accepts only TLS connections, and the node's
outgoing peer connections use TLS. The handshake keyed by
`pgraft.initial_cluster_token` still runs, inside the TLS connection,
so the token is needed as well. TLS 1.3 is used.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.cert_file` | string | empty | postmaster |
| `pgraft.key_file` | string | empty | postmaster |
| `pgraft.trusted_ca_file` | string | empty | postmaster |
| `pgraft.client_cert_auth` | boolean | `off` | postmaster |
| `pgraft.client_cert_file` | string | empty | postmaster |
| `pgraft.client_key_file` | string | empty | postmaster |
| `pgraft.peer_cert_file` | string | empty | postmaster |
| `pgraft.peer_key_file` | string | empty | postmaster |
| `pgraft.peer_trusted_ca_file` | string | empty | postmaster |
| `pgraft.peer_client_cert_auth` | boolean | `off` | postmaster |

`pgraft.cert_file`, `pgraft.key_file`
:   The certificate of the peer listener and its private key, as PEM
    files that the operating system user running PostgreSQL can read.
    The key must not be encrypted. Set both to turn TLS on. The
    certificate file may hold a chain, with the node's own certificate
    first. The same certificate is presented on outgoing connections
    unless `pgraft.client_cert_file` is set.

`pgraft.trusted_ca_file`
:   PEM file with the certificate authorities that peer certificates
    are checked against: the listener's certificate when this node
    connects to a peer, and, with `pgraft.client_cert_auth`, the
    certificate of a peer that connects to this node. When it is empty,
    outgoing connections check the listener's certificate against the
    operating system's certificate authorities.

`pgraft.client_cert_auth`
:   When `on`, a peer that connects to this node must present a
    certificate signed by an authority in `pgraft.trusted_ca_file`, and
    is refused otherwise. Requires `pgraft.trusted_ca_file`. Turn it on
    on every node for mutual certificate authentication.

`pgraft.client_cert_file`, `pgraft.client_key_file`
:   A separate certificate and key to present on outgoing peer
    connections. Leave them empty to present `pgraft.cert_file`.

`pgraft.peer_cert_file`, `pgraft.peer_key_file`, `pgraft.peer_trusted_ca_file`, `pgraft.peer_client_cert_auth`
:   The names etcd uses for its peer transport. Each means the same as
    the setting without `peer_` and takes precedence over it when both
    are set; client certificate authentication is on when either
    setting is `on`.

Certificate requirements:

- A node connects to each peer at the host in `pgraft.initial_cluster`
  (or the address given to `pgraft.add_node()`) and requires the peer's
  certificate to be valid for that host. The certificate must list it
  as a subject alternative name: a DNS name, or an IP address when
  members are addressed by IP.
- A certificate that restricts its use with an extended key usage must
  allow server authentication to be used by the listener, and client
  authentication to be presented on outgoing connections. A certificate
  used for both needs both.

TLS is all or nothing. A node with TLS and a node without it do not
connect, in either direction, and there is no fallback to plain text.
Both nodes log the reason, for example `node 2 requires TLS, but this
node does not use it` on one and `the peer connected without TLS, which
this node requires` on the other. Turning TLS on in a running cluster
therefore needs every node restarted with the new settings: a node
restarted alone with TLS stays cut off until the others follow, and the
cluster needs a majority of nodes that can talk to each other.

The scheme of the peer URLs does not select TLS. `http://` URLs keep
working when TLS is configured; an `https://` URL in
`pgraft.listen_peer_urls` is refused at startup unless TLS is
configured.

Certificates and keys are read when the worker starts. Restart the
server to load a renewed certificate.

Example, the same on every node except for the node's own files:

```ini
pgraft.cert_file = '/etc/pgraft/tls/node1.crt'
pgraft.key_file = '/etc/pgraft/tls/node1.key'
pgraft.trusted_ca_file = '/etc/pgraft/tls/ca.crt'
pgraft.client_cert_auth = on
```

pgraft does not restrict peer certificates by common name or host name
beyond the checks above, and does not let the cipher suites be chosen.

## Startup Checks

The server does not start when its configuration sets a parameter that
pgraft has removed; see
[Settings Removed in 3.0](#settings-removed-in-30).

When the worker starts, pgraft checks the configuration and the worker
fails to start, with a message in the server log, if:

- `pgraft.data_dir` is not set, is a relative path, or is inside the
  PostgreSQL data directory;
- `pgraft.initial_cluster_token`, `pgraft.listen_peer_urls` or
  `pgraft.initial_cluster` is empty;
- `pgraft.initial_cluster_token` is `etcd-cluster`, the default of
  earlier releases;
- a member of `pgraft.initial_cluster` is not of the form `name=URL` or
  `name:id=URL`, has an empty name, has an ID outside 1 to 2147483647,
  or has a URL that does not start with `http://` or `https://`;
- `pgraft.initial_cluster` lists a name twice, gives two members the
  same ID, lists more than 64 members, or does not list `pgraft.name`;
- `pgraft.initial_cluster` gives this node another member ID than the
  raft state in `pgraft.data_dir` belongs to;
- `pgraft.initial_cluster_state` is neither `new` nor `existing`;
- `pgraft.election_timeout` or `pgraft.heartbeat_interval` is not a
  multiple of `pgraft.tick_interval`, or the election timeout is less
  than ten times the heartbeat interval;
- `pgraft.listen_peer_urls` is an `https://` URL and TLS is not
  configured;
- the TLS settings cannot take effect: only one of `pgraft.cert_file`
  and `pgraft.key_file` is set, `pgraft.trusted_ca_file`,
  `pgraft.client_cert_auth` or a client certificate is set without
  them, `pgraft.client_cert_auth` is on without
  `pgraft.trusted_ca_file`, or a certificate, key or CA file cannot be
  read;
- the settings of the client port cannot take effect: a client URL is
  not of the form `http://host:port` or `https://host:port`, an
  `https://` URL lacks a certificate or key, TLS is configured without an
  `https://` URL, `pgraft.client_api_cert_auth` is on without
  `pgraft.client_api_trusted_ca_file` or the other way round, it is on
  with an `http://` URL and no password file,
  `pgraft.client_api_access_file` is set while clients are not
  authenticated, `pgraft.advertise_client_urls` has a wildcard address, or
  a file cannot be read, is not valid or, for the password and access
  files, is accessible to others;
- `pgraft.force_new_cluster` is on and another member still answers at
  its peer address, or this node has no raft state to recover from;
- `pgraft.initial_snapshot` is set and the node already has raft state or
  a key/value store that did not come from that file, the file cannot be
  read or is not valid, `pgraft.initial_cluster_token` is that of the
  cluster the snapshot was taken in, `pgraft.initial_cluster_state` is
  `existing`, or `pgraft.force_new_cluster` is on;
- the address in `pgraft.listen_peer_urls` cannot be listened on, for
  example because another program uses the port.

PostgreSQL restarts the worker after `pgraft.worker_restart_delay`, and it
checks everything again, so a port that becomes free is picked up without
help. Until then `pgraft.get_worker_state()` does not return `RUNNING`, and
the message is repeated in the server log.

## Example

A complete configuration for the first of three nodes:

```ini
shared_preload_libraries = 'pgraft'

pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://10.0.0.1:7001,node2=http://10.0.0.2:7001,node3=http://10.0.0.3:7001'
pgraft.listen_peer_urls = 'http://10.0.0.1:7001'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node
pgraft.data_dir = '/var/lib/pgraft'

# Optional; these are the defaults
pgraft.election_timeout = 1000
pgraft.heartbeat_interval = 100
pgraft.snapshot_count = 10000
```

## Viewing the Current Values

```sql
SELECT name, setting, context
FROM pg_settings
WHERE name LIKE 'pgraft.%'
ORDER BY name;
```
