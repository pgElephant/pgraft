# Changelog

All notable changes to pgraft will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and releases are numbered MAJOR.MINOR (1.0, 2.0), the same as the extension
version.

## [Unreleased]

## [2.2] - 2026-12-31

Correctness release, recommended for every cluster that runs 2.0 or 2.1. The
SQL objects are the same as in 2.1. Install the new files, restart each
server, and run `ALTER EXTENSION pgraft UPDATE` in each database.

### Changed

- `pgraft.add_node()` and `pgraft.remove_node()` return `false`, with a
  warning, when the background worker has not begun the change within 30
  seconds. They returned `NULL`, and the change could still be made (#131).
- `dropped_queue_full` in `pgraft.apply_queue_status` is always 0 (#130).

### Fixed

- A proposal that another member passes on can no longer stop a node from
  taking part in raft. If it arrived while the node knew no leader, the node
  read no further message of the others, heartbeats and votes included, until
  it was restarted (#129).
- A full apply queue is not reported as dropped entries any more. Raft waits
  until there is room, and nothing is lost, but the server log had a warning
  about dropped committed entries, for example after a restart that replayed
  more than 1000 of them, and `pgraft.apply_queue_status` counted them in
  `dropped_queue_full`. The log now says that raft waited, and the column is
  always 0 (#130).
- A change of the membership is not made any more after its caller has
  given up. If the statement was cancelled, or its session ended, while the
  background worker was busy, the worker still carried out the command when
  its turn came. That could be much later, and remove a member that had been
  added again since. Such a command is now withdrawn, unless it has been begun
  (#131).

## [2.1] - 2026-12-24

Security and correctness release. The SQL objects are the same as in 2.0.
Install the new files, restart each server, and run
`ALTER EXTENSION pgraft UPDATE` in each database.

### Security

- `pgraft.initial_cluster_token` is no longer shown. It is what the
  members authenticate each other with, and any role could read it with
  `SHOW`, in `pg_settings` and as `"clusterID"` in `pgraft.cluster_info`;
  all three now say `(hidden)`, and the token is no longer written to the
  server log. This takes effect with the new library and a restart of
  the server. **Set a new token** with the same restart or afterwards,
  because the old one may be known; the operations guide describes how.
- A node whose `pgraft.initial_cluster_token` is the default,
  `etcd-cluster`, logs a warning at every start. The notes on 2.0 below
  say that the token is required, but only an empty one is refused, and
  a cluster that does not set it runs with the default. Everyone knows
  it, so such a cluster is open to anyone who can reach a peer port.
  Change it as the operations guide describes; 3.0 does not start raft
  with it.
- `scripts/pgraft_cluster.py` gives each cluster it creates a random
  token, and writes the files that hold it readable by their owner only.

### Fixed

- `pgraft.kv_put()` takes every value of up to 1023 bytes that consists of
  text. One with many quotes, backslashes, slashes or line breaks could
  be refused although it was short enough (#110).
- A node that was cut off as leader with a write outstanding, and leads
  again soon after, takes new writes at once. It went on waiting for the
  old write, which another leader had replaced in the meantime, for up to
  10 seconds, and every other write made with the SQL functions waited
  behind it. The old write is now reported as failed as soon as that is
  certain (#109).
- A new member catches up when the leader's last snapshot is older than the
  change that added it. The leader sent it that snapshot, which does not
  list it, again and again; the member ignored it and held no data until
  `pgraft.snapshot_count` more entries had been written. When it
  counted towards the majority, losing one more node stopped the cluster.
  The leader now takes a new snapshot for such a member at once, whether
  or not anything is written (#107).
- Status functions report what they are documented to report (#101):
    - A member is listed once by `pgraft.get_nodes()` after
      `pgraft.add_node()` is repeated.
    - `messages_processed`, `heartbeats_sent` and `elections_triggered` of
      `pgraft.get_cluster_status()` are counted; they were always 0.
    - `pgraft.get_applied_index()` is right after a restart; it was 0
      until the next write.
    - `pgraft.get_queue_status()` lists the commands that are waiting. It
      listed processed ones, and could show the data of an earlier log
      command with a later command of another kind.
- `pgraft.log_append()`, `pgraft.log_commit()` and `pgraft.log_apply()` no
  longer cut terms and indexes to 32 bits (#101).
- IPv6 addresses work in `pgraft.add_node()`, `pgraft.initial_cluster` and
  `pgraft.listen_peer_urls`; in the settings they are written in brackets
  (#101).
- The documentation says that every role can read all keys and values
  unless `USAGE` on the `pgraft` schema is revoked from `PUBLIC`. It said
  that other roles had no access to the schema. It also no longer
  recommends `pgraft.log_get_stats()` and
  `pgraft.log_get_replication_status()`, which describe a separate log, for
  watching raft replication (#101).
- `pgraft.remove_node()` refuses to remove the only voting member of the
  cluster with an error. The
  removal used to be committed, and applying it stopped the background
  worker, then and at every later start. A node whose raft log already
  holds such a removal starts again: it passes over the entry with a
  warning in the server log, as every other node does. A membership
  change made while an earlier one is still waiting to be committed now
  fails at once and says so, where it used to wait until its timeout
  (#100).
- The errors for a member of `pgraft.initial_cluster` without `=` or with a
  URL that lacks a scheme or a port show the member as it is written and
  name the setting. Some were built from memory that had been freed (#104).
- If the address in `pgraft.listen_peer_urls` cannot be listened on, for
  example because another program uses the port, raft does not start and
  the error names the address; the background worker tries again when it is
  restarted. The node used to run without hearing from its peers, with only
  a warning in the log (#104).
- A damaged record length in the raft log is reported, and raft does not
  start. A length that ran past the end of the file was taken for a record
  that a crash had left incomplete, so everything from there on was cut
  off without an error, including entries the node had acknowledged. An
  incomplete record, which nothing valid follows, is still cut off (#103).
- A write returns `false` only if it cannot take effect any more. When the
  leader lost the majority while a write waited, `pgraft.kv_put()` and
  `pgraft.kv_delete()` could return `false` although the write could still
  be committed; they now return `NULL`, as for any outcome that is not
  known. A leader that is cut off also stops reporting itself as leader
  within about one election timeout while a write waits; it used to do so
  only after the wait (#102).
- A node that has stopped being the leader no longer passes on writes it
  still receives from other members. The new leader refused them and
  closed the connection between the two nodes (#99).
- A key/value entry that could not be saved to disk is saved when the
  worker retries it. The retry skipped the entry as already applied, so
  the store file stayed behind until the next write, and the client that
  made the write waited until its timeout (#98).
- A node that restarts keeps a membership change made since its last
  raft snapshot. If a key/value write had followed the change, the node
  came back with the membership of the snapshot, counted majorities by
  it, and could store it in its next snapshot. Such a change is now
  applied again at startup (#97).
- A node that catches up from a raft snapshot takes over the membership
  the snapshot carries. It kept the membership it had before, so a member
  removed in the meantime was still listed and connected to, and one added
  was missing. A member added that way gets the address
  `pgraft.initial_cluster` gives it on that node (#95).
- `pgraft.command_status` shows the client ID of `add_node` and
  `remove_node` commands, so a membership change can be looked up by the
  ID that its timeout warning names. The column was filled for key/value
  commands only (#96).
- A node refuses to start when the raft state in `pgraft.data_dir`
  belongs to another member or another cluster, as it does after the
  directory is copied from another node or after `pgraft.initial_cluster`
  is reordered. The data directory records its owner in
  `pgraft_identity.json`; state from an earlier release is accepted and
  stamped (#88, #78).
- A member that `pgraft.initial_cluster` places under a different ID than
  the stored membership is reported with a warning (#78).
- The worker warns when a reload changes `pgraft.election_timeout`,
  `pgraft.heartbeat_interval` or `pgraft.snapshot_count`, which take
  effect only after a restart (#83).
- The worker warns at startup about every setting that is accepted but
  not used, TLS settings included, when it is set to anything but its
  default (#84).

## [2.0] - 2026-12-18

Correctness and security release, with one breaking change: every SQL object
moves into the `pgraft` schema.  Upgrading is
`ALTER EXTENSION pgraft UPDATE TO '2.0'` followed by a restart (the C and Go
libraries must be reloaded together), but callers have to be updated too.

### Changed - SQL namespace (breaking)

- Every function and view now lives in the `pgraft` schema, without the
  redundant `pgraft_` prefix: `pgraft_get_cluster_status()` is
  `pgraft.get_cluster_status()`, `pgraft_add_node()` is `pgraft.add_node()`,
  and so on.  Nothing is created in `public` any more.  The schema is named in
  the control file, the extension is no longer relocatable, and installing it
  requires a superuser.  Argument lists and result columns are unchanged, so the rename is
  the only edit a caller needs.
- The `pgraft_kv_status` view is `pgraft.kv_store_status`.
- Seven views that reported fixed values instead of the cluster's state are
  removed: `endpoint_hashkv`, `cluster_health`, `alarm_list`, `auth_status`,
  `kv_status`, `watch_status` and `snapshot_status`.  The three tables 1.0
  created and never used are dropped as well.
- `pgraft.init()` no longer starts raft; the background worker does, and
  loading pgraft without `shared_preload_libraries` is an error.
- The upgrade script drops the old unqualified objects, views before the
  functions they select from, and without `CASCADE` - so an object of yours
  that depends on a pgraft function stops the upgrade instead of disappearing
  with it.  An upgraded database matches a fresh install, `pg_dump` output
  included.

### Fixed - raft and replication

- The key/value store travels in raft snapshots.  A node that falls further
  behind than the leader's log reaches is caught up from a snapshot holding
  the store's contents; snapshots used to carry no data at all.
- Committed entries are never dropped when the apply queue is full, and an
  entry that fails to apply is retried with backoff instead of skipped.
- Membership changes reach every node through the raft log, take effect only
  once committed, and can be made with `pgraft.add_node()` and
  `pgraft.remove_node()`, which run in the background worker and wait for
  the change to be applied.  A new member joins with
  `pgraft.initial_cluster_state = 'existing'`.
- Raft state is kept in an append-only log with checksummed records instead
  of a JSON file rewritten on every change; an existing state file is
  migrated on first start.  A state file that fails to load stops the node
  instead of being treated as a fresh start.
- `ReportSnapshot` and `ReportUnreachable` are called, so raft stops
  waiting on a follower that cannot be reached.
- Peer connections no longer desynchronize and close each other, raft ticks
  are driven independently of the worker loop, and stopping and restarting
  the Go layer is safe.
- Panics in the Go layer are reported as failures instead of success, and
  the raft term is carried as a 64-bit value throughout.

### Fixed - SQL functions and views

- `pgraft.is_leader()` is false until a leader is elected, and a worker that
  has exited no longer leaves its leader visible.
- `pgraft.kv_put()` and `pgraft.kv_delete()` return only once the write is
  applied, `NULL` if that takes more than ten seconds; the local variants are
  refused while raft runs.  The store is kept in `kv_store.dat` under
  `pgraft.data_dir` instead of a fixed path in `/tmp`.
- Functions that take arguments are `STRICT`, so NULL arguments no longer
  crash the backend, and the 1001st `pgraft.log_append()` no longer crashes
  the worker.
- `pgraft.get_nodes()` reports real ports, and large node and key lists are
  no longer truncated.  The cluster views report real data.
- New `pgraft.get_command_status()` and `pgraft.get_apply_queue_stats()`,
  with the views `pgraft.command_status` and `pgraft.apply_queue_status`.
- Spinlocks are no longer held while logging or copying large structures.
- Ordinary roles can use the `pgraft` schema, so the read-only functions and
  views granted to `PUBLIC` are actually reachable.
- `raftIndex` in `pgraft.endpoint_status` and `pgraft.cluster_info` is NULL
  instead of the last index of the unrelated log kept by
  `pgraft.log_append()`.  `raftAppliedIndex` is unchanged.

### Fixed - data durability and Raft safety

- Only the first entry of the Raft log was ever written to disk.  `saveToDisk()`
  passed `maxSize = 0` to `MemoryStorage.Entries()`, and etcd's `limitSize()`
  returns exactly one entry for that; every persisted log therefore held a
  single entry with a commit index far past it, and a restart recovered a
  truncated log.
- The Raft state file was never fsynced.  HardState (term and vote) and log
  entries were published with a plain write plus rename, so a crash could lose
  state that Raft had already been told was durable - losing committed writes
  and allowing two leaders in one term.  The temp file and its directory are
  now both synced before the rename is considered done.
- Persistence failures were swallowed.  `Append()` and `SetHardState()` logged
  the error and returned success, and `processReady()` went on to send messages
  and call `Advance()`.  Both now return the error, and `processReady()` stops
  before advancing so the same Ready is retried.
- `loadFromDisk()` could rewind the commit index.  A snapshot with no trailing
  log entries hit a "no entries, so reset Commit to 0" rule, un-committing
  committed data.  Commit is now only ever clamped down to a genuinely higher
  bound, and the snapshot is restored before HardState is validated.
- The Raft log was never compacted.  Nothing on the live path called
  `CreateSnapshot()` or `Compact()`, so the log grew without bound - and since
  the whole log is rewritten on every append, each write got progressively more
  expensive.  `pgraft.snapshot_count` (previously read and then ignored) now
  drives snapshot-and-compact from the Ready loop, recording the real
  `ConfState` so a restart can recover the voter set.
- `Config.Applied` was never set, so every restart redelivered the entire
  committed history to the state machine and re-applied it.  It is now set from
  the durable applied index, except when no snapshot exists to recover the
  configuration from - in that case the log is deliberately replayed, because
  the voter set lives only in those entries.

### Fixed - crashes

- The Go to C apply callbacks were not exported.  The module is linked with
  `-fvisibility=hidden`, so `pgraft_enqueue_for_apply_from_go` was absent from
  the module's symbol table; the Go library binds it lazily via
  `-undefined dynamic_lookup`, resolved it to address 0, and segfaulted the
  background worker on the first committed entry.  Both callbacks are now
  `PGDLLEXPORT`.
- The Go Raft goroutine called PostgreSQL internals directly.  The apply
  callback ran `ShmemInitStruct()` (LWLocks, `MyProc`), took a spinlock, and
  called `elog()` - none of which is safe off the main thread, and
  `elog(ERROR)` siglongjmps into another thread's exception stack.  The apply
  queue is now a lock-free single-producer/single-consumer ring; the producer
  path takes no locks, allocates nothing, and logs nothing, reporting dropped
  entries through counters the worker surfaces instead.
- Worker shared memory was never allocated at startup.
  `pgraft_worker_init_shared_memory()` was an empty stub, so the command and
  apply queues were created lazily by whichever process touched them first,
  with no lock: a second process could observe `found == true` and use the
  spinlock before `SpinLockInit()` had run.  All five segments are now
  allocated in the shmem startup hook under `AddinShmemInitLock`, and the
  getters are pure attach.
- `pgraft_go_remove_peer()` dereferenced a nil `raftNode` and had no
  `recover()`, so a panic propagated through cgo and killed the worker process.
- `pgraft_go_tick()` cached its resolved symbol in a function static that
  unload/reload left dangling, and a single failed lookup disabled ticking for
  the life of the process.

### Security

- Every SQL function was executable by PUBLIC, PostgreSQL's default for a new
  function.  Any logged-in role could rewrite cluster membership with
  `pgraft.remove_node()`, push entries into the replicated log with
  `pgraft.replicate_entry()`, or wipe the key/value store.  Mutating functions
  are now revoked from PUBLIC; read-only introspection is granted back
  explicitly.
- SQL injection in the replicated log-entry parser.  `pgraft_parse_kv_json_entry()`
  interpolated the replicated key and value straight into
  `SELECT pgraft.kv_put_local('%s', '%s')`, which then ran through
  `SPI_execute()` - so a key containing a quote executed arbitrary SQL on every
  node in the cluster.  Both are now passed through `quote_literal_cstr()`.
- Peer frame lengths were unbounded.  The 4-byte length prefix from an
  unauthenticated peer socket was fed straight to `make([]byte, msgLen)`,
  allowing a single frame to request up to 4 GiB.  Frames are now capped at
  64 MiB and an oversized announcement drops the connection.

### Fixed - correctness

- `pgraft_core_update_nodes()` zeroed every node's port and leader flag.  It
  rebuilt the array from the id/address pairs the Go layer reports and ran
  every ~500 ms, so ports registered by `pgraft_core_add_node()` were
  discarded.  Ports are now parsed out of the reported `host:port` and
  unreported fields are carried over.
- `pgraft_parse_log_entry()` mis-parsed entries.  `strtok_r` collapses runs of
  delimiters, so an empty database or schema shifted every later field, and
  parsing stopped at the first `|` inside the SQL text.
- `pgraft_remove_completed_commands()` corrupted the status ring: it compacted
  survivors to the head and then also advanced the head past them.
- `pgraft_serialize_log_entry()` returned `snprintf`'s would-be length, so a
  truncated entry reported a length past the end of its buffer.
- Recoverable failures used `elog(ERROR)` inside the background worker, which
  unwound the apply and command loops the caller was trying to protect, left
  `result = -1` lines unreachable, and leaked json-c objects allocated off the
  palloc heap.
- Peer writes had no deadline.  `sendMessage()` is called synchronously from
  the single Ready consumer, so one peer that vanished without closing its
  socket stalled all Raft progress indefinitely.
- The apply path now refuses SQL entries explicitly instead of crashing: the
  worker holds `BGWORKER_SHMEM_ACCESS` only, so `GetTransactionSnapshot()` and
  `SPI_connect()` cannot legally run in it.
- A failed write of raft state no longer stalls the node for good.  The
  write is retried until it succeeds; it used to be abandoned, after which
  the node persisted, sent and applied nothing until PostgreSQL was
  restarted.

### Changed

- 26 GUCs were registered without the `pgraft.` prefix (`cert_file`, `metrics`,
  `cors`, `auto_compaction_mode`, ...), so they were unreachable under their
  documented names and collided in the global GUC namespace.  All 43 are now
  properly qualified; user-facing names are unchanged for the ones that already
  were.
- The GUC C variables were exported as generic globals (`name`, `data_dir`,
  `metrics`, `key_file`, ...) from a library loaded `RTLD_GLOBAL`, a collision
  hazard against the backend and other extensions.  They now carry a
  `pgraft_guc_` prefix.  GUC names are unaffected.
- The background worker no longer busy-polls.  It waits on its latch, honours
  `CHECK_FOR_INTERRUPTS()` and SIGHUP, unblocks signals before its startup
  delays (it previously ignored shutdown requests for the first several
  seconds), and emits periodic diagnostics roughly once a minute instead of
  several log lines every 100 ms.
- `src/pgraft_go.h` is no longer tracked; it is generated by
  `go build -buildmode=c-shared` and removed by `make clean`, so hand edits
  were silently reverted on the next build.
- Removed dead code: `src/pgraft_go_apply.c` (never in `OBJS`, no references),
  and the unreachable `processRaftReady`, `processRaftTicker`, `processMessage`,
  `sendToNode`, `broadcastToAllNodes`, `processCommittedEntry`,
  `handleIncomingMessage` and `getClusterNodes` in the Go layer.  Several were
  live hazards: `sendToNode` wrote frames without holding the connection mutex,
  `processCommittedEntry` mutated indices non-atomically, and `getClusterNodes`
  iterated array indices as if they were node IDs and fell back to a hardcoded
  `{1, 2, 3}` voter set.
- CI builds with the Go version `src/go.mod` names, runs regression,
  upgrade and three-node cluster tests on PostgreSQL 15 through 18, and also
  builds and tests on macOS.  The build no longer needs network access
  beyond the Go module cache.
- Packages are built for PostgreSQL 15 through 18 from the PGDG
  repositories: DEBs for Ubuntu 22.04 and 24.04 and RPMs for Enterprise
  Linux 8 and 9, on amd64 and arm64.  Each is installed in a clean
  container and tested there, and a pushed release tag builds them all and
  attaches them to the GitHub release with the source tarball and
  checksums.  The RPM no longer ships JIT bitcode.
- Raft `CheckQuorum` is enabled.  A leader that cannot hear from a majority
  within an election timeout steps down, instead of reporting itself as
  leader indefinitely while isolated.
- `pgraft.get_nodes_from_raft()` on the leader reports a follower as `active`
  only if a raft message has arrived from it within the last election
  timeout.  It used to mark every configured member active.
- On a node that is not the leader, `active` is now `true` for the node
  itself and for any peer heard from within the last election timeout,
  `false` for a leader that has gone silent, and `null` for members the node
  cannot observe.  A follower used to report every voter as active, and a
  node with no leader reported every member, itself included, as inactive.
- WAL entries are encoded directly into the write buffer instead of through
  a separately allocated buffer per entry.  The on-disk format is unchanged.
- `pgraft.get_nodes_from_raft()` encodes each member with a typed structure
  instead of a map, so polling it allocates far less.  Its output is
  unchanged.
- `pgraft.get_command_status()` copies only the fields it returns while it
  holds the worker's spinlock, rather than whole command records with their
  payloads.
- pgraft 2.0 supports PostgreSQL 15 through 18.

### Fixed - build and tools
- A parallel `make install` no longer copies the Go library before PGXS has
  created the library directory.
- `make uninstall` removes the Go library along with the extension's other
  files.
- `scripts/pgraft_cluster.py --status` prints the results of its queries,
  which it used to discard, and exits with a failure status if one of them
  fails.

### Known limitations

- Peers authenticate each other with an HMAC challenge keyed by
  `pgraft.initial_cluster_token`, which is now required, and listen only on
  the `pgraft.listen_peer_urls` host.  Traffic is not encrypted: TLS is not
  implemented and the `pgraft.*_cert_file` GUCs are accepted but unused.  Do
  not expose the peer port outside a trusted network.
- Node IDs are assigned from each member's position in `pgraft.initial_cluster`,
  so every node must list members in the same order or they will disagree about
  identities.
- SQL/DDL replication is not implemented; only shared-memory key/value entries
  are applied.

## [1.0] - 2025-10-29

### Added
- Initial release of pgraft
- Raft consensus protocol integration using etcd-io/raft library
- Automatic leader election with quorum-based voting
- Crash-safe log replication across cluster nodes
- Background worker architecture for Raft state machine
- SQL functions for cluster management and status monitoring
- Support for dynamic node addition and removal
- Persistent storage for Raft state and log entries
- Split-brain prevention with mathematical guarantees
- Comprehensive documentation and examples
- GitHub Actions CI/CD workflows for multiple PostgreSQL versions (16, 17, 18)
- RPM and DEB packaging support
- Prometheus metrics integration
- PostgreSQL extension registration and control files

### Technical Details
- Written in PostgreSQL C with Go integration for Raft consensus
- Compatible with PostgreSQL versions 16, 17, and 18
- Zero compilation warnings
- Follows PostgreSQL C coding conventions
- Comprehensive error handling and logging
- Production-ready quality and testing

[Unreleased]: https://github.com/pgElephant/pgraft/compare/v2.2...HEAD
[2.2]: https://github.com/pgElephant/pgraft/compare/v2.1...v2.2
[2.1]: https://github.com/pgElephant/pgraft/compare/v2.0...v2.1
[2.0]: https://github.com/pgElephant/pgraft/compare/v1.0...v2.0
[1.0]: https://github.com/pgElephant/pgraft/releases/tag/v1.0
