
# pgraft — PostgreSQL Raft Consensus Extension

<div align="center" markdown>

[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-15+-blue.svg)](https://postgresql.org/)
[![Go](https://img.shields.io/badge/Go-1.23+-00ADD8.svg)](https://golang.org/)
[![CI](https://github.com/pgElephant/pgraft/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/pgElephant/pgraft/actions/workflows/ci.yml)

**Distributed consensus for PostgreSQL using the Raft algorithm**

[Get Started](getting-started/installation.md){ .md-button .md-button--primary }
[View on GitHub](https://github.com/pgelephant/pgraft){ .md-button }

</div>

---

## Overview

**pgraft** embeds a Raft group in PostgreSQL for leader election and
a replicated key/value store. It replicates pgraft key/value writes and
Raft membership changes, not PostgreSQL tables, SQL statements, or DDL.
It does not promote PostgreSQL standbys or move client connections.

See [limits and operational behavior](operations/limits.md) for the
boundary between pgraft and PostgreSQL replication.

## Detailed Features List

- **Raft Consensus Engine**: Embedded etcd-io/raft for proven, production-grade consensus
- **Automatic Leader Election**: Raft elects a leader when a voting majority is available
- **Replicated pgraft State**: The Raft log carries pgraft key/value writes and membership changes
- **Single Raft Leader Per Term**: Raft election safety applies to the pgraft group, not PostgreSQL primary roles
- **Raft Leader Recovery**: The group can elect a replacement leader; writes can pause during the election
- **Leader-Driven Cluster Management**: Node addition/removal and configuration changes are always performed by the elected leader and automatically replicated
- **Background Worker Architecture**: PostgreSQL C background worker drives Raft ticks and state transitions
- **Persistent Storage**: HardState, log entries, and snapshots survive crashes and restarts
- **Production-Ready Quality**: 0 compilation errors/warnings, 100% PostgreSQL C standards compliant, and comprehensive test coverage
- **Observability**: Built-in monitoring functions and views, and detailed logging to the server log
- **Access Control**: Functions and views that show the state of the cluster are available to all roles; reading keys and values, and changing anything, needs a grant
- **Comprehensive Documentation**: Complete documentation with examples, tutorials, and operational guides

## Quick Example

Every node lists the same members in `postgresql.conf`; raft starts
with the server and the nodes elect a leader on their own:

```ini
shared_preload_libraries = 'pgraft'
pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://node1.example.com:7001,node2=http://node2.example.com:7001,node3=http://node3.example.com:7001'
pgraft.listen_peer_urls = 'http://node1.example.com:7001'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node
pgraft.data_dir = '/var/lib/pgraft'
```

```sql
-- Install the SQL interface (does not start or configure raft)
CREATE EXTENSION pgraft;

-- Check cluster status
SELECT * FROM pgraft.get_cluster_status();

-- Check if current node is leader
SELECT pgraft.is_leader();

-- View all cluster nodes
SELECT * FROM pgraft.get_nodes();
```

## Architecture at a Glance

```
PostgreSQL background worker (C)
    ↓ loads the Go raft library and starts raft from postgresql.conf
Tick goroutine: raftNode.Tick() every pgraft.tick_interval [etcd-io/raft]
    ↓
Ready() messages
    ↓
Processing goroutine
    ↓
Persist → Send → Apply → Advance
```

## Why pgraft?

### Raft Quorum

A candidate needs votes from a majority of the Raft group. Raft elects at
most one leader per term, and a leader that can no longer contact a quorum
steps down after a timeout. These properties govern the Raft group; they
do not prevent separate PostgreSQL servers from accepting ordinary SQL
writes.

### Automatic Replication

The initial members come from `pgraft.initial_cluster` on every node. When you later add a node to a running cluster, you run **one command on the leader** and the membership change is replicated to all other nodes by raft.

### Production Quality

- **0 compilation errors/warnings**
- **PostgreSQL C coding standards compliant**
- **All variables at function start (C89/C90)**
- **C-style comments only**
- **Tab indentation**
- **Production-ready error handling**

## Performance

- **Tick Interval**: 100ms (default, configurable)
- **Election Timeout**: 1000ms (default, configurable)
- **Heartbeat**: 100ms (default, configurable)

Throughput and latency depend on your hardware; [Benchmarks](operations/benchmarks.md)
describes how to measure them.

## Next Steps

<div class="grid cards" markdown>

-   **Installation**

    ---

    Get pgraft installed and running

    [Install pgraft](getting-started/installation.md)

-   **Quick Start**

    ---

    Set up your first cluster in minutes

    [Quick Start Guide](getting-started/quick-start.md)

-   **Tutorial**

    ---

    Complete setup and usage guide

    [Read Tutorial](user-guide/tutorial.md)

-   **Architecture**

    ---

    Understand how pgraft works

    [Learn More](concepts/architecture.md)

</div>

## License

MIT License - see LICENSE file for details.

