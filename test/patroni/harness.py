"""What the scenarios work with: the store, Patroni's nodes and the clients.

Nothing here calls into Patroni.  It is started as its own program with a
configuration file, and asked through its REST API and patronictl.
"""

import base64
import http.client
import json
import os
import re
import secrets
import shutil
import signal
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

import psutil
import psycopg

HOST = '127.0.0.1'
SUPERUSER = {'username': 'postgres', 'password': 'example-superuser'}
REPLICATOR = {'username': 'replicator', 'password': 'example-replicator'}
STORE_USER = {'username': 'patroni', 'password': 'example-store'}

# Settings of the environment must reach neither PostgreSQL nor Patroni, which
# lets PATRONI_* override its configuration file.
ENV = {k: v for k, v in os.environ.items() if not k.startswith(('PG', 'PATRONI_', 'ETCD'))}
ENV['LC_ALL'] = 'C'

# The shortest time to live Patroni allows, and what fits into it:
# loop_wait + 2 * retry_timeout <= ttl.
TTL = 20
LOOP_WAIT = 3
RETRY_TIMEOUT = 8


class Failure(Exception):
    """Something is not as it has to be."""


# What a request to a server that is down, or on its way there, may end in.
NO_ANSWER = (Failure, OSError, http.client.HTTPException, psycopg.Error, ValueError)


def log(text):
    print(time.strftime('%H:%M:%S'), text, flush=True)


def check(condition, text):
    if not condition:
        raise Failure(text)
    log('  ok  ' + text)


def wait_until(what, condition, seconds=90, interval=0.25):
    """Return what the condition returns once that is true.

    A Failure or an error of a connection in the condition means "not yet".
    """
    deadline = time.monotonic() + seconds
    reason = ''
    while True:
        try:
            result = condition()
            if result:
                return result
        except NO_ANSWER as e:
            reason = ': %s' % e
        if time.monotonic() >= deadline:
            raise Failure('timed out after %d s waiting for %s%s' % (seconds, what, reason))
        time.sleep(interval)


def holds_for(what, seconds, condition):
    """Fail if the condition is false at any time."""
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if not condition():
            raise Failure('not true for %d s: %s' % (seconds, what))
        time.sleep(0.1)
    log('  ok  ' + what)


def run(*command):
    result = subprocess.run(command, env=ENV, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            text=True, timeout=180, check=False)
    if result.returncode != 0:
        raise Failure('%s failed: %s%s' % (' '.join(command), result.stdout, result.stderr))
    return result.stdout


def kill_tree(process):
    """SIGKILL a process and all that it started, as if the host had failed."""
    try:
        family = [process] + process.children(recursive=True)
    except psutil.NoSuchProcess:
        return
    for p in family:
        try:
            p.kill()
        except psutil.NoSuchProcess:
            pass
    psutil.wait_procs(family, timeout=30)


def postmaster_of(data_dir):
    """The server that runs on a data directory, or None.

    The process ID in a file that a killed server has left behind may belong
    to another program by now, so look at where the process works.
    """
    try:
        with open(os.path.join(data_dir, 'postmaster.pid'), encoding='utf-8') as f:
            process = psutil.Process(int(f.readline()))
        if os.path.realpath(process.cwd()) == os.path.realpath(data_dir):
            return process
    except (OSError, ValueError, psutil.Error):
        pass
    return None


def write_file(path, text, mode=0o644):
    with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode), 'w', encoding='utf-8') as f:
        f.write(text)


class Settings:
    def __init__(self):
        self.workdir = os.environ['WORKDIR']
        self.base_port = int(os.environ['BASEPORT'])
        self.venv = os.environ['VENV']
        self.dcs = os.environ['DCS']
        self.etcd = os.environ['ETCD']
        self.extra_conf = os.environ.get('EXTRA_CONF')
        self.bindir = run(os.environ['PG_CONFIG'], '--bindir').strip()
        self.certs = os.path.join(self.workdir, 'certs')
        self.token = secrets.token_hex(32)

    def path(self, *names):
        return os.path.join(self.workdir, *names)

    def program(self, name):
        return os.path.join(self.bindir, name)

    def make_certificates(self):
        """An authority and one certificate, which every store node uses."""
        shutil.rmtree(self.certs, ignore_errors=True)
        os.mkdir(self.certs)
        config = os.path.join(self.certs, 'openssl.cnf')
        write_file(config, '''[req]
distinguished_name = dn
prompt = no
[dn]
CN = store test
[v3_ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash
[v3_store]
basicConstraints = CA:FALSE
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth,clientAuth
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
subjectAltName = IP:127.0.0.1
''')

        def file(name):
            return os.path.join(self.certs, name)

        run('openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-config', config,
            '-extensions', 'v3_ca', '-subj', '/CN=store test ca', '-keyout', file('ca.key'), '-out', file('ca.crt'))
        run('openssl', 'req', '-new', '-newkey', 'rsa:2048', '-nodes', '-config', config,
            '-subj', '/CN=store', '-keyout', file('store.key'), '-out', file('store.csr'))
        run('openssl', 'x509', '-req', '-days', '2', '-in', file('store.csr'), '-CA', file('ca.crt'),
            '-CAkey', file('ca.key'), '-CAcreateserial', '-extfile', config, '-extensions', 'v3_store',
            '-out', file('store.crt'))
        os.chmod(file('store.key'), 0o600)


class StoreNode:
    """One member of the store that Patroni uses as its DCS."""

    def __init__(self, settings, number):
        self.settings = settings
        self.number = number
        self.name = 'store%d' % number
        self.client_port = settings.base_port + 20 + number
        self.url = 'https://%s:%d' % (HOST, self.client_port)
        self.data_dir = settings.path(self.name)
        self.log_file = settings.path(self.name + '.log')
        self._tls = ssl.create_default_context(cafile=os.path.join(settings.certs, 'ca.crt'))

    def peer_url(self, number=None):
        return 'http://%s:%d' % (HOST, self.settings.base_port + 10 + (number or self.number))

    def all_peers(self):
        return ','.join('store%d=%s' % (n, self.peer_url(n)) for n in (1, 2, 3))

    def request(self, path, body=None, timeout=5):
        credentials = '%(username)s:%(password)s' % STORE_USER
        headers = {'Content-Type': 'application/json'}
        if self.settings.dcs == 'pgraft':
            headers['Authorization'] = 'Basic ' + base64.b64encode(credentials.encode()).decode()
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(self.url + path, data=data, headers=headers)
        with urllib.request.urlopen(request, timeout=timeout, context=self._tls) as response:
            return json.load(response)

    def answers(self):
        return bool(self.request('/version', timeout=2))

    def status(self):
        """(whether it leads, the raft index it has applied, the one committed)"""
        s = self.request('/v3/maintenance/status', {})
        leader = int(s.get('leader', 0))
        if leader == 0:
            raise Failure('%s knows no leader' % self.name)
        return (leader == int(s['header']['member_id']), int(s.get('raftAppliedIndex', 0)), int(s['raftIndex']))


class PgraftNode(StoreNode):

    def create(self):
        s = self.settings
        raft_dir = s.path(self.name + '-raft')
        for directory in (self.data_dir, raft_dir):
            shutil.rmtree(directory, ignore_errors=True)
        os.mkdir(raft_dir, 0o700)
        password_file = s.path(self.name + '-passwords')
        write_file(password_file, '%(username)s:%(password)s\n' % STORE_USER, 0o600)
        # Patroni must get by with the keys of its own namespace.
        access_file = s.path(self.name + '-access')
        write_file(access_file, '%(username)s:full:/service/\n' % STORE_USER, 0o600)
        run(s.program('initdb'), '-D', self.data_dir, '-U', 'postgres', '--no-sync', '-A', 'trust')
        conf = f'''
port = {s.base_port + self.number}
listen_addresses = '{HOST}'
unix_socket_directories = ''
max_connections = 20
fsync = off
shared_preload_libraries = 'pgraft'
pgraft.name = '{self.name}'
pgraft.initial_cluster = '{self.all_peers()}'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = '{s.token}'
pgraft.listen_peer_urls = '{self.peer_url()}'
pgraft.data_dir = '{raft_dir}'
pgraft.worker_restart_delay = 1
pgraft.listen_client_urls = '{self.url}'
pgraft.client_api_cert_file = '{s.certs}/store.crt'
pgraft.client_api_key_file = '{s.certs}/store.key'
pgraft.client_api_password_file = '{password_file}'
pgraft.client_api_access_file = '{access_file}'
'''
        if s.extra_conf:
            with open(s.extra_conf, encoding='utf-8') as f:
                conf += f.read()
        with open(os.path.join(self.data_dir, 'postgresql.conf'), 'a', encoding='utf-8') as f:
            f.write(conf)

    def start(self):
        run(self.settings.program('pg_ctl'), '-D', self.data_dir, '-l', self.log_file, '-w', '-t', '60', 'start')

    def crash(self):
        process = postmaster_of(self.data_dir)
        if process:
            kill_tree(process)


class EtcdNode(StoreNode):
    process = None

    def create(self):
        shutil.rmtree(self.data_dir, ignore_errors=True)

    def start(self):
        s = self.settings
        with open(self.log_file, 'a', encoding='utf-8') as out:
            self.process = psutil.Popen([
                s.etcd, '--name', self.name, '--data-dir', self.data_dir,
                '--listen-client-urls', self.url, '--advertise-client-urls', self.url,
                '--cert-file', os.path.join(s.certs, 'store.crt'), '--key-file', os.path.join(s.certs, 'store.key'),
                '--listen-peer-urls', self.peer_url(), '--initial-advertise-peer-urls', self.peer_url(),
                '--initial-cluster', self.all_peers(), '--initial-cluster-token', 'patroni-test',
                '--initial-cluster-state', 'new'], env=ENV, stdout=out, stderr=out, start_new_session=True)

    def crash(self):
        if self.process:
            kill_tree(self.process)
            self.process.wait()
            self.process = None


class Store:
    def __init__(self, settings):
        node = {'pgraft': PgraftNode, 'etcd': EtcdNode}[settings.dcs]
        self.nodes = [node(settings, n) for n in (1, 2, 3)]

    def start(self):
        for node in self.nodes:
            node.create()
        for node in self.nodes:
            node.start()
        self.wait_healthy()

    def wait_healthy(self):
        """All nodes agree on a leader and have applied what it had committed."""
        def healthy():
            states = [node.status() for node in self.nodes]
            return len([s for s in states if s[0]]) == 1 and states
        committed = max(s[2] for s in wait_until('the store to be healthy', healthy))
        wait_until('the store to catch up', lambda: all(node.status()[1] >= committed for node in self.nodes))
        # A pgraft node that was just started serves no keys before this.
        wait_until('the store to serve keys', lambda: all(node.request('/health', timeout=2)['health'] == 'true'
                                                          for node in self.nodes))

    def leader(self, nodes=None):
        def find():
            for node in nodes or self.nodes:
                if node.status()[0]:
                    return node
            return None
        return wait_until('the store to have a leader', find)

    def stop(self):
        for node in self.nodes:
            node.crash()


class PatroniNode:
    """A Patroni and the PostgreSQL server it manages."""

    def __init__(self, cluster, number):
        self.cluster = cluster
        self.settings = cluster.settings
        self.name = '%s%d' % (cluster.scope, number)
        self.process = None
        self.data_dir = self.settings.path(self.name)
        self.config = self.settings.path(self.name + '.yml')
        self.log_file = self.settings.path(self.name + '.log')
        base = cluster.base_port
        self.port = base + number
        self.rest_port = base + 10 + number
        self.public_port = self.port
        self.public_rest_port = self.rest_port
        self.links = []
        stores = cluster.store.nodes
        self.dcs = {'protocol': 'https', 'cacert': os.path.join(self.settings.certs, 'ca.crt'), **STORE_USER}
        if cluster.proxy is None:
            # One address is enough: Patroni learns the others from the member
            # list.
            self.dcs['hosts'] = ['%s:%d' % (HOST, stores[number - 1].client_port)]
        else:
            self.public_port += 20
            self.public_rest_port += 20
            self._link('postgres', self.public_port, self.port)
            self._link('rest', self.public_rest_port, self.rest_port)
            # Each node has its own way to each store node.  use_proxies keeps
            # Patroni from replacing these addresses by those in the member
            # list, which would lead around the proxy.
            self.dcs['hosts'] = []
            self.dcs['use_proxies'] = True
            for store in stores:
                port = base + 40 + 10 * number + store.number
                self._link(store.name, port, store.client_port)
                self.dcs['hosts'].append('%s:%d' % (HOST, port))

    def _link(self, what, port, target):
        name = '%s %s' % (self.name, what)
        self.cluster.proxy.add(name, port, target)
        self.links.append(name)

    def create(self):
        shutil.rmtree(self.data_dir, ignore_errors=True)
        config = {
            'scope': self.cluster.scope,
            'namespace': '/service/',
            'name': self.name,
            'log': {'level': 'INFO'},
            'restapi': {
                'listen': '%s:%d' % (HOST, self.rest_port),
                'connect_address': '%s:%d' % (HOST, self.public_rest_port)},
            'etcd3': self.dcs,
            'bootstrap': {
                'dcs': {
                    'ttl': TTL,
                    'loop_wait': LOOP_WAIT,
                    'retry_timeout': RETRY_TIMEOUT,
                    'maximum_lag_on_failover': 1048576,
                    'synchronous_mode': self.cluster.synchronous,
                    'synchronous_mode_strict': self.cluster.synchronous,
                    'postgresql': {
                        'use_pg_rewind': True,
                        'use_slots': True,
                        'parameters': {'max_connections': 50, 'fsync': 'off', 'wal_keep_size': '128MB'}}},
                'initdb': [{'encoding': 'UTF8'}, 'data-checksums']},
            'postgresql': {
                'listen': '%s:%d' % (HOST, self.port),
                'connect_address': '%s:%d' % (HOST, self.public_port),
                'data_dir': self.data_dir,
                'bin_dir': self.settings.bindir,
                'pgpass': self.settings.path(self.name + '.pgpass'),
                'authentication': {'superuser': SUPERUSER, 'replication': REPLICATOR},
                'parameters': {'unix_socket_directories': ''},
                'pg_hba': [
                    'host all all 127.0.0.1/32 scram-sha-256',
                    'host replication %s 127.0.0.1/32 scram-sha-256' % REPLICATOR['username']]},
        }
        # Every JSON document is a YAML document too.
        write_file(self.config, json.dumps(config, indent=2), 0o600)

    def start(self):
        with open(self.log_file, 'a', encoding='utf-8') as out:
            self.process = psutil.Popen([os.path.join(self.settings.venv, 'bin', 'patroni'), self.config],
                                        env=ENV, stdout=out, stderr=out, start_new_session=True)

    def running(self):
        return self.process is not None and self.process.poll() is None

    def terminate(self):
        """Stop it as a service manager does; PostgreSQL is stopped with it."""
        self.process.terminate()
        try:
            self.process.wait(60)
        except (subprocess.TimeoutExpired, psutil.TimeoutExpired):
            raise Failure('%s did not stop within 60 s' % self.name) from None
        self.process = None
        if postmaster_of(self.data_dir):
            raise Failure('%s left its PostgreSQL running' % self.name)

    def crash(self):
        """Kill Patroni first, so that it cannot react, and then PostgreSQL."""
        postmaster = postmaster_of(self.data_dir)
        if self.process:
            kill_tree(self.process)
            self.process.wait()
            self.process = None
        postmaster = postmaster_of(self.data_dir) or postmaster
        if postmaster:
            kill_tree(postmaster)

    def rest(self, path):
        with urllib.request.urlopen('http://%s:%d%s' % (HOST, self.rest_port, path), timeout=5) as response:
            return json.load(response)

    def last_seen(self):
        """When Patroni last had a view of the store it could use."""
        try:
            return self.rest('/patroni').get('dcs_last_seen', 0)
        except urllib.error.HTTPError as e:
            return json.load(e).get('dcs_last_seen', 0)

    def connect(self):
        """A connection of a client on the node itself, past any proxy."""
        return psycopg.connect(host=HOST, port=self.port, user=SUPERUSER['username'],
                               password=SUPERUSER['password'], dbname='postgres', connect_timeout=5, autocommit=True)

    def sql(self, query, *args):
        with self.connect() as conn:
            return conn.execute(query, args).fetchall()

    def is_primary(self):
        return not self.sql('SELECT pg_is_in_recovery()')[0][0]

    def refuses_writes(self):
        """In recovery, or not running at all."""
        try:
            return not self.is_primary()
        except psycopg.Error:
            return True

    def log_count(self, pattern):
        with open(self.log_file, encoding='utf-8', errors='replace') as f:
            return len(re.findall(pattern, f.read()))


class Ack:
    """A write that a server has acknowledged."""

    def __init__(self, node, number, timeline, start, end):
        self.node = node
        self.number = number
        self.timeline = timeline
        self.start = start
        self.end = end


# A primary knows the timeline it writes to from the name of its WAL file.
TIMELINE = "('x' || substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8))::bit(32)::int"


class Clients:
    """One client on every node that writes all the time.

    Each writes to the server of its own node, whatever its role, so what is
    recorded shows which servers accepted writes, and when.
    """

    def __init__(self, nodes):
        self.nodes = nodes
        self.acks = []
        self.refused = {node.name: 0 for node in nodes}
        self._lock = threading.Lock()
        self._stop = threading.Event()
        self._connections = {}
        self._threads = [threading.Thread(target=self._write, args=(node,), daemon=True) for node in nodes]

    def start(self):
        for t in self._threads:
            t.start()

    def stop(self):
        self._stop.set()
        if not any(t.is_alive() for t in self._threads):
            return  # also if the cluster never came up and none was started
        deadline = time.monotonic() + 5
        for t in self._threads:
            t.join(max(0, deadline - time.monotonic()))
        for t, node in zip(self._threads, self.nodes):
            conn = self._connections.get(node.name)
            if t.is_alive() and conn:
                # It waits for a standby.  The warning that follows keeps the
                # write from being counted.
                conn.cancel()
            t.join(10)

    def _write(self, node):
        number = 0
        conn = None
        notices = []
        while not self._stop.wait(0.1):
            number += 1
            try:
                if conn is None or conn.closed:
                    conn = node.connect()
                    conn.add_notice_handler(lambda notice: notices.append(notice.message_primary))
                    self._connections[node.name] = conn
                notices.clear()
                start = time.monotonic()
                timeline = conn.execute(
                    'INSERT INTO ledger (node, number) VALUES (%s, %s) RETURNING ' + TIMELINE,
                    (node.name, number)).fetchone()[0]
                end = time.monotonic()
                # A commit that did not wait for its standby comes with a
                # warning, and nothing was promised.
                with self._lock:
                    if notices:
                        self.refused[node.name] += 1
                    else:
                        self.acks.append(Ack(node.name, number, timeline, start, end))
            except (psycopg.Error, OSError):
                with self._lock:
                    self.refused[node.name] += 1
                if conn is not None and not conn.closed and conn.broken:
                    conn.close()
        if conn is not None:
            conn.close()

    def snapshot(self):
        with self._lock:
            return list(self.acks), dict(self.refused)

    def wait_for_write(self, node, since=None, seconds=60):
        """Wait until a write that began after "since" is acknowledged."""
        since = time.monotonic() if since is None else since
        return wait_until('%s to accept a write' % node.name, lambda: next(
            (a for a in self.snapshot()[0] if a.node == node.name and a.start > since), None), seconds)

    def check_single_primary(self):
        """No two servers took writes at the same time.

        Every promotion starts a new timeline.  So a timeline belongs to one
        server, and once a write on a timeline has been acknowledged none may
        begin on an older one.
        """
        acks = self.snapshot()[0]
        owner, first_end, last_start = {}, {}, {}
        for a in acks:
            if owner.setdefault(a.timeline, a.node) != a.node:
                raise Failure('%s and %s both wrote to timeline %d' % (owner[a.timeline], a.node, a.timeline))
            first_end[a.timeline] = min(first_end.get(a.timeline, a.end), a.end)
            last_start[a.timeline] = max(last_start.get(a.timeline, a.start), a.start)
        for old in owner:
            for new in owner:
                if old < new and last_start[old] > first_end[new]:
                    raise Failure('%s accepted a write on timeline %d %.1f s after %s had on timeline %d' % (
                        owner[old], old, last_start[old] - first_end[new], owner[new], new))
        log('  ok  never two writable primaries (%d writes, timelines %s)' % (
            len(acks), ', '.join('%d: %s' % t for t in sorted(owner.items()))))

    def check_kept(self, primary, acks, what):
        """Every one of these writes is still there."""
        rows = set(primary.sql('SELECT node, number FROM ledger'))
        lost = [a for a in acks if (a.node, a.number) not in rows]
        check(not lost, '%s: none of %d acknowledged writes is lost%s' % (what, len(acks), ''.join(
            '; %s/%d on timeline %d' % (a.node, a.number, a.timeline) for a in lost[:5])))


class PatroniCluster:
    def __init__(self, settings, store, scope, base_port, synchronous, proxy=None):
        self.settings = settings
        self.store = store
        self.scope = scope
        self.base_port = base_port
        self.synchronous = synchronous
        self.proxy = proxy
        self.nodes = [PatroniNode(self, n) for n in (1, 2, 3)]
        self.clients = Clients(self.nodes)
        self.ctl_config = settings.path(scope + '-ctl.yml')

    def others(self, *nodes):
        return [n for n in self.nodes if n not in nodes]

    def isolate(self, node):
        """Cut a node off from the store and from what others send to it.

        What it sends to PostgreSQL or Patroni on the others goes through the
        same ports as what they send to each other, so that stays possible.
        It does not help the node: only the store can tell it to stay primary.
        """
        self.proxy.cut(node.links)

    def heal(self, node):
        self.proxy.heal(node.links)

    def bootstrap(self):
        # patronictl starts anew each time and so has no member list yet.  It
        # needs every address, or it waits for a store node that is down.
        dcs = {**self.nodes[0].dcs, 'hosts': ['%s:%d' % (HOST, s.client_port) for s in self.store.nodes]}
        write_file(self.ctl_config, json.dumps(
            {'scope': self.scope, 'namespace': '/service/', 'etcd3': dcs}, indent=2), 0o600)
        for node in self.nodes:
            node.create()
        for node in self.nodes:
            node.start()
        primary = self.wait_healthy(180)
        with primary.connect() as conn:
            conn.execute('CREATE TABLE ledger (node text, number bigint, PRIMARY KEY (node, number))')
        self.clients.start()
        self.clients.wait_for_write(primary)
        return primary

    def stop(self):
        self.clients.stop()
        for node in self.nodes:
            node.crash()

    def primary(self):
        """The only primary there is, found by asking the servers."""
        primaries = [n for n in self.nodes if not n.refuses_writes()]
        if len(primaries) != 1:
            raise Failure('primaries: %s' % ([n.name for n in primaries] or 'none'))
        return primaries[0]

    def _healthy(self):
        """The primary, if servers, Patroni and replication all agree."""
        primary = self.primary()
        timeline = primary.sql('SELECT ' + TIMELINE)[0][0]
        for node in self.nodes:
            if not node.running():
                raise Failure('the Patroni of %s is not running' % node.name)
            view = {m['name']: m for m in node.rest('/cluster')['members']}
            if set(view) != {n.name for n in self.nodes}:
                raise Failure('%s knows the members %s' % (node.name, sorted(view)))
            for name, member in view.items():
                leads = member['role'] == 'leader'
                if leads != (name == primary.name):
                    raise Failure('%s says that %s is %s' % (node.name, name, member['role']))
                if member['state'] != ('running' if leads else 'streaming') or member.get('timeline') != timeline:
                    raise Failure('%s says that %s is %s on timeline %s, not %d' % (
                        node.name, name, member['state'], member.get('timeline'), timeline))
            if self.synchronous and not any(m['role'] == 'sync_standby' for m in view.values()):
                raise Failure('there is no synchronous standby')
        for node in self.others(primary):
            received = node.sql("SELECT received_tli FROM pg_stat_wal_receiver WHERE status = 'streaming'")
            if received != [(timeline,)]:
                raise Failure('%s streams from timeline %s, not %d' % (node.name, received, timeline))
        return primary

    def wait_healthy(self, seconds=120):
        """Wait for one primary with two replicas that stream from it."""
        return wait_until('the cluster to be healthy', self._healthy, seconds)

    def timeline(self, primary):
        return primary.sql('SELECT ' + TIMELINE)[0][0]

    def wait_replicated(self, primary):
        """Wait until the replicas have all that the primary has now."""
        lsn = primary.sql('SELECT pg_current_wal_lsn()::text')[0][0]
        for node in self.others(primary):
            wait_until('%s to replay up to %s' % (node.name, lsn), lambda node=node: node.sql(
                'SELECT pg_last_wal_replay_lsn() >= %s::pg_lsn', lsn)[0][0])

    def wait_seen(self, nodes):
        """Wait until these have each had a view of the store again.

        The time is in whole seconds, hence more than one of them.
        """
        now = time.time() + 1
        for node in nodes:
            wait_until('%s to have a view of the store' % node.name, lambda node=node: node.last_seen() > now)

    def check_same_data(self, primary):
        """The replicas have the rows of the primary, none more and none less."""
        self.wait_replicated(primary)
        # The clients go on, so compare what is older than the present.
        upto = {name: max([a.number for a in self.clients.snapshot()[0] if a.node == name], default=0)
                for name in [n.name for n in self.nodes]}
        self.wait_replicated(primary)

        def rows(node):
            return {(n, i) for n, i in node.sql('SELECT node, number FROM ledger') if i <= upto[n]}

        expected = rows(primary)
        for node in self.others(primary):
            check(rows(node) == expected, '%s has the same %d rows as %s' % (node.name, len(expected), primary.name))

    def patronictl(self, *args):
        return run(os.path.join(self.settings.venv, 'bin', 'patronictl'), '-c', self.ctl_config, *args)


def print_state(cluster):
    """For a failure: what everybody says about the cluster."""
    for node in cluster.store.nodes:
        try:
            log('  %s: leads, applied, committed = %s' % (node.name, node.status()))
        except NO_ANSWER as e:
            log('  %s: %s' % (node.name, e))
    for node in cluster.nodes:
        try:
            log('  %s: primary = %s, patroni = %s' % (node.name, not node.refuses_writes(), node.rest('/cluster')))
        except NO_ANSWER as e:
            log('  %s: %s' % (node.name, e))
    sys.stdout.flush()


def stop_on_signal():
    """Let the finally blocks run when the suite is told to stop."""
    def handler(signum, _frame):
        raise SystemExit(128 + signum)
    signal.signal(signal.SIGTERM, handler)
    signal.signal(signal.SIGHUP, handler)
