# Benchmarks

`bench/run.py` in the source tree measures pgraft on your own hardware, and
etcd under the same load.

## Results

!!! warning "Not measured yet"
    There are no results for pgraft 3.0 yet. This section will hold the tables
    the benchmark prints, with the hardware, the settings and the command that
    repeats them.

## Running It

pgraft must be [installed](../development/building.md) in a PostgreSQL that has
`pgbench`. Go, which building pgraft needs too, and Python 3.9 or later are
needed as well.

```bash
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config ETCD=/path/to/etcd bench/run.py
```

This one command starts a cluster of three nodes on this host, measures it, stops
it, and does the same with etcd. Without `ETCD` it takes the `etcd` in
`PATH`, and measures only pgraft if there is none.

For numbers worth keeping:

- Use a PostgreSQL built with optimization and without assertions, as packages
  are.
- Run nothing else on the machine. The benchmark warns if it was busy at the
  start.
- Have the data on the disk you want to measure. It is in `bench/out` unless
  `WORKDIR` names another directory. `/tmp` is often in memory.

| Option | Default | Meaning |
|--------|---------|---------|
| `--clients` | `1,8,32,128` | Clients at a time |
| `--sizes` | `100,1000,10000` | Bytes of a value |
| `--keys` | `1000` | Keys that are written and read |
| `--duration`, `--warmup` | `10`, `2` | Seconds a run is measured, and seconds before that |
| `--runs` | `3` | Runs of each case |
| `--trials` | `5` | Failovers, and catch-ups |
| `--nodes` | `3` | Nodes of each cluster |
| `--parts` | `load,failover,catch-up` | What to measure |
| `--stores` | `pgraft,etcd` | Which stores to measure |

`--help` lists the others and the environment variables. `--smoke` runs every
part for a moment to see whether the script works; its numbers mean nothing.

The tables are printed and written to `results.txt` in a new directory in
`bench/out`. `results.json` there has everything: the hardware, the
versions, the settings and options, the command, and each single run. Neither
contains the name of the host or of the user.

## What Is Measured

### Throughput and Latency

| Operation | Over SQL | Over the client port, and etcd |
|-----------|----------|--------------------------------|
| write | `pgraft.kv_put(key, value)` | `/v3/kv/put` |
| read | `pgraft.kv_get(key)` | `/v3/kv/range` with `"serializable": true` |
| consistent read | `pgraft.kv_get(key, true)` | `/v3/kv/range` |

- Every client has a connection of its own, and sends its next request when it
  has the answer to the last one. The latency is that of the store under as
  many requests as there are clients, not under a given rate of requests.
- Each request takes a random key. All keys are written before the
  measurement. Values are random letters and digits.
- All requests go to the leader. Other members answer reads as well, which is
  not measured.
- A case is run several times, spread over the whole benchmark. The table has the
  median of the runs for the rate and for each percentile (50th, 95th and
  99th), and the lowest and highest rate.
- A request that fails, or a write that is not confirmed, makes the run fail,
  and so does a change of leader. Failures are listed under the tables.

### Failover

The leader's processes are killed with `SIGKILL`. Throughout, writes are sent to
each of the other nodes every 20 ms (`--probe-interval`), whether or not earlier
ones were answered. The time is the one from the kill to the answer to the
first successful write that was sent after it, so it is what a client sees and not only
the election. The interval between the writes limits its precision.

This is the failure of a process. The operating system closes the connections of
a killed process, which it does not do when a host or a network fails.

### Catch-Up from a Snapshot

A follower is stopped, and more writes are made than the leader keeps in its log
(two times `--snapshot-count`, plus 5000), to `--snapshot-keys` keys with values of
`--snapshot-size` bytes. The time is the one from the start of the follower's
server until it serves reads and has applied everything that was committed before the
start. The benchmark checks that the follower did receive a snapshot.

A start with nothing missed is measured in the same way. The difference is what
the snapshot costs.

## The Load Generator

SQL clients are `pgbench` with prepared statements. HTTP clients are
`bench/loadgen`, a Go program that sends exactly the same requests to pgraft
and to etcd. Both keep the time of every single request, and the percentiles are
computed from all of them by the same code.

The table shows for every row that the generator was not what limited the
result:

- **generator busy** is the CPU time the generator used, as a share of what its
  threads could have used. The highest of the runs counts.
- **of its ceiling** compares the rate with the one the same generator reached,
  with the same number of clients and size of values, when there was nothing to
  do. Over HTTP it then talks to a server that answers from memory.
  Over SQL it runs a statement that moves the same data and does not touch
  pgraft.

A row is marked `(!)` if the generator was busy for more than 70%, or if a rate
over HTTP is more than half of the ceiling. Do not use such a row; give the
generator more threads with `--generator-threads`. A SQL rate near
its ceiling is not marked: the ceiling includes PostgreSQL's own work for a
statement, so it means that pgraft adds little to that.

## Settings, and What the Comparison Means

Both stores run on the same disk with syncing on, without TLS or
authentication, and take snapshots after the same number of entries. The history
etcd keeps is limited to 10000 revisions, the default of
`pgraft.history_revisions`. Everything else is at its default, and the
output lists every setting that is not.

- All nodes and the load generator share one host. They compete for the
  CPU and the disk, and there is no network between them. Expect other numbers
  from a cluster on hosts of its own.
- etcd is measured through its JSON API, because that is what pgraft offers.
  etcd translates each such request for its gRPC server. Clients that speak
  gRPC avoid that step, so the results say nothing about etcd with such
  clients.
