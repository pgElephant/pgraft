
# User Guide

Comprehensive guides for using **pgraft** in production.

## Overview

This section contains detailed documentation for operating pgraft clusters, from basic configuration to advanced cluster operations.

## Contents

- [Complete Tutorial](tutorial.md){ .md-button .md-button--primary } — Step-by-step guide covering installation, configuration, and advanced usage scenarios
- [Configuration Guide](configuration.md){ .md-button } — Complete reference of all configuration parameters and tuning guidelines
- [SQL Functions](sql-functions.md){ .md-button } — Comprehensive reference for all SQL functions provided by pgraft
- [etcd API](etcd-api.md){ .md-button } — What the client port serves of etcd's API, as JSON and over gRPC, and how it differs from etcd
- [Cluster Operations](cluster-operations.md){ .md-button } — Learn how to add/remove nodes, handle elections, and perform maintenance
- [Using pgraft with Patroni](patroni.md){ .md-button } — Run Patroni on a pgraft store in place of etcd

## Quick Links

**Setting up:** pgraft is configured entirely in `postgresql.conf`.
`shared_preload_libraries = 'pgraft'` is mandatory; raft runs in a
background worker that starts with the server, and the initial members
come from `pgraft.initial_cluster`. There is no SQL step to start raft
or to add the initial members. See the
[Quick Start](../getting-started/quick-start.md).

**Common Tasks:**
- **Check if leader**: `SELECT pgraft.is_leader();`
- **Get cluster status**: `SELECT * FROM pgraft.get_cluster_status();`
- **View all nodes**: `SELECT * FROM pgraft.get_nodes();`
- **Add a node to a running cluster**: `SELECT pgraft.add_node(node_id, host, peer_port);` on the leader (see [Cluster Operations](cluster-operations.md#adding-a-node))

**Key Configuration Parameters:**
- `pgraft.name` — This member's name; must appear in `pgraft.initial_cluster`
- `pgraft.initial_cluster` — All members as `name=http://host:port`, identical on every node
- `pgraft.listen_peer_urls` — Host and port of this node's raft peer listener
- `pgraft.initial_cluster_token` — Shared cluster token, identical on every node
- `pgraft.data_dir` — Directory for this node's raft state
- `pgraft.election_timeout` — Election timeout in milliseconds

**Common Patterns:**

Three-node cluster setup, on each node:
```ini
# postgresql.conf (node1; change the name and own address on each node)
shared_preload_libraries = 'pgraft'
pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://192.168.1.11:7001,node2=http://192.168.1.12:7001,node3=http://192.168.1.13:7001'
pgraft.listen_peer_urls = 'http://192.168.1.11:7001'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node
pgraft.data_dir = '/var/lib/pgraft'
```
then restart PostgreSQL and run `CREATE EXTENSION pgraft;`.

Health check:
```sql
SELECT 
    pgraft.is_leader() as is_leader,
    pgraft.get_term() as term,
    pgraft.get_leader() as leader_id,
    pgraft.get_worker_state() as worker;
```

## Best Practices

1. **Use odd number of nodes** (3, 5, or 7) for optimal fault tolerance
2. **Add nodes to a running cluster from the leader, one at a time** — The membership change replicates automatically
3. **Monitor continuously** — Track leader, term, and worker status
4. **Test failover scenarios** before going to production
5. **Use fast storage** — SSD or NVMe recommended

## Next Steps

- **New users**: Start with the [Complete Tutorial](tutorial.md)
- **Configuring pgraft**: See [Configuration Reference](configuration.md)
- **Need SQL reference**: Check [SQL Functions](sql-functions.md)
- **Managing clusters**: Read [Cluster Operations](cluster-operations.md)
- **Failover of PostgreSQL itself**: [Using pgraft with Patroni](patroni.md)

