# etcd API

The [client port](configuration.md#client-port) serves the API of etcd v3
in both of its forms, on the same address: [gRPC](#grpc), which etcd's own
clients speak, and the JSON API that etcd offers through its gRPC gateway,
which programs such as [Patroni](https://patroni.readthedocs.io/) with its
`etcd3` settings use. They can use pgraft's key/value store in place of an
etcd cluster.

The model is etcd 3.5; `GET /version` answers `3.5.0`. Both forms have the
same calls, limits on what a client may do, and errors.

```ini
# on every member
pgraft.listen_client_urls = 'http://10.0.0.1:2379'
pgraft.client_api_password_file = '/etc/pgraft/client_passwords'
```

```bash
# put key "greeting", value "hello"; both are base64
curl -u patroni http://10.0.0.1:2379/v3/kv/put \
    -d '{"key": "Z3JlZXRpbmc=", "value": "aGVsbG8="}'
curl -u patroni http://10.0.0.1:2379/v3/kv/range -d '{"key": "Z3JlZXRpbmc="}'
```

For Patroni, list the client port of every member:

```yaml
etcd3:
  hosts: 10.0.0.1:2379,10.0.0.2:2379,10.0.0.3:2379
  username: patroni
  password: a long random password
```

## Which Member to Ask

Any member accepts every request.

- A write, that is a put, a delete, a transaction or the grant or revoke of
  a lease, goes through raft. A follower passes it on to the leader over the
  peer connections. The member that has the client's request answers once
  the write is applied to its own store, so a client that goes on with the
  same member always sees its own writes.
- A keepalive, and the question how much time a lease has left, are
  answered by the leader and passed on in the same way.
- A read is linearizable by default: the member asks the leader how far the
  raft log is committed, and answers when its store has got that far. With
  `"serializable": true` it answers from its own store at once, which may
  lag behind, and does so without a leader too.
- A member that was just started refuses every request for keys, leases and
  watches, serializable reads too, until its store has reached the point up
  to which the log was committed after the start, and it knows the
  [cluster ID](sql-functions.md#pgraftget_cluster_id). The error has code 14, with which clients
  go to another member. No write is needed for that, but a leader is.

Without a leader, requests that need one are answered with
`etcdserver: no leader` after at most `pgraft.client_api_request_timeout`.
If a write was proposed but its outcome did not become known in that time,
the answer is `etcdserver: request timed out`. As with etcd, the write may
still take effect. A write whose outcome is unknown is not sent again.

### Every Member Has to Support the API

A member whose build of pgraft does not know what a client writes here would
skip it, and its store would no longer be the same as that of the others. (A
node of pgraft 2.x is one, but 3.0 does not connect to it at all.) So the leader
refuses writes from the client port, and grants and revokes of leases, while
a voting member or learner takes part in the cluster without having announced
that it supports them. They are refused with code 14 and
`pgraft: not every member is known to support this API`, and the server log
of the leader names the members. Reads and keepalives go on.

The same goes for keys longer than 255 bytes, the limit of earlier builds: a
write that names one, also as the end of a range, or that comes from a client
limited to such a prefix, is refused with code 14 while a member has not
announced that it supports them. Other writes go on.

A member announces this whenever it connects, whether or not it has a client
port, so a new member may hold up writes for a moment when it connects for the
first time. Each member keeps what it has heard in its raft directory.

A member that has never connected does not hold up writes, so a new member can
be added before its server is started. Make sure that it runs the same version
of pgraft as the others.

## Endpoints

All are `POST` with a JSON body, except where noted. The paths below start
with `/v3`; `/v3beta` and `/v3alpha` are the same.

| Path | Request fields |
|------|----------------|
| `/kv/range` | `key`, `range_end`, `limit`, `revision`, `sort_order`, `sort_target`, `serializable`, `keys_only`, `count_only`, `min_mod_revision`, `max_mod_revision`, `min_create_revision`, `max_create_revision` |
| `/kv/put` | `key`, `value`, `lease`, `prev_kv` |
| `/kv/deleterange` | `key`, `range_end`, `prev_kv` |
| `/kv/txn` | `compare`, `success`, `failure`; see below |
| `/lease/grant` | `TTL`, `ID` |
| `/lease/revoke`, `/kv/lease/revoke` | `ID` |
| `/lease/keepalive` | `ID`; a stream |
| `/lease/timetolive`, `/kv/lease/timetolive` | `ID`, `keys` |
| `/lease/leases`, `/kv/lease/leases` | none |
| `/watch` | `create_request`, `cancel_request`, `progress_request`; a stream |
| `/cluster/member/list` | `linearizable` |
| `/maintenance/status` | none |
| `/auth/authenticate` | `name`, `password` |
| `/auth/status` | none; `enabled` says whether clients can log in, as users of a password file or of the store, and `authRevision` how often the users and roles in the store have changed. The member answers from what it knows |
| `/auth/enable`, `/auth/disable` | none |
| `/auth/user/add` | `name`, `password`, `options` with `no_password` |
| `/auth/user/get`, `/auth/user/delete` | `name` |
| `/auth/user/list` | none |
| `/auth/user/changepw` | `name`, `password` |
| `/auth/user/grant` | `user`, `role` |
| `/auth/user/revoke` | `name`, `role` |
| `/auth/role/add` | `name` |
| `/auth/role/get`, `/auth/role/delete` | `role` |
| `/auth/role/list` | none |
| `/auth/role/grant` | `name`, `perm` with `permType` (`READ`, `WRITE` or `READWRITE`), `key` and `range_end` |
| `/auth/role/revoke` | `role`, `key`, `range_end` |
| `GET /version` (no prefix) | |
| `GET /health` (no prefix) | `?serializable=true` |
| `GET /metrics` (no prefix) | see [Prometheus Metrics](../operations/monitoring.md#prometheus-metrics) |

Other endpoints of etcd, such as those for compaction, members, snapshots
and alarms, do not exist and answer with status 404. pgraft
has [SQL functions](sql-functions.md) for compaction and membership.

As in etcd's gateway, field names may be written `range_end` or `rangeEnd`,
64-bit numbers may be numbers or strings and are strings in answers,
enumerations may be names or numbers, keys and values are base64, and a
field with its default value is left out of an answer. Fields that are not
known are ignored.

A comparison in a transaction has `key`, `range_end`, `target` (`VERSION`,
`CREATE`, `MOD`, `VALUE` or `LEASE`), `result` (`EQUAL`, `NOT_EQUAL`,
`GREATER` or `LESS`) and the member that goes with the target. An operation
is one of `request_range`, `request_put`, `request_delete_range` and
`request_txn`.

A watch has `key`, `range_end`, `start_revision`, `filters`, `prev_kv`,
`progress_notify` and `watch_id`. `fragment` is accepted and has no effect. A
body may hold several messages one after the other, each answered in turn.

### Errors

An error has the form of etcd 3.5,

```json
{"error": "etcdserver: permission denied", "code": 7, "message": "etcdserver: permission denied"}
```

with etcd's text and gRPC code wherever etcd has an error for the case, and
the HTTP status that goes with the code. The text about a request that
cannot be read, such as one that is not valid JSON, differs from etcd's.
Errors that only pgraft has start with `pgraft:`. In a stream that has begun the error is a message of the
stream, `{"error": {"grpc_code": ..., "http_code": ..., "message": ...}}`.

## gRPC

A client library of etcd needs nothing but the URLs of the members, and the
name and password if clients have to authenticate:

```go
client, err := clientv3.New(clientv3.Config{
    Endpoints: []string{"http://10.0.0.1:2379", "http://10.0.0.2:2379", "http://10.0.0.3:2379"},
    Username:  "app",
    Password:  "a long random password",
})
```

| Service | Calls |
|---------|-------|
| `KV` | `Range`, `Put`, `DeleteRange`, `Txn` |
| `Watch` | `Watch` |
| `Lease` | `LeaseGrant`, `LeaseRevoke`, `LeaseKeepAlive`, `LeaseTimeToLive`, `LeaseLeases` |
| `Cluster` | `MemberList` |
| `Maintenance` | `Status` |
| `Auth` | all of them |

They do what the endpoints of the JSON API do, of which this page tells
more. The other calls of these services, among them `Compact`, `Alarm`,
`Snapshot` and those that change members, answer `Unimplemented`. Locks and
elections work as far as the client library makes them from the calls above,
as that of Go does in its package `concurrency`; etcd's `Lock` and
`Election` services are not there.

The protocol is recognised on each connection. On an `https://` URL the
client asks for HTTP/2 in the TLS handshake (ALPN `h2`); one that offers
HTTP/1.1 as well gets that, and with it the JSON API. On an `http://` URL a
gRPC client begins with HTTP/2 at once. The JSON API is served over HTTP/1.1
only.

- A client authenticates with a certificate, or with the metadata `token`,
  as etcd's clients do, or `authorization`, which may hold a token or, after
  `Basic`, a name and password. A connection is closed if it sends more than
  64 kB before its client is authenticated, so one that wants to send large
  messages should use a token.
- With the metadata `hasleader: true` (`clientv3.WithRequireLeader`) a call
  is refused with `etcdserver: no leader` while the member knows none, and a
  stream ends with that error after about three seconds without one.
- The errors have the codes and messages of etcd, which its clients turn
  into the errors of `rpctypes`. A message that is too large gets the code
  `ResourceExhausted`.
- Requests must not be compressed.
- Limits on connections and time are described under
  [Client Port](configuration.md#client-port).

## Authentication

Clients authenticate as described under
[Client Authentication](configuration.md#client-authentication).
`/auth/authenticate` exchanges a name and password for a token, which the
client sends in the `Authorization` header, bare as etcd's clients do, or
after `Bearer`. `/auth/authenticate` and `GET /version` are the only
requests that need no authentication, and `GET /metrics` if
`pgraft.client_api_metrics` is `public`. TLS covers every request on an
`https://` URL.

Users, roles and permissions work as in etcd: `/auth/enable` turns them on
and needs a user `root` with the role `root`, and only a user with that role
manages them. They can be combined with a password file, and with
[a file](configuration.md#limiting-what-a-client-may-do) that limits a client
to reading, or to the keys with a prefix.
[Users and Roles in the Store](configuration.md#users-and-roles-in-the-store)
has the rules, and what to do if nobody can log in any more.

A put or a delete with `prev_kv`, also in a transaction, returns values that
were there before. As in etcd it needs the permission to read the keys as well
as the one to write them.

```bash
api=http://127.0.0.1:2379/v3/auth
curl $api/user/add -d '{"name": "root", "password": "secret"}'
curl $api/user/grant -d '{"user": "root", "role": "root"}'
curl $api/role/add -d '{"name": "app"}'
# read and write every key from "app/" on and before "app0"
curl $api/role/grant -d '{"name": "app", "perm":
    {"permType": "READWRITE", "key": "YXBwLw==", "range_end": "YXBwMA=="}}'
curl $api/enable -d '{}'
curl -u root:secret $api/user/list -d '{}'
```

## Differences from etcd

- `etcdctl` commands that need a call that is not there fail. One of them is
  `etcdctl endpoint health`, which asks for alarms; use `GET /health`.
- `GET /health` needs the same authentication as other requests. It also
  answers 503 while a member that was just started has not caught up.
- `GET /metrics` needs authentication too, unless
  `pgraft.client_api_metrics` is `public`, and has only some of etcd's
  metrics.
- If clients have to authenticate, a request without a password or token
  is refused with status 401 and code 16. etcd answers it with
  `etcdserver: user name is empty` and code 3. Tokens are valid for one hour
  and on every member.
- A key, the end of a range in a write and the prefix of a client have at
  most 65536 bytes. A key longer than 255 bytes is refused while a member
  [does not support it](#every-member-has-to-support-the-api).
- `ignore_value` and `ignore_lease` of a put, and a range at a `revision`
  inside a transaction, are refused with code 12.
- Transactions may be nested 8 deep. The 128 operations of a transaction
  are counted for each branch, as in etcd.
- The body of `/auth/authenticate` may have at most 16 kB.
- A request may be as large as `pgraft.max_request_bytes` allows for the
  raft entry it becomes. Keys and values that are not UTF-8 text take a
  third more room in it.
- The ranges and `prev_kv` of one write or transaction return at most 128 MB
  together, and a range on its own at most 512 MB, with less than 100 bytes for
  each key counted in. A larger answer is refused with code 8
  (`ResourceExhausted`). A write has then been carried out all the same, and
  the message says so and gives its revision; if nothing was changed it says
  that. Read large ranges in parts, with `limit`.
- Every transaction goes through raft, also one that only reads.
- A lease ID must be positive, and an ID that pgraft chooses is random. A
  new leader gives every lease its full time to live again, as in etcd.
- A user whose roles limit it can use a lease only if it may write every key
  attached to it. It may grant one if it may write any key at all, and
  `/lease/leases` lists for it only leases that have keys.
- A password must not be empty.
- A client that is limited to a prefix can use only leases granted to a
  client with the same or a longer prefix; see
  [Limiting What a Client May Do](configuration.md#limiting-what-a-client-may-do).
- The history that watches and reads at a revision use is bounded by
  `pgraft.history_revisions` and `pgraft.history_max_bytes`; clients cannot
  compact it. A member that runs out of shared memory drops its own history
  and logs a warning. A watch from an earlier revision is then canceled with
  `compact_revision`, as after a compaction in etcd. A watch from the
  current revision is accepted, since that is what a client asks for that has
  just read the store. It gets the puts of that revision, without
  `prev_kv` and in the order of the keys, but not its deletes, which are no
  longer known. The client's own read, if it was made at that revision, has
  them already.
- A watch that the server refuses for a lack of permission, or because its
  range is empty, is answered with `created` and `canceled` in one message,
  with a `cancel_reason`, as in etcd.
- `cluster_id` is the number that `pgraft.get_cluster_id()` returns, the same
  on every member. The answers of a member that was just started, to
  requests for the member list or the status, do not have it until the
  member has caught up.
- `member_id` and the `ID` in the member list are pgraft's member IDs. The
  member list shows the client URLs that each member has announced, from
  `pgraft.advertise_client_urls`; those of a member that has not yet run
  with a client port are missing.
- `dbSize` and `dbSizeInUse` in the status are both the size of the store's
  keys and values with their headers. A member that is not a leader reports
  the leader it knows, and there is no `storageVersion`.

Keys and values written here can be read with the SQL functions and the
other way round. The two number revisions alike. Through SQL, keys are text;
see [SQL Functions](sql-functions.md) for how other bytes are shown.
