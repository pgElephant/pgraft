# Troubleshooting

This page covers common issues and their solutions.

## Worker Not Running

### Symptom

```sql
SELECT pgraft.get_worker_state();
-- Returns: STOPPED or ERROR
```

### Diagnosis

Check if pgraft is in `shared_preload_libraries`:

```sql
SHOW shared_preload_libraries;
```

This is mandatory: raft runs only in the pgraft background worker,
which is registered when the server starts. pgraft refuses to load
without it. Calling `pgraft.init()` does not start raft; it only
reports whether the worker has initialized it.

If pgraft is preloaded, look in the server log for `pgraft:` messages
from the worker. When the worker fails, PostgreSQL restarts it after
`pgraft.worker_restart_delay` (default 5 seconds).

### Solution

1. Add pgraft to `postgresql.conf`:
```ini
shared_preload_libraries = 'pgraft'
```

2. Restart PostgreSQL:
```bash
pg_ctl restart -D /path/to/data
```

3. Verify:
```sql
SELECT pgraft.get_worker_state();
-- Should return: RUNNING
```

---

## Cannot Add Node

### Symptom

```sql
SELECT pgraft.add_node(pgraft.member_id('node2'), '127.0.0.1', 7002);
-- Error: "Cannot add node - this node is not the leader"
```

### Diagnosis

You're trying to add a node on a follower. Only the leader can add nodes.

### Solution

1. Find the leader:
```sql
SELECT pgraft.get_leader();  -- Returns leader node ID
```

2. Connect to the leader node and run the command there:
```bash
# If node 1 is leader, connect to its PostgreSQL port
psql -h 127.0.0.1 -p 5432 -c "SELECT pgraft.add_node(pgraft.member_id('node2'), '127.0.0.1', 7002);"
```

---

## No Leader Elected

### Symptom

```sql
SELECT pgraft.get_leader();
-- Returns: 0 (no leader)

SELECT * FROM pgraft.get_cluster_status();
-- Shows term 0 or very low term
```

### Possible Causes

1. **Cluster just started**: No node calls an election before the election timeout has passed
2. **Network issues**: Nodes cannot communicate
3. **No quorum**: Insufficient nodes for majority. If the missing nodes are lost for good, see [Recovering from the Loss of a Majority](index.md#recovering-from-the-loss-of-a-majority)
4. **Configuration mismatch**: Nodes have different `pgraft.initial_cluster` lists (or orders), or different `pgraft.initial_cluster_token` values

### Solution

#### 0. Check That Raft Runs

Raft does not start with a setting that is wrong, while PostgreSQL itself
runs. The server log then has an `ERROR` that names the setting, for
example `pgraft: initial_cluster_token must be set`. The token has no
default, and `etcd-cluster`, the default up to 2.0, is refused as well.

#### 1. Wait for Election

```bash
# Wait 10 seconds and check again
sleep 10
psql -c "SELECT pgraft.get_leader();"
```

#### 2. Check Network Connectivity

```bash
# From Node 1, test connection to Node 2's Raft port
nc -zv 127.0.0.1 7002

# Or use telnet
telnet 127.0.0.1 7002
```

#### 3. Verify Cluster Configuration

```sql
-- On each node, check configuration
SHOW pgraft.name;                  -- Must be unique and appear in initial_cluster
SHOW pgraft.initial_cluster;       -- Must list the same members on all nodes
SHOW pgraft.initial_cluster_token; -- As a superuser; must be the same on all nodes
SHOW pgraft.listen_peer_urls;      -- This node's raft address (not the PostgreSQL port)
```

#### 4. Check Logs

```bash
tail -100 /path/to/postgresql/log/postgresql-*.log | grep pgraft
```

Look for errors like:
- "Connection refused"
- "Network unreachable"
- "Failed to send message"

---

## Frequent Leader Changes

### Symptom

```sql
-- Term keeps increasing rapidly
SELECT pgraft.get_term();
-- Returns: 156 (very high)

-- Different leader each time you check
SELECT pgraft.get_leader();
```

### Possible Causes

1. **Network instability**: Packet loss or high latency
2. **Election timeout too low**: Nodes timeout before receiving heartbeats
3. **Node overload**: Nodes too busy to respond in time

### Solution

#### 1. Increase Election Timeout

Edit `postgresql.conf`:
```ini
# Increase from 1000ms to 2000ms or higher
pgraft.election_timeout = 2000
```

Restart PostgreSQL on all nodes.

#### 2. Check Network Latency

```bash
# Measure latency between nodes
ping -c 10 node2_address

# Check packet loss
ping -c 100 node2_address | grep loss
```

#### 3. Monitor System Load

```bash
# Check CPU usage
top

# Check if PostgreSQL is swapping
vmstat 1 10
```

---

## Node Cannot Join Cluster

### Symptom

Added node using `pgraft.add_node()` but node doesn't appear in cluster:

```sql
SELECT * FROM pgraft.get_nodes();
-- New node not listed
```

### Diagnosis

#### 1. Check if Node is Running

```bash
# On the new node
psql -c "SELECT pgraft.get_worker_state();"
# Should be RUNNING
```

#### 2. Check Node Configuration

```sql
-- On the new node
SHOW pgraft.initial_cluster_token; -- As a superuser; must match the existing cluster
SHOW pgraft.initial_cluster_state; -- Must be 'existing'
SHOW pgraft.initial_cluster;       -- Position of this node gives the ID used in pgraft.add_node()
SHOW pgraft.listen_peer_urls;      -- Host and port must match those used in pgraft.add_node()
```

### Solution

1. **Ensure the node's worker is running:** the new node must be started
with `shared_preload_libraries = 'pgraft'`,
`pgraft.initial_cluster_state = 'existing'` and an empty
`pgraft.data_dir`; check its server log for `pgraft:` messages.
See [Adding a Node](../user-guide/cluster-operations.md#adding-a-node).

2. **Verify network connectivity:**
```bash
# From existing node to new node
nc -zv new_node_address new_node_port

# From new node to existing nodes
nc -zv existing_node_address existing_node_port
```

3. **Check firewall rules:**
```bash
# Ensure Raft ports are open
sudo firewall-cmd --list-all  # CentOS/RHEL
sudo ufw status               # Ubuntu
```

---

## Nodes of 2.x and 3.0 Refuse Each Other

### Symptom

There is no leader, or a node stays cut off, and the log of a 3.0 node says
one of these:

```
rejecting peer connection from 10.0.0.2:41822: the peer, which says it is node 2, runs pgraft 2.x: it cannot be in one cluster with this release. Stop it, install this release there and start it again
node 2 closed the connection during the handshake; its log says why. If it runs pgraft 2.x, it cannot be in one cluster with this release. ...
```

A 2.x node logs `not a pgraft peer, or an incompatible version`.

### Solution

Install 3.0 on the node that still runs 2.x, with its server stopped, and start
it again. It keeps its `pgraft.data_dir`. See
[Upgrading](best-practices.md#upgrading).

---

## A Node Is Too Old for the Cluster

### Symptom

A node stays cut off, and the logs say one of these:

```
node 2 is too old for this cluster, which runs at cluster version 4: its release of pgraft supports versions 1 to 3. Install a newer release there
this node is too old for the cluster of node 1, which runs at cluster version 4: this release of pgraft supports versions 1 to 3. Install a newer release here
```

Or raft does not start on it, and the log says that the key/value store, or a
raft entry, has a cluster version that this release does not support.

### Solution

Install the release that the other members run, and start the node again. A
cluster cannot go back to an earlier version; see
[Upgrading](best-practices.md#upgrading).

If a feature is refused because not every member supports it, look at
`pgraft.peer_stats` on the leader. Upgrade or start the member whose
`latest_version` is too low or `NULL`, or that is not `active`, or remove it.

---

## Data Directory Errors

### Symptom

```
ERROR: pgraft: Failed to persist HardState
ERROR: pgraft: Cannot create directory
```

### Solution

1. **Check directory permissions:**
```bash
# Ensure PostgreSQL can write to data_dir
ls -ld /var/lib/postgresql/pgraft
# Should be owned by postgres user

# If not, fix permissions:
sudo chown -R postgres:postgres /var/lib/postgresql/pgraft
sudo chmod 700 /var/lib/postgresql/pgraft
```

2. **Check disk space:**
```bash
df -h /var/lib/postgresql/pgraft
```

3. **Verify configuration:**
```sql
SHOW pgraft.data_dir;
```

---

## Raft Does Not Start: `pgraft.data_dir`

### Symptom

The server starts, but there is no leader and the key/value functions
fail. The server log has one of:

```
ERROR:  pgraft: pgraft.data_dir is not set
ERROR:  pgraft: pgraft.data_dir "raft" is a relative path
ERROR:  pgraft: pgraft.data_dir "/pgdata/raft" is inside the PostgreSQL data directory
ERROR:  pgraft: could not resolve pgraft.data_dir "/mnt/raft": No such file or directory
```

### Solution

`pgraft.data_dir` has no default and must be an absolute path outside
the PostgreSQL data directory, so that a base backup does not copy one
node's raft state to another.

1. **A new node:** set `pgraft.data_dir`, for example to
   `/var/lib/pgraft`, and restart PostgreSQL.

2. **A node with raft state inside the data directory** (the hint of
   the message names the directory; before 3.0 the default was
   `default.etcd` in the data directory): move it, do not start empty.
```bash
pg_ctl stop -D $PGDATA
mv $PGDATA/default.etcd /var/lib/pgraft
# postgresql.conf: pgraft.data_dir = '/var/lib/pgraft'
pg_ctl start -D $PGDATA
```

3. **A path that cannot be resolved:** a symbolic link in the path
   leads nowhere, or the path has `..` below a directory that does not
   exist. Fix the path or create the directory.

---

## Not Enough Dynamic Shared Memory

### Symptom

A write fails:

```
ERROR:  pgraft_kv: not enough dynamic shared memory for key "config/setting"
DETAIL:  The write was not made.
```

Or the server log has one of these:

```
WARNING:  pgraft_kv: dynamic shared memory is running out
WARNING:  pgraft_kv: could not restore the history of the key/value store
ERROR:  pgraft: out of shared memory reading the key/value store from "..."
```

### Solution

See how much there is, and how much the store takes:

```bash
df -h /dev/shm
```

```sql
SELECT total_bytes FROM pgraft.kv_store_status;
SELECT total_bytes FROM pgraft.kv_history();
```

Enlarge `/dev/shm`, for a container with `docker run --shm-size`, and restart
the server. [Dynamic Shared Memory](limits.md#dynamic-shared-memory) says how
much a node needs. Until then, delete keys that are no longer needed, or
lower `pgraft.history_max_bytes`.

---

## Extension Won't Load

### Symptom

```sql
CREATE EXTENSION pgraft;
-- ERROR: could not load library "pgraft"
```

### Solution

1. **Verify extension files are installed** (by `make install`, which
puts the libraries in `pg_config --pkglibdir`; use `.so` instead of
`.dylib` on Linux):
```bash
# Check library files
ls -l $(pg_config --pkglibdir)/pgraft*.dylib
ls -l $(pg_config --pkglibdir)/pgraft_go.dylib

# Check SQL files
ls -l $(pg_config --sharedir)/extension/pgraft*
```

2. **Check file permissions:**
```bash
chmod 755 $(pg_config --pkglibdir)/pgraft*.dylib
```

3. **Verify architecture compatibility:**
```bash
# Check if library is for correct architecture
file $(pg_config --pkglibdir)/pgraft.dylib

# Should match your system architecture
uname -m
```

4. **Check for missing dependencies:**
```bash
# macOS
otool -L $(pg_config --pkglibdir)/pgraft.dylib

# Linux
ldd $(pg_config --pkglibdir)/pgraft.so
```

---

## Compilation Errors

### Symptom

```
make
-- Errors during compilation
```

### Solution

#### 1. PostgreSQL Development Headers Missing

```bash
# Ubuntu/Debian
sudo apt-get install postgresql-server-dev-17

# CentOS/RHEL
sudo yum install postgresql17-devel

# macOS
brew install postgresql@17
```

#### 2. Go Not Found

```bash
# Check Go installation
go version

# If not installed:
# Ubuntu/Debian
sudo apt-get install golang-go

# macOS
brew install go
```

#### 3. pg_config Not in PATH

```bash
# Find pg_config
which pg_config

# If not found, add to PATH:
export PATH="/usr/local/pgsql/bin:$PATH"

# Or set PG_CONFIG in Makefile
make PG_CONFIG=/path/to/pg_config
```

---

## Performance Issues

### Symptom

- High CPU usage
- Slow replication
- Queries taking too long

### Diagnosis

```sql
-- On the leader: lag and last contact of every other member
SELECT node_id, state, lag_entries, last_contact_ms FROM pgraft.peer_stats;

-- On any node: entries waiting to be applied
SELECT queue_depth, retry_index FROM pgraft.apply_queue_status;
```

### Solution

#### 1. Adjust Snapshot Frequency

```ini
# More frequent snapshots keep the raft log shorter (takes effect at restart)
pgraft.snapshot_count = 5000
```

#### 2. Check System Resources

```bash
# CPU usage
top -p $(pidof postgres)

# Memory usage
free -h

# I/O wait
iostat -x 1 10
```

---

## Split-Brain Concerns

### Symptom

"I'm worried about split-brain. How do I verify protection?"

### Verification

1. **Test minority partition:**
```bash
# In a 3-node cluster, isolate one node
# On isolated node:
psql -c "SELECT pgraft.is_leader();"  # Should be false (if it was the leader, within one election timeout)
psql -c "SELECT pgraft.kv_put('partition-test', 'minority');"  # Should fail

# On majority partition (2 nodes):
psql -c "SELECT pgraft.is_leader();"  # One should be true
psql -c "SELECT pgraft.kv_put('partition-test', 'majority');"  # Should succeed on the leader
```

2. **Monitor term numbers:**
```sql
-- Term should be stable during normal operation
SELECT pgraft.get_term();
```

See [Split-Brain Protection](../concepts/split-brain.md) for detailed explanation.

---

## Debug Mode

### Enable Debug Logging

```sql
ALTER SYSTEM SET pgraft.log_level = 'debug';
SELECT pg_reload_conf();
```

This will log detailed information about:
- Raft messages
- State transitions
- Log replication
- Network events

### View Debug Logs

```bash
tail -f /path/to/postgresql/log/postgresql-*.log | grep "pgraft:"
```

### Disable Debug Logging

```sql
ALTER SYSTEM RESET pgraft.log_level;
SELECT pg_reload_conf();
```

---

## Getting Help

If you're still experiencing issues:

1. **Check logs:**
```bash
tail -100 /path/to/postgresql/log/postgresql-*.log | grep pgraft
```

2. **Gather diagnostic information:**
```sql
SELECT pgraft.get_version();
SELECT * FROM pgraft.get_cluster_status();
SELECT * FROM pgraft.get_nodes();
SELECT * FROM pgraft.peer_stats;  -- on the leader
SELECT pgraft.get_worker_state();
```

3. **Enable debug mode and reproduce the issue:**
```sql
ALTER SYSTEM SET pgraft.log_level = 'debug';
SELECT pg_reload_conf();
-- Reproduce the problem
-- Copy relevant logs
ALTER SYSTEM RESET pgraft.log_level;
SELECT pg_reload_conf();
```

4. **Report the issue** on the GitHub repository with:
   - pgraft version
   - PostgreSQL version
   - Operating system
   - Configuration (postgresql.conf relevant sections)
   - Error messages and logs
   - Steps to reproduce

