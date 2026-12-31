# pgraft tests

CI runs these suites on PostgreSQL 15 to 18 (see
`.github/workflows/ci.yml`), and the regression tests again against every
package it builds. Run them locally after `make install`.

## A throwaway server

The regression and upgrade tests need a running server with pgraft
preloaded. `test/single-node.sh` starts one in a temporary directory, runs
a command against it with `PGHOST`, `PGPORT` and `PGUSER` set, and stops it
again; the command defaults to `make installcheck`. Its settings are
`PG_CONFIG`, `PGPORT` and `EXTRA_CONF`, a file appended to
`postgresql.conf`.

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config test/single-node.sh
```

## Go unit tests

```bash
cd src
go test -race -count=1 pgraft_go.go wal_test.go nodes_test.go last_voter_test.go append_test.go snapshot_test.go receiver_test.go
```

On Linux, add `CGO_LDFLAGS=-Wl,--unresolved-symbols=ignore-all`. The C
functions the Go layer calls come from the PostgreSQL module that loads
it, so the stand-alone test binary must link without them. The tests do
not call them.

These cover the raft log storage (restart, compaction, and recovery from a
torn or corrupt record), the member list the Go layer reports,
which errors of a proposed write mean that it cannot be committed, and
membership changes that would leave no voter (refused, and passed over
when the log already holds one) or that arrive while one is pending, and
that a proposal passed on to a node that knows no leader does not keep it
from hearing of one (`receiver_test.go`).

## Regression tests

`make installcheck` runs the pg_regress suite in `test/sql` against a
running server, which must have pgraft in `shared_preload_libraries` and
run a single-node cluster; `test/single-node.sh` provides one. The suite
checks:

- the objects `CREATE EXTENSION` creates, all in the `pgraft` schema
- that every function taking arguments is `STRICT` and returns NULL for
  NULL input
- privileges: what `PUBLIC` may call and read, and what it may not
- that the cluster token is not shown by its setting, a view or a
  function, and that `pgraft.cluster_info` works for an ordinary role
- that every view can be selected
- that the only voting member cannot be removed, and goes on working
- the key/value functions: write, read, overwrite, delete and list, the
  longest key and value, and the keys and values that are refused

```bash
test/single-node.sh
```

Differences end up in `test/regression.diffs`.

## Upgrade test

`test/upgrade/run.sh` installs 1.0 the way its package did, with its own
control file. It then installs the current control file, runs
`ALTER EXTENSION pgraft UPDATE`, and requires the result to match a fresh
install object for object, `pg_dump` output included. It runs against the
same server as the regression tests and briefly replaces `pgraft.control`
in the extension directory. Set `SUDO=sudo` if that directory is not
writable.

```bash
SUDO=sudo test/single-node.sh test/upgrade/run.sh
```

## Cluster test

`test/cluster/run.sh` creates three servers on this host and checks:

- election, and replication of key/value writes
- refusal of writes on followers
- failover and catch-up after a restart
- catch-up from a snapshot
- a node added to a cluster without writes, also when the leader changes
  before the node starts, while every snapshot is older than its addition
- `remove_node` and `add_node` with a node rejoining as `existing`
- rejection of a peer with the wrong `pgraft.initial_cluster_token`, and
  that no server log holds a token
- a key/value write whose store file cannot be written at first
- a write that waits when the leader loses its majority: the leader stops
  reporting itself as leader, and the write is reported as unknown
- the errors for a member that is not written correctly, and for a peer
  port that is in use
- that raft runs with the default token, and warns about it once

It needs no running server. The comment at the top of the script lists
its settings: `PG_CONFIG`, `WORKDIR`, `BASEPORT` and `EXTRA_CONF`.

```bash
PG_CONFIG=/usr/lib/postgresql/17/bin/pg_config test/cluster/run.sh
```

## TAP tests

`make tapcheck` runs the Perl tests in `test/t` with `prove`. Each file
creates its own cluster of servers with PostgreSQL's `PostgreSQL::Test`
modules, on free ports, and stops it at the end, so the files can run alone,
in any order and in parallel. They use the installed pgraft and need no
running server.

| File | What it checks |
|---|---|
| `001_config_errors.pl` | each setting that raft must refuse, and a peer port that is in use: the log says why, PostgreSQL keeps running, and the node carries on once it is corrected |
| `002_warnings.pl` | the warnings for settings that have no effect, for a reload that changes a setting read only at the start, and for the default token, each of them once |
| `003_identity.pl` | a node refuses raft state copied from another member or written in another cluster, and a list that changes its own ID; a list that changes the IDs of others gives a warning |
| `004_full_store.pl` | a store with 1000 keys refuses one more on every node alike, and has room again after a delete |
| `010_partition.pl` | an isolated leader and an isolated follower, links cut in one direction only, and a slow network |
| `011_unknown_outcome.pl` | a leader without its majority stops saying it leads within an election timeout, also with a write outstanding; a write that may still be committed is not reported as failed, and one that was replaced is, at once |
| `012_quorum_loss.pl` | one node of three left: no write is acknowledged, and the cluster goes on with the second node |
| `013_peer_port.pl` | strangers on the peer port are turned away without disturbing raft |
| `020_crash.pl` | crashes of the leader, of all nodes and of the background worker while writes arrive; a torn or damaged raft log file |
| `030_membership_load.pl` | a node added and another removed, all nodes restarted in turn, and the removed one added again, while writes arrive |
| `031_membership_restart.pl` | membership changes made after the last snapshot survive a restart of all nodes |
| `034_membership_idle.pl` | nodes join a cluster without writes whose snapshots are older than their addition, also after a change of leader |
| `040_token_change.pl` | the cluster token changed one node at a time, as the operations guide describes, while writes arrive |
| `050_upgrade.pl` | a cluster with 2.0 or 2.1, whichever `PGRAFT_OLD_INSTALL` has, is upgraded one node at a time while writes arrive, with a compacted log; and a single node whose raft state has no snapshot. Skipped without `PGRAFT_OLD_INSTALL` |
| `062_apply_queue.pl` | a start that replays more entries than the apply queue holds loses none of them, and says in the log that raft waited and not that entries were dropped |
| `063_cancelled_change.pl` | a membership change whose session is cancelled or terminated before the background worker takes it is not made later |

They need the Perl module IPC::Run (`libipc-run-perl` on Debian and
Ubuntu); if it is not in Perl's own path, put its directory in `PERL5LIB`.
The PostgreSQL modules come with its server development package.

```bash
make tapcheck PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config
make tapcheck PROVE_TESTS=test/t/001_config_errors.pl PROVE_FLAGS=-v
make tapcheck PROVE_FLAGS="--timer -j 4"
```

The upgrade needs the earlier release, 2.0 or 2.1, as well.
`test/upgrade/install-old.sh` builds it and installs it into a copy of the
PostgreSQL installation, so that the current one stays as it is:

```bash
git worktree add /tmp/pgraft-2.0 v2.0
PGRAFT_OLD_INSTALL=$(test/upgrade/install-old.sh /tmp/pgraft-2.0 /tmp/pg-2.0) \
    make tapcheck PROVE_TESTS=test/t/050_upgrade.pl
```

`EXTRA_CONF` is a file appended to every `postgresql.conf`, as for the other
tests. The servers' logs and the output of each test are in
`test/tmp_check/log`.

Two modules in `test/perl` do the common work; `perldoc` shows their
interface. `PgraftCluster` creates the nodes, waits for a leader, changes the
membership, runs a client that records the outcome of every write, and
compares the stores. A node carries out about ten writes a second, so a test
that needs a long raft log has `PgraftCluster` write the log files before the
nodes start. `PgraftProxy` is a TCP proxy between the peers that cuts, delays
and heals each direction of each link. It needs no privileges.

## Where to add a test

- Logic inside the Go layer that needs no server: the Go unit tests.
- SQL functions, views, privileges and settings that one node can show: the
  regression tests.
- Anything that needs several nodes, a restart, a crash, a broken network or
  a look at the server log: a TAP test, in a new file unless one has the same
  subject. Wait for conditions with `wait_until`, not for a fixed time.
- `test/cluster/run.sh` keeps the steps it has, which build on each other.

## Docker helper tests

This suite exercises the `--status` entry point with stand-ins for Docker
and PostgreSQL. It does not require a running container or database.

```bash
python3 -m unittest discover -s test/cli
```
