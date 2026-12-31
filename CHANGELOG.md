# Changelog

All notable changes to pgraft will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and releases are numbered MAJOR.MINOR (1.0, 2.0), the same as the extension
version.

## [Unreleased]

Development of pgraft 4.0.  `main` carries extension version 4.0; 3.0 is
prepared on the `V3_STABLE` branch and has not been released yet, and 2.x is
maintained on the `V2_STABLE` branch.

## [3.0] - not released yet

This section lists what differs from 2.2.

### Added

- Rolling upgrades from 3.0 to later releases. Every member announces the
  range of cluster versions it supports in the peer handshake, where the
  token's HMAC covers it. The leader raises the version of the cluster, with a
  raft entry, to the highest that all members support, once it is connected
  to all of them. The version is saved with the store, is part of snapshots
  and never goes down; `pgraft.get_cluster_version()` returns it, and
  `pgraft.peer_stats` has the new columns `oldest_version` and
  `latest_version`. What a version adds is refused before that. A member that
  does not support the cluster's version is refused, and does not start raft
  on a store that has it; both say why in the log. Members of 2.x still
  cannot run together with 3.0 (#118).
- `GET /metrics` on the client port returns the state of raft, the counters of
  `pgraft.stats` and `pgraft.peer_stats`, the size of the store and the
  requests of clients in the Prometheus text format. It answers also without a
  leader, before the member has caught up and while the background worker is
  busy. Names are those of etcd where the meaning is the same.
  `pgraft.client_api_metrics` says who may request it: by default only clients
  that may make other requests, everyone with `public`, and nobody with `off`
  (#114).
- Snapshot files of the key/value store.
  `pgraft.snapshot_export(path)` writes the store of a running node, with
  its revisions, leases and history, to a new file with a versioned header
  and a SHA-256 checksum; writes wait only while the store is copied in
  memory. `pgraft.snapshot_verify(path)` checks a file and shows its
  revision and number of keys. Both need a grant and the privileges of
  `pg_write_server_files` or `pg_read_server_files`. With
  `pgraft.initial_snapshot` set on every member, a new cluster starts from
  such a file, with an ID and a token of its own, so that members of the
  old cluster cannot mix with it. The setting is refused on a node that has
  raft state, and members that started from different files exchange no
  raft messages. Leases are restored and get their full time to live
  again (#116).
- A benchmark, `bench/run.py`. One command starts a three-node cluster on the
  local host and measures the throughput and latency of writes, plain reads and
  consistent reads over SQL and over the client port, for several numbers of
  clients and sizes of values, the time a failover takes, and the time a node
  needs to catch up from a snapshot. It puts the same load on etcd if there is
  one, and writes a table and a JSON file with the hardware and the settings.
  The new page "Benchmarks" describes the method; it has no results yet.
  Performance figures that were never measured are gone from the documentation
  (#113).
- A test that applies random faults to a cluster, several at a time, while
  clients use it over SQL and the client port: partitions, slow and broken
  connections, crashes, frozen workers, leadership transfers and membership
  changes. A checker proves that the recorded history of all operations is
  linearizable. A short run is part of CI; a seed repeats the faults of a run
  (#111).
- Users, roles and permissions for clients of the etcd API, kept in the
  replicated store as in etcd and changed at run time, with the `/v3/auth`
  calls or with SQL functions such as `pgraft.auth_user_add()`,
  `pgraft.auth_role_grant()` and `pgraft.auth_enable()`. A change takes effect
  on every member without a restart, for tokens and running watches too.
  Passwords are stored as salted PBKDF2 hashes. The password and access files
  go on working, next to the users in the store or without them. They need
  cluster version 3. The saved store, snapshots and snapshot files have a new
  section for them, which is empty until the first change, so a cluster
  started from a snapshot file has the users of the file (#121).
- The JSON API of etcd v3 on the client port, for Patroni and other
  programs that use etcd's gRPC gateway: ranges, puts, deletes and
  transactions, leases, watches, the member list, the status and
  authentication, under `/v3`, `/v3beta` and `/v3alpha`. Any member
  accepts every request; a follower passes writes and keepalives on to the
  leader over the peer connections, and answers once the write is applied
  to its own store. Reads are linearizable unless the client asks for a
  serializable one. A write whose outcome is not known is answered with
  etcd's timeout error. After a start a member serves the store only once
  it has caught up with the cluster, and `GET /health` answers 503 until then.
  `pgraft.client_api_access_file` limits clients to reading, or to the keys
  with a prefix, and to the leases granted under it. The leader refuses
  writes from this port while a member that takes part in the cluster has
  not announced that it can apply them. Keys and values may be any bytes; the SQL functions show
  those that are not text as `\x` and hexadecimal digits (#94).
- The etcd API over gRPC, on the same address as the JSON API, for etcd's
  own client libraries: `KV`, `Watch`, `Lease`, `Cluster`, `Maintenance` and
  `Auth` with the calls the JSON API has; the others answer `Unimplemented`.
  Watches and keepalives are streams. TLS, authentication and the access file
  apply as they do to the JSON API, and errors have etcd's codes and
  messages. `pgraft.client_api_max_connections` also limits the gRPC calls in
  progress. The JSON API has got `/v3/auth/status`. The Go library now
  contains `google.golang.org/grpc` and etcd's API module, which make it
  larger, and the packages install the licenses of all modules in it as
  `THIRD-PARTY-LICENSES` (#119).
- pgraft can be the consensus store of an unmodified Patroni, through
  Patroni's `etcd3` backend. The new page "Using pgraft with Patroni" has
  the deployment layout, the configuration of both sides, what happens when
  the store loses its majority, and how the timing settings fit together. A
  test suite runs a pinned Patroni release on a three-node store: bootstrap,
  failover, switchover, a partitioned primary, crashes of store nodes, loss
  of the store's majority and restarts of every Patroni node (#91).
- Leases on the key/value store. `pgraft.lease_grant(ttl)` grants one,
  `pgraft.lease_keepalive(lease_id)` starts its time to live again and
  `pgraft.lease_revoke(lease_id)` ends it. `pgraft.kv_put(key, value,
  lease_id)` and the puts of `pgraft.kv_txn()` attach a key to a lease,
  and a transaction can compare the lease of a key. When a lease expires
  or is revoked its keys are deleted on every node, as one revision. The
  leader measures the time with its own monotonic clock and removes an
  expired lease with a raft entry; a new leader gives every lease its full
  time to live again, and without a majority nothing expires.
  `pgraft.lease_time_to_live(lease_id)` and `pgraft.lease_list()` show the
  leases, which are saved with the store and part of snapshots. While a
  write waits for its outcome, the background worker now goes on applying
  committed entries (#87).
- Watches on the key/value store. Every node keeps a history of the
  recent changes, the same on all of them.
  `pgraft.kv_watch(key, after_revision)`, `pgraft.kv_watch_range()` and
  `pgraft.kv_watch_prefix()` return the changes made after a revision, in
  order, with the value before each. A client that passes the last
  revision it has seen gets exactly what it missed, on any member, also
  after a change of leader, a restart or a snapshot. With `wait_ms` the
  functions wait for the first change. A revision that is no longer kept
  is an error with SQLSTATE `PR001` that names the oldest one available.
  The leader compacts the history on every node when it outgrows
  `pgraft.history_revisions` (default 10000) or
  `pgraft.history_max_bytes` (default 64 MB); `pgraft.kv_compact(revision)`
  does so by hand, and `pgraft.kv_history()` shows what is kept. With
  `pgraft.notify_database` set, a background worker also announces every
  revision with `NOTIFY` on the channel `pgraft_kv` (#92).
- The key/value store can be read and deleted by range.
  `pgraft.kv_range(start_key, end_key)` and
  `pgraft.kv_get_prefix(prefix)` return the keys with their values and
  revisions as rows in byte order, all from one state of the store.
  `max_keys` limits the rows, `start_after` reads the next page and
  `keys_only` leaves out the values; every row reports the number of keys
  in the range, whether more are left and the store revision of the read.
  `at_revision` reads the store as it was at a past revision, as far back
  as its history goes.
  `pgraft.kv_count_range()` and `pgraft.kv_count_prefix()` return only
  the number of keys and the revision.
  `pgraft.kv_delete_prefix(prefix)` deletes every key under a prefix as
  one raft entry and one revision. The deletes and reads of
  `pgraft.kv_txn()` accept ranges as well, with `range_end`, `prefix` or
  `from_key`, and its reads take `limit`, `keys_only` and `count_only`
  (#90).
- Consistent reads of the key/value store. With `consistent => true`,
  `pgraft.kv_get()`, `pgraft.kv_exists()`, `pgraft.kv_list_keys()`,
  `pgraft.kv_get_entry()`, `pgraft.kv_revision()` and the range, prefix
  and count functions return the latest committed state on any member,
  learners included. The node obtains a
  read index from the leader, which a majority of the voting members has
  to confirm, and waits until it has applied the log up to it. If that
  takes longer than `pgraft.write_timeout`, the read fails with an error
  instead of returning a value that may be out of date. Reads without the
  argument are unchanged (#79).
- Keys may have up to 65536 bytes, over SQL and over the client port; the
  limit was 255. The layout of `kv_store.dat` and of snapshots has not
  changed: existing ones are read as before. A key longer than 255 bytes, also
  as the end of a range or a prefix, is refused before it is written to the
  raft log while a member of the cluster has not announced that it supports
  them (#117).
- TAP tests, run with `make tapcheck`, for clusters under failure:
  network partitions in one or both directions, crashes and membership
  changes while clients write, concurrent conditional writes while
  leadership moves, the loss of a majority, damaged raft log files, and
  settings that raft must refuse.
- The key/value store has revisions, conditional writes and
  transactions, with the meaning etcd gives them. The store has a
  revision that starts at 1 and grows by one with every write that
  changes it, and each key has the revision that created it, the revision
  that last changed it and a version counting its changes.
  `pgraft.kv_get_entry(key)` returns a key with these and the store
  revision, and `pgraft.kv_revision()` the store revision.
  `pgraft.kv_put_if(key, value, expected_revision)` and
  `pgraft.kv_delete_if(key, expected_revision)` write only if the key is
  still at the revision the caller read; revision 0 means the key must
  not exist. `pgraft.kv_txn(jsonb)` compares the value, version or
  revisions of some keys and applies one of two lists of puts, deletes
  and reads, as one raft entry that every node applies in one step and
  that produces one revision. All three report which branch was taken and
  the store revision. Revisions are part of `kv_store.dat` and of
  snapshots, so they are the same on every node after a restart and after
  catching up from a snapshot (#86).
- The key/value store has no fixed size. It was a table of 1000 slots in
  shared memory with values of up to 1023 bytes, and a deleted key kept
  its slot. It now lives in dynamic shared memory that grows and shrinks
  with its contents: a value may be as large as fits in a raft entry of
  `pgraft.max_request_bytes`, the store may grow to
  `pgraft.quota_backend_bytes`, and a deleted key no longer counts
  towards it. Both settings existed but did nothing; the leader now applies
  them, and a write beyond either fails with an error.
  `pgraft.kv_list_keys()` returns the keys in byte order,
  `pgraft.kv_get_stats()` and `pgraft.kv_store_status` have a
  `total_bytes` column, and `pgraft.kv_compact()` without a revision does nothing. Snapshots
  and `kv_store.dat` carry the whole store in a new layout. The file is
  no longer rewritten for every write: it is saved at most once a second
  and at shutdown, and after a crash the raft log supplies what it lacks
  (#77).
- `pgraft.write_timeout` (milliseconds, default 10000, settable by any
  role) bounds how long `pgraft.kv_put()`, `pgraft.kv_delete()`,
  `pgraft.add_node()` and `pgraft.remove_node()` wait for their change to
  be committed; `0` waits without limit. `pgraft.add_node()` and
  `pgraft.remove_node()` waited a fixed 30 seconds before. An error that
  ends the wait, such as a cancel request or a statement timeout, names
  the client ID to look up in `pgraft.command_status` (#89).
- `pgraft.transfer_leadership(node_id)` hands leadership to the named
  voting member, and `pgraft.transfer_leadership()` to the reachable
  follower whose log is the most up to date. Run on the leader before
  maintenance, it returns the new leader's ID once that node has taken
  over, so the cluster is not left without a leader for an election
  timeout. A target that is not a voting member or not reachable is
  refused with an error (#80).
- `pgraft.force_new_cluster` recovers a cluster that has lost a majority
  of its members for good. A surviving node started with it removes
  every other member and carries on as a cluster of one, keeping its
  raft log and key/value store, and the others are added back as new
  members. The recovery is refused while another member still answers
  at its peer address, runs once however long the setting stays on, and
  is reported with warnings in the server log. Operations documents the
  procedure and its risks (#82).
- TLS for the peer transport. With `pgraft.cert_file` and
  `pgraft.key_file` set, the peer listener and outgoing peer connections
  use TLS; with `pgraft.client_cert_auth`, a peer must present a
  certificate signed by `pgraft.trusted_ca_file`. A node with TLS and a
  node without it do not connect, and both log why. TLS settings that
  cannot take effect, and an `https://` listen URL without TLS, stop the
  worker at startup. The etcd `pgraft.peer_*` names for these settings
  are honoured too, and none of them is reported as unused any more
  (#76).
- Cumulative statistics. The view `pgraft.stats` counts proposals,
  committed and applied entries, leader changes, elections, snapshots
  sent and received and failed sends to peers, with totals of commit and
  apply time. `pgraft.peer_stats` shows, on the leader, the match index,
  lag and time since last contact of every other member.
  `pgraft.stats_reset()` sets the counters to zero. The counters survive
  a restart of the background worker (#85).
- Non-voting members. `pgraft.add_learner()` adds a member that receives
  the log but does not vote and is not counted towards the quorum, and
  `pgraft.promote_learner()` makes it a voter, refusing until it has
  caught up with the leader. `pgraft.add_node()` refuses a node that is
  a learner. `pgraft.get_nodes()` and
  `pgraft.nodes` gain the columns `role` and `match_index`, the node list
  from `pgraft.get_nodes_from_raft()` gains `role` and `match`, and
  `pgraft.member_list`, `pgraft.member_list_legacy` and
  `pgraft.member_details` report learners. The upgrade drops and
  recreates `pgraft.get_nodes()` and the views `pgraft.cluster_state`,
  `pgraft.cluster_overview`, `pgraft.nodes` and
  `pgraft.member_list_legacy`, so views of your own that depend on them
  have to be dropped first (#81).
- A member's raft ID is taken from its name instead of its position in
  `pgraft.initial_cluster`, so the order of the list no longer matters
  and may differ between nodes. A member written `name:id=URL` has the
  ID given. `pgraft.member_id(name)` returns the ID a name gives, to
  pass to `pgraft.add_node()` or `pgraft.add_learner()`. A cluster
  created by 2.0 keeps the position IDs its members have: each node
  recognizes its raft state at its first start with 3.0, which needs
  the list in its old order once, and stores the members' IDs in
  `pgraft_identity.json`. A node whose list gives it another ID than
  its raft state belongs to refuses to start and names both IDs, and so
  does a list that gives two members the same ID. The SQL functions
  accept any ID from 1 to 2147483647 instead of 1 to 1000, and a cluster
  may have 64 members instead of 10 (#78).
- A client port that serves HTTP and HTTPS from the background worker,
  for programs that are not PostgreSQL sessions. It is opened on the
  addresses in `pgraft.listen_client_urls` and is off by default. It has
  TLS settings of its own (`pgraft.client_api_cert_file`,
  `pgraft.client_api_key_file`), and authenticates clients by certificate
  (`pgraft.client_api_cert_auth`, `pgraft.client_api_trusted_ca_file`) or
  by the names and passwords in `pgraft.client_api_password_file`.
  `pgraft.client_api_max_connections` and
  `pgraft.client_api_request_timeout` limit what clients can take up. An
  address that cannot be bound is reported in the server log and tried
  again, while raft runs without it. The port answers `GET /health`
  (#93).

### Changed

- Building pgraft takes Go 1.26 or later; it was 1.23. The current releases of
  gRPC and of Go's HTTP/2 library need it (#119).
- **An upgrade from 2.x needs all nodes stopped at the same time.** Nodes of
  2.x and 3.0 refuse each other's connections and say so in the log. 2.x
  passes over raft entries it does not know, so its store would silently
  fall behind in a mixed cluster. A `pgraft.data_dir` that 3.0 has used
  cannot go back to 2.x. The operations guide has the procedure (#108).
- A write made before the first leader has given the cluster its ID waits
  for that, for at most `pgraft.write_timeout` (#108).
- Reading keys and values needs a grant. In 2.x every role that could
  connect to the database could read the whole store. `pgraft.kv_get()`,
  `pgraft.kv_exists()` and `pgraft.kv_list_keys()` are no longer granted to
  `PUBLIC`, on a new installation and after the update, and neither are the
  functions new in 3.0 that show entries, ranges, prefixes, counts of keys,
  watches or the keys of a lease. `pgraft.command_status` stays open, but
  shows the key only to a role that may execute `pgraft.kv_get(text)`.
  Functions and views that show the state of the cluster stay open to every
  role. After the upgrade, grant what a role needs, for example
  `GRANT EXECUTE ON FUNCTION pgraft.kv_get(text) TO app_reader`; the SQL
  reference has the statement for a role that reads everything. Grants made
  to a role by name on 2.0 stay in force. PostgreSQL then counts those on
  the three 2.0 functions as part of the extension, so `pg_dump` leaves
  them out: make them again after restoring a dump into a new database
  (#105).
- `pgraft.data_dir` has no default and must be set to an absolute path
  outside the PostgreSQL data directory. The default was `default.etcd`,
  a relative path that resolves inside the data directory, where
  `pg_basebackup` copies one node's raft state to another. Raft now does
  not start, and the server log and the key/value functions say why and
  what to set, when the setting is empty, is a relative path, or names a
  directory inside the data directory; symbolic links and `..` are
  resolved before the comparison. A node that relied on the old default
  is told to move `default.etcd` out of the data directory and to set
  the new path, so it does not start with empty state elsewhere. The
  fallback directories in `/tmp`, used when the setting was empty, are
  gone (#88).
- `pgraft.log_level` sets the lowest level of message that the raft
  layer writes to the server log: `debug`, `info`, `warn` or `error`.
  It covers raft itself, the peer transport and the raft log, whose
  messages `log_min_messages` does not filter, and a change takes effect
  with a reload. The setting existed but did nothing. It now accepts
  only these four values (#84).
- `pgraft.max_log_entries` is the number of raft log entries kept behind
  a snapshot when the log is compacted, which was fixed at 1000. The
  setting existed but did nothing; its default changes from 10000 to
  1000, so the behaviour is the same unless it is set, and its range is
  0 to 1000000. A change takes effect with a reload (#84).
- `pgraft.listen_client_urls` and `pgraft.advertise_client_urls` are
  empty by default instead of `http://localhost:2379`, and now act: the
  first opens the client port, and the second is the address clients are
  told. A configuration that sets `pgraft.listen_client_urls`, which had
  no effect before, opens a port after the upgrade (#84, #93).
- The `pgraft` prefix is reserved for the settings pgraft defines. A
  `pgraft.*` name that is not a setting, a misspelled one for example,
  is an error in `SET` and `ALTER SYSTEM`, and in `postgresql.conf` it
  is discarded with a warning in the server log. It used to be accepted
  silently (#84).

- `"clusterID"` in `pgraft.cluster_info` is an ID of the cluster's own, a
  random number that the first leader gives it and that every member
  reports. It was the value of `pgraft.initial_cluster_token`, and is
  `(hidden)` in 2.1. The new
  function `pgraft.get_cluster_id()` returns it as a `bigint`.
- `pgraft.initial_cluster_token` can be read only by superusers and roles
  with the privileges of `pg_read_all_settings`; 2.1 shows `(hidden)` to
  everyone. `pgraft.cluster_info` fails for ordinary roles until
  `ALTER EXTENSION pgraft UPDATE` has been run.
- `pgraft.initial_cluster_token` has no default and must be set. Raft does
  not start without a token, nor with `etcd-cluster`, the default of 2.x,
  for which 2.1 only logs a warning; the server log says why, and
  PostgreSQL itself runs. A cluster that uses it has to change its token
  before the upgrade to 3.0; the operations guide has the procedure,
  which goes node by node.

### Removed

- The settings that were accepted but never acted on. A server whose
  configuration sets one of them does not start, and the message names
  each one, so remove them from `postgresql.conf` and
  `postgresql.auto.conf` before upgrading; nothing else changes, because
  they had no effect. The configuration reference says what to use
  instead of each (#84). The removed settings are:
    - `pgraft.initial_advertise_peer_urls`
    - `pgraft.listen_metrics_urls`
    - `pgraft.metrics`
    - `pgraft.log_outputs`
    - `pgraft.log_package_levels`
    - `pgraft.max_snapshots`
    - `pgraft.max_wals`
    - `pgraft.auto_compaction_mode`
    - `pgraft.auto_compaction_retention`
    - `pgraft.compaction_batch_limit`
    - `pgraft.batch_size`
    - `pgraft.max_batch_delay`
    - `pgraft.peer_cert_allowed_cn`
    - `pgraft.peer_cert_allowed_hostname`
    - `pgraft.cipher_suites`
    - `pgraft.cors`
    - `pgraft.host_whitelist`

- `pgraft.test()`, `pgraft.set_debug(boolean)`,
  `pgraft.replicate_entry(text)` and `pgraft.record_applied_index(bigint)`.
  The first three needed the raft layer, which only the background worker
  loads, so in a session the first always returned false, the second did
  nothing and the third always failed. Set `pgraft.log_level` to `debug`
  for debug messages, and use `pgraft.kv_put()` to replicate data.
  `pgraft.record_applied_index()` replaced a position the worker keeps
  with any number it was given. Drop views and functions of your own that
  use one of these before `ALTER EXTENSION pgraft UPDATE`, which fails
  while a view depends on one (#101).
- The functions on a separate log in the memory of one node, and the view
  on it. Raft and the key/value store never used that log. It was not
  replicated and was lost at a restart. To replicate data use
  `pgraft.kv_put()`; to watch replication use `pgraft.peer_stats` on the
  leader. Drop views of your own on them before
  `ALTER EXTENSION pgraft UPDATE`, as above. They had no settings, so
  `postgresql.conf` needs no change for this (#106). Removed are:
    - `pgraft.log_append(bigint, text)`
    - `pgraft.log_commit(bigint)`
    - `pgraft.log_apply(bigint)`
    - `pgraft.log_get_entry(bigint)`
    - `pgraft.log_get_stats()`
    - `pgraft.log_get_replication_status()`
    - `pgraft.log_sync_with_leader()`
    - the view `pgraft.log_status`
    - the column `log_data` of `pgraft.get_queue_status()`, which only
      `pgraft.log_append()` filled

### Fixed

- A snapshot of a large store no longer makes the leader step down. Raft
  waited while the raft log was replaced by one that begins with the snapshot,
  and the store was written twice for that. With a few hundred megabytes this
  took longer than the election timeout, on all members at about the same
  time. The new log is now written once and next to raft, which goes on saving
  to the old one until the new one is complete (#126).
- A node can restart when its key/value store, with its history, exceeds
  1 GiB. The raft log took a snapshot of any size but refused to read one
  above that, so raft did not start any more. Such a log can be read now, and
  a record that could not be read back is refused before it replaces the log
  (#124).
- What the reads of one transaction return is limited to 128 MB, `prev_kv` on
  the client port included. A transaction can read a range 128 times, and each
  read was copied in the background worker, so a small request could take many
  times the memory of the store, and a client whose answer passed 1 GB was
  told that the request had timed out. The transaction still takes effect,
  and the error, or for `pgraft.kv_txn()` a warning, says what it did. A range
  over the client port returns at most 512 MB.
- Once the users in the store are enabled, a client certificate with a common
  name that only the password file has no longer lets a client in without the
  password. As documented, the name has to be a user in the store or have a
  line of its own in the access file.
- A put or a delete with `prev_kv` on the client port needs the permission to
  read the keys, as in etcd, also in a transaction. A user of the store whose
  role allowed only writing could get the values it replaced or deleted.
- The client port takes values with many `<`, `>` or `&` up to
  `pgraft.max_request_bytes`, as `pgraft.kv_put()` does. It wrote each of these
  characters with six bytes in the raft entry, so a value of 300 kB could be
  refused as too large (#127).
- More than 100 sessions can write over SQL at the same time. One that found
  the command queue full failed at once; it now waits for its turn, for at
  most `pgraft.write_timeout`, and can be cancelled. The same applies to
  membership changes and leadership transfers. The documentation says that
  what is written over SQL is carried out one command after the other, so
  that more sessions do not write more per second (#128).
- A node whose dynamic shared memory (`/dev/shm`) is full keeps working, and
  comes back after a restart. The lack of memory was raised as an error past
  the code that handles it: the worker failed again and again while it loaded
  the store, no command was accepted, not even a delete, and an entry
  written over the client port could stop all that came after it. A write
  that needs more memory than there is is now refused before it is proposed,
  deletes and compactions always go through, the history is given up when it
  does not fit, and a transaction that was applied is reported as such even if
  its result does not fit. The documentation says how much a node needs and
  how to set it for a container, which has only 64 MB by default (#125).
- A write over SQL no longer waits for the next round of the background
  worker, which began ten times a second and took one command each time.
  A queued command wakes the worker, which carries out all that are waiting,
  and the session is woken when the outcome is known (#122).
- A follower that needs a snapshot of a large store over a slow network can
  catch up. The snapshot was one raft message that had to be written within
  five seconds, and heartbeats waited behind it. It is now sent in chunks,
  with other messages between them, and fails only if there is no progress
  for ten seconds or the connection or the leadership is lost. The follower
  checks a checksum of the whole before it applies anything (#115).
- A node upgraded from 2.x keeps its key/value store. 3.0 could not read
  `kv_store.dat` and raft snapshots of 2.x: without a snapshot it replayed
  the log, and with one it never got its data back. Both are now read and
  converted. 2.x had no revisions, so the first 3.0 leader gives all keys
  one common revision with a raft entry, and every member has the same
  revisions, whatever it read its store from. Each logs the revision, the
  number of keys and a checksum, to compare. Raft entries of 2.x are
  applied with the limits of 2.x (#108).
- `pgraft.get_nodes()` lists up to 64 members; it stopped at 16. A new
  learner is listed as a learner from the start, and
  `pgraft.command_status` shows the node and the client ID of leadership
  transfers (#101).
- `pgraft.add_node()` and `pgraft.add_learner()` refuse an address that is
  neither a host name nor an IP address, such as one with a URL scheme or
  a port (#101).
- `pgraft.election_timeout`, `pgraft.heartbeat_interval` and
  `pgraft.snapshot_count` take effect on a reload. They could be changed
  with a reload before, but were read only when the worker started. The
  worker gives the running raft node the new values and logs each
  change. For a new election timeout or heartbeat interval the raft node
  is replaced inside the worker by one with the same term, vote, log and
  membership; a leader hands leadership to a follower first, and the new
  node grants no vote before the old election timeout has passed (#83).
- `pgraft.tick_interval` sets the length of a raft tick, which was fixed
  at 100 ms. It can be changed with a reload. The election timeout and
  the heartbeat interval must be multiples of it, and the election
  timeout at least ten times the heartbeat interval. Raft does not start
  with settings that break either rule, and a reload that brings such
  settings is refused with a warning and leaves the values in force
  unchanged. The values used to be rounded down to whole ticks, with a
  warning below five times (#83).
- `pgraft.worker_restart_delay` sets how long PostgreSQL waits before it
  restarts the background worker after a failure. The default is 5
  seconds; it was fixed at 60 (#83).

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

[Unreleased]: https://github.com/pgElephant/pgraft/compare/V3_STABLE...HEAD
[3.0]: https://github.com/pgElephant/pgraft/compare/v2.2...V3_STABLE
[2.2]: https://github.com/pgElephant/pgraft/compare/v2.1...v2.2
[2.1]: https://github.com/pgElephant/pgraft/compare/v2.0...v2.1
[2.0]: https://github.com/pgElephant/pgraft/compare/v1.0...v2.0
[1.0]: https://github.com/pgElephant/pgraft/releases/tag/v1.0
