<div align="center">

# pgraft

**Raft consensus for distributed PostgreSQL clusters**

[![CI](https://github.com/pgElephant/pgraft/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/pgElephant/pgraft/actions/workflows/ci.yml)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-15%20%E2%80%93%2018-336791.svg?logo=postgresql&logoColor=white)](https://postgresql.org/)
[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8.svg?logo=go&logoColor=white)](https://golang.org/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Documentation](https://img.shields.io/badge/docs-GitHub%20Pages-336791.svg)](https://pgelephant.github.io/pgraft/)

[Documentation](https://pgelephant.github.io/pgraft/) ·
[Quick Start](https://pgelephant.github.io/pgraft/getting-started/quick-start/) ·
[Releases](https://github.com/pgelephant/pgraft/releases) ·
[Discussions](https://github.com/pgelephant/pgraft/discussions)

</div>

---

## Overview

**pgraft** is a PostgreSQL extension that brings the [Raft consensus
algorithm](https://raft.github.io/) to distributed PostgreSQL clusters. It
provides automatic leader election, a replicated log and key/value store, and
a single leader per term, built on the
[etcd-io/raft](https://github.com/etcd-io/raft) library and run inside
PostgreSQL by a background worker — no external agents or dependencies.

| | Feature | Description |
|---|---|---|
| **Consensus** | Automatic leader election | Quorum-based, deterministic, fully automated |
| **Durability** | Replicated log | Raft state is fsynced before it is acknowledged |
| **Safety** | Split-brain prevention | One leader per term, by Raft's quorum rules; an isolated leader steps down |
| **Availability** | Automatic failover | The followers elect a new leader when theirs falls silent |
| **Integration** | Native PostgreSQL | Background-worker architecture, managed via SQL |
| **Storage** | etcd-compatible KV store | Raft-replicated key/value storage included |
| **Patroni** | Consensus store for Patroni | Works with unmodified Patroni, in place of etcd |
| **Observability** | Status & metrics | Cluster status, replication stats, structured logging |

### Supported platforms

| Platform | PostgreSQL | Status |
|---|---|:---:|
| Linux — RHEL / Rocky / AlmaLinux | 15 – 18 | Supported |
| Linux — Ubuntu / Debian | 15 – 18 | Supported |
| macOS | 15 – 18 | Supported |

> [!NOTE]
> CI builds and smoke-tests every push against PostgreSQL 15 through 18.
> Each release publishes DEB and RPM packages for PostgreSQL 15 through 18.

---

## Installation

<details>
<summary><strong>From source</strong></summary>

```bash
# Prerequisites: PostgreSQL 15+, Go 1.26+, json-c, pkg-config
git clone https://github.com/pgelephant/pgraft.git
cd pgraft
make
sudo make install
```

Build against a specific PostgreSQL installation:

```bash
make PG_CONFIG=/usr/pgsql-17/bin/pg_config
sudo make install PG_CONFIG=/usr/pgsql-17/bin/pg_config
```

</details>

<details>
<summary><strong>Pre-built packages</strong></summary>

Each [release](https://github.com/pgElephant/pgraft/releases) has packages
for PostgreSQL 15 to 18 from the PGDG repositories: DEBs for Ubuntu 22.04
and 24.04, RPMs for Enterprise Linux 8 and 9, on amd64 and arm64.

```bash
# Enterprise Linux (RHEL, Rocky, AlmaLinux)
sudo dnf install ./pgraft_18-2.2-1.el9.x86_64.rpm

# Ubuntu
sudo apt install ./postgresql-18-pgraft_2.2-1.noble_amd64.deb
```

See [packaging/README.md](packaging/README.md) for how they are built.

</details>

<details>
<summary><strong>Build prerequisites by platform</strong></summary>

```bash
# Ubuntu / Debian
sudo apt update
sudo apt install build-essential postgresql-server-dev-17 golang-go \
                 libjson-c-dev pkg-config git

# RHEL / Rocky / AlmaLinux
sudo dnf install gcc make postgresql17-devel golang json-c-devel \
                 pkg-config git

# macOS
brew install postgresql@17 go json-c pkg-config
```

</details>

> [!TIP]
> See the [complete installation guide](https://pgelephant.github.io/pgraft/getting-started/installation/)
> for detailed, platform-specific instructions.

---

## Configuration

Add the following to `postgresql.conf` on **every** node, adjusting `pgraft.name`
and the addresses per node:

```ini
shared_preload_libraries = 'pgraft'

# Node identity (must be unique and appear in initial_cluster)
pgraft.name = 'node1'

# Cluster membership — identical on all nodes
pgraft.initial_cluster = 'node1=http://10.0.1.11:7001,node2=http://10.0.1.12:7001,node3=http://10.0.1.13:7001'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node

# Local Raft transport endpoint: this node's own address.  The peer port
# carries raft traffic; keep it on a trusted network (see Security below).
pgraft.listen_peer_urls = 'http://10.0.1.11:7001'

# Persistent storage for raft state; keep it outside the PostgreSQL data directory
pgraft.data_dir = '/var/lib/pgraft'

# Consensus timing (optional)
pgraft.election_timeout = 1000     # milliseconds
pgraft.heartbeat_interval = 100    # milliseconds
```

> [!IMPORTANT]
> - `pgraft.name` must be unique and match a member name in `pgraft.initial_cluster`.
> - `pgraft.initial_cluster` and `pgraft.initial_cluster_token` must be **identical** on all nodes.
> - `pgraft.initial_cluster_token` is a secret and has no default. Generate it
>   once with `openssl rand -hex 32`; raft does not start without one.
> - Node IDs are taken from the member names, so the order of `initial_cluster` does not matter; `name:id=URL` gives a member an explicit ID.
> - `shared_preload_libraries = 'pgraft'` is mandatory: raft runs only in the
>   background worker, and pgraft refuses to load any other way. Changing it
>   requires a PostgreSQL restart.
> - Every peer URL must start with `http://`.

See the [configuration reference](https://pgelephant.github.io/pgraft/user-guide/configuration/)
for the full list of parameters.

---

## Quick start

Start (or restart) PostgreSQL on every node. The pgraft background worker
starts raft from the configuration above and the nodes elect a leader; no SQL
call is needed to initialize raft or to add the initial members.
`pgraft.init()` is kept only for compatibility and does not start raft.

Then create the extension on each node to get the SQL interface:

```sql
CREATE EXTENSION pgraft;

-- Cluster state, leadership, and membership
SELECT * FROM pgraft.get_cluster_status();
SELECT * FROM pgraft.get_nodes();
```

> [!NOTE]
> Leader election completes within a few seconds of the cluster starting. Query
> `pgraft.get_leader()` to confirm a leader has been elected before issuing
> leader-only operations.

Follow the [quick start guide](https://pgelephant.github.io/pgraft/getting-started/quick-start/)
for a complete walkthrough.

### Upgrading from 1.0

Install the new files, then update the extension in each database and restart
the server so the C and Go libraries are reloaded together:

```sql
ALTER EXTENSION pgraft UPDATE;
```

Two things change, and both need attention before you upgrade.

**Every object moved into the `pgraft` schema and lost its `pgraft_` prefix.**
`pgraft_get_cluster_status()` is now `pgraft.get_cluster_status()`, and so on
for every function and view. The upgrade drops the old unqualified
objects, so update your application first, or at least at the same time. It
does not use `CASCADE`: if something of yours depends on an old function, the
upgrade stops rather than dropping your object along with it.

**Argument lists and result columns are unchanged**, so the rename is the only
edit a caller needs.

**Privileges are stricter.** Functions that mutate cluster or key/value state
are no longer executable by `PUBLIC`. Grant them explicitly to the roles that
need them.

The [changelog](CHANGELOG.md) lists every change in 2.0.

### Upgrading from 3.0

3.0 has not been released yet; it is prepared on the `V3_STABLE` branch. From
3.0 on, nodes are upgraded one at a time while the cluster takes writes.
New features that the older release does not know are refused until every node
has been upgraded, and until then a downgrade is possible. The
[best-practices guide](docs/operations/best-practices.md#upgrading) says which
versions can run together.

### Upgrading from 2.x

**Stop every node, install 3.0 or later on all of them, then start them
again.** Nodes of 2.x and 3.0 refuse to talk to each other. The first 3.0
leader takes over the keys and values that 2.x stored, and all of them get a
new, common revision. There is no way back to 2.x on the same
`pgraft.data_dir`. When the cluster has a leader, run
`ALTER EXTENSION pgraft UPDATE` in each database; it works from 2.0, 2.1 and
2.2.

A cluster that uses the default `pgraft.initial_cluster_token`,
`etcd-cluster`, has to change it first: raft does not start with it in 3.0.
Each node also needs `pgraft.data_dir` outside the PostgreSQL data directory.
The [best-practices guide](docs/operations/best-practices.md#upgrading) has the
whole procedure.

---

## Usage

### Cluster status and health

```sql
SELECT pgraft.is_leader();                        -- is this node the leader?
SELECT pgraft.get_leader();                        -- current leader id
SELECT * FROM pgraft.get_cluster_status();         -- full status
SELECT * FROM pgraft.get_nodes();                  -- all members

SELECT * FROM pgraft.peer_stats;                   -- on the leader: how far each member is
SELECT pgraft.get_applied_index();                 -- raft index this node has applied
```

### Key/value store (etcd-compatible)

```sql
SELECT pgraft.kv_put('app/config', '{"timeout":30,"retries":3}');  -- leader only
SELECT pgraft.kv_get('app/config');                                -- any node
SELECT pgraft.kv_get('app/config', consistent => true);            -- any node, latest committed value
SELECT pgraft.kv_list_keys();
SELECT pgraft.kv_delete('app/config');                             -- leader only

-- Every key under a prefix, in order, from one state of the store
SELECT key, value FROM pgraft.kv_get_prefix('app/');               -- any node
SELECT * FROM pgraft.kv_delete_prefix('app/tmp/');                 -- leader only

-- What has changed since a revision, to follow the store
SELECT * FROM pgraft.kv_watch_prefix('app/', 42);                  -- any node

-- Write only if the key is unchanged since it was read (0: must not exist)
SELECT * FROM pgraft.kv_get_entry('app/config');                   -- any node
SELECT * FROM pgraft.kv_put_if('app/lock', 'me', 0);               -- leader only

-- Keys that go away when their client stops keeping the lease alive
SELECT pgraft.lease_grant(30, 1234);                               -- leader only
SELECT pgraft.kv_put('app/owner', 'me', 1234);                     -- leader only
SELECT pgraft.lease_keepalive(1234);                               -- leader only
```

### Using pgraft with Patroni

From version 3.0, pgraft can be the consensus store of a
[Patroni](https://patroni.readthedocs.io/) cluster in place of etcd. Patroni
is used as released, through its `etcd3` backend, with no plugin or patch.

Run pgraft in three or five PostgreSQL instances of its own, not in the ones
that Patroni manages. Set `pgraft.listen_client_urls` on each, and name them
in Patroni's configuration:

```yaml
etcd3:
  hosts:
    - 10.0.0.1:2379
    - 10.0.0.2:2379
    - 10.0.0.3:2379
  protocol: https
  cacert: /etc/patroni/tls/ca.crt
  username: patroni
  password: example-password
```

See [Using pgraft with Patroni](https://pgelephant.github.io/pgraft/user-guide/patroni/)
for the complete setup, including TLS, users and timing.

### Dynamic membership

The initial members come from `pgraft.initial_cluster`. To add a member
to a running cluster, start it with `pgraft.initial_cluster_state =
'existing'` (its `pgraft.initial_cluster` lists the current members
followed by itself), then run on the leader:

```sql
SELECT pgraft.add_node(pgraft.member_id('node4'), '10.0.1.14', 7001);   -- raft ID, host, raft peer port; leader only
SELECT pgraft.remove_node(pgraft.member_id('node4'));                     -- leader only
```

Both wait until the membership change is committed. Make one change at a time.

> [!WARNING]
> Write operations — `pgraft.kv_put`, `pgraft.kv_delete`, `pgraft.add_node` and
> `pgraft.remove_node` — must be issued on the **leader**. Guard automated jobs
> with `pgraft.is_leader()` to avoid errors on followers.

See the [SQL function reference](https://pgelephant.github.io/pgraft/user-guide/sql-functions/)
for the complete API.

---

## Architecture

```mermaid
flowchart TD
    subgraph PG["PostgreSQL server"]
        direction TB
        BW["Background worker (C)<br/>starts raft, applies entries"]
        SHM["Shared memory<br/>status · command queue · KV"]
        API["SQL functions (C)<br/>in each backend"]
    end

    BW -->|starts| GO["Go Raft engine<br/>(etcd-io/raft)<br/>ticks every 100&nbsp;ms"]
    GO -->|committed entries, status| BW
    BW <--> SHM
    API -->|read status, queue commands| SHM

    GO --> ELECT["Leader election"]
    GO --> REPL["Log replication"]
    GO --> STORE["Persistent storage<br/>logs · snapshots · HardState"]
    GO --> NET["TCP transport"]

    NET <-->|Raft RPC| PEERS["Peer nodes"]
```

| Layer | Responsibility |
|---|---|
| **C layer** | PostgreSQL integration, SQL functions, background worker |
| **Go layer** | Raft consensus engine (etcd-io/raft) |
| **Storage** | Durable logs, snapshots, and HardState on disk |
| **Network** | TCP transport for inter-node Raft communication |

The background worker starts raft at server start; raft ticks every 100 ms in its own goroutine. The Go engine
handles elections, log replication, and consensus; committed entries are applied
locally on every node, and all state is persisted for crash safety. Management
and monitoring are exposed entirely through SQL.

Further reading:
[architecture](https://pgelephant.github.io/pgraft/concepts/architecture/) ·
[automatic replication](https://pgelephant.github.io/pgraft/concepts/automatic-replication/) ·
[split-brain protection](https://pgelephant.github.io/pgraft/concepts/split-brain/).

---

## Testing with Docker

The `pgraft_cluster.py` helper provisions a multi-node cluster for local testing:

```bash
cd scripts

./pgraft_cluster.py --docker --init --nodes 3   # start a 3-node cluster
./pgraft_cluster.py --docker --status           # inspect status
./pgraft_cluster.py --docker --destroy          # tear down
```

See the [cluster script guide](https://pgelephant.github.io/pgraft/user-guide/pgraft-cluster-script/).

If you start containers yourself, give them more than the 64 MB of `/dev/shm`
that Docker allows by default, for example with `--shm-size=512m`; see
[Dynamic Shared Memory](https://pgelephant.github.io/pgraft/operations/limits/#dynamic-shared-memory).

---

## Performance characteristics

| Setting | Default | Notes |
|---|---|---|
| Tick interval | 100 ms | Raft tick, `pgraft.tick_interval`; the timing settings are multiples of it |
| Election timeout | 1000 ms | Configurable (500 – 3000 ms recommended) |
| Heartbeat interval | 100 ms | Configurable (100 – 500 ms recommended) |

A follower calls an election between one and two election timeouts after it last
heard from the leader. Throughput, latency and the time of a failover depend on
the disks and the network: `bench/run.py` measures them, and etcd under the same
load. See [Benchmarks](docs/operations/benchmarks.md). No results are published
yet.

---

## Production deployment

<details>
<summary><strong>System requirements</strong></summary>

| Resource | Minimum (testing) | Recommended (production) |
|---|---|---|
| CPU | 2 cores | 4+ cores |
| Memory | 2 GB / node | 8 GB+ / node |
| Disk | 10 GB | 50 GB+ SSD |
| Network | 100 Mbps | 1 Gbps+, < 10 ms latency |

</details>

Recommended practices:

- Run an **odd number of nodes** (3, 5, or 7) for a stable quorum.
- Keep inter-node latency **below 10 ms**.
- Use a **dedicated network** for Raft traffic where possible.
- **Monitor** leader changes and replication lag, and alert on them.
- Maintain regular **PostgreSQL backups** alongside Raft logs.
- **Test failover** thoroughly before going to production.

See the [best-practices guide](https://pgelephant.github.io/pgraft/operations/best-practices/).

---

## Security and limitations

- **Peer port.** Peers prove membership with a handshake keyed by
  `pgraft.initial_cluster_token`, so set a long, secret token and keep it
  identical on every node. Raft traffic between nodes is not encrypted unless
  TLS is configured with `pgraft.cert_file` and `pgraft.key_file`;
  `pgraft.client_cert_auth` adds mutual certificate authentication. Without
  TLS, keep the peer port on a trusted network and firewall it from everything
  else.
- **Key/value writes.** `pgraft.kv_put` and `pgraft.kv_delete` return
  `true` after the write is committed and applied on the leader. A
  `NULL` result means the operation was not confirmed within
  `pgraft.write_timeout`; it can still be applied later. Follower reads may lag
  the leader, unless they are made with `consistent => true`.
- **Membership.** Node IDs come from each member's position in
  `pgraft.initial_cluster`; only append to it. Add or remove one member at a
  time.
- **Replication scope.** Only the key/value store is replicated through raft;
  SQL and DDL are not.

See [limits and operational behaviour](https://pgelephant.github.io/pgraft/operations/limits/)
for the full list.

---

## Troubleshooting

<details>
<summary><strong>Background worker not starting</strong></summary>

```sql
SHOW shared_preload_libraries;   -- must include 'pgraft'
```

`shared_preload_libraries` changes require a PostgreSQL restart.

</details>

<details>
<summary><strong>No leader elected</strong></summary>

```sql
SELECT pgraft.get_leader(), pgraft.is_leader();
```

Allow a few seconds after cluster start. Confirm that `pgraft.initial_cluster`
and `pgraft.initial_cluster_token` are identical on every node and that the peer
ports are reachable.

</details>

<details>
<summary><strong>A node cannot join</strong></summary>

```sql
SELECT name, setting FROM pg_settings WHERE name LIKE 'pgraft.%';
```

Verify that this node's `pgraft.name` appears in `pgraft.initial_cluster` and
that its `listen_peer_urls` endpoint is reachable from the other nodes.

</details>

<details>
<summary><strong>High CPU usage</strong></summary>

```sql
SELECT elections_triggered FROM pgraft.get_cluster_status();
```

Repeated elections usually indicate network instability or an
`election_timeout` that is too low for the link latency; increase it.

</details>

See the full [troubleshooting guide](https://pgelephant.github.io/pgraft/operations/troubleshooting/).

---

## Documentation

| Section | Topics |
|---|---|
| [Getting started](https://pgelephant.github.io/pgraft/getting-started/installation/) | Installation, quick start |
| [User guide](https://pgelephant.github.io/pgraft/user-guide/configuration/) | Configuration, SQL functions, cluster operations, tutorial |
| [Patroni](https://pgelephant.github.io/pgraft/user-guide/patroni/) | Using pgraft as the consensus store of a Patroni cluster |
| [etcd API](https://pgelephant.github.io/pgraft/user-guide/etcd-api/) | Endpoints, authentication, differences from etcd |
| [Concepts](https://pgelephant.github.io/pgraft/concepts/architecture/) | Architecture, automatic replication, split-brain protection |
| [Operations](https://pgelephant.github.io/pgraft/operations/monitoring/) | Monitoring, troubleshooting, best practices |
| [Development](https://pgelephant.github.io/pgraft/development/building/) | Building, testing, contributing |

---

## Contributing

Contributions are welcome — bug reports, feature requests, documentation, and
code. A typical workflow:

1. Search existing [issues](https://github.com/pgelephant/pgraft/issues) and
   [discussions](https://github.com/pgelephant/pgraft/discussions).
2. Open an issue describing the problem or proposal.
3. Fork the repository and develop on a feature branch.
4. Submit a pull request with tests and documentation.

Please read the
[contributing guidelines](https://pgelephant.github.io/pgraft/development/contributing/)
before opening a pull request.

```bash
# Runs the SQL regression tests listed in the Makefile against an
# already running server that has pgraft installed and preloaded.
make installcheck
```

See the [testing guide](https://pgelephant.github.io/pgraft/development/testing/)
for what CI checks and how to test cluster behaviour by hand.

---

## Technology stack

| Component | Technology |
|---|---|
| Core language | C (PostgreSQL extension) |
| Consensus engine | Go — [etcd-io/raft](https://github.com/etcd-io/raft) |
| Build system | PostgreSQL PGXS, GNU Make |
| JSON parsing | json-c |
| Documentation | MkDocs (Material theme) |
| CI/CD | GitHub Actions |
| Packaging | RPM (RHEL/Rocky), DEB (Ubuntu/Debian) |

---

## License

Released under the [MIT License](LICENSE). Copyright &copy; 2024–2026 pgElephant.

---

<div align="center">

Built for the PostgreSQL community.

[Documentation](https://pgelephant.github.io/pgraft/) ·
[Issues](https://github.com/pgelephant/pgraft/issues) ·
[Discussions](https://github.com/pgelephant/pgraft/discussions)

</div>
