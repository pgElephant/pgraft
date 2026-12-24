"""The scenarios.  run.sh starts this and describes the settings."""

import json
import sys
import time
import traceback

from harness import (LOOP_WAIT, RETRY_TIMEOUT, TTL, Failure, PatroniCluster, Settings, Store, check, holds_for, log,
                     print_state, stop_on_signal, wait_until)
from proxy import Proxy

# When the primary is gone, its lock lasts for up to TTL, and a new leader of
# the store may start that again.  The rest is for the election among the
# replicas, the promotion and a slow machine.
FAILOVER = 2 * TTL + 30


def check_history(cluster, primary, what):
    """What has to be true after every scenario on the synchronous cluster."""
    cluster.clients.check_single_primary()
    # With synchronous_mode_strict no write is acknowledged that is not on
    # the standby that may take over.
    cluster.clients.check_kept(primary, cluster.clients.snapshot()[0], what)
    cluster.check_same_data(primary)


def bootstrap(cluster):
    primary = cluster.bootstrap()
    check(cluster.timeline(primary) == 1, 'the cluster is on its first timeline')
    identifiers = {n.sql('SELECT system_identifier FROM pg_control_system()')[0][0] for n in cluster.nodes}
    check(len(identifiers) == 1, 'all servers come from one initdb')
    # patronictl reads the store itself, and asks for the latest state.
    members = json.loads(cluster.patronictl('list', '--format', 'json'))
    check(sorted(m['Member'] for m in members) == [n.name for n in cluster.nodes], 'patronictl lists every node')
    check([m['Member'] for m in members if m['Role'] == 'Leader'] == [primary.name], 'and one leader')


def failover(cluster):
    old = cluster.wait_healthy()
    timeline = cluster.timeline(old)
    log('killing %s, the primary' % old.name)
    old.crash()
    new = wait_until('a new primary', cluster.primary, FAILOVER)
    cluster.clients.wait_for_write(new)
    check(new is not old and cluster.timeline(new) == timeline + 1, '%s was promoted, and only once' % new.name)

    log('starting %s again' % old.name)
    old.start()
    check(cluster.wait_healthy(180) is new, '%s is a replica of %s' % (old.name, new.name))
    check(cluster.timeline(new) == timeline + 1, 'its return promoted nobody')
    check_history(cluster, new, 'failover')


def switch(cluster):
    """Move the primary with patronictl, and return the new one."""
    old = cluster.wait_healthy()
    timeline = cluster.timeline(old)
    view = old.rest('/cluster')['members']
    target = next(m['name'] for m in view if m['role'] == 'sync_standby')
    log('switching from %s to %s' % (old.name, target))
    cluster.patronictl('switchover', cluster.scope, '--leader', old.name, '--candidate', target, '--force')
    new = cluster.wait_healthy()
    cluster.clients.wait_for_write(new)
    check(new.name == target and cluster.timeline(new) == timeline + 1, '%s is the primary now' % target)
    return new


def switchover(cluster):
    check_history(cluster, switch(cluster), 'switchover')


def store_restarts(cluster):
    primary = cluster.wait_healthy()
    timeline = cluster.timeline(primary)
    refused = cluster.clients.snapshot()[1][primary.name]
    canceled = {n.name: n.log_count('Watch request canceled') for n in cluster.nodes}
    store = cluster.store

    def undisturbed(what):
        check(cluster.wait_healthy() is primary and cluster.timeline(primary) == timeline,
              '%s: %s is still the primary, on the same timeline' % (what, primary.name))
        cluster.clients.wait_for_write(primary)
        check(cluster.clients.snapshot()[1][primary.name] == refused, '%s: it has refused no write' % what)

    def crash(node):
        log('killing %s' % node.name)
        node.crash()
        # Those that used the node have to find another one.
        cluster.wait_seen(cluster.nodes)

    for node in store.nodes:
        crash(node)
        undisturbed('%s down' % node.name)
        node.start()
        store.wait_healthy()
        undisturbed('%s back' % node.name)

    leader = store.leader()
    crash(leader)
    check(store.leader([n for n in store.nodes if n is not leader]) is not leader, 'the store has a new leader')
    undisturbed('the leader of the store down')
    leader.start()
    store.wait_healthy()
    undisturbed('the leader of the store back')

    # A watch that is refused as soon as it is made would be made again and
    # again, without a pause.
    many = {n.name: n.log_count('Watch request canceled') - canceled[n.name] for n in cluster.nodes}
    check(max(many.values()) <= 20, 'no watch was canceled over and over (%s)' % many)
    check_history(cluster, primary, 'store restarts')


def stale_store_node(cluster):
    """A store node that was away while the primary changed.

    Until it has caught up it has the old primary as the leader.  A Patroni
    that took this for the present would demote the new one.  So have clients
    look for another store node just when this one is back.
    """
    store = cluster.store
    for _ in range(3):
        leader = store.leader()
        stale, other = [n for n in store.nodes if n is not leader]
        log('killing %s' % stale.name)
        stale.crash()
        primary = switch(cluster)
        timeline = cluster.timeline(primary)
        refused = cluster.clients.snapshot()[1][primary.name]
        log('starting %s again, and killing %s' % (stale.name, other.name))
        stale.start()
        wait_until('%s to answer' % stale.name, stale.answers, interval=0.02)
        other.crash()
        cluster.wait_seen(cluster.nodes)
        check(cluster.wait_healthy() is primary and cluster.timeline(primary) == timeline,
              '%s is still the primary, on the same timeline' % primary.name)
        check(cluster.clients.snapshot()[1][primary.name] == refused, 'and has refused no write')
        other.start()
        store.wait_healthy()
    check_history(cluster, primary, 'store node that was behind')


def store_majority(cluster):
    old = cluster.wait_healthy()
    store = cluster.store
    leader = store.leader()
    lost = [leader, next(n for n in store.nodes if n is not leader)]
    log('killing %s and %s' % tuple(n.name for n in lost))
    for node in lost:
        node.crash()
    # Patroni gives up being primary before the lock could have run out.
    wait_until('%s to be demoted' % old.name, old.refuses_writes, TTL + LOOP_WAIT + 15)
    begin = time.monotonic()
    holds_for('without a majority of the store no server is a primary', 2 * LOOP_WAIT + RETRY_TIMEOUT,
              lambda: all(n.refuses_writes() for n in cluster.nodes))
    check(not [a for a in cluster.clients.snapshot()[0] if a.start > begin], 'and none accepts a write')
    check(all(n.running() for n in cluster.nodes), 'Patroni keeps running on every node')
    wait_until('the replicas to answer reads',
               lambda: all(n.sql('SELECT count(*) FROM ledger')[0][0] > 0 for n in cluster.others(old)))

    log('starting them again')
    for node in lost:
        node.start()
    store.wait_healthy()
    primary = cluster.wait_healthy(180)
    cluster.clients.wait_for_write(primary)
    check(True, '%s is the primary once the majority is back' % primary.name)
    check_history(cluster, primary, 'loss of the store')


def patroni_restarts(cluster):
    cluster.wait_healthy()
    for node in cluster.nodes:
        log('restarting Patroni on %s%s' % (node.name, '' if node.refuses_writes() else ', the primary'))
        node.terminate()
        node.start()
        primary = cluster.wait_healthy(180)
        cluster.clients.wait_for_write(primary)
        check(True, 'the cluster is healthy with %s as the primary' % primary.name)
    check_history(cluster, primary, 'restarts of Patroni')


def partition(cluster):
    """On a cluster of its own, with asynchronous replication.

    That way the isolated primary could go on acknowledging writes: that it
    does not is for the lease of the leader lock to ensure, not for a standby
    that is missing.
    """
    old = cluster.bootstrap()
    timeline = cluster.timeline(old)
    before = cluster.clients.snapshot()[0]
    cluster.wait_replicated(old)

    log('isolating %s, the primary' % old.name)
    cluster.isolate(old)
    begin = time.monotonic()
    cluster.clients.wait_for_write(old, begin)
    check(True, 'cut off, it accepts writes at first')
    wait_until('%s to be demoted' % old.name, old.refuses_writes, TTL + LOOP_WAIT + 15)
    log('      demoted after %.1f s' % (time.monotonic() - begin))
    new = wait_until('a new primary', cluster.primary, FAILOVER)
    first = cluster.clients.wait_for_write(new, begin)
    log('      %s has accepted a write after %.1f s' % (new.name, first.end - begin))
    check(new is not old and cluster.timeline(new) == timeline + 1, '%s was promoted, and only once' % new.name)
    holds_for('%s stays without writes while it is cut off' % old.name, 2 * LOOP_WAIT, old.refuses_writes)
    cluster.clients.check_single_primary()

    log('healing the network')
    cluster.heal(old)
    check(cluster.wait_healthy(180) is new, '%s is a replica of %s' % (old.name, new.name))
    check(cluster.timeline(new) == timeline + 1, 'its return promoted nobody')
    cluster.clients.check_single_primary()
    # Replication is asynchronous: only what had reached the replicas before,
    # and what the new primary acknowledged, is promised.
    acks = cluster.clients.snapshot()[0]
    cluster.clients.check_kept(new, before, 'written before the partition')
    cluster.clients.check_kept(new, [a for a in acks if a.timeline > timeline], 'written to the new primary')
    cluster.check_same_data(new)


# In this order on one cluster, after bootstrap.
SHARED = [failover, switchover, store_restarts, stale_store_node, store_majority, patroni_restarts]


def run_all(wanted):
    settings = Settings()
    settings.make_certificates()
    store = Store(settings)
    proxy = Proxy()
    clusters = []

    def scenario(function, cluster):
        log('== %s' % function.__name__)
        begin = time.monotonic()
        try:
            function(cluster)
        except Exception:
            log('FAIL  %s' % function.__name__)
            traceback.print_exc()
            print_state(cluster)
            raise
        log('== %s passed in %d s' % (function.__name__, time.monotonic() - begin))

    try:
        log('starting the store (%s)' % settings.dcs)
        store.start()
        shared = [f for f in SHARED if f.__name__ in wanted]
        if shared or 'bootstrap' in wanted:
            main = PatroniCluster(settings, store, 'main', settings.base_port + 30, synchronous=True)
            clusters.append(main)
            for function in [bootstrap] + shared:
                scenario(function, main)
            main.stop()
            clusters.remove(main)
        if 'partition' in wanted:
            cut = PatroniCluster(settings, store, 'cut', settings.base_port + 100, synchronous=False, proxy=proxy)
            clusters.append(cut)
            scenario(partition, cut)
    finally:
        for cluster in clusters:
            cluster.stop()
        store.stop()
        proxy.stop()


def main():
    names = ['bootstrap'] + [f.__name__ for f in SHARED] + ['partition']
    wanted = sys.argv[1:] or names
    unknown = [name for name in wanted if name not in names]
    if unknown:
        sys.exit('no such scenario: %s (there are %s)' % (', '.join(unknown), ', '.join(names)))
    stop_on_signal()
    try:
        run_all(wanted)
    except Failure as e:
        sys.exit('FAILED: %s' % e)
    log('all passed: %s' % ', '.join(wanted))


if __name__ == '__main__':
    main()
