
# Configuration

This page lists every configuration parameter pgraft defines. The list
is taken from the `DefineCustom*Variable` calls in `src/pgraft_guc.c`;
any `pgraft.*` setting not listed here does not exist, and PostgreSQL
treats it as an unknown placeholder.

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
`pgraft.force_new_cluster`, must be set on every node.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.name` | string | `default` | postmaster |
| `pgraft.initial_cluster` | string | `default=http://localhost:2380` | postmaster |
| `pgraft.initial_cluster_state` | string | `new` | postmaster |
| `pgraft.initial_cluster_token` | string | `etcd-cluster` | postmaster |
| `pgraft.listen_peer_urls` | string | `http://localhost:2380` | postmaster |
| `pgraft.data_dir` | string | `default.etcd` | postmaster |
| `pgraft.force_new_cluster` | boolean | `off` | postmaster |

`pgraft.name`
:   This member's name. It must appear in `pgraft.initial_cluster` and be
    unique within the cluster.

`pgraft.initial_cluster`
:   Comma-separated list of `name=URL` pairs, one per member, for example
    `node1=http://10.0.0.1:7001,node2=http://10.0.0.2:7001,node3=http://10.0.0.3:7001`.
    Each URL must start with `http://` or `https://` and include a port;
    the URL gives the host and port of that member's raft peer listener.
    The list must be identical, in the same order, on every node: each
    member's raft ID is its position in the list (the first member is
    ID 1). At most 10 members are supported.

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
    not encrypt traffic.

`pgraft.listen_peer_urls`
:   The URL whose host and port the raft peer listener binds to, for
    example `http://10.0.0.1:7001`. Required. Use a single URL. The port
    carries raft traffic only and is not the PostgreSQL port.

`pgraft.data_dir`
:   Directory for this node's raft state (the raft log and snapshots) and
    the key/value store file. A relative path, including the default,
    is resolved against the PostgreSQL data directory. Set an absolute
    path outside the data directory (for example `/var/lib/pgraft`),
    owned by the operating system user that runs PostgreSQL. Inside the
    data directory, tools such as `pg_basebackup` would copy one node's
    raft state to another. See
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

## Raft Timing and Snapshots

| Parameter | Type | Default | Range | Context |
|-----------|------|---------|-------|---------|
| `pgraft.election_timeout` | integer (ms) | `1000` | 100 to 30000 | sighup |
| `pgraft.heartbeat_interval` | integer (ms) | `100` | 10 to 10000 | sighup |
| `pgraft.snapshot_count` | integer | `10000` | 100 to 1000000 | sighup |

`pgraft.election_timeout`
:   How long a follower waits without hearing from a leader before it
    starts an election, in milliseconds.

`pgraft.heartbeat_interval`
:   How often the leader sends heartbeats, in milliseconds.

`pgraft.snapshot_count`
:   Number of applied raft entries after which pgraft takes a snapshot
    and compacts the raft log.

Raft advances in ticks of 100 ms. `election_timeout` and
`heartbeat_interval` are divided by 100 and rounded down to whole ticks,
so values below 100 ms, or that are not multiples of 100, do not mean
what they say: a `heartbeat_interval` below 100 is treated as one tick.
Keep `election_timeout` about ten times `heartbeat_interval`; pgraft
warns when it is less than five times. Although these three parameters
can be changed with a reload, they are read only when the background
worker starts, so a change takes effect only after a restart.

## Library Location

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.go_library_path` | string | empty | postmaster |

`pgraft.go_library_path`
:   Full path of the Go raft library. When empty, pgraft loads
    `pgraft_go.so` (`pgraft_go.dylib` on macOS) from PostgreSQL's
    package library directory (`pg_config --pkglibdir`), where
    `make install` puts it. Set this only if the library lives elsewhere.

## Accepted but Not Used

pgraft takes many of its parameter names from etcd. The following are
defined, so setting them is not an error, and some are checked for
format at startup, but pgraft does not otherwise act on them. pgraft
does not open a client or metrics listener. When the background worker
starts, it logs a warning for each of them that is set to anything but
its default, so that a setting that does nothing is not mistaken for one
that does. Leave them out of the configuration.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.initial_advertise_peer_urls` | string | `http://localhost:2380` | postmaster |
| `pgraft.listen_client_urls` | string | `http://localhost:2379` | postmaster |
| `pgraft.advertise_client_urls` | string | `http://localhost:2379` | postmaster |
| `pgraft.listen_metrics_urls` | string | empty | postmaster |
| `pgraft.metrics` | string | `basic` | sighup |
| `pgraft.quota_backend_bytes` | integer | `2147483647` (range 1048576 to 2147483647) | sighup |
| `pgraft.max_request_bytes` | integer | `1572864` (range 1024 to 67108864) | sighup |
| `pgraft.log_level` | string | `info` | sighup |
| `pgraft.log_outputs` | string | `default` | sighup |
| `pgraft.log_package_levels` | string | empty | sighup |
| `pgraft.max_snapshots` | integer | `5` (range 1 to 100) | sighup |
| `pgraft.max_wals` | integer | `5` (range 1 to 100) | sighup |
| `pgraft.auto_compaction_mode` | string | `periodic` | sighup |
| `pgraft.auto_compaction_retention` | string | `0` | sighup |
| `pgraft.compaction_batch_limit` | integer | `1000` (range 1 to 10000) | sighup |
| `pgraft.max_log_entries` | integer | `10000` (range 100 to 1000000) | sighup |
| `pgraft.batch_size` | integer | `100` (range 1 to 10000) | sighup |
| `pgraft.max_batch_delay` | integer (ms) | `10` (range 1 to 1000) | sighup |
| `pgraft.write_timeout` | integer (ms) | `10000` (0 or more) | user |

`pgraft.write_timeout` is how long `pgraft.kv_put()`, `pgraft.kv_delete()`,
`pgraft.add_node()` and `pgraft.remove_node()` wait for their change to be
committed and applied before they return `NULL`. Any role can set it for
its session or transaction, and `0` waits without limit. See
[Waiting for a commit](sql-functions.md#waiting-for-a-commit).

pgraft writes its messages to the PostgreSQL server log. Use the
server's own logging settings (`log_min_messages` and so on) to control
them; `pgraft.log_level` has no effect.

## TLS and HTTP Security Settings (Not Implemented)

These parameters are defined for etcd compatibility, but **TLS is not
implemented**. Setting them does not enable encryption or certificate
authentication; raft traffic between nodes is always unencrypted.
Restrict the peer port to the cluster's nodes with a firewall, and
rely on `pgraft.initial_cluster_token` for peer authentication. The
background worker logs a warning at startup for each of these that is
set.

| Parameter | Type | Default | Context |
|-----------|------|---------|---------|
| `pgraft.client_cert_auth` | boolean | `off` | postmaster |
| `pgraft.trusted_ca_file` | string | empty | postmaster |
| `pgraft.cert_file` | string | empty | postmaster |
| `pgraft.key_file` | string | empty | postmaster |
| `pgraft.client_cert_file` | string | empty | postmaster |
| `pgraft.client_key_file` | string | empty | postmaster |
| `pgraft.peer_client_cert_auth` | boolean | `off` | postmaster |
| `pgraft.peer_trusted_ca_file` | string | empty | postmaster |
| `pgraft.peer_cert_file` | string | empty | postmaster |
| `pgraft.peer_key_file` | string | empty | postmaster |
| `pgraft.peer_cert_allowed_cn` | string | empty | postmaster |
| `pgraft.peer_cert_allowed_hostname` | boolean | `off` | postmaster |
| `pgraft.cipher_suites` | string | empty | postmaster |
| `pgraft.cors` | string | empty | postmaster |
| `pgraft.host_whitelist` | string | empty | postmaster |

## Startup Checks

When the worker starts, pgraft checks the configuration and the worker
fails to start, with a message in the server log, if:

- `pgraft.initial_cluster_token`, `pgraft.listen_peer_urls` or
  `pgraft.initial_cluster` is empty;
- a member of `pgraft.initial_cluster` is not of the form `name=URL`,
  has an empty name, or has a URL that does not start with `http://` or
  `https://`;
- `pgraft.initial_cluster_state` is neither `new` nor `existing`;
- `pgraft.force_new_cluster` is on and another member still answers at
  its peer address, or this node has no raft state to recover from.

## Example

A complete configuration for the first of three nodes:

```ini
shared_preload_libraries = 'pgraft'

pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://10.0.0.1:7001,node2=http://10.0.0.2:7001,node3=http://10.0.0.3:7001'
pgraft.listen_peer_urls = 'http://10.0.0.1:7001'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'my-cluster'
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
