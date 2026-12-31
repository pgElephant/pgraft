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
go test -race -count=1 ./*.go
```

Name the files as shown: `go test .` would also compile the C sources in
the directory. On Linux, add `CGO_LDFLAGS=-Wl,--unresolved-symbols=ignore-all`. The C
functions the Go layer calls come from the PostgreSQL module that loads
it, so the stand-alone test binary must link without them. The tests do
not call them.

These cover which errors of a proposed write mean that it cannot be
committed any more, the raft log storage (restart, compaction, and recovery from a
torn or corrupt record), the member list the Go layer reports,
leadership transfer (which targets are refused, which follower is
picked, and how the outcome is recognised), the rewrite of the log
that `pgraft.force_new_cluster` asks for, the counters behind
`pgraft.stats`, the filtering of messages by `pgraft.log_level`, the
log tail that `pgraft.max_log_entries` keeps behind a snapshot, the
checks on the timing settings and the replacement of a running raft
node by one with a new election timeout (which keeps its term, log and
membership and waits the new timeout before it starts an election),
consistent reads (how readers share a round, requests that get no
answer, and read indexes on every member, a learner and an isolated
leader included, of a raft cluster inside the test process),
that a proposal passed on to a node that knows no leader does not keep it
from hearing of one (`receiver_test.go`),
and TLS for the peer transport: mutual certificate authentication, refusal of a peer
without a trusted certificate, and the errors when only one side uses
TLS. The TLS tests connect over the loopback interface.

`handshake_test.go` checks that a peer that speaks another version of the
peer protocol, that of 2.x for example, is refused, and what each side says.
`version_test.go` covers the cluster version: which ranges of versions can run
together, that an announcement changed on the way fails the handshake, when the
leader raises the version, and when a feature may be used.

`checkpoint_test.go` covers the snapshots that replace the raft log while raft
goes on saving to it. After every save the log is read back as if the node had
crashed there, and must have everything saved so far. A snapshot from the
leader, a stop, and a write, sync or rename that fails come in the middle. In a
raft cluster inside the test process, a leader whose disk needs several
election timeouts for a snapshot must stay the leader and go on committing.

`snapshot_transfer_test.go` covers snapshots sent in chunks, between a
leader and a member joined by a connection that the test slows down or
breaks: a large store over a slow connection with heartbeats in between, a
connection that breaks in the middle, a change of leader and a newer
snapshot during the transfer, a member that does not answer, and data that
the member must refuse. Each checks that raft is told one outcome.

`lease_test.go` covers leases: with a clock the test sets, when a lease
expires, keepalives that are late, unconfirmed or sent to a node that no
longer leads, the full time under a new leader, and that nothing expires
without a majority; and, on a raft cluster inside the test process whose
nodes have clocks years apart, a change of leader, the loss of the majority,
and that clients that compete for a key never hold it at the same time.

`restore_test.go` covers the start of a new cluster from a snapshot file: the
raft state a member makes from it, when the setting is refused or ignored,
and which members exchange messages by the way their state began.

`client_test.go` covers the client port: its settings, start, stop with
connections and streams open, a second start on the same address, TLS,
refusal of clients without a valid certificate, password or token, the
limits on request size, connections and time, a panic in a handler, and
the queue to the background worker. It also checks that the code that
serves HTTP does not call C, and that the C functions the rest of the Go
layer calls are only those written for any thread.

`client_etcd_test.go` covers the etcd API with stand-ins for raft and the
store: both spellings of the messages, the exact answers and raft entries of
the requests Patroni makes, the errors, what clients with a limit are
refused, the outcome of writes across a change of leader, keepalives,
watches, also one from the current revision after the history was dropped,
and that a member that was just started serves no reads before it has caught
up.

`client_long_keys_test.go` covers which writes count as having a key longer
than 255 bytes, and that these are refused while a member lacks support.

`client_metrics_test.go` covers `GET /metrics`: the text format, the values,
who may request it, an answer without a leader, without a store that has
caught up and without the background worker, and that nothing a client sends
appears in it.
`client_grpc_test.go` covers the gRPC side with the same stand-ins: that every
error is one that etcd's `rpctypes` knows, the calls and the ones that are
not implemented, authentication, TLS and the choice of the protocol, watches
and keepalives as streams, stop with streams open, clients that send too much,
too little or nothing, a panic in a handler, and deeply nested transactions.

`client_auth_test.go` covers the client users and roles of the store: the
password hash against published values, which keys a set of permissions covers,
which clients get in with and without files, when a token and a remembered
password end, a write whose rights change on the way, the requests and the raft
entries of the `/v3/auth` calls, running watches that lose their user or role,
and the same over gRPC, where a password that has to be hashed must not hold up
the connection.

## Regression tests

`make installcheck` runs the pg_regress suite in `test/sql` against a
running server, which must have pgraft in `shared_preload_libraries` and
run a single-node cluster; `test/single-node.sh` provides one. The suite
checks:

- the objects `CREATE EXTENSION` creates, all in the `pgraft` schema
- that every function taking arguments is `STRICT` and returns NULL for
  NULL input
- privileges: what `PUBLIC` may call and read, that no view shows a key
  to a role without a grant, and what a grant opens
- that an ordinary role cannot obtain the cluster token from the setting,
  a view or a function, and that `pgraft.cluster_info` works for it
- that every view can be selected
- that `pgraft.write_timeout` can be set by any role
- that the removed settings are gone and a `pgraft.*` name that is not
  a setting is an error, and the defaults of `pgraft.log_level`,
  `pgraft.max_log_entries`, the client URL settings and those of the
  client port
- the key/value store: a value of 120 kB, keys listed in byte order, the
  refusal of an entry larger than `pgraft.max_request_bytes`, and the
  store's size returning to what it was once the keys are deleted
- ranges and prefixes: order, bounds, paging, counts, the revision a read
  reports, `pgraft.kv_delete_prefix()`, and ranges in a transaction
- consistent reads, which on a single node agree with the plain ones
- watches: the changes of a key, a range and a prefix, resuming, limits,
  waiting, reads at a past revision, and what a compaction leaves
- that the counters in `pgraft.stats` move with a write and return to
  zero on `pgraft.stats_reset()`
- keys and values at their limits, and ones that JSON or SQL could
  misread; writes that exceed `pgraft.max_request_bytes` or
  `pgraft.quota_backend_bytes`, and one that exceeds
  `pgraft.write_timeout`
- keys longer than 255 bytes, up to the limit and one byte more, in prefixes,
  ranges, transactions, leases and watches
- transactions: every compare, revisions, the limit of 128 operations,
  and what is said about a document that is not valid
- leases: keys attached, moved and detached, compares, revoke, a lease that
  outlasts its time to live while it is kept alive and then expires, and
  the deletes a watch reports
- snapshot files: what the export returns and the check shows, that a file
  is never replaced, relative paths, and the privileges both functions need
- the client users and roles: every function, what is refused, that `root`
  cannot be locked out while they are enabled, and that no function shows a
  password
- what the status functions and views report on a healthy node, and that
  those that report the same fact agree
- membership: arguments that are refused, repeated calls, and a learner
  that never answers
- who may change a setting, when, and within which range

The tests change and reset `pgraft.max_request_bytes` and
`pgraft.quota_backend_bytes` with `ALTER SYSTEM`, and add and remove a
learner, so do not run them against a server that is in use.

```bash
test/single-node.sh
```

Differences end up in `test/regression.diffs`.

## Upgrade test

`test/upgrade/run.sh` installs 1.0 the way its package did, with its own
control file. It then installs the current control file, runs
`ALTER EXTENSION pgraft UPDATE`, and requires the result to match a fresh
install object for object, `pg_dump` output included. In another database
it stops at 2.0, grants a role access to the store, and requires that grant
to survive the update and those of `PUBLIC` to go. It does the same from 2.1,
2.2 and 3.0, and requires 2.0, 2.1 and 2.2 to have the same objects. It runs
against the same server as the regression tests and briefly replaces
`pgraft.control` in the extension directory. Set `SUDO=sudo` if that directory
is not writable.

```bash
SUDO=sudo test/single-node.sh test/upgrade/run.sh
```

`test/upgrade/real-2x.sh` upgrades a cluster that really ran 2.x. It builds
2.1 from its tag, installs it over the current version, writes data with three
nodes, one of which starts from a snapshot and one of which crashes, installs
the current version again and requires every node to have the same keys, values
and revision. It starts its own servers. Do not run it with a PostgreSQL
installation that is in use, as it replaces pgraft there while it runs. A
shallow clone needs the tag first.

```bash
git fetch --depth 1 origin tag v2.1
SUDO=sudo test/upgrade/real-2x.sh
```

## Cluster test

`test/cluster/run.sh` creates three servers on this host, and a fourth for
the learner checks, and checks:

- election, and replication of key/value writes
- the cluster ID: the same on every node, over a failover, a snapshot, a
  rejoin and a disaster recovery, and that the cluster token is in no
  server log
- the counters in `pgraft.stats` across writes, a failover and a
  snapshot, and the peers in `pgraft.peer_stats`
- range reads of a prefix on the leader and on a follower, also while the
  prefix is being rewritten, and `kv_delete_prefix` on every node, over a
  restart and a crash
- refusal of writes on followers
- failover and catch-up after a restart
- catch-up from a snapshot of a store with more than 1300 keys, values of
  2 kB and one of 200 kB, and that the store survives a restart and a
  crash
- `remove_node` and `add_node` with a node rejoining as `existing`
- `add_learner` and `promote_learner`: a learner is not counted towards a
  commit and is promoted only once it has caught up
- rejection of a peer with the wrong `pgraft.initial_cluster_token`
- `pgraft.write_timeout`, and a statement timeout and
  `pg_cancel_backend()` ending a wait for a commit
- `transfer_leadership` to a named node and to the most up to date
  follower while writes arrive, and its refusal of a node that is not a
  member or is down
- recovery with `pgraft.force_new_cluster` after two of the three nodes
  are lost, and two fresh nodes added back
- TLS: the errors logged when only one node has it, the cluster with
  TLS and client certificate authentication on every node, and refusal
  of a peer whose certificate is signed by another authority
- `pgraft.data_dir`: raft does not start, and the error says what to
  do, when it is not set, is relative, or is inside the PostgreSQL data
  directory, also through a symbolic link or `..`, and nothing is
  written there
- settings: `pgraft.log_level` and `pgraft.max_log_entries` taking
  effect on a reload, a server that does not start with a removed
  setting in its configuration, and the warning for an advertised client
  URL without a client port
- member IDs: a cluster numbered by position, as 2.0 left it, keeps its
  IDs and then runs with the list in a different order on every node; a
  node whose list gives it another ID is refused; and three fresh nodes
  whose lists differ only in order form one cluster with IDs taken from
  their names, which `transfer_leadership`, `add_learner`,
  `promote_learner` and `remove_node` accept
- timing settings on a reload: a combination that breaks the ten-times
  rule is refused and changes nothing, a new election timeout and
  heartbeat interval take effect on all three nodes without a restart
  with the leader handing over first, the next failover takes as long as
  the new election timeout says, and a background worker that is
  terminated is restarted after `pgraft.worker_restart_delay`
- consistent reads: on a follower that lags behind, a plain read returns
  the old value and a consistent one the latest; they see the last write
  on every node, also right after a membership change or a leadership
  transfer with no write since; and on a leader cut off from the others
  they fail, while plain reads still work
- the client port: a health request over HTTP with a password and over
  HTTPS with a client certificate, refusal without either, the port
  closed after a shutdown with a connection open and back after a restart
  of the background worker, and an address in use, which is reported
  while raft runs
- watches: a follower's watcher sees every change in order although the
  leader crashes; one that was away gets exactly what it missed, on any
  node; a waiting one is woken and can be cancelled; notifications; a
  compaction, by hand and automatic, leaves the same history on every
  node; and a node restored from a snapshot serves a watch from before it,
  also after a restart and a crash
- leases: one outlives a change of the timing settings, a failover, a
  restart of all nodes and a snapshot; an expired one takes its keys from
  every node in one revision, and after a failover not before its full time
  to live has passed

It needs no running server, the `openssl` command for the TLS
certificates and `curl` for the client port. The comment at the top of the script lists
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
| `010_partition.pl` | an isolated leader and an isolated follower, links cut in one direction only, consistent reads behind a cut, and a slow network |
| `011_unknown_outcome.pl` | a leader without its majority stops saying it leads within an election timeout, also with a write outstanding, and does not report a write as failed that may still be committed |
| `012_quorum_loss.pl` | one node of three left: no write is acknowledged, and the cluster goes on with the second node |
| `013_peer_port.pl` | strangers on the peer port are turned away without disturbing raft |
| `020_crash.pl` | crashes of the leader, of all nodes and of the background worker while writes arrive; a torn or damaged raft log file |
| `021_cas_linearity.pl` | clients incrementing one counter with `pgraft.kv_put_if()` while leadership moves lose no increment |
| `022_leases.pl` | two clients competing for a key with leases while its leader is cut off; keepalives at an old leader, and at one that leads again while a lost write is outstanding; a planned change of leader; and no node hearing another |
| `030_membership_load.pl` | a learner added, promoted and a voter removed, and all nodes restarted in turn, while writes arrive |
| `031_membership_restart.pl` | membership changes made after the last snapshot survive a restart of all nodes |
| `032_force_new_cluster.pl` | leadership is not transferred to a learner; `pgraft.force_new_cluster` is refused while a member answers and on a learner, and recovers a voter |
| `033_status.pl` | message counters, the applied index after a restart, a list of more than 16 members, and the commands waiting in the queue |
| `034_membership_idle.pl` | a learner, after a change of leader, and a voter join a cluster without writes whose snapshots are older than their addition |
| `035_transfer_load.pl` | leadership handed over again and again while writes arrive, also right after the leader was silent for about an election timeout |
| `036_sql_writes.pl` | writes over SQL take about as long as over the client port, also after a restart of the background worker, keep their order, and are confirmed while both kinds arrive |
| `040_etcd_api.pl` | the etcd API on three nodes: every request through the leader and the followers, watches, leases, clients with limits, a change of leader, and the error without a majority |
| `041_etcd_restart.pl` | a restarted member refuses reads on the client port until it has caught up, also after a restart of all nodes without a write; a watch from the current revision after the history was dropped |
| `042_etcd_compat.pl` | the same requests to a real etcd and to pgraft give the same answers, and every call of an unmodified Patroni's etcd3 client works; each part is skipped if etcd or Patroni is not installed |
| `043_metrics.pl` | `GET /metrics` agrees with the SQL views, follows `pgraft.client_api_metrics`, shows no key or password, and answers on a member without a leader that has not caught up |
| `044_etcd_go_client.pl` | etcd's official Go client on three nodes: reads, writes, transactions, errors, watches, leases, users and roles, locks and elections; writes, watches, locks and elections also while leadership is transferred and while the leader crashes; skipped if there is no `go` |
| `045_etcd_auth.pl` | client users and roles of the store on three nodes: each right and its loss for a connected client, tokens and watches that end, users of the files next to them, a snapshot, a restart and a crash, a damaged section of the saved store, and no password in clear text in a log or raft file |
| `050_upgrade_2x.pl` | nodes that start on the files of 2.x, at different points of the raft log, with and without a compacted log, a full store and damaged files, come to the same keys, values and revisions; a node of 2.x is refused |
| `051_rolling_upgrade.pl` | three nodes upgraded one at a time from an older build while a client writes, with a downgrade and changes of leader on the way: the cluster version goes up after the last one, no write is lost, and an older build is refused from then on, with its own data and as a new member |
| `052_cluster_version.pl` | a member that has never started holds the cluster version back until it is removed, and does not lower it when it is added again |
| `060_long_keys.pl` | keys longer than 255 bytes are refused, over SQL and the client port, while a member runs a build without support for them; afterwards they are the same on every node over a snapshot, a restart and a crash, with leases, watches and a client limited to a long prefix |
| `061_snapshot_file.pl` | a snapshot exported under load starts a new cluster on two of three nodes while a member of the old one still runs; damaged files, the old token, a node with raft state and members with another file or none are refused; a restart with the setting still on; the client users of the file; a node added later |
| `062_apply_queue.pl` | a restart that replays more entries than the apply queue holds loses none of them, and says in the log that raft waited and not that entries were dropped |
| `063_low_shared_memory.pl` | a node with 64 MB of dynamic shared memory: writes that need more are refused over SQL and the client port, reads, deletes and compaction go on and make room, no transaction that was applied is reported as unconfirmed, and the node starts without its history, or as soon as it has room for the keys; needs `PGRAFT_SMALL_FS` |
| `064_low_shared_memory_member.pl` | a member with less memory than the others stops at an entry it has no room for, does not skip it, and has the same store as the others when it gets the memory; needs `PGRAFT_SMALL_FS` |
| `065_full_queue.pl` | more sessions write than the command queue has room for: they wait for their turn and every write is confirmed, in the order of its session; with the background worker held up, one that waits can be cancelled and gives up after `pgraft.write_timeout`, and its change is not made |
| `066_cancelled_change.pl` | a membership change whose session is cancelled or terminated, or gives up, before the background worker takes it is not made later, nor is a transfer of the leadership |
| `070_chaos.pl` | random faults, several at a time, while clients read and write on every node; the recorded history is linearizable, and at the end all nodes hold the same data and every confirmed write; see [below](#random-faults) |

`042_etcd_compat.pl` runs the `etcd` in `PATH`, and
`test/etcd/patroni_calls.py` with `python3`. To use others, for example the
Python of a virtual environment that `test/patroni/install.sh` made, give
`ETCD=` and `PYTHON=` as arguments of `make`, not as environment variables:
PostgreSQL's makefiles set `PYTHON` too. The Patroni job in CI has both, and
fails if a part is skipped.

```bash
make tapcheck PROVE_TESTS=test/t/042_etcd_compat.pl \
    ETCD=/path/to/etcd PYTHON=/path/to/venv/bin/python
```

The older builds are made by `make tapcheck`, which therefore needs Go. They
are the current code, linked with `-X main.testLatestVersion=N` so that they
support only the cluster versions up to N, or with -1 all but the latest; see
`OLDER_GO_LIBS` in the `Makefile`. `$cluster->use_build($n, 'previous')` or
`'oldest'` has a node use one, and `wait_version` waits for a cluster version.
A new cluster is at version 1 until all its members have connected, so a test
that uses what a later version adds has to wait for that.
`044_etcd_go_client.pl` builds the Go program in `test/etcd/client`. That is a
module of its own, so that etcd's client does not get into the library, and
Go fetches what its `go.mod` names if the module cache does not have it.
Another go command than the one in `PATH` can be given as `GO=`. The program
also runs by itself, on any pgraft cluster; without `-control` it
skips the tests that need a change of leader:

```bash
cd test/etcd/client
go test -v . -endpoints http://127.0.0.1:2379 -user app -password secret
```

The test of users and roles enables them for a moment. It is skipped without
`-auth`, which is for a cluster that has none, and a client that may manage
them, such as one of the password file without a limit.

They need the Perl module IPC::Run (`libipc-run-perl` on Debian and
Ubuntu); if it is not in Perl's own path, put its directory in `PERL5LIB`.
The PostgreSQL modules come with its server development package.

```bash
make tapcheck PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config
make tapcheck PROVE_TESTS=test/t/010_partition.pl PROVE_FLAGS=-v
make tapcheck PROVE_FLAGS="--timer -j 4"
```

`EXTRA_CONF` is a file appended to every `postgresql.conf`, as for the other
tests. The servers' logs and the output of each test are in
`test/tmp_check/log`.

The modules in `test/perl` do the common work; `perldoc` shows their
interface. `PgraftCluster` creates the nodes, waits for a leader, changes the
membership, runs a client that records the outcome of every write, and
compares the stores. `EtcdClient` sends requests to the client port, or to
etcd. `PgraftProxy` is a TCP proxy between the peers that cuts,
delays and heals each direction of each link. It needs no privileges, but
does not work with TLS. `PgraftWorkload`, `PgraftChaos` and `PgraftRandom` are
the clients, the faults and the random numbers of the next section.

### Random faults

In `070_chaos.pl` eight clients, half of them over SQL and half over the client
port, read, write, delete, write conditionally and run transactions on all
nodes at once. Each records when an operation began and ended and what it
returned. Meanwhile rounds of one to three overlapping faults strike:
partitions in one or both directions, slow links, connections that break,
crashes, killed and frozen background workers, and leadership transfers. Nodes
are added as learners, promoted and removed at the same time.

`test/linearizability`, a Go program that the test builds, then looks for an
order of all operations that explains every answer. It treats a write with an
unknown outcome as one that may take effect at any later time or never, and
reads of what a node has applied as reads of a state that may be old but must
have existed. The comment in its `check.go` says how it works, and why it does
not check each key alone. Its own tests plant stale reads, lost writes and
other faults in histories:

```bash
cd test/linearizability && go test ./...
```

The plan of the faults depends on nothing but a seed, which is chosen at random
and printed when the test fails, with the command that repeats the run. The
same seed gives the same faults at the same times, but the timing of the
servers and clients differs, so a failure may take several runs to return. The
history is kept in `test/tmp_check/log/070_chaos_history`, where the checker
can be run on it again. For a long run, give the time in seconds:

```bash
make tapcheck PROVE_TESTS=test/t/070_chaos.pl PROVE_FLAGS=-v \
    PGRAFT_CHAOS_SECONDS=1800 PGRAFT_CHAOS_SEED=12345
```

| Setting | Meaning |
|---|---|
| `PGRAFT_CHAOS_SEED` | the seed, a whole number; without it one is chosen |
| `PGRAFT_CHAOS_SECONDS` | how long the faults go on; 40 without it, as in CI |
| `GO` | the `go` command that builds the checker |

## Patroni tests

`test/patroni/run.sh` runs an unmodified Patroni, the release pinned in
`test/patroni/requirements.txt`, on a pgraft cluster through its `etcd3`
backend. Three servers with pgraft are the store, with TLS and a password on
the client port, where Patroni may use only the keys of its namespace. Patroni
manages three more servers, which do not load
pgraft.

| Scenario | What it checks |
|---|---|
| `bootstrap` | three empty data directories become one cluster from one `initdb`; `patronictl` reads the store |
| `failover` | the primary is killed: one promotion, and the old primary returns as a replica |
| `switchover` | `patronictl switchover` to the synchronous standby |
| `store_restarts` | each store node, and the store's raft leader, crashes and returns: the primary refuses no write and stays on its timeline |
| `stale_store_node` | a store node that was down during a switchover returns while Patroni looks for another one: the new primary does not notice |
| `store_majority` | two store nodes are lost: no server accepts writes and Patroni keeps running; the cluster recovers with them |
| `patroni_restarts` | each Patroni node is restarted in turn |
| `partition` | the primary is cut off from the store and the replicas: it demotes itself before another server takes a write, and returns as a replica |

A client on every node writes to that node's server all the time, whatever
its role. The timeline and the time of each acknowledged write show whether
two servers ever accepted writes at once. With strict synchronous replication,
which all scenarios but `partition` use, no acknowledged write may be missing
afterwards. The replicas must stream from the primary's timeline and have
the same rows.

`partition` has a cluster of its own with asynchronous replication, so that
the isolated primary could go on acknowledging writes. The connections to the
store and to the addresses the nodes advertise then go through `proxy.py`,
which loses what is sent over a link that is cut, and needs no privileges.

It needs `openssl`, Python 3.11 or later with the `venv` module, and access
to a package index. `install.sh` installs Patroni and what it needs, at the
versions and with the checksums in the two requirements files. The comment at the top of the script
lists its settings: `PG_CONFIG`, `WORKDIR`, `BASEPORT`, `EXTRA_CONF`, `PYTHON`,
`VENV`, `DCS` and `ETCD`. Names of scenarios as arguments run only those, after
a bootstrap.

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config test/patroni/run.sh
test/patroni/run.sh failover partition
```

To tell a fault of pgraft from something Patroni does anyway, run the same
scenarios on a real etcd:

```bash
DCS=etcd ETCD=/path/to/etcd test/patroni/run.sh store_restarts
```

On failure the script prints what every node says about the cluster and
leaves the logs in `WORKDIR`.

## Where to add a test

- Logic inside the Go layer that needs no server: the Go unit tests.
- SQL functions, views, privileges and settings that one node can show: the
  regression tests.
- Anything that needs several nodes, a restart, a crash, a broken network or
  a look at the server log: a TAP test, in a new file unless one has the same
  subject. Wait for conditions with `wait_until`, not for a fixed time.
- `test/cluster/run.sh` keeps the steps it has, which build on each other and
  cover TLS, timing changes and upgraded clusters. Add to it only what
  belongs to one of them.
- What concerns Patroni: a scenario in `test/patroni/scenarios.py`.

## Benchmark

`bench/run.py` is not a test: it measures performance, and passes no judgement
on the numbers. `docs/operations/benchmarks.md` describes it. To check that the
script itself works, run it for a few seconds per part, and the unit tests of
its load generator, which cover the percentiles and the reading of pgbench's
log:

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config bench/run.py --smoke
go test ./bench/loadgen/*.go
```

## Docker helper tests

This suite exercises the `--status` entry point with stand-ins for Docker
and PostgreSQL. It does not require a running container or database.

```bash
python3 -m unittest discover -s test/cli
```
