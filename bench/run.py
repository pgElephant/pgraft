#!/usr/bin/env python3
"""Performance benchmark of pgraft, and of etcd under the same load.

Starts a cluster on this host, measures it, stops it, and prints tables.  The
same tables and all results, with the hardware and the settings, are written to
results.txt and results.json.

  bench/run.py                    pgraft, and etcd if there is one
  bench/run.py --clients 1,64     see --help for what can be chosen
  bench/run.py --smoke            a few seconds per part, to test the script

What is measured, and how to read it, is described in
docs/operations/benchmarks.md.

pgraft must already be installed ("make install") in the PostgreSQL that
PG_CONFIG names, which must have pgbench.  Needed as well: Go, for the load
generator, and Python 3.9 or later.  Settings in the environment:

  PG_CONFIG   pg_config of that installation (default: from PATH)
  ETCD        the etcd program (default: from PATH; without one, only pgraft
              is measured)
  WORKDIR     where the servers live (default: next to the results).  It must
              be on the disk to be measured, not in memory.
  BASEPORT    first of the ports used (default 27400, up to BASEPORT+39)
  EXTRA_CONF  file appended to every postgresql.conf, e.g. to load pgraft from
              a non-standard location
"""

import argparse
import json
import os
import platform
import random
import re
import resource
import secrets
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
HOST = '127.0.0.1'
FIRST_KEY = 10000000  # as in loadgen
OPERATIONS = ('write', 'read', 'consistent read')
HTTP_OPERATIONS = {'write': 'put', 'read': 'get', 'consistent read': 'consistent-get'}

# Above these the load generator, not the server, may set the result.
MAX_BUSY = 0.7
MAX_OF_CEILING = 0.5

ENV = {k: v for k, v in os.environ.items() if not k.startswith(('PG', 'ETCD', 'GOMAXPROCS'))}
ENV['LC_ALL'] = 'C'


class Failure(Exception):
    """The benchmark cannot go on, or one part of it has failed."""


def log(text):
    print(time.strftime('%H:%M:%S'), text, file=sys.stderr, flush=True)


def run(*command, env=None):
    command = [str(c) for c in command]
    result = subprocess.run(command, env=env or ENV, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            text=True, check=False)
    if result.returncode != 0:
        raise Failure('%s failed: %s' % (os.path.basename(command[0]), (result.stderr or result.stdout).strip()))
    return result.stdout.strip()


def output_of(*command):
    """What a command prints, or an empty string if it does not work here."""
    try:
        return run(*command)
    except (OSError, Failure):
        return ''


def wait_until(what, condition, seconds=120, interval=0.1):
    deadline = time.monotonic() + seconds
    reason = ''
    while time.monotonic() < deadline:
        try:
            result = condition()
            if result:
                return result
        except (Failure, OSError, ValueError, KeyError) as e:
            reason = ': %s' % e
        time.sleep(interval)
    raise Failure('timed out after %d s waiting for %s%s' % (seconds, what, reason))


# ---------------------------------------------------------------------------
# The two clusters
# ---------------------------------------------------------------------------

class Node:
    def __init__(self, cluster, number):
        self.cluster = cluster
        self.number = number
        self.name = '%s%d' % (cluster.name, number)
        self.data_dir = cluster.workdir / self.name
        self.log_file = cluster.logs / (self.name + '.log')
        self.sql_port = cluster.base_port + number
        self.peer_url = 'http://%s:%d' % (HOST, cluster.base_port + 10 + number)
        self.url = 'http://%s:%d' % (HOST, cluster.base_port + 20 + number)

    def request(self, path, body=None):
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(self.url + path, data=data, headers={'Content-Type': 'application/json'})
        with urllib.request.urlopen(request, timeout=2) as response:
            return response.read().decode()

    def status(self):
        """(member ID, ID of the leader, index committed, index applied)"""
        s = json.loads(self.request('/v3/maintenance/status', {}))
        return (int(s['header']['member_id']), int(s.get('leader', 0)),
                int(s.get('raftIndex', 0)), int(s.get('raftAppliedIndex', 0)))

    def serves(self, index):
        """Whether the node answers reads and has applied the log up to index."""
        return self.status()[3] >= index and json.loads(self.request('/health'))['health'] == 'true'


class PgraftNode(Node):
    def create(self):
        c = self.cluster
        raft_dir = c.workdir / (self.name + '-raft')
        for directory in (self.data_dir, raft_dir):
            shutil.rmtree(directory, ignore_errors=True)
        raft_dir.mkdir(mode=0o700)
        run(c.program('initdb'), '-D', self.data_dir, '-U', 'postgres', '-A', 'trust')
        settings = dict(c.settings)
        settings.update({
            'port': self.sql_port,
            'listen_addresses': HOST,
            'unix_socket_directories': '',
            'pgraft.name': self.name,
            'pgraft.initial_cluster': c.all_peers(),
            'pgraft.initial_cluster_token': c.token,
            'pgraft.listen_peer_urls': self.peer_url,
            'pgraft.listen_client_urls': self.url,
            'pgraft.data_dir': raft_dir,
        })
        conf = ''.join("%s = '%s'\n" % (k, str(v).replace("'", "''")) for k, v in settings.items())
        if os.environ.get('EXTRA_CONF'):
            conf += Path(os.environ['EXTRA_CONF']).read_text(encoding='utf-8')
        with open(self.data_dir / 'postgresql.conf', 'a', encoding='utf-8') as f:
            f.write('\n' + conf)

    def start(self):
        run(self.cluster.program('pg_ctl'), '-D', self.data_dir, '-l', self.log_file, '-W', 'start')

    def _postmaster(self):
        """Its process ID.  A killed server leaves its file behind, and the ID
        may belong to another program by then, so look at the command too."""
        try:
            pid = int((self.data_dir / 'postmaster.pid').read_text(encoding='utf-8').split('\n', 1)[0])
        except (OSError, ValueError):
            return None
        return pid if str(self.data_dir) in output_of('ps', '-ww', '-o', 'args=', '-p', pid) else None

    def stop(self):
        if self._postmaster():
            run(self.cluster.program('pg_ctl'), '-D', self.data_dir, '-m', 'fast', '-w', '-t', '120', 'stop')

    def processes(self):
        """The postmaster and its children, among them the one that runs raft."""
        postmaster = self._postmaster()
        if postmaster is None:
            return []
        pairs = [line.split() for line in run('ps', '-axo', 'pid=,ppid=').splitlines()]
        return [postmaster] + [int(pid) for pid, parent in pairs if int(parent) == postmaster]

    def abort(self):
        if self._postmaster():
            subprocess.run([str(self.cluster.program('pg_ctl')), '-D', str(self.data_dir), '-m', 'immediate',
                            'stop'], env=ENV, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)

    def running(self):
        return self._postmaster() is not None

    def sql(self, statement):
        return run(self.cluster.program('psql'), '-XAtq', '-h', HOST, '-p', self.sql_port, '-U', 'postgres',
                   '-d', 'postgres', '-v', 'ON_ERROR_STOP=1', '-c', statement)

    def snapshots_received(self):
        return int(self.sql('SELECT snapshots_received FROM pgraft.stats'))


class EtcdNode(Node):
    process = None

    def create(self):
        shutil.rmtree(self.data_dir, ignore_errors=True)

    def start(self):
        command = [self.cluster.etcd, '--name', self.name, '--data-dir', str(self.data_dir),
                   '--listen-client-urls', self.url, '--advertise-client-urls', self.url,
                   '--listen-peer-urls', self.peer_url, '--initial-advertise-peer-urls', self.peer_url,
                   '--initial-cluster', self.cluster.all_peers(), '--initial-cluster-state', 'new']
        for name, value in self.cluster.settings.items():
            command += ['--' + name, str(value)]
        with open(self.log_file, 'a', encoding='utf-8') as out:
            self.process = subprocess.Popen(command, env=ENV, stdout=out, stderr=out, start_new_session=True)

    def stop(self):
        if self.process:
            self.process.terminate()
            self.process.wait(timeout=120)
            self.process = None

    def processes(self):
        return [self.process.pid] if self.process else []

    def running(self):
        return self.process is not None and self.process.poll() is None

    def abort(self):
        if self.process:
            self.process.kill()
            self.process.wait()
            self.process = None

    def snapshots_received(self):
        found = re.findall(r'^etcd_network_snapshot_receive_success\S* (\S+)$', self.request('/metrics'), re.M)
        return int(sum(float(n) for n in found))


class Cluster:
    node_class = None

    def __init__(self, bench):
        self.workdir = bench.workdir
        self.logs = bench.logs
        self.base_port = int(os.environ.get('BASEPORT', '27400'))
        self.nodes = [self.node_class(self, n + 1) for n in range(bench.args.nodes)]

    def all_peers(self):
        return ','.join('%s=%s' % (node.name, node.peer_url) for node in self.nodes)

    def start(self):
        for node in self.nodes:
            for port in (node.sql_port, *(int(url.rsplit(':', 1)[1]) for url in (node.peer_url, node.url))):
                with socket.socket() as s:
                    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                    try:
                        s.bind((HOST, port))
                    except OSError as e:
                        raise Failure('port %d is in use; set BASEPORT' % port) from e
        for node in self.nodes:
            node.create()
        for node in self.nodes:
            node.start()
        self.wait_healthy()

    def leader(self):
        """The node that all nodes say leads."""
        states = {node: node.status() for node in self.nodes}
        leaders = {s[1] for s in states.values()}
        if len(leaders) != 1 or leaders == {0}:
            raise Failure('the nodes do not agree on a leader')
        return next(node for node, s in states.items() if s[0] == s[1])

    def wait_healthy(self):
        leader = wait_until('a leader', self.leader)
        index = leader.status()[2]
        for node in self.nodes:
            wait_until('%s to catch up' % node.name, lambda n=node: n.serves(index))
        return wait_until('a leader', self.leader)

    def abort(self):
        for node in self.nodes:
            node.abort()


class PgraftCluster(Cluster):
    name = 'pgraft'
    node_class = PgraftNode

    def __init__(self, bench):
        super().__init__(bench)
        self.bindir = bench.bindir
        self.token = secrets.token_hex(32)
        clients = max(bench.args.clients)
        # Everything else is at its default, fsync included.
        self.settings = {
            'shared_preload_libraries': 'pgraft',
            'max_connections': clients + 20,
            'pgraft.snapshot_count': bench.args.snapshot_count,
            'pgraft.client_api_max_connections': 2 * clients + 200,
        }

    def program(self, name):
        return self.bindir / name

    def start(self):
        super().start()
        for node in self.nodes:
            node.sql('CREATE EXTENSION pgraft')

    def version(self):
        return 'pgraft %s, PostgreSQL %s' % (
            self.nodes[0].sql("SELECT extversion FROM pg_extension WHERE extname = 'pgraft'"),
            self.nodes[0].sql('SHOW server_version'))


class EtcdCluster(Cluster):
    name = 'etcd'
    node_class = EtcdNode

    def __init__(self, bench):
        super().__init__(bench)
        self.etcd = bench.etcd
        # The history etcd keeps is limited as pgraft limits its own by
        # default, and the quota is raised so that it lasts between two
        # compactions, which etcd makes every five minutes.
        self.settings = {
            'snapshot-count': bench.args.snapshot_count,
            'auto-compaction-mode': 'revision',
            'auto-compaction-retention': 10000,
            'quota-backend-bytes': 8 * 1024 ** 3,
        }

    def version(self):
        return run(self.etcd, '--version').splitlines()[0].replace('etcd Version:', 'etcd')


# ---------------------------------------------------------------------------
# The measurements
# ---------------------------------------------------------------------------

def child_cpu():
    usage = resource.getrusage(resource.RUSAGE_CHILDREN)
    return usage.ru_utime + usage.ru_stime


class Bench:
    def __init__(self, args, bindir, etcd, out):
        self.args = args
        self.bindir = bindir
        self.etcd = etcd
        self.out = out
        self.workdir = Path(os.environ.get('WORKDIR') or out / 'data').resolve()
        self.logs = out / 'logs'
        for directory in (self.workdir, self.logs):
            directory.mkdir(parents=True, exist_ok=True)
        self.loadgen_path = self.workdir / 'loadgen'
        self.cluster = None
        self.stubs = {}
        self.load = []
        self.ceilings = {}
        self.failover = {}
        self.catch_up = {}
        self.versions = {}
        self.settings = {}
        self.failures = []

    def build(self):
        run('go', 'build', '-o', self.loadgen_path, HERE / 'loadgen' / 'main.go')

    def loadgen(self, *arguments):
        env = dict(ENV, GOMAXPROCS=str(self.args.generator_threads))
        return json.loads(run(self.loadgen_path, *arguments, env=env))

    def http_load(self, url, operation, size, clients, warmup, duration):
        r = self.loadgen('load', '-url', url, '-op', HTTP_OPERATIONS[operation], '-prefix', 'bench/%d/' % size,
                         '-keys', self.args.keys, '-size', size, '-clients', clients, '-warmup', '%gs' % warmup,
                         '-duration', '%gs' % duration, '-threads', self.args.generator_threads)
        if r['errors']:
            raise Failure('%d requests failed: %s' % (r['errors'], r['first_error']))
        return r

    def fill(self, url, prefix, size, count, keys=None):
        """Write count times, over many connections, key after key."""
        r = self.loadgen('load', '-url', url, '-prefix', prefix, '-keys', keys or self.args.keys, '-size', size,
                         '-clients', 32, '-count', count)
        if r['errors']:
            raise Failure('%d writes failed: %s' % (r['errors'], r['first_error']))

    def sql_load(self, node, statement, size, clients, warmup, duration):
        """Run one statement with pgbench.  A statement that fails ends it."""
        for old in self.workdir.glob('pgbench-log*'):
            old.unlink()
        script = self.workdir / 'pgbench.sql'
        script.write_text('\\set k random(%d, %d)\n%s;\n' % (FIRST_KEY, FIRST_KEY + self.args.keys - 1, statement),
                          encoding='utf-8')
        # The value goes over the connection as a parameter of a prepared
        # statement.  It starts with a letter so that it is not a number.
        value = 'v' + ''.join(random.choices('abcdefghijklmnopqrstuvwxyz0123456789', k=size - 1))
        threads = min(clients, self.args.generator_threads)
        cpu, begin = child_cpu(), time.monotonic()
        # pgbench takes whole seconds.
        run(self.bindir / 'pgbench', '-n', '-M', 'prepared', '-h', HOST, '-p', node.sql_port, '-U', 'postgres',
            '-c', clients, '-j', threads, '-T', int(warmup + duration + 0.999), '-f', script, '-D', 'v=' + value,
            '-l', '--log-prefix', self.workdir / 'pgbench-log', 'postgres')
        busy = (child_cpu() - cpu) / (time.monotonic() - begin) / threads
        r = self.loadgen('pgbench-log', '-warmup', '%gs' % warmup, '-duration', '%gs' % duration,
                         *self.workdir.glob('pgbench-log*'))
        r['busy'] = busy
        return r

    @staticmethod
    def statement(operation, size):
        key = "'bench/%d/' || :k::text" % size
        if operation == 'write':
            # kv_put returns false or NULL for a write that is not confirmed:
            # make that an error, which pgbench notices.
            return 'SELECT 1 / coalesce(pgraft.kv_put(%s, :v)::int, 0)' % key
        if operation == 'read':
            return 'SELECT pgraft.kv_get(%s)' % key
        return 'SELECT pgraft.kv_get(%s, true)' % key

    @staticmethod
    def null_statement(operation, size):
        """What moves the same data to and from the server and does nothing."""
        if operation == 'write':
            return 'SELECT 1 / coalesce((length(:v) > 0 AND :k::int > 0)::int, 0)'
        return "SELECT repeat('x', %d) WHERE :k::int > 0" % size

    def ceiling(self, path, operation, size, clients):
        """The rate the generator reaches when the store has nothing to do."""
        kind = 'write' if operation == 'write' else 'read'
        key = (path, kind, size, clients)
        if key not in self.ceilings:
            duration = max(1, min(3, self.args.duration))
            if path == 'sql':
                r = self.sql_load(self.cluster.leader(), self.null_statement(operation, size), size, clients, 0,
                                  duration)
            else:
                r = self.http_load(self.stub(size), operation, size, clients, 0, duration)
            self.ceilings[key] = r
        return self.ceilings[key]

    def stub(self, size):
        if size not in self.stubs:
            process = subprocess.Popen([str(self.loadgen_path), 'stub', '-size', str(size)], env=ENV,
                                       stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
            self.stubs[size] = (process, process.stdout.readline().strip())
        return self.stubs[size][1]

    def measure_load(self):
        cluster = self.cluster
        paths = [p for p in self.args.paths if p == 'http' or cluster.name == 'pgraft']
        cases = {}
        for size in self.args.sizes:
            self.fill(cluster.leader().url, 'bench/%d/' % size, size, self.args.keys)
        cluster.wait_healthy()
        # The runs of a case are spread over the whole time, so that a
        # disturbance does not hit all of them.
        for number in range(self.args.runs):
            for size in self.args.sizes:
                for path in paths:
                    for operation in OPERATIONS:
                        for clients in self.args.clients:
                            key = (path, operation, size, clients)
                            case = cases.setdefault(key, {'runs': []})
                            log('%s run %d: %s over %s, %d bytes, %d clients'
                                % (cluster.name, number + 1, operation, path, size, clients))
                            try:
                                case['ceiling'] = self.ceiling(*key)['rate']
                                case['runs'].append(self.one_run(*key))
                            except Failure as e:
                                self.failed('%s %s over %s, %d bytes, %d clients: %s'
                                            % (cluster.name, operation, path, size, clients, e))
                                cluster.wait_healthy()
        for (path, operation, size, clients), case in cases.items():
            if case['runs']:
                self.load.append(dict(store=cluster.name, path=path, operation=operation, size=size,
                                      clients=clients, **self.combine(path, case)))

    def one_run(self, path, operation, size, clients):
        leader = self.cluster.leader()
        if path == 'sql':
            r = self.sql_load(leader, self.statement(operation, size), size, clients, self.args.warmup,
                              self.args.duration)
        else:
            r = self.http_load(leader.url, operation, size, clients, self.args.warmup, self.args.duration)
        if self.cluster.leader() is not leader:
            raise Failure('the leader changed during the run')
        return r

    @staticmethod
    def combine(path, case):
        """The median of the runs, and whether the generator held them back."""
        runs = case['runs']
        r = {name: statistics.median(run[name] for run in runs)
             for name in ('rate', 'mean_ms', 'p50_ms', 'p95_ms', 'p99_ms', 'max_ms')}
        r['rate_min'], r['rate_max'] = min(run['rate'] for run in runs), max(run['rate'] for run in runs)
        r['busy'] = max(run.get('busy', 0) for run in runs)
        r['ceiling'] = case['ceiling']
        r['of_ceiling'] = r['rate'] / r['ceiling'] if r['ceiling'] else 0
        # Over SQL the ceiling includes PostgreSQL's own work for a statement,
        # so being close to it says nothing against the generator.
        r['generator_limited'] = r['busy'] > MAX_BUSY or (path == 'http' and r['of_ceiling'] > MAX_OF_CEILING)
        r['runs'] = runs
        return r

    def failed(self, text):
        log('FAILED ' + text)
        self.failures.append(text)

    def measure_failover(self):
        """Kill the leader and time the first write sent after that."""
        times = []
        for number in range(self.args.trials):
            leader = self.cluster.wait_healthy()
            urls = ','.join(node.url for node in self.cluster.nodes if node is not leader)
            answers = []
            probe = subprocess.Popen([str(self.loadgen_path), 'probe', '-urls', urls,
                                      '-interval', '%dms' % self.args.probe_interval],
                                     env=ENV, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

            def collect(lines=probe.stdout, into=answers):
                for line in lines:
                    into.append(tuple(int(n) for n in line.split()))

            reader = threading.Thread(target=collect, daemon=True)
            reader.start()
            try:
                wait_until('writes to succeed', lambda: len(answers) > 10)
                # Not always at the same point of a heartbeat interval.
                time.sleep(random.uniform(0.5, 1))
                processes = leader.processes()
                killed = time.time_ns()
                for pid in processes:
                    try:
                        os.kill(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass

                def recovered():
                    # Answers may arrive in another order than they were sent.
                    return [end for start, end in list(answers) if start > killed]

                wait_until('a write after the failover', recovered, interval=0.02)
                time.sleep(0.2)
                times.append((min(recovered()) - killed) / 1e9)
            finally:
                probe.stdin.close()
                probe.wait()
                reader.join()
            log('%s failover %d: %.3f s' % (self.cluster.name, number + 1, times[-1]))
            wait_until('the killed processes to be gone', lambda n=leader: not n.running())
            leader.start()
        self.cluster.wait_healthy()
        self.failover[self.cluster.name] = times

    def measure_catch_up(self):
        """Time from the start of a node until it serves the current state."""
        a = self.args
        leader = self.cluster.wait_healthy()
        self.fill(leader.url, 'bench/catchup/', a.snapshot_size, a.snapshot_keys, a.snapshot_keys)
        # Enough for the leader to take a snapshot and to drop what the node
        # misses from the log; etcd keeps 5000 entries behind a snapshot,
        # pgraft 1000.
        missed = 2 * a.snapshot_count + 5000
        result = {'restart': [], 'snapshot': [], 'missed_writes': missed}
        for number in range(a.trials):
            for kind in ('restart', 'snapshot'):
                leader = self.cluster.wait_healthy()
                node = next(n for n in self.cluster.nodes if n is not leader)
                node.stop()
                if kind == 'snapshot':
                    self.fill(leader.url, 'bench/catchup/', a.snapshot_size, missed, a.snapshot_keys)
                index = leader.status()[2]
                begin = time.monotonic()
                node.start()
                wait_until('%s to catch up' % node.name, lambda n=node, i=index: n.serves(i), 600, 0.01)
                seconds = time.monotonic() - begin
                time.sleep(2)  # pgraft updates its counters about once a second
                received = node.snapshots_received()
                if (kind == 'snapshot') != (received > 0):
                    raise Failure('%s received %d snapshots in the %s test' % (node.name, received, kind))
                result[kind].append(seconds)
                log('%s %s %d: %.3f s' % (self.cluster.name, kind, number + 1, seconds))
        self.catch_up[self.cluster.name] = result

    def measure(self, cluster):
        self.cluster = cluster
        log('starting %s' % cluster.name)
        cluster.start()
        self.versions[cluster.name] = cluster.version()
        self.settings[cluster.name] = cluster.settings
        if cluster.name == 'pgraft':
            self.settings['assertions'] = cluster.nodes[0].sql('SHOW debug_assertions') == 'on'
        for part, measure in (('load', self.measure_load), ('failover', self.measure_failover),
                              ('catch-up', self.measure_catch_up)):
            if part in self.args.parts:
                try:
                    measure()
                except Failure as e:
                    self.failed('%s %s: %s' % (cluster.name, part, e))
        for node in cluster.nodes:
            node.stop()
        self.cluster = None

    def close(self):
        for process, _ in self.stubs.values():
            process.stdin.close()
            process.wait()
        self.stubs = {}
        if self.cluster:
            self.cluster.abort()


# ---------------------------------------------------------------------------
# The hardware
# ---------------------------------------------------------------------------

def sync_time(directory):
    """Median time in milliseconds to write 4 kB to a file and sync it."""
    name = directory / 'sync-test'
    times = []
    with open(name, 'wb', buffering=0) as f:
        for _ in range(100):
            begin = time.perf_counter()
            f.write(b'x' * 4096)
            if sys.platform == 'darwin':
                # As Go's File.Sync does: fsync() alone does not reach the disk.
                import fcntl  # pylint: disable=import-outside-toplevel
                fcntl.fcntl(f, fcntl.F_FULLFSYNC)
            else:
                os.fsync(f.fileno())
            times.append((time.perf_counter() - begin) * 1000)
    name.unlink()
    return statistics.median(times)


def file_system(directory):
    if sys.platform == 'darwin':
        mount = run('df', '-P', directory).splitlines()[-1].split(None, 5)[5]
        found = re.search(r' on %s \((\w+)' % re.escape(mount), output_of('mount'))
        return found.group(1) if found else 'unknown'
    return output_of('stat', '-f', '-c', '%T', directory) or 'unknown'


def disk(directory):
    """The model of the disk, where the system tells."""
    if sys.platform == 'darwin':
        found = re.search(r'Model:\s*(.+)', output_of('system_profiler', 'SPNVMeDataType'))
        return found.group(1) if found else 'unknown'
    device = output_of('findmnt', '-no', 'SOURCE', '-T', directory).split('[')[0]
    models = [line.strip() for line in output_of('lsblk', '-sno', 'MODEL', device).splitlines() if line.strip()]
    return ', '.join(models) or 'unknown'


def hardware(directory):
    """No host name, user name or path: the file is meant to be published."""
    if sys.platform == 'darwin':
        cpu = output_of('sysctl', '-n', 'machdep.cpu.brand_string')
        memory = int(output_of('sysctl', '-n', 'hw.memsize') or 0)
    else:
        found = re.search(r'^Model name:\s*(.+)$', output_of('lscpu'), re.M)
        cpu = found.group(1) if found else ''
        memory = os.sysconf('SC_PAGE_SIZE') * os.sysconf('SC_PHYS_PAGES')
    return {
        'cpu': cpu or platform.machine(),
        'cpus': os.cpu_count(),
        'memory_gb': round(memory / 1024 ** 3, 1),
        'disk': disk(directory),
        'file_system': file_system(directory),
        'sync_4kb_ms': round(sync_time(directory), 3),
        'system': '%s %s %s' % (platform.system(), platform.release(), platform.machine()),
        'load_average_before': round(os.getloadavg()[0], 2),
    }


def warnings(args, hw, assertions):
    found = []
    if args.smoke:
        found.append('this was a smoke test: the numbers mean nothing')
    if assertions:
        found.append('PostgreSQL was built with assertions, which makes it slower')
    if hw['load_average_before'] > hw['cpus'] / 10:
        found.append('the machine was busy before the benchmark began (load average %(load_average_before)s)' % hw)
    if hw['file_system'] in ('tmpfs', 'ramfs'):
        found.append('the servers wrote to memory, not to a disk')
    if os.environ.get('EXTRA_CONF'):
        found.append('settings were added with EXTRA_CONF, which are not listed here')
    return found


# ---------------------------------------------------------------------------
# The output
# ---------------------------------------------------------------------------

def table(header, rows):
    """A Markdown table that is aligned as text too."""
    rows = [[str(cell) for cell in row] for row in rows]
    widths = [max(len(row[i]) for row in [header] + rows) for i in range(len(header))]
    lines = [header, ['-' * (w - 1) + ':' for w in widths]] + rows
    return ['| ' + ' | '.join(cell.rjust(w) for cell, w in zip(line, widths)) + ' |' for line in lines]


def report(results):
    hw = results['hardware']
    lines = ['Command: `%s`' % results['command'], '',
             'Hardware: %(cpu)s, %(cpus)s CPUs, %(memory_gb)s GB of memory, disk %(disk)s (%(file_system)s), '
             '%(sync_4kb_ms)s ms to write and sync 4 kB; %(system)s' % hw, '']
    for name, version in results['versions'].items():
        settings = ', '.join('%s = %s' % item for item in results['settings'][name].items())
        lines += ['%s; %d nodes; %s' % (version, results['options']['nodes'], settings), '']
    for text in results['warnings']:
        lines += ['WARNING: ' + text, '']
    if results['load']:
        rows = [[r['store'], r['path'], r['operation'], r['size'], r['clients'], '%.0f' % r['rate'],
                 '%.0f-%.0f' % (r['rate_min'], r['rate_max']), '%.2f' % r['p50_ms'], '%.2f' % r['p95_ms'],
                 '%.2f' % r['p99_ms'], '%.0f%%' % (100 * r['busy']),
                 '%.0f%%' % (100 * r['of_ceiling']) + (' (!)' if r['generator_limited'] else '')]
                for r in results['load']]
        lines += table(['store', 'path', 'operation', 'bytes', 'clients', 'per second', 'lowest-highest', 'p50 ms',
                        'p95 ms', 'p99 ms', 'generator busy', 'of its ceiling'], rows) + ['']
        if any(r['generator_limited'] for r in results['load']):
            lines += ['(!) The load generator may have been the limit. Do not use this row.', '']

    def seconds(store, what, times):
        return [store, what, len(times), *('%.2f' % f(times) for f in (min, statistics.median, max))]

    rows = [seconds(store, 'failover', times) for store, times in results['failover_seconds'].items() if times]
    for store, r in results['catch_up_seconds'].items():
        rows += [seconds(store, 'start with nothing missed', r['restart']),
                 seconds(store, 'start and catch up from a snapshot', r['snapshot'])]
    if rows:
        lines += table(['store', 'what', 'trials', 'shortest s', 'median s', 'longest s'], rows) + ['']
    lines += ['FAILED: ' + text for text in results['failures']]
    return '\n'.join(lines).rstrip() + '\n'


def parse_arguments():
    def numbers(text):
        values = [int(n) for n in text.split(',')]
        if min(values) < 1:
            raise ValueError
        return values

    def names(*allowed):
        def parse(text):
            values = text.split(',')
            if not set(values) <= set(allowed):
                raise argparse.ArgumentTypeError('choose from ' + ','.join(allowed))
            return values
        return parse

    cpus = os.cpu_count() or 1
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument('--stores', type=names('pgraft', 'etcd'), default=['pgraft', 'etcd'], help='pgraft,etcd')
    p.add_argument('--parts', type=names('load', 'failover', 'catch-up'), default=['load', 'failover', 'catch-up'],
                   help='load,failover,catch-up')
    p.add_argument('--paths', type=names('sql', 'http'), default=['sql', 'http'], help='sql,http')
    p.add_argument('--nodes', type=int, choices=(3, 5, 7), default=3)
    p.add_argument('--clients', type=numbers, default=[1, 8, 32, 128], help='default 1,8,32,128')
    p.add_argument('--sizes', type=numbers, default=[100, 1000, 10000],
                   help='bytes of a value (default 100,1000,10000; at most 100000)')
    p.add_argument('--keys', type=int, default=1000, help='keys written and read (default 1000)')
    p.add_argument('--duration', type=int, default=10, help='seconds a run is measured (default 10)')
    p.add_argument('--warmup', type=int, default=2, help='seconds before that (default 2)')
    p.add_argument('--runs', type=int, default=3, help='runs of each case; the median counts (default 3)')
    p.add_argument('--trials', type=int, default=5, help='failovers, and catch-ups (default 5)')
    p.add_argument('--probe-interval', type=int, default=20,
                   help='ms between two writes during a failover (default 20)')
    p.add_argument('--snapshot-count', type=int, default=10000,
                   help='applied entries between two snapshots, for both stores (default 10000)')
    p.add_argument('--snapshot-keys', type=int, default=10000, help='keys in the snapshot (default 10000)')
    p.add_argument('--snapshot-size', type=int, default=1000, help='bytes of their values (default 1000)')
    p.add_argument('--generator-threads', type=int, default=max(2, cpus // 4),
                   help='threads of the load generator (default: a quarter of the CPUs, at least 2)')
    p.add_argument('--output', type=Path, help='directory for the results (default: a new one in bench/out)')
    p.add_argument('--smoke', action='store_true', help='very short and small; the numbers mean nothing')
    args = p.parse_args()
    if args.smoke:
        args.clients, args.sizes = [2], [100]
        args.keys = args.snapshot_keys = 100
        args.duration, args.warmup, args.runs, args.trials = 1, 0, 1, 1
        args.snapshot_count, args.snapshot_size = 200, 100
    # pgbench gets the value as an argument, whose length Linux limits.
    if max(args.sizes) > 100000:
        p.error('--sizes: at most 100000')
    for name in ('keys', 'duration', 'runs', 'trials', 'probe_interval', 'snapshot_keys', 'snapshot_size',
                 'generator_threads'):
        if getattr(args, name) < 1:
            p.error('--%s must be at least 1' % name.replace('_', '-'))
    if args.warmup < 0 or args.snapshot_count < 100:
        p.error('--warmup must not be negative, --snapshot-count at least 100')
    return args


def shown_command():
    """The command without the name of the output directory, which is private."""
    words = []
    arguments = iter(sys.argv[1:])
    for word in arguments:
        if word == '--output':
            next(arguments, None)
        elif not word.startswith('--output='):
            words.append(word)
    return ' '.join(['bench/run.py'] + words)


def main():
    args = parse_arguments()
    stores = list(args.stores)
    etcd = shutil.which(os.environ.get('ETCD') or 'etcd')
    if 'etcd' in stores and not etcd:
        if os.environ.get('ETCD'):
            sys.exit('ETCD does not name a program')
        log('there is no etcd in PATH and ETCD is not set: measuring pgraft only')
        stores.remove('etcd')
    if not stores:
        sys.exit('nothing to measure')
    try:
        bindir = Path(run(os.environ.get('PG_CONFIG') or 'pg_config', '--bindir'))
    except (OSError, Failure) as e:
        if 'pgraft' in stores:
            sys.exit('pg_config: %s' % e)
        bindir = None

    out = (args.output or HERE / 'out' / time.strftime('%Y%m%d-%H%M%S')).resolve()
    bench = Bench(args, bindir, etcd, out)
    # SIGTERM stops the servers too.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    try:
        hw = hardware(bench.workdir)
        bench.build()
        for name in stores:
            # What was measured before a failure is reported all the same.
            try:
                bench.measure({'pgraft': PgraftCluster, 'etcd': EtcdCluster}[name](bench))
            except (Failure, OSError, subprocess.SubprocessError) as e:
                bench.failed('%s: %s' % (name, e))
                if bench.cluster:
                    bench.cluster.abort()
    except (Failure, OSError) as e:
        sys.exit('FAILED %s' % e)
    finally:
        bench.close()

    assertions = bench.settings.pop('assertions', False)
    options = {k: v for k, v in vars(args).items() if k != 'output'}
    results = {
        'format': 1,
        'date': time.strftime('%Y-%m-%d'),
        'command': shown_command(),
        'commit': output_of('git', '-C', HERE, 'describe', '--always', '--dirty', '--exclude', '*'),
        'warnings': warnings(args, hw, assertions),
        'hardware': hw,
        'versions': bench.versions,
        'settings': bench.settings,
        'options': options,
        'load': bench.load,
        'failover_seconds': bench.failover,
        'catch_up_seconds': bench.catch_up,
        'failures': bench.failures,
    }
    text = report(results)
    (out / 'results.json').write_text(json.dumps(results, indent=2) + '\n', encoding='utf-8')
    (out / 'results.txt').write_text(text, encoding='utf-8')
    for name in ('pgraft', 'etcd'):
        for directory in bench.workdir.glob(name + '[0-9]*'):
            shutil.rmtree(directory)
    for file in [bench.loadgen_path, *bench.workdir.glob('pgbench*')]:
        file.unlink(missing_ok=True)
    print(text)
    log('written to %s' % out)
    return 1 if bench.failures else 0


if __name__ == '__main__':
    sys.exit(main())
