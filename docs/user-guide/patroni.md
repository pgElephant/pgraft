# Using pgraft with Patroni

[Patroni](https://patroni.readthedocs.io/) keeps a PostgreSQL cluster with
one primary running, and needs a consensus store for its leader lock and the
state of the cluster. pgraft can be that store. Its client port answers the
calls of [etcd's v3 JSON gateway](etcd-api.md) that Patroni's `etcd3` backend makes, so
Patroni is used as it is released: there is no plugin to install and nothing
to patch.

The test suite is written for Patroni 5.0.0.

## Deployment Layout

Run pgraft in **PostgreSQL instances of its own**, not in the ones that
Patroni manages:

```mermaid
flowchart TB
    subgraph H1["Host 1"]
        P1["Patroni + PostgreSQL<br/>port 5432"]
        S1["pgraft store<br/>port 5433"]
    end
    subgraph H2["Host 2"]
        P2["Patroni + PostgreSQL<br/>port 5432"]
        S2["pgraft store<br/>port 5433"]
    end
    subgraph H3["Host 3"]
        P3["Patroni + PostgreSQL<br/>port 5432"]
        S3["pgraft store<br/>port 5433"]
    end
    S1 <-->|raft| S2
    S2 <-->|raft| S3
    S1 <-->|raft| S3
    P1 -->|etcd v3 JSON| S1
    P2 -->|etcd v3 JSON| S2
    P3 -->|etcd v3 JSON| S3
```

Patroni stops, restarts, rewinds and rebuilds the servers it manages. A
store inside one of them would go down with it, just when Patroni needs the
store to decide who may be the primary. When Patroni rebuilds a replica, it
replaces the whole data directory. The store also has to be there before the
first managed server exists, because Patroni asks it who may run `initdb`.

- Use three store instances, or five. One on each database host is enough
  for a small installation. Apart from the database hosts they are not
  affected by the load on those, or by their maintenance.
- Put them in different failure domains. The store works as long as a
  majority of its instances can reach each other.
- The data of a Patroni cluster is small, but the store needs reliable
  storage for `pgraft.data_dir`, because every change is written to the raft
  log. Avoid sharing a busy disk with the databases.
- Do not put the store instances under the control of Patroni, and do not
  configure streaming replication between them. pgraft replicates the store.
- Several Patroni clusters can share one store if their `scope` or
  `namespace` differs.

## The Store

Create an ordinary PostgreSQL instance on each host, for example with
`initdb -D /var/lib/pgraft-store/data`, and add to its `postgresql.conf`:

```ini
port = 5433
shared_preload_libraries = 'pgraft'

pgraft.name = 'store1'
pgraft.initial_cluster = 'store1=https://10.0.0.1:2380,store2=https://10.0.0.2:2380,store3=https://10.0.0.3:2380'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'REPLACE-WITH-RANDOM-TOKEN'  # openssl rand -hex 32; the same on every node
pgraft.listen_peer_urls = 'https://10.0.0.1:2380'
pgraft.data_dir = '/var/lib/pgraft-store/raft'

# TLS between the store instances
pgraft.cert_file = '/etc/pgraft/tls/store1.crt'
pgraft.key_file = '/etc/pgraft/tls/store1.key'
pgraft.trusted_ca_file = '/etc/pgraft/tls/ca.crt'
pgraft.client_cert_auth = on

# The port for Patroni
pgraft.listen_client_urls = 'https://10.0.0.1:2379'
pgraft.advertise_client_urls = 'https://10.0.0.1:2379'
pgraft.client_api_cert_file = '/etc/pgraft/tls/store1.crt'
pgraft.client_api_key_file = '/etc/pgraft/tls/store1.key'
pgraft.client_api_password_file = '/etc/pgraft/client_passwords'
pgraft.client_api_access_file = '/etc/pgraft/client_access'
```

`pgraft.name`, the addresses and the certificate differ on each host. The
rest is the same everywhere.

- **Token.** Raft does not start without `pgraft.initial_cluster_token`.
  Generate one value with `openssl rand -hex 32` and use it on all store
  instances. Patroni does not need it.
- **Addresses.** Patroni asks the store for its members and then uses the
  URLs in `pgraft.advertise_client_urls`, whatever its own configuration
  lists. They must be reachable from every Patroni host, and the
  certificates must name them: each needs its host name or IP address as a
  subject alternative name.
- **Users.** The password file has a line `name:password` for each client.
  The access file
  [limits what a client may do](configuration.md#limiting-what-a-client-may-do);
  a line for Patroni with the default namespace is

    ```text
    patroni:full:/service/
    ```

    Both files must not be accessible to others.

    Users can be kept in the store instead, and then changed without a
    restart; see
    [Users and Roles in the Store](configuration.md#users-and-roles-in-the-store).

- **Certificates instead of a password.** Set
  `pgraft.client_api_trusted_ca_file` and `pgraft.client_api_cert_auth = on`,
  leave out the password file, and give Patroni `cert` and `key` below. The
  name in the access file is then the common name of the certificate.

See the [Configuration Reference](configuration.md) for each setting. Start
the three instances and check that each is healthy. An instance answers with
status 503 until it has caught up with the others, and serves Patroni from
then on:

```bash
curl --cacert /etc/pgraft/tls/ca.crt -u patroni https://10.0.0.1:2379/health
```

`CREATE EXTENSION pgraft` in a store instance is not needed for Patroni. It
gives you the SQL functions and views to look into the store.

## Patroni

Install Patroni with its `etcd3` extra, and name the store instances in the
`etcd3` section of its configuration:

```yaml
scope: main
namespace: /service/
name: db1

etcd3:
  hosts:
    - 10.0.0.1:2379
    - 10.0.0.2:2379
    - 10.0.0.3:2379
  protocol: https
  cacert: /etc/patroni/tls/ca.crt
  username: patroni
  password: example-password
  # With pgraft.client_api_cert_auth, in place of the user name:
  # cert: /etc/patroni/tls/db1.crt
  # key: /etc/patroni/tls/db1.key

restapi:
  listen: 10.0.0.1:8008
  connect_address: 10.0.0.1:8008

bootstrap:
  dcs:
    ttl: 30
    loop_wait: 10
    retry_timeout: 10
    maximum_lag_on_failover: 1048576
    postgresql:
      use_pg_rewind: true
  initdb:
    - encoding: UTF8
    - data-checksums

postgresql:
  listen: 10.0.0.1:5432
  connect_address: 10.0.0.1:5432
  data_dir: /var/lib/postgresql/main
  bin_dir: /usr/lib/postgresql/18/bin
  authentication:
    superuser:
      username: postgres
      password: example-password
    replication:
      username: replicator
      password: example-password
  pg_hba:
    - local all all peer
    - host all all 127.0.0.1/32 scram-sha-256
    - host all all 10.0.0.0/24 scram-sha-256
    - host replication replicator 10.0.0.0/24 scram-sha-256
```

Use the section `etcd3`, not `etcd`: the latter speaks etcd's v2 API, which
pgraft does not serve. The managed servers do not load pgraft.

List all store instances in `hosts`. Patroni needs one that answers to
start, and learns the others from it. `patronictl` uses the same
configuration.

## How the Primary Is Protected

The primary holds the leader key, which is attached to a lease in the store,
and renews the lease in every round of its loop. If it cannot, it gives up
and restarts PostgreSQL read-only before the lease can have run out. The
others can take the key only after the lease has run out, by a
transaction that succeeds for one of them.

pgraft's part is that a lease never ends early for a client that kept it
alive, that two transactions cannot both create the key, and that a store
instance without a majority confirms neither. Like with every store, this
relies on Patroni being able to act: use Patroni's
[watchdog support](https://patroni.readthedocs.io/en/latest/watchdog.html)
against a host that hangs and later goes on.

Which writes survive a failover is decided by PostgreSQL's replication, not
by the store. With asynchronous replication, the default, the last writes of
a failed primary can be lost. Set `synchronous_mode`, and
`synchronous_mode_strict` if the primary must rather block than run without a
standby.

## When the Store Is Not Available

**One of three store instances is down.** Patroni turns to another one. If
it was the raft leader, the store elects a new one first, which takes about
one to three election timeouts. The primary stays the primary. A new raft
leader does not know when a lease was last renewed and starts each one from
the beginning, so a failover that is waiting for a lease to run out at that
moment takes longer, by up to `ttl`.

**The majority is lost.** The store can confirm nothing any more, and
Patroni does what it does when etcd is unavailable:

- The primary cannot renew its lease. After `retry_timeout` it demotes
  itself, and the cluster is **read-only**. No other server is promoted.
- Leases do not run out, because this takes a majority as well.
- Patroni keeps running and keeps trying.
- When the majority is back, one server becomes the primary without manual
  steps.

Patroni's `failsafe_mode`, which is off by default, changes the first point:
the primary goes on without the store for as long as it reaches **every**
other member through Patroni's REST API.

If the majority cannot be brought back, restore the store first; see
[Recovering from the Loss of a Majority](../operations/index.md#recovering-from-the-loss-of-a-majority).

**The primary is cut off from the store.** It demotes itself as above. The
others still reach the store and elect a new primary once the lease has run
out. When the network is back, the old primary becomes a replica.

## Timing

Three settings of Patroni have to fit together, and with pgraft's
`pgraft.election_timeout`:

| Setting | Default | Meaning |
|---|---|---|
| `ttl` | 30 s | how long the leader key outlives the last renewal; at least 20 s |
| `loop_wait` | 10 s | time between two rounds of Patroni's loop |
| `retry_timeout` | 10 s | how long Patroni keeps trying to reach the store or PostgreSQL before it gives up |
| `pgraft.election_timeout` | 1000 ms | how long the store waits for its leader before it elects another |

- **`loop_wait + 2 * retry_timeout <= ttl`.** Patroni requires this and
  adjusts values that break it. It makes sure that the primary has given up
  before its key can run out.
- **`retry_timeout` at least ten times `pgraft.election_timeout`.** An
  ordinary change of the raft leader must not cost the primary its role.
  Patroni divides `retry_timeout` among the store instances, so with three of
  them and 10 s it waits 3.3 s for an answer from each, and an election
  should be over within that time. The defaults of both satisfy this.
- **`pgraft.election_timeout` at least ten times
  `pgraft.heartbeat_interval`**, and long enough for the network between the
  store instances, as for every pgraft cluster. If you raise it for a slow
  network, raise `retry_timeout` and `ttl` with it: 3000 ms go with
  `retry_timeout: 30`, `loop_wait: 10` and `ttl: 70`.

After a crash of the primary's host, a new primary is there after about
`ttl` and an election among the replicas. A shorter `ttl` makes this faster,
and makes it more likely that a short disturbance causes a failover. If the
host also carried the raft leader, add up to another `ttl`.

`pgraft.client_api_request_timeout` need not be changed for this. Patroni
gives up on a request by itself.

## Maintenance

- Restart the store instances one at a time, and wait until `/health` of each
  reports `true` before the next.
- Changes to the password file, the access file and the certificates take
  effect when a store instance is restarted.
- A store instance is replaced like any member of a pgraft cluster; see
  [Cluster Operations](cluster-operations.md). Bring Patroni's `hosts` up to
  date as well.
- To see what Patroni has stored, in a store instance with the extension
  created:

    ```sql
    SELECT key, value FROM pgraft.kv_get_prefix('/service/main/');
    ```

    Do not change these keys by hand; use `patronictl`.
