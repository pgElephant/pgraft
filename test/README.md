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
go test -race -count=1 pgraft_go.go wal_test.go nodes_test.go last_voter_test.go append_test.go snapshot_test.go
```

On Linux, add `CGO_LDFLAGS=-Wl,--unresolved-symbols=ignore-all`. The C
functions the Go layer calls come from the PostgreSQL module that loads
it, so the stand-alone test binary must link without them. The tests do
not call them.

These cover the raft log storage (restart, compaction, and recovery from a
torn or corrupt record), the member list the Go layer reports,
which errors of a proposed write mean that it cannot be committed, and
membership changes that would leave no voter (refused, and passed over
when the log already holds one) or that arrive while one is pending.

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

## Docker helper tests

This suite exercises the `--status` entry point with stand-ins for Docker
and PostgreSQL. It does not require a running container or database.

```bash
python3 -m unittest discover -s test/cli
```
