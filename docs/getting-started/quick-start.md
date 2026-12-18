
# Quick Start

This page sets up a three-node **pgraft** cluster. It assumes pgraft is
already [installed](installation.md) on every node, and uses three hosts,
`10.0.0.1`, `10.0.0.2` and `10.0.0.3`; substitute your own addresses.

Raft runs inside a PostgreSQL background worker that starts with the
server. The cluster is formed from configuration alone: there is no SQL
step to initialize raft or to add the initial members.

## Step 1: Create the State Directory

On every node, create the directory that will hold raft state and give
it to the operating system user that runs PostgreSQL:

```bash
sudo mkdir -p /var/lib/pgraft
sudo chown postgres:postgres /var/lib/pgraft
sudo chmod 700 /var/lib/pgraft
```

Keep this directory outside the PostgreSQL data directory, so that tools
such as `pg_basebackup` do not copy one node's raft state to another.
The Debian and RPM packages create `/var/lib/pgraft` for you.

## Step 2: Configure PostgreSQL

Add these settings to `postgresql.conf` on **node1**:

```ini
shared_preload_libraries = 'pgraft'

pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://10.0.0.1:7001,node2=http://10.0.0.2:7001,node3=http://10.0.0.3:7001'
pgraft.listen_peer_urls = 'http://10.0.0.1:7001'
pgraft.initial_advertise_peer_urls = 'http://10.0.0.1:7001'
pgraft.listen_client_urls = 'http://10.0.0.1:2379'
pgraft.advertise_client_urls = 'http://10.0.0.1:2379'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'my-cluster'
pgraft.data_dir = '/var/lib/pgraft'
```

On **node2** and **node3**, use the same settings, changing only
`pgraft.name` and the four URLs that name the node's own address:

```ini
# node2
pgraft.name = 'node2'
pgraft.listen_peer_urls = 'http://10.0.0.2:7001'
pgraft.initial_advertise_peer_urls = 'http://10.0.0.2:7001'
pgraft.listen_client_urls = 'http://10.0.0.2:2379'
pgraft.advertise_client_urls = 'http://10.0.0.2:2379'
```

```ini
# node3
pgraft.name = 'node3'
pgraft.listen_peer_urls = 'http://10.0.0.3:7001'
pgraft.initial_advertise_peer_urls = 'http://10.0.0.3:7001'
pgraft.listen_client_urls = 'http://10.0.0.3:2379'
pgraft.advertise_client_urls = 'http://10.0.0.3:2379'
```

!!! important "Rules for these settings"
    - `shared_preload_libraries = 'pgraft'` is mandatory. pgraft does not
      work when loaded any other way.
    - `pgraft.initial_cluster` must be **identical**, including the order
      of the members, on every node. Each node's raft ID is its position
      in this list (the first member is ID 1).
    - Every URL must start with `http://`. A URL without a scheme is
      rejected.
    - `pgraft.name` must match one of the names in `pgraft.initial_cluster`.
    - `pgraft.listen_peer_urls` is required. The peer port (7001 here) is
      used only for raft traffic between nodes; it is not the PostgreSQL
      port.
    - `pgraft.initial_cluster_token` must be the same on every node.

To try pgraft on a single machine, give each node its own PostgreSQL
port and data directory, its own `pgraft.data_dir`, and its own peer
port on `127.0.0.1`, for example
`node1=http://127.0.0.1:7001,node2=http://127.0.0.1:7002,node3=http://127.0.0.1:7003`.

The peer port carries raft traffic with no encryption. Allow it through
the firewall only between the cluster's nodes; see
[Operational Behaviour and Limits](../operations/limits.md#network-and-security).

## Step 3: Start PostgreSQL

Start (or restart) PostgreSQL on all three nodes:

```bash
pg_ctl -D /path/to/data restart
```

The pgraft background worker starts a few seconds after the server and
the nodes elect a leader once a majority of them are running.

## Step 4: Create the Extension

Connect to each node as a superuser and create the extension. This
installs the SQL functions and views in the `pgraft` schema; it does not
start or configure raft.

```sql
CREATE EXTENSION pgraft;
```

## Step 5: Verify the Cluster

On any node:

```sql
-- Is this node the leader? (false on every node until a leader is elected)
SELECT pgraft.is_leader();

-- Raft ID of the current leader, and the current term
SELECT pgraft.get_leader(), pgraft.get_term();

-- Cluster members as this node sees them
SELECT * FROM pgraft.get_nodes();

-- State of the background worker
SELECT pgraft.get_worker_state();
```

Exactly one node should report `is_leader()` as true, and all nodes
should report the same leader and term.

If no leader appears, check the PostgreSQL log on each node for lines
starting with `pgraft:`, and see
[Troubleshooting](../operations/troubleshooting.md).

## Next Steps

- [Configuration reference](../user-guide/configuration.md)
- [Cluster operations](../user-guide/cluster-operations.md), including
  adding a node to a running cluster
- [Operational behaviour and limits](../operations/limits.md)
- [Architecture](../concepts/architecture.md)
