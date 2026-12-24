#!/usr/bin/env python3
"""Make every call of Patroni's etcd3 client to an etcd-compatible server.

    patroni_calls.py HOST:PORT [USER PASSWORD]

Uses the installed Patroni as it is, and prints "ok NAME" or
"not ok NAME: REASON" for each step.  The exit status is 1 if one failed.
Run by test/t/042_etcd_compat.pl.
"""
import json
import os
import sys
import time

from patroni.dcs import get_dcs
from patroni.dcs.etcd3 import base64_decode

TTL = 20
failures = 0


def check(name, code):
    """Run one step, which returns whether it did what it should."""
    global failures
    try:
        result = code()
        reason = 'returned %r' % (result,)
    except Exception as e:
        result, reason = False, repr(e)
    if result:
        print('ok ' + name)
    else:
        failures += 1
        print('not ok %s: %s' % (name, reason))


def wait_for(code, seconds=15):
    deadline = time.time() + seconds
    while time.time() < deadline:
        if code():
            return True
        time.sleep(0.1)
    return False


def connect(name):
    etcd3 = {'host': sys.argv[1]}
    if len(sys.argv) > 3:
        etcd3.update(username=sys.argv[2], password=sys.argv[3])
    return get_dcs({'scope': 'demo', 'namespace': '/service/', 'name': name, 'ttl': TTL,
                    'loop_wait': 5, 'retry_timeout': 5, 'etcd3': etcd3})


def main():
    # The constructor asks for the version and the members, logs in, starts
    # the watch and grants a lease.
    a, b = connect('a'), connect('b')
    client = a._client

    check('/version', lambda: client._cluster_version >= (3, 4))
    check('/cluster/member/list', lambda: client.machines_cache)
    if len(sys.argv) > 3:
        check('/auth/authenticate', lambda: client._token)
    check('/lease/grant', lambda: a._lease and b._lease and a._lease != b._lease)
    check('/lease/keepalive', lambda: int(client.lease_keepalive(a._lease)) == TTL)
    check('/lease/keepalive of no lease', lambda: client.lease_keepalive('1') is None)

    def cluster(dcs):
        return dcs.get_cluster()

    check('/kv/range of a cluster that does not exist', lambda: cluster(a).leader is None)
    check('initialize, a txn that creates a key', lambda: a.initialize(True, '1'))
    check('initialize by another node', lambda: not b.initialize(True, '2'))
    check('initialize again, a plain put', lambda: a.initialize(False, '3'))
    check('touch_member, a put with a lease', lambda: a.touch_member({'conn_url': 'a', 'state': 'running'})
          and b.touch_member({'conn_url': 'b', 'state': 'running'}))
    check('both members are seen', lambda: wait_for(lambda: len(cluster(a).members) == 2))
    check('attempt_to_acquire_leader', lambda: a.attempt_to_acquire_leader())
    check('attempt_to_acquire_leader by another node', lambda: not b.attempt_to_acquire_leader())
    check('the watch shows the leader', lambda: wait_for(
        lambda: cluster(b).leader and cluster(b).leader.name == 'a'))

    check('update_leader, a keepalive', lambda: a.update_leader(cluster(a), 100))
    check('the status is seen', lambda: wait_for(lambda: cluster(b).status.last_lsn == 100))

    def new_lease():
        # The leader key has the old lease, so the nested txn is used.
        a._lease = client.lease_grant(TTL)
        return a.update_leader(cluster(a), 200) and wait_for(
            lambda: str(cluster(b).leader.session) == str(a._lease))
    check('update_leader with a new lease', new_lease)

    def lost_key():
        # The first compare fails and the nested txn creates the key.
        leader = cluster(a)
        client.deleterange(a.leader_path)
        a._lease = client.lease_grant(TTL)
        return a.update_leader(leader, 300)
    check('update_leader after the key was lost', lost_key)
    check('the leader is back', lambda: wait_for(lambda: cluster(b).leader and cluster(b).leader.name == 'a'))

    check('take_leader', lambda: a.take_leader())
    check('set_config_value', lambda: a.set_config_value(json.dumps({'ttl': TTL})))
    check('the config is seen', lambda: wait_for(lambda: cluster(b).config))
    check('set_config_value with a revision that is current', lambda: a.set_config_value(
        '{}', cluster(b).config.modify_version if hasattr(cluster(b).config, 'modify_version')
        else cluster(b).config.version))
    check('set_config_value with an old revision', lambda: not a.set_config_value('{"x": 1}', '1'))
    check('set_failover_value', lambda: a.set_failover_value('{"member": "b"}'))
    check('the failover key is seen', lambda: wait_for(lambda: cluster(b).failover))
    check('set_history_value', lambda: a.set_history_value('[]'))

    sync = []

    def set_sync():
        sync.append(a.set_sync_state_value('{"leader": "a"}'))
        return int(sync[0]) > 0
    check('set_sync_state_value', set_sync)
    check('delete_sync_state with an old revision', lambda: not a.delete_sync_state('1'))
    check('delete_sync_state', lambda: a.delete_sync_state(sync[0]))

    def woken():
        b.event.clear()
        a.delete_leader(cluster(a).leader)
        return b.event.wait(5)
    check('delete_leader wakes the other node', woken)
    check('the leader is gone', lambda: wait_for(lambda: cluster(b).leader is None))

    def expired():
        lease = client.lease_grant(2)
        client.put(a.client_path('short'), 'x', lease)
        gone = lambda: not client.range(a.client_path('short'), serializable=False).get('kvs')
        return not gone() and wait_for(gone)
    check('a key goes away with its lease', expired)

    def no_lease():
        try:
            client.put(a.client_path('short'), 'x', '1')
        except Exception as e:
            return type(e).__name__ == 'LeaseNotFound'
        return False
    check('put with a lease that is gone', no_lease)
    check('linearizable range of a prefix', lambda: {base64_decode(kv['key']) for kv in client.prefix(
        a.members_path, serializable=False)['kvs']} == {a.member_path, b.member_path})

    check('cancel_initialization', lambda: a.cancel_initialization())
    check('delete_cluster', lambda: a.delete_cluster())
    check('nothing is left', lambda: not client.prefix(a.client_path(''), serializable=False).get('kvs'))


main()
sys.stdout.flush()
# Patroni's watch threads would keep the process alive.
os._exit(1 if failures else 0)
