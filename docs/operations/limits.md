# Operational Behaviour and Limits

This page collects behaviour that operators need to plan for. The
[Configuration](../user-guide/configuration.md) reference describes
each setting in detail.

## Loading

`shared_preload_libraries = 'pgraft'` is mandatory. Raft runs only in
the pgraft background worker, which PostgreSQL can register only while
the server starts; pgraft refuses to load any other way. Adding or
removing it requires a restart.

`CREATE EXTENSION pgraft` installs the SQL functions and views. It does
not start raft, and neither does `pgraft.init()`, which is kept for
compatibility and only reports whether the worker has initialized raft.

## Membership and Node IDs

- The initial members come from `pgraft.initial_cluster`. Each member's
  raft ID is taken from its **name**: it is a number between 1073741824
  and 2147483647 computed from the name alone, which
  `pgraft.member_id('name')` returns. The order of the list does not
  matter and need not be the same on every node.
- A member written `name:id=URL` has the ID given, between 1 and
  2147483647. A member must be written the same way, with the same ID,
  on every node that lists it.
- A member's ID never changes. A node refuses to start, with an error
  that gives the ID its raft state belongs to and the ID the list now
  gives it, if the two differ: after the node was renamed, or after its
  explicit ID was changed or removed. The error says how to write the
  member so that it keeps its ID. Other members that the list places
  under another ID than the membership stored by the cluster are
  reported with a warning, and the stored membership is used for them.
- Two members whose names give the same ID are refused at startup, with
  an error naming both; give one of them an explicit ID. With a handful
  of members this is not expected to happen.
- A cluster created by 2.0, which numbered its members by their position
  in the list (1, 2, 3 and so on), **keeps those IDs** after the upgrade.
  Nothing has to be renumbered or configured. Start each node once with
  the new release and the list in the order it has always had: the node
  recognizes its raft state, logs that the cluster numbered its members
  by position, and stores the IDs of the listed members in
  `pgraft_identity.json`. After that first start the order of the list
  is free on that node too. A node started with a reordered list before
  then refuses to start and says so; restore the order, or write every
  member with its ID as `name:id`. A member added to such a cluster
  later takes its ID from its name, or the one given for it explicitly,
  like in any other cluster.
- A cluster has at most **64** members, voters and learners together.
  `pgraft.add_node()` and `pgraft.add_learner()` fail with an error once
  it is full. The limit is fixed when pgraft is built.
- To add a member to a running cluster, start it with
  `pgraft.initial_cluster_state = 'existing'`, run
  `pgraft.add_learner()` on the leader, and run
  `pgraft.promote_learner()` once it has caught up; see
  [Adding a Node](../user-guide/cluster-operations.md#adding-a-node).
  The membership functions run only on the leader and wait until the
  membership change has been committed. Make one membership change at a
  time.
- A learner counts as a member but not towards the quorum. It does not
  vote and cannot become the leader, so it adds no fault tolerance until
  it is promoted.
- `pgraft.promote_learner()` refuses a learner that is more than 16
  entries behind the leader's log, is being probed or sent a snapshot, or
  has not been heard from within the election timeout. The allowance is
  fixed.
- A voter cannot be turned back into a learner; remove it and add it
  again as a learner.
- Each member's `match_index` is known only on the leader.

## Raft State and `pgraft.data_dir`

Each node keeps its raft state in `pgraft.data_dir`: the raft log, as an
append-only write-ahead log, its snapshots, and the key/value store
file.

- `pgraft.data_dir` has no default and must be an absolute path
  **outside the PostgreSQL data directory**, for example
  `/var/lib/pgraft`. Anything that copies the data directory, such as
  `pg_basebackup` when building a standby, would otherwise copy one
  node's raft identity and log to another node. When the setting is
  empty, is a relative path (which resolves inside the data directory),
  or names a directory inside the data directory, the worker reports an
  error and raft does not start; PostgreSQL itself keeps running, and
  the key/value functions report the same error. The paths are compared
  after symbolic links and `..` are resolved. If the path cannot be
  resolved, for example because a symbolic link in it leads nowhere, it
  is refused too.
- Releases before 3.0 defaulted to `default.etcd`, a relative path, so
  a node that never set `pgraft.data_dir` has its raft state in
  `default.etcd` inside the data directory. Such a node does not start
  raft after the upgrade until the directory is moved: stop the server,
  move `default.etcd` out of the data directory (for example
  `mv $PGDATA/default.etcd /var/lib/pgraft`), set `pgraft.data_dir` to
  the new path and start the server. Do not point the setting at an
  empty directory instead: the node would come back without its log and
  its vote. The same applies to any other path inside the data
  directory.
- Only the data directory itself is checked. Do not put
  `pgraft.data_dir` inside a tablespace or a relocated `pg_wal`
  either: a base backup copies those too.
- Every file pgraft writes is in `pgraft.data_dir`: the raft log and
  state, the membership, `pgraft_identity.json`, the recovery record,
  `pgraft_origin.json`, `kv_store.dat` and `cluster_state.json`. There is
  no fallback location, in `/tmp` or elsewhere. Only
  `pgraft.snapshot_export()` writes elsewhere, to the path it is given.
- `pgraft_origin.json` records that the node joined a running cluster, or
  which snapshot file it started from. Do not edit or remove it: members
  that started from a snapshot file exchange raft messages only with
  members that started from the same one or joined later.
- The directory records the cluster and member its state belongs to, in
  `pgraft_identity.json`: a digest of `pgraft.initial_cluster_token` (not
  the token itself), the member ID, the member name, and how the cluster
  numbers its members. A node refuses to
  start, with an error naming the owner, if the state belongs to another
  member or to a cluster with another token, or if the directory holds
  another member's raft files, as it does after being copied from
  another node. State written by an earlier release, which has no such
  record, is accepted if it holds only the files of the member this node
  is by its position in `pgraft.initial_cluster`, by its name or by its
  explicit ID, and the record is added. Do not edit or remove the record
  of a cluster created by 2.0: it holds the members' IDs. A node whose copied state is refused must be added
  back as a new member, with an empty directory. If the cluster token is
  changed on purpose, follow
  [Changing the Cluster Token](../user-guide/cluster-operations.md#changing-the-cluster-token).
  A short token can be guessed from its digest, so keep the file, and
  backups of it, as private as the token.
- Put it on durable local storage. Raft's safety depends on a node never
  forgetting what it has acknowledged. A node that loses or rolls back
  this directory must not simply be restarted: remove it with
  `pgraft.remove_node()` and add it back as a new member. If so many
  nodes lost their state that no majority is left to remove them, see
  [Recovering from the Loss of a Majority](index.md#recovering-from-the-loss-of-a-majority).
- A record at the end of the raft log that a crash left incomplete is cut
  off when the node starts, with a warning; it was never acknowledged. If
  the log is damaged anywhere else, raft does not start and the server log
  gives the file and the offset. Such a node has lost state: unless the
  file can be restored as it was, remove the node and add it back as a new
  member, as above.
- It must be owned by, and writable only by, the operating system user
  that runs PostgreSQL (mode 700). The Debian and RPM packages create
  `/var/lib/pgraft` that way.
- Each node needs its own directory. Several PostgreSQL instances on one
  machine must not share one.
- Back it up together with the node's configuration, but restore a
  node's raft state only to that same node.

## Snapshots and Log Compaction

Every `pgraft.snapshot_count` applied entries (default 10000), pgraft
takes a snapshot and compacts the raft log, keeping the most recent
`pgraft.max_log_entries` entries (default 1000) so that a follower that
is slightly behind can catch up from the log instead of receiving a
full snapshot. The leader also takes a snapshot when a new member needs
one and the last snapshot is older than the change that added it.

Each member writes the snapshot, with the entries that are kept, to a new
file in `pgraft.data_dir`, which then replaces its raft log. That needs
room for a second copy of the store. Heartbeats, elections and writes go on
meanwhile, and the old file stays the log until the new one is complete, so
a crash loses nothing. The log is not compacted any further until then. If
the file cannot be written, for example because the disk is full, the server
log says so, the raft log stays as it was, and a new snapshot is taken after
30 seconds at the earliest.

A snapshot is sent in chunks of 16 kB over the connection that also
carries heartbeats and log entries, which go out between the chunks. The
leader sends only as far ahead of what the follower has confirmed as the
network takes without delay, and never more than 4 MB.

- The transfer as a whole has **no time limit**. It fails if the follower
  confirms nothing for 10 seconds, if the connection breaks, or if the
  leader loses its leadership. It then starts again from the beginning; a
  part that was received is not kept.
- The follower checks a SHA-256 checksum of the whole snapshot before it
  hands it to raft. A partly received snapshot is never applied.
- The leader sends from the snapshot that it holds in memory anyway, and
  copies one chunk at a time. If it takes a newer snapshot during a
  transfer, the older one stays in memory until that transfer ends, so
  there can be one older snapshot for each follower being sent one.
- A follower receives one snapshot at a time. The buffer for it grows with
  the data that arrives, up to the size of the snapshot, and for a moment
  one and a half times that when it is enlarged; up to about 4 MB more can
  wait to be added to it. Applying the snapshot takes the memory described
  under [Key/Value Store](#keyvalue-store).
- After the snapshot the follower needs the log entries written since. If
  they are no longer in the leader's log, because the leader took another
  snapshot and more than `pgraft.max_log_entries` entries were written
  during the transfer, it is sent the newer snapshot. Raise that setting if
  a follower on a slow network does not catch up under a steady load.
- A member that has not announced that it supports chunks, because it runs
  an earlier build, is sent the snapshot as one message, which has to be
  written within five seconds.

These snapshots are part of a node's raft state. A
[snapshot file](../user-guide/sql-functions.md#snapshot-files) is a backup
of the key/value store that a new cluster can start from. The store in it,
with its history, can have at most 1 GB less 64 kB, and it can be used only
on machines with the byte order of the one that wrote it.

## Timing

- Raft ticks every `pgraft.tick_interval` (default **100 ms**), in its
  own goroutine inside the server process.
- `pgraft.election_timeout` and `pgraft.heartbeat_interval` must each be
  a **multiple of the tick interval**, and the election timeout must be
  at least **ten times** the heartbeat interval (the defaults are
  1000 ms and 100 ms). Raft does not start with settings that break
  either rule.
- The three timing settings and `pgraft.snapshot_count` **take effect on
  a reload**. A combination that breaks a rule is refused with a
  warning, and the values in force stay as they were.
- A reload that changes the election timeout or the heartbeat interval
  on the leader moves leadership to a follower first. If no follower can
  take over, the cluster is without a leader for about one election
  timeout. See
  [Changing the Timing with a Reload](../user-guide/configuration.md#changing-the-timing-with-a-reload).
- `pgraft.is_leader()` returns false on every node until a leader has
  been elected.
- `pgraft.transfer_leadership()` runs only on the leader and moves
  leadership to a reachable voting member. While a transfer is in
  progress the leader accepts no writes. raft abandons a transfer that
  has not completed within one election timeout, and the function then
  fails with the leader unchanged. The background worker handles one
  command at a time, so membership changes and key/value writes queued
  on that node wait until the transfer has finished.

## Worker Restarts

The background worker starts raft as soon as the server has reached a
consistent state, on a primary and on a hot standby. If the worker exits
with an error, PostgreSQL restarts it after
`pgraft.worker_restart_delay` (default 5 seconds), so a failed worker
leaves the node out of the cluster for that long. A worker that fails
every time, because of a setting that is wrong for example, is restarted
and logs its error at that interval until the cause is removed. Check
the server log for `pgraft:` messages to find the cause.

## Network and Security

- The raft peer listener binds to the host and port in
  `pgraft.listen_peer_urls`. No client port is open unless
  `pgraft.listen_client_urls` is set.
- The client port has settings of its own for TLS and authentication; see
  [Client Port](../user-guide/configuration.md#client-port). Without
  authentication it serves everyone who can connect.
- The client port speaks HTTP/1.1, and HTTP/2 for gRPC. It accepts request headers of up to 32
  kB, request bodies of up to four thirds of `pgraft.max_request_bytes`
  plus 512 kB, `pgraft.client_api_max_connections` connections, and gives
  a request `pgraft.client_api_request_timeout`. An idle connection is
  closed after two minutes, or after ten seconds if no client has
  authenticated on it. Such connections can take at most three quarters of
  the number allowed, and requests that need no authentication have at most
  16 kB. Requests are held in the memory of the
  background worker, so the first two limits and the number of
  connections bound what clients can make it use.
- Over gRPC at most `pgraft.client_api_max_connections` calls, streams
  included, are in progress on a member at a time. A message has the same
  limit as a request body, and requests cannot be compressed. A connection
  on which no client has authenticated is closed after 64 kB. A client that
  sends HTTP/2 pings more often than every five seconds is disconnected.
- Requests to the client port that need the key/value store are served by
  the background worker one at a time, between its other work. While it
  waits for a write made over SQL to be committed, they wait too.
- A key put through the client port has at most 65536 bytes, as over SQL,
  a transaction at most 128 operations and transactions nested at most 8 deep. A key or
  value that is not UTF-8 text takes a third more room of
  `pgraft.max_request_bytes`. What else differs from etcd is listed under
  [etcd API](../user-guide/etcd-api.md#differences-from-etcd).
- What the operations of one transaction or write over the client port
  return, `prev_kv` included, can have at most 128 MB together, and a range
  at most 512 MB, counted as for `pgraft.kv_txn()` (see
  [Key/Value Store](#keyvalue-store)). The copies are made in the memory of
  the background worker.
- Writes through the client port are refused while a member takes part in the
  cluster that has not announced that it supports them; see
  [etcd API](../user-guide/etcd-api.md#every-member-has-to-support-the-api).
- After a start a member serves the store on the client port only
  once it has applied everything that was committed up to then. That needs
  a leader; `GET /health` answers 503 until then.
- At a shutdown the client port is closed first, and requests still in
  progress are ended after at most about a second.
- Peers authenticate each other with an HMAC handshake keyed by
  `pgraft.initial_cluster_token`; every node must use the same token.
  Choose a long random token and keep it out of world-readable files.
  Whoever can reach the peer port can start a handshake and test guesses
  against the answer, so a short token does not protect the port. The
  setting can be read by superusers and `pg_read_all_settings` only.
- Raft traffic is **not encrypted** unless TLS is configured with
  `pgraft.cert_file` and `pgraft.key_file`; `pgraft.client_cert_auth`
  and `pgraft.trusted_ca_file` add mutual certificate authentication.
  See [TLS for the Peer Transport](../user-guide/configuration.md#tls-for-the-peer-transport).
  Without TLS, allow the peer port only from the cluster's own nodes
  with a firewall, or run the cluster on a private network or VPN.
- TLS is set per node and is all or nothing: a node with TLS and a node
  without it do not connect, and each logs why. Turning TLS on or off
  needs every node restarted with the new settings; it cannot be rolled
  out one node at a time without the restarted nodes being cut off from
  the others in the meantime.
- Certificates and keys are read when the worker starts. A renewed
  certificate is loaded only by restarting the server.
- A peer's certificate must be valid for the host the peer is addressed
  by. Peer certificates cannot be restricted further by common name,
  certificates cannot be revoked with a revocation list, and the cipher
  suites cannot be chosen.

## Key/Value Store

- `pgraft.kv_put()` and `pgraft.kv_delete()` run only on the leader.
  They return `true` after the operation is committed and applied there,
  `false` on a known rejection, or `NULL` if the wait for confirmation
  outlasts `pgraft.write_timeout` (ten seconds by default). A timed-out
  write may still be applied, and so may one whose wait was cancelled.
  Look up the client ID from the timeout warning or the error context in
  `pgraft.command_status` before deciding whether to retry.
- **Writes over SQL are carried out one after the other.** The background
  worker waits until a command has been committed and applied before it takes
  the next one, which keeps them in order. Each takes at least the time of a
  sync of the raft log on a majority of the members, so that time limits how
  many the cluster makes per second, and with more sessions each only waits
  longer. To write more, put several keys in one transaction
  (`pgraft.kv_txn()`), which is one command, or use the client port, where
  writes that are under way at the same time can share a sync.
- The queue of the background worker has room for **100** commands: writes,
  membership changes and leadership transfers. A session that finds it full
  waits for its turn, for at most `pgraft.write_timeout`, then fails with the
  error `the command queue is full`, SQLSTATE `53400`. Its change is not made,
  nor if the wait is cancelled. The wait for the commit comes after
  that and has the same limit again. PostgreSQL 17 and later show the wait
  as `PgraftCommandQueue` in `pg_stat_activity`.
- Reads (`pgraft.kv_get()`, `pgraft.kv_exists()`,
  `pgraft.kv_list_keys()`, `pgraft.kv_range()`, `pgraft.kv_get_prefix()`
  and the counts) return the state applied on the node you ask.
  On a follower that can lag behind the leader, so reads may be stale.
  With `consistent => true`, `pgraft.kv_get()`, `pgraft.kv_exists()`,
  `pgraft.kv_list_keys()`, `pgraft.kv_get_entry()` and
  `pgraft.kv_revision()` return the latest committed state on any member,
  learners included, and fail with an error when a majority of the
  voting members cannot be reached within `pgraft.write_timeout`. See
  [Consistent reads](../user-guide/sql-functions.md#consistent-reads).
- Keys are up to **65536 bytes** (64 kB) long, and may not be empty or
  contain a tab, a newline or a carriage return. Keys and values are text.
  The key is part of the raft entry, so with a small
  `pgraft.max_request_bytes` that is the limit. The end of a range and a
  prefix in a write have the same limit as a key.
- A write with a key longer than 255 bytes, the limit of earlier builds, is
  refused while a member that takes part in the cluster has not announced
  that it supports longer ones. `pgraft.kv_put()` and `pgraft.kv_delete()`
  then return `false` with a warning, and the other functions fail with an
  error. Only a build that supports longer keys can read a
  `kv_store.dat` or a snapshot with one, in the store or in the history of
  changes; without one, both are the same as before.
- A value is as large as fits in one raft entry of
  `pgraft.max_request_bytes` (1.5 MB by default, 64 MB at most) together
  with its key and about 100 bytes more. Quotes, backslashes and control
  characters count two to six bytes each, because the entry is JSON. A
  larger write fails with an error.
- There is no fixed number of keys. The store holds up to
  `pgraft.quota_backend_bytes` (2 GB by default, which is also the most
  it can ever hold) of keys and values, counting 64 bytes more for each
  key; `total_bytes` in `pgraft.kv_store_status` shows the current size.
  A write that would grow a full store fails with an error. Both limits
  are applied by the leader, so set them alike on every node.
- A range read copies the keys and values it returns into the session's
  memory, and writes wait while it does. Read a large range in pages with
  `max_keys`, or without values with `keys_only`.
- Conditional writes (`pgraft.kv_put_if()`, `pgraft.kv_delete_if()`),
  `pgraft.kv_delete_prefix()` and transactions (`pgraft.kv_txn()`) run
  only on the leader, and wait and time out like the other writes. After
  a timeout the result is `NULL` and it is not known which branch was
  taken, or whether the write was applied at all; read the keys before
  retrying.
- A transaction takes at most **128** compares and **128** operations in
  each branch, and may not put a key twice in one branch, or put a key
  that the branch also deletes. A compare names one key; a delete or a
  read may cover a range. What the reads of a transaction return can have
  at most **128 MB** together: the keys, the values and less than 100 bytes
  for each key. Beyond that the transaction still takes effect on every
  member, but the caller gets `NULL` and a warning that says which branch
  was taken. The result is one `jsonb` value, which cannot hold more than
  256 MB; escapes can make it larger than that, and the caller then gets an
  error. The whole transaction is one raft entry, so it must fit in
  `pgraft.max_request_bytes`, and the store must have room for the puts
  of either branch.
- The time to live of a lease is between one and a half times
  `pgraft.election_timeout` and 9000000000 seconds. A lease takes 24 bytes
  of `pgraft.quota_backend_bytes`. There is no limit on the number of
  leases or of keys attached to one, but writes wait while the keys of a
  lease that ends are deleted.
- Only the leader keeps leases alive and expires them, and it needs a
  majority for both. After a change of leader every lease has its full time
  to live again, so a lease whose client has failed can outlive it by that
  much. A client must not rely on a lease for longer than its time to live
  after it sent the last successful keepalive.
- The leader's clock for leases stops while its machine is suspended. A
  leader that wakes up asks the others before it expires or renews
  anything.
- Changes are kept for the last `pgraft.history_revisions` revisions
  (10000 by default), or fewer if they take more than
  `pgraft.history_max_bytes` (64 MB by default). A watch or a read at an
  older revision fails with an error that names the oldest one left, and
  the client has to read the current state again.
- A watch is a query that returns; it does not push. One that waits keeps
  its session busy and holds back vacuum in its database. Notifications
  (`pgraft.notify_database`) can be lost while a session is not
  connected, and only say that there is something to read.
- `pgraft.kv_put()` and `pgraft.kv_delete()` do not report the revision
  they produced. `pgraft.kv_put_local()`, `pgraft.kv_delete_local()` and
  `pgraft.kv_reset()` change one node's store only, revisions included,
  and are for offline repair.
- A deleted key no longer counts towards `pgraft.quota_backend_bytes`,
  but its last value, like every value that was replaced, stays in memory
  until the history is compacted beyond it.
- The store lives in dynamic shared memory, outside `shared_buffers`,
  and uses about as much memory as it holds data, plus about 100 bytes
  for each key. The history of changes comes on top of that, up to about
  `pgraft.history_max_bytes`. Taking a snapshot, saving the store and restoring it from
  a snapshot each need a copy of it for a moment, so leave memory for
  two to three times its size. If the server's shared memory is limited, as
  in a container, see [Dynamic Shared Memory](#dynamic-shared-memory).
- The store is saved as a whole to `kv_store.dat` in `pgraft.data_dir`:
  when the server shuts down, and while it runs no more than once a
  second and no more than about a twentieth of the time. A write is
  durable once it is committed to the raft log, not when the file is
  written. After a crash the node reads the file and applies the
  committed entries that follow it from its raft log, or from a snapshot
  if the log has been compacted further.
- A snapshot carries the whole store and its history. A store of hundreds
  of megabytes takes long to send, and a follower that needs it lags until
  it has all of it; see
  [Snapshots and Log Compaction](#snapshots-and-log-compaction).

## Dynamic Shared Memory

The store and its history are in PostgreSQL's dynamic shared memory. On
Linux that is `/dev/shm`, unless `dynamic_shared_memory_type` says
otherwise. On a host it may usually take half of the memory, but **a
container has only 64 MB by default**, which is as much as the history alone
may take with the default of `pgraft.history_max_bytes`.

Give each node three times the size that the store and its history may
reach, and what PostgreSQL needs for parallel queries. For a store of up to
100 MB with the default history that is about 500 MB; a node with a small
store does well with 256 MB. This is a limit: memory is taken only when it
is needed. The reasons for the factor are that

- a node that restores a snapshot holds the old and the new store for a
  moment, and
- PostgreSQL enlarges the memory in steps of up to half of what is there,
  so the last part of a small `/dev/shm` stays unused, and
- pgraft keeps 4 MB in reserve.

`total_bytes` in `pgraft.kv_store_status` and in `pgraft.kv_history()` show
the sizes. To set the limit:

```bash
# Docker
docker run --shm-size=512m ...

# A host: until the next restart, or with size=... in /etc/fstab
mount -o remount,size=4G /dev/shm
```

```yaml
# Kubernetes; what is used counts towards the memory limit of the container
spec:
  containers:
    - name: postgres
      volumeMounts:
        - name: dshm
          mountPath: /dev/shm
  volumes:
    - name: dshm
      emptyDir:
        medium: Memory
        sizeLimit: 512Mi
```

When a node runs out of it, a warning in the server log says so, and

- the leader compacts the history, down to the latest revision if need be,
  so watches and reads at older revisions may fail;
- a write that needs more memory than is left fails with the error
  `not enough dynamic shared memory`, SQLSTATE `53200`, and is not made.
  Over the client port it fails like a write to a full store. A write over
  SQL first waits for the compaction, at most for `pgraft.write_timeout`;
- reads, deletes, the end of leases and compactions go on. A delete whose raft
  entry is larger than 32 kB can still fail. After deletes of scattered
  keys large values may be refused for longer, because the memory that
  became free is in small pieces; a restart of the server puts it together;
- a node that starts and has no room for the history loads the store without
  it. If the store does not fit either, the worker logs an error and tries
  again every `pgraft.worker_restart_delay`. No data is lost.

The leader looks at its own memory only. A member that has less stops
at the first entry that it has no room for, falls behind, and
goes on where it stopped once it has more memory, which takes a restart. So
give every member the same.

## Statistics

- `pgraft.stats` and `pgraft.peer_stats` describe the node they are read
  on. Nothing collects them for the whole cluster; query every node.
- The counters are kept in shared memory. They start at zero when the
  server starts, and are not saved across a server restart.
- The background worker updates both views about twice a second, so they
  can be up to half a second behind.
- `pgraft.peer_stats` has rows only on the leader.
- Commit time is measured only on the leader, for at most 65536 entries
  awaiting commit at once.
- `GET /metrics` needs the client port, which the background worker opens. It
  does not answer while the worker does not run. The figures of the store in
  it are from the worker's last report.

## Quorum

A cluster of N members needs a majority, floor(N/2) + 1 members, to
elect a leader and commit anything. A three-node cluster tolerates one
failed node and a five-node cluster two. A node cut off from the
majority steps down within one election timeout, and writes on it fail.

Membership changes need a majority too, so a cluster that has lost a
majority of its members for good cannot repair itself by removing them.
The only way forward is `pgraft.force_new_cluster` on one surviving
node, which makes it a cluster of one and can lose or split data if
used wrongly; see
[Recovering from the Loss of a Majority](index.md#recovering-from-the-loss-of-a-majority).
