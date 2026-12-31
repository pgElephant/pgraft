# Testing

This page describes how pgraft is tested and how to test a change
yourself.

## Continuous Integration

Four workflows in `.github/workflows` build and test pgraft:

| Workflow | Runs on | What it does |
|---|---|---|
| **CI** (`ci.yml`) | every push to `main` and `V*_STABLE`, every pull request | lints the workflows and shell scripts; runs the Go tests with the race detector; on PostgreSQL 15 to 18 builds pgraft and runs the regression, upgrade, three-node cluster and TAP tests, and an upgrade of a cluster of the real release 2.1, and Patroni on a pgraft store; builds and tests on macOS; builds one DEB and one RPM package and tests them installed |
| **Packages** (`packages.yml`) | called by CI and Release, or by hand | makes the source tarball and builds DEB packages for Ubuntu 22.04 and 24.04 and RPM packages for Enterprise Linux 8 and 9, for PostgreSQL 15 to 18 on amd64 and arm64; each package is installed in a clean container and the regression tests run against it |
| **Release** (`release.yml`) | a pushed `vX.Y` tag, or by hand | checks that the tag, `pgraft.control`, the RPM spec and `CHANGELOG.md` agree on the version, builds every package, and attaches them with the source tarball and `SHA256SUMS` to the GitHub release |
| **Docs** (`docs.yml`) | changes to the documentation | builds this site with `mkdocs build --strict`, and publishes it from `main` |

The tests themselves are described in `test/README.md`.

## Regression Tests

`make installcheck` runs the SQL regression tests in `test/sql` with
`pg_regress`, against a running server with pgraft preloaded.
`test/single-node.sh` starts such a server in a temporary directory, runs
the tests against it, and stops it again:

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config test/single-node.sh
```

## TAP Tests

`make tapcheck` runs the Perl tests in `test/t`. Each starts a cluster of
its own from the installed pgraft and covers what needs several nodes and
a failure: network partitions, crashes while writes arrive, conditional
writes while leadership moves, the loss of a majority, membership changes
under load, and settings that raft must refuse. They need the Perl module
IPC::Run (`libipc-run-perl` on Debian and Ubuntu) and PostgreSQL's own
test modules, which are in its server development package.

One of them builds the program in `test/etcd/client`, which uses etcd's
official Go client, and runs it on a cluster while the leader changes. It
needs the `go` command and is skipped without it.

```bash
make tapcheck PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config
make tapcheck PROVE_TESTS=test/t/010_partition.pl PROVE_FLAGS=-v
```

One of them, `070_chaos.pl`, applies random faults, several at a time, while
clients read and write on every node over SQL and the client port. A checker
then proves that the recorded history is linearizable. A failure prints the
seed of the faults. To repeat them, or for a longer run than that of CI, give
the seed and the time in seconds:

```bash
make tapcheck PROVE_TESTS=test/t/070_chaos.pl PROVE_FLAGS=-v \
    PGRAFT_CHAOS_SEED=12345 PGRAFT_CHAOS_SECONDS=1800
```

Two of them, `063_low_shared_memory.pl` and `064_low_shared_memory_member.pl`,
need a file system of 64 MB, because they fill it up. They are skipped unless
`PGRAFT_SMALL_FS` names its mount point:

```bash
sudo mkdir /mnt/small
sudo mount -t tmpfs -o size=64m,mode=1777 tmpfs /mnt/small
PGRAFT_SMALL_FS=/mnt/small make tapcheck PROVE_TESTS='test/t/06[34]_*.pl'
```

## Patroni Tests

`test/patroni/run.sh` installs a pinned Patroni release in a virtual
environment and runs it, without changes, on a three-node pgraft store through
failover, switchover, a network partition, and the loss of store nodes and of
the store's majority.

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config test/patroni/run.sh
```

## Rolling Upgrade Tests

No release can run together with this one yet: 2.x cannot at all, and 3.0,
which can, has not been released. So the tests of rolling upgrades
make their own older builds. `make tapcheck` builds the Go library twice more
with the linker flag `-X main.testLatestVersion=N`: once with `-1`, which
supports all cluster versions but the latest, and once with `1`, which supports
only the first. They announce and accept only those versions, and are otherwise
the current code. They stay in `test/older` and are never installed.
`test/upgrade/real-2x.sh` builds the real release 2.1 from its tag and upgrades
a cluster that it has written.

`test/README.md` describes these and the Go, upgrade and cluster tests,
and where to add a test.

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
was not confirmed within `pgraft.write_timeout`.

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

Set `pgraft.log_level = 'debug'` and reload for the messages of the raft
layer at debug level.

## Reporting Issues

When reporting a test failure, include the PostgreSQL and pgraft
versions, the `pgraft.*` settings of each node, and the `pgraft:` lines
from each node's server log. See [Contributing](contributing.md).
