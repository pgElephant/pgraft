# Testing

This page describes how pgraft is tested and how to test a change
yourself.

## Continuous Integration

`.github/workflows/ci.yml` runs on every push to `main` and every pull
request. It:

- builds and installs pgraft against PostgreSQL 14, 15, 16, 17 and 18
  on Ubuntu, and against PostgreSQL 17 on Rocky Linux 9 and macOS;
- on Ubuntu, starts a server with `shared_preload_libraries = 'pgraft'`,
  runs `CREATE EXTENSION pgraft`, checks that every extension object
  lives in the `pgraft` schema, and selects from every view;
- builds the documentation with `mkdocs build --strict`.

## Regression Tests

`make installcheck` runs the SQL regression tests listed in the
Makefile's `REGRESS` variable with `pg_regress`, against a server that
is **already running** with pgraft installed and preloaded. It does not
start a server of its own:

```bash
# postgresql.conf of the test server: a single-node cluster, using the
# default initial_cluster ('default=http://localhost:2380')
#   shared_preload_libraries = 'pgraft'
#   pgraft.name = 'default'
#   pgraft.data_dir = '/path/to/an/empty/directory'

make installcheck PG_CONFIG=/path/to/pg_config PGPORT=5432
```

When `REGRESS` is empty, `make installcheck` has nothing to run. There
is no `make test` target.

## Manual Testing on One Machine

A three-node cluster fits on one machine: give each node its own
PostgreSQL port, data directory, `pgraft.data_dir` and raft peer port.
The [Tutorial](../user-guide/tutorial.md) walks through such a setup
(PostgreSQL ports 5433 to 5435, raft peer ports 7001 to 7003).

### Basic Functionality

On each node:

```sql
CREATE EXTENSION pgraft;

-- Worker state
SELECT pgraft.get_worker_state();

-- After a few seconds, exactly one node returns true
SELECT pgraft.is_leader();

-- All nodes report the same leader and term
SELECT pgraft.get_leader(), pgraft.get_term();

SELECT * FROM pgraft.get_nodes();
SELECT * FROM pgraft.get_cluster_status();
```

### Key/Value Store

```sql
-- On the leader
SELECT pgraft.kv_put('test/key', 'value');

-- On any node, once the entry has been applied there
SELECT pgraft.kv_get('test/key');
```

If `kv_put` returns `true`, the operation has been committed and applied
on the leader. The follower may still return an old value until it
applies the same entry. If the leader returns `NULL`, check
`pgraft.command_status` using the client ID in the warning; the write
was not confirmed before the timeout.

## Failover Testing

### Leader Failure

```bash
# 1. Find the leader: the node where this returns t
psql -p 5433 -c "SELECT pgraft.is_leader(), pgraft.get_leader(), pgraft.get_term();"

# 2. Stop it
pg_ctl -D /data/node1 stop

# 3. On the remaining nodes, a new leader appears with a higher term
#    within a few election timeouts
psql -p 5434 -c "SELECT pgraft.is_leader(), pgraft.get_term();"
psql -p 5435 -c "SELECT pgraft.is_leader(), pgraft.get_term();"

# 4. Restart the old leader; it rejoins as a follower
pg_ctl -D /data/node1 -l /data/node1/logfile start
```

### Network Partition

Block the raft peer port of one node (for example with `iptables` on
Linux, or by stopping only that node's network on a test VM). The
isolated node must stop reporting itself as leader within one election
timeout, writes on it must fail, and the majority side must keep or
elect a leader. Restore the network and check that the node rejoins.

```sql
-- On the isolated node
SELECT pgraft.is_leader();                       -- false
SELECT pgraft.kv_put('partition-test', 'x');      -- fails: not the leader

-- On the majority side
SELECT pgraft.is_leader();                        -- true on one node
```

## Docker-Based Cluster

`scripts/pgraft_cluster.py` builds a Docker cluster of one primary and
streaming replicas, each running pgraft, and `scripts/test_cluster.sh`
and `scripts/verify_cluster.sh` check it. See
[Cluster Script](../user-guide/pgraft-cluster-script.md).

## Debugging Test Failures

pgraft writes its messages to the PostgreSQL server log, prefixed with
`pgraft:`:

```bash
grep 'pgraft:' /data/node*/logfile
```

`SELECT pgraft.set_debug(true);` enables more detailed pgraft logging
(superuser, or a role granted EXECUTE on it).

## Reporting Issues

When reporting a test failure, include the PostgreSQL and pgraft
versions, the `pgraft.*` settings of each node, and the `pgraft:` lines
from each node's server log. See [Contributing](contributing.md).
