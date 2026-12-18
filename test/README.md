# pgraft tests

CI runs all four suites on PostgreSQL 14 to 18 (see
`.github/workflows/ci.yml`). Run them locally after `make install`.

## Go unit tests

```bash
cd src
go test -race -count=1 pgraft_go.go wal_test.go
```

On Linux, add `CGO_LDFLAGS=-Wl,--unresolved-symbols=ignore-all`. The C
functions the Go layer calls come from the PostgreSQL module that loads
it, so the stand-alone test binary must link without them. The tests do
not call them.

These cover the raft log storage: restart, compaction, and recovery from a
torn or corrupt record.

## Regression tests

`make installcheck` runs the pg_regress suite in `test/sql` against a
running server. pgraft must be in `shared_preload_libraries`, and the
server should run a single-node cluster. Use the settings from the
`Start a single-node server` step in `ci.yml`. The suite checks:

- the objects `CREATE EXTENSION` creates, all in the `pgraft` schema
- that every function taking arguments is `STRICT` and returns NULL for
  NULL input
- privileges: what `PUBLIC` may call and read, and what it may not
- that every view can be selected

```bash
PGHOST=localhost PGPORT=5432 PGUSER=postgres make installcheck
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
PGHOST=localhost PGPORT=5432 PGUSER=postgres SUDO=sudo test/upgrade/run.sh
```

## Cluster test

`test/cluster/run.sh` creates three servers on this host and checks:

- election, and replication of key/value writes
- refusal of writes on followers
- failover and catch-up after a restart
- catch-up from a snapshot
- `remove_node` and `add_node` with a node rejoining as `existing`
- rejection of a peer with the wrong `pgraft.initial_cluster_token`

It needs no running server. The comment at the top of the script lists
its settings: `PG_CONFIG`, `WORKDIR`, `BASEPORT` and `EXTRA_CONF`.

```bash
PG_CONFIG=/usr/lib/postgresql/17/bin/pg_config test/cluster/run.sh
```


## Docker helper CLI tests

This suite exercises the `--status` entry point with stand-ins for Docker
and PostgreSQL. It does not require a running container or database.

```bash
python3 -m unittest discover -s test/cli
```
