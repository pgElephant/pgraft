#!/bin/bash
# pass always succeeds, so "check && pass ... || fail ..." is safe.
# shellcheck disable=SC2015
#
# Cluster test: three PostgreSQL servers on this host, each running pgraft,
# exercised through SQL only.
#
#   1. election          exactly one leader, and every node agrees on it
#   2. replication       kv_put on the leader is readable on every node
#   3. follower writes   refused, naming the leader
#   4. failover          the leader stops promptly, a new one is elected, and
#                        the old leader catches up when it returns
#   5. snapshot          a node that misses more entries than the leader
#                        keeps after compacting its log (1000) catches up
#                        from a snapshot
#   6. membership        remove_node and add_node, with the node rejoining
#                        with pgraft.initial_cluster_state = 'existing'
#   7. snapshot members  a new node is sent a snapshot that lists it, also
#                        after a change of leader and without writes, and a
#                        node that catches up from a snapshot takes over
#                        the membership the snapshot carries
#   8. membership kept   a follower that restarts knows of a node added or
#                        removed after its last snapshot
#   9. failed save       a kv_put whose store file cannot be written is
#                        saved and confirmed once it can be
#  10. peer auth         a node with the wrong cluster token is rejected
#  11. lost majority     a leader whose followers hang while a write waits
#                        stops saying that it leads, and the write is
#                        reported as unknown, not as failed
#  12. startup errors    a member without "=" or without a URL scheme, and a
#                        peer port that is in use, keep raft from starting,
#                        and the log shows the member or the address
#
# pgraft must already be installed ("make install") in the PostgreSQL that
# PG_CONFIG names.
#
#   PG_CONFIG   pg_config of that installation (default: from PATH)
#   WORKDIR     where the servers live (default: a new temporary directory,
#               removed on success)
#   BASEPORT    first of the ports used (default 56400); the test uses
#               BASEPORT+1..4 for PostgreSQL and +101..104 for raft peers
#   EXTRA_CONF  file appended to every postgresql.conf, e.g. to load pgraft
#               from a non-standard location
#
set -uo pipefail

PG_CONFIG=${PG_CONFIG:-pg_config}
bindir=$("$PG_CONFIG" --bindir)
BASEPORT=${BASEPORT:-56400}
keep_workdir=${WORKDIR:+1}
WORKDIR=${WORKDIR:-$(mktemp -d)}
TOKEN=pgraft-cluster-test

failures=0
started=()

log()  { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*"; }
pass() { log "ok    $*"; }
fail() { log "FAIL  $*"; failures=$((failures + 1)); }

pgport()   { echo $((BASEPORT + $1)); }
peerport() { echo $((BASEPORT + 100 + $1)); }
datadir()  { echo "$WORKDIR/node$1"; }

# q NODE SQL: run SQL on a node, print the unaligned result, keep stderr.
q() {
    "$bindir/psql" -X -At -h "$WORKDIR" -p "$(pgport "$1")" -U postgres \
        -d postgres -v ON_ERROR_STOP=1 -c "$2"
}

# wait_for SECONDS DESCRIPTION COMMAND...: retry COMMAND until it succeeds.
wait_for() {
    local limit=$1 what=$2 deadline
    shift 2
    deadline=$(( $(date +%s) + limit ))
    while [ "$(date +%s)" -lt "$deadline" ]; do
        if "$@" >/dev/null 2>&1; then
            return 0
        fi
        sleep 0.5
    done
    log "timed out after ${limit}s waiting for $what"
    return 1
}

initial_cluster() {
    local n out=""
    for n in "$@"; do
        out="${out:+$out,}node$n=http://127.0.0.1:$(peerport "$n")"
    done
    echo "$out"
}

# configure NODE STATE TOKEN MEMBERS...: write the node's postgresql.conf.
configure() {
    local n=$1 state=$2 token=$3
    shift 3
    cat >> "$(datadir "$n")/postgresql.conf" <<EOF
port = $(pgport "$n")
listen_addresses = ''
unix_socket_directories = '$WORKDIR'
shared_preload_libraries = 'pgraft'
fsync = off
pgraft.name = 'node$n'
pgraft.initial_cluster = '$(initial_cluster "$@")'
pgraft.listen_peer_urls = 'http://127.0.0.1:$(peerport "$n")'
pgraft.initial_cluster_state = '$state'
pgraft.initial_cluster_token = '$token'
pgraft.data_dir = '$(datadir "$n")/pgraft'
pgraft.snapshot_count = 100
EOF
    if [ -n "${EXTRA_CONF:-}" ]; then
        cat "$EXTRA_CONF" >> "$(datadir "$n")/postgresql.conf"
    fi
}

create_node() {
    local n=$1
    rm -rf "$(datadir "$n")"
    "$bindir/initdb" -D "$(datadir "$n")" -U postgres --no-sync -A trust >/dev/null
    mkdir -p "$(datadir "$n")/pgraft"
}

start_node() {
    "$bindir/pg_ctl" -D "$(datadir "$1")" -l "$WORKDIR/node$1.log" -w -t 60 start >/dev/null
    started+=("$1")
}

# stop_node NODE: a fast shutdown must finish well within the timeout; a
# worker that ignores the request would hold it up.
stop_node() {
    local t0
    t0=$(date +%s)
    if ! "$bindir/pg_ctl" -D "$(datadir "$1")" -m fast -w -t 30 stop >/dev/null; then
        fail "node$1 did not shut down within 30s"
        "$bindir/pg_ctl" -D "$(datadir "$1")" -m immediate stop >/dev/null 2>&1
        return 1
    fi
    log "      node$1 stopped in $(( $(date +%s) - t0 ))s"
}

# shellcheck disable=SC2329  # run by the EXIT trap
cleanup() {
    local n
    # "${started[@]}" alone fails under set -u in bash 3 when it is empty.
    for n in ${started[@]+"${started[@]}"}; do
        "$bindir/pg_ctl" -D "$(datadir "$n")" -m immediate stop >/dev/null 2>&1
    done
}
trap cleanup EXIT

leader_of()  { q "$1" "SELECT pgraft.get_leader()"; }
is_leader()  { [ "$(q "$1" "SELECT pgraft.is_leader()")" = "t" ]; }

# agreed_leader NODES...: print the leader id if every node reports the
# same one, and it is one of NODES; fail otherwise.
agreed_leader() {
    local n l first=""
    for n in "$@"; do
        l=$(leader_of "$n") || return 1
        [ -n "$l" ] && [ "$l" -gt 0 ] || return 1
        if [ -z "$first" ]; then first=$l; elif [ "$l" != "$first" ]; then return 1; fi
    done
    for n in "$@"; do
        if [ "$n" = "$first" ]; then
            is_leader "$first" || return 1
            echo "$first"
            return 0
        fi
    done
    return 1
}

# shellcheck disable=SC2329  # called through wait_for
kv_is()    { [ "$(q "$1" "SELECT pgraft.kv_get('$2')")" = "$3" ]; }
kv_count() { q "$1" "SELECT count(*) FROM json_array_elements_text(pgraft.kv_list_keys()::json) k WHERE k LIKE '$2%'"; }
# shellcheck disable=SC2329  # called through wait_for
kv_count_is() { [ "$(kv_count "$1" "$2")" = "$3" ]; }
members_are() { [ "$(q "$1" "SELECT json_array_length(pgraft.get_nodes_from_raft()::json)")" = "$2" ]; }

# The background worker has no database connection, so look for the process.
worker_pid() {
    local postmaster
    postmaster=$(head -n 1 "$(datadir "$1")/postmaster.pid") || return 1
    ps -A -o pid= -o ppid= -o args= |
        awk -v p="$postmaster" '$2 == p && /pgraft worker/ { print $1; exit }'
}

others() {
    local n
    for n in 1 2 3; do
        [ "$n" = "$1" ] || printf '%s ' "$n"
    done
}

wait_leader() {
    local l
    wait_for "$1" "a leader agreed by nodes ${*:2}" agreed_leader "${@:2}" || return 1
    l=$(agreed_leader "${@:2}")
    echo "$l"
}

log "work directory: $WORKDIR"

# ---------------------------------------------------------------------------
log "setting up three nodes"
for n in 1 2 3; do
    create_node "$n"
    configure "$n" new "$TOKEN" 1 2 3
done
for n in 1 2 3; do
    start_node "$n"
done
for n in 1 2 3; do
    q "$n" "CREATE EXTENSION pgraft" >/dev/null
done

# ---------------------------------------------------------------------------
log "1. election"
if leader=$(wait_leader 60 1 2 3); then
    pass "node$leader elected and recognised by all three nodes"
else
    fail "no leader agreed by all three nodes"
    exit 1
fi
n_leaders=0
for n in 1 2 3; do
    is_leader "$n" && n_leaders=$((n_leaders + 1))
done
[ "$n_leaders" = 1 ] && pass "exactly one node reports is_leader()" \
                     || fail "$n_leaders nodes report is_leader()"

# ---------------------------------------------------------------------------
log "2. replication"
r=$(q "$leader" "SELECT pgraft.kv_put('greeting', 'hello')")
[ "$r" = "t" ] && pass "kv_put on the leader returned true" \
               || fail "kv_put on the leader returned '$r'"
for n in 1 2 3; do
    wait_for 15 "greeting on node$n" kv_is "$n" greeting hello \
        && pass "node$n reads the value" || fail "node$n does not read the value"
done
r=$(q "$leader" "SELECT pgraft.kv_delete('greeting')")
[ "$r" = "t" ] && pass "kv_delete on the leader returned true" \
               || fail "kv_delete on the leader returned '$r'"
for n in 1 2 3; do
    wait_for 15 "greeting deleted on node$n" kv_is "$n" greeting "" \
        && pass "node$n sees the delete" || fail "node$n still has the key"
done

# ---------------------------------------------------------------------------
log "3. writes on a follower"
follower=$(others "$leader" | awk '{print $1}')
err=$(q "$follower" "SELECT pgraft.kv_put('nope', 'x')" 2>&1)
if grep -q "only allowed on the leader" <<< "$err" && grep -q "node $leader" <<< "$err"; then
    pass "follower refuses kv_put and names node$leader"
else
    fail "follower kv_put: $err"
fi
err=$(q "$follower" "SELECT pgraft.add_node(9, '127.0.0.1', 7999)" 2>&1)
grep -q "only allowed on the leader" <<< "$err" \
    && pass "follower refuses add_node" || fail "follower add_node: $err"

# ---------------------------------------------------------------------------
log "4. failover"
old=$leader
rest=$(others "$old")
stop_node "$old" && pass "leader node$old shut down promptly"
# shellcheck disable=SC2086
if leader=$(wait_leader 60 $rest); then
    pass "node$leader took over from node$old"
else
    fail "no new leader among nodes $rest"
    exit 1
fi
r=$(q "$leader" "SELECT pgraft.kv_put('after_failover', 'yes')")
[ "$r" = "t" ] && pass "kv_put on the new leader returned true" \
               || fail "kv_put on the new leader returned '$r'"
start_node "$old"
wait_for 60 "node$old to catch up" kv_is "$old" after_failover yes \
    && pass "node$old caught up after restarting" || fail "node$old did not catch up"
leader=$(wait_leader 30 1 2 3) && pass "all three agree on node$leader again" \
    || fail "nodes disagree on the leader after the restart"

# ---------------------------------------------------------------------------
log "5. snapshot catch-up"
lagger=$(others "$leader" | awk '{print $1}')
stop_node "$lagger"
# 1600 writes from ten sessions at once, each overwriting its own 20 keys
# eight times: enough log for the leader to snapshot and compact past
# everything the stopped node has, while staying well inside the store's
# 1000-key capacity.
for w in 0 1 2 3 4 5 6 7 8 9; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 8) r, generate_series(1, 20) k
                 WHERE pgraft.kv_put('snap_${w}_' || k, 'r' || r)" >/dev/null &
done
wait
r=$(kv_count "$leader" snap_)
[ "$r" = 200 ] && pass "leader holds 200 keys" || fail "leader holds $r keys"
grep -q "compacted log to" "$WORKDIR/node$leader.log" \
    && pass "leader compacted its log" || fail "leader never compacted its log"
start_node "$lagger"
wait_for 120 "node$lagger to hold the final values" kv_is "$lagger" snap_9_20 r8 \
    && pass "node$lagger caught up" \
    || fail "node$lagger did not catch up"
r=$(q "$lagger" "SELECT count(*) FROM json_array_elements_text(pgraft.kv_list_keys()::json) k
                 WHERE k LIKE 'snap_%' AND pgraft.kv_get(k) = 'r8'")
[ "$r" = 200 ] && pass "node$lagger has all 200 final values" \
    || fail "node$lagger has $r of 200 final values"

# ---------------------------------------------------------------------------
log "6. membership"
victim=$(others "$leader" | awk '{print $2}')
r=$(q "$leader" "SELECT pgraft.remove_node($victim)")
[ "$r" = "t" ] && pass "remove_node($victim) returned true" \
               || fail "remove_node($victim) returned '$r'"
wait_for 15 "two members" members_are "$leader" 2 \
    && pass "leader lists two members" || fail "leader does not list two members"
stop_node "$victim"

# The node rejoins with an empty raft state and 'existing', as a new member.
rm -rf "$(datadir "$victim")/pgraft"
mkdir -p "$(datadir "$victim")/pgraft"
configure "$victim" existing "$TOKEN" 1 2 3
r=$(q "$leader" "SELECT pgraft.add_node($victim, '127.0.0.1', $(peerport "$victim"))")
[ "$r" = "t" ] && pass "add_node($victim) returned true" \
               || fail "add_node($victim) returned '$r'"
# A membership change that times out names its client ID in a warning, so
# pgraft.command_status must show the ID for these commands as well.
r=$(q "$leader" "SELECT count(*) FROM pgraft.command_status
                 WHERE command_type IN ('add_node', 'remove_node')
                   AND node_id = $victim AND client_id LIKE 'pg\_%\_m%'")
[ "$r" = 2 ] && pass "command_status shows the client ID of both membership changes" \
             || fail "command_status shows a client ID for $r of 2 membership changes"
start_node "$victim"
wait_for 120 "node$victim to rejoin" kv_is "$victim" snap_9_20 r8 \
    && pass "node$victim rejoined and caught up" || fail "node$victim did not catch up"
wait_for 30 "three members" members_are "$leader" 3 \
    && pass "leader lists three members" || fail "leader does not list three members"

# ---------------------------------------------------------------------------
log "7. membership from a snapshot"
# listed_in_snapshot NODE: whether NODE was sent only snapshots that list it.
listed_in_snapshot() {
    if grep -q "attempted to restore snapshot but it is not in the ConfState" \
        "$WORKDIR/node$1.log"; then
        fail "node$1 was sent a snapshot that does not list it"
    else
        pass "node$1 was sent no snapshot that does not list it"
    fi
}

# A fourth node joins and every node applies the change.  It is then removed
# while one node is down for longer than the leader keeps its log, so that
# node never sees the removal as a log entry: it has to take the membership
# from the snapshot it catches up from.
create_node 4
configure 4 existing "$TOKEN" 1 2 3 4
r=$(q "$leader" "SELECT pgraft.add_node(4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] && pass "add_node(4) returned true" \
               || fail "add_node(4) returned '$r'"
for n in 1 2 3; do
    wait_for 60 "four members on node$n" members_are "$n" 4 \
        && pass "node$n lists four members" || fail "node$n does not list four members"
done
# The new node comes up only after an election.  Whichever node leads then has
# a snapshot from before the change, and nothing is written.
stop_node "$leader"
start_node "$leader"
if leader=$(wait_leader 60 1 2 3); then
    pass "node$leader leads after an election with four members"
else
    fail "no leader agreed by nodes 1 2 3"
    exit 1
fi
start_node 4
lagger=$(others "$leader" | awk '{print $1}')
wait_for 120 "node 4 to hold the log" \
    grep -q "Snapshot applied, appliedIndex updated" "$WORKDIR/node4.log" \
    && pass "node4 caught up" || fail "node4 did not catch up"
listed_in_snapshot 4
installed=$(grep -c "installed snapshot at index" "$WORKDIR/node$lagger.log" || true)
stop_node "$lagger"
r=$(q "$leader" "SELECT pgraft.remove_node(4)")
[ "$r" = "t" ] && pass "remove_node(4) returned true" \
               || fail "remove_node(4) returned '$r'"
wait_for 15 "three members" members_are "$leader" 3 \
    && pass "leader lists three members" || fail "leader does not list three members"
stop_node 4
# The next step starts another node 4 and reads its log.
mv "$WORKDIR/node4.log" "$WORKDIR/node4-member.log"
for w in 0 1 2 3 4 5 6 7 8 9; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 8) r, generate_series(1, 20) k
                 WHERE pgraft.kv_put('mem_${w}_' || k, 'r' || r)" >/dev/null &
done
wait
start_node "$lagger"
wait_for 120 "node$lagger to hold the final values" kv_is "$lagger" mem_9_20 r8 \
    && pass "node$lagger caught up" || fail "node$lagger did not catch up"
r=$(grep -c "installed snapshot at index" "$WORKDIR/node$lagger.log" || true)
[ "$r" -gt "$installed" ] && pass "node$lagger caught up from a snapshot" \
    || fail "node$lagger did not catch up from a snapshot"
wait_for 15 "three members on node$lagger" members_are "$lagger" 3 \
    && pass "node$lagger took the membership from the snapshot" \
    || fail "node$lagger lists $(q "$lagger" "SELECT json_array_length(pgraft.get_nodes_from_raft()::json)") members, not three"
leader=$(wait_leader 30 1 2 3) || { fail "no leader agreed by nodes 1 2 3"; exit 1; }

# ---------------------------------------------------------------------------
log "8. membership after a restart"
# A change that follows the last snapshot is only in the log, and the write
# after it moves the store past it.  The restarted node has to apply the
# change again.
restarter=$(others "$leader" | awk '{print $1}')
count_logged() { grep -c "$2" "$WORKDIR/node$1.log" || true; }

# new_snapshot NODE: write until NODE has just taken a snapshot, so that it
# does not take another one within the next few entries.
new_snapshot() {
    local before i
    before=$(count_logged "$1" "snapshotted at index")
    for i in $(seq 1 300); do
        q "$leader" "SELECT pgraft.kv_put('filler', 'v$i')" >/dev/null
        [ "$(count_logged "$1" "snapshotted at index")" -gt "$before" ] && return 0
    done
    return 1
}

# restart_keeps_members KEY COUNT: write KEY, restart the follower, and
# expect it to list COUNT members, as the leader does, after replaying.
restart_keeps_members() {
    local replays
    r=$(q "$leader" "SELECT pgraft.kv_put('$1', 'yes')")
    [ "$r" = "t" ] && pass "kv_put after the change returned true" \
                   || fail "kv_put after the change returned '$r'"
    wait_for 30 "$1 on node$restarter" kv_is "$restarter" "$1" yes \
        || fail "node$restarter did not apply $1"
    replays=$(count_logged "$restarter" "replaying the raft log from index")
    stop_node "$restarter"
    start_node "$restarter"
    wait_for 30 "$2 members on node$restarter" members_are "$restarter" "$2" \
        && pass "node$restarter lists $2 members after a restart" \
        || fail "node$restarter lists $(q "$restarter" "SELECT json_array_length(pgraft.get_nodes_from_raft()::json)") members after a restart, not $2"
    wait_for 5 "$2 members on the leader" members_are "$leader" "$2" \
        && pass "the leader lists $2 members too" \
        || fail "the leader does not list $2 members"
    [ "$(count_logged "$restarter" "replaying the raft log from index")" -gt "$replays" ] \
        && pass "node$restarter applied the change again" \
        || fail "node$restarter had nothing to replay, so the restart tested nothing"
    kv_is "$restarter" "$1" yes && pass "node$restarter still holds $1" \
                                || fail "node$restarter lost $1"
    r=$(q "$restarter" "SELECT pgraft.get_applied_index() > 0")
    [ "$r" = "t" ] && pass "node$restarter reports its applied index" \
                   || fail "node$restarter reports no applied index after a restart"
}

create_node 4
configure 4 existing "$TOKEN" 1 2 3 4
new_snapshot "$restarter" || fail "node$restarter took no snapshot"
r=$(q "$leader" "SELECT pgraft.add_node(4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] && pass "add_node(4) returned true" \
               || fail "add_node(4) returned '$r'"
start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
# With one of four nodes down the other three have to be up to date.
wait_for 120 "node4 to catch up" kv_is 4 snap_9_20 r8 \
    && pass "node4 caught up" || fail "node4 did not catch up"
listed_in_snapshot 4
restart_keeps_members restart_add 4

new_snapshot "$restarter" || fail "node$restarter took no snapshot"
r=$(q "$leader" "SELECT pgraft.remove_node(4)")
[ "$r" = "t" ] && pass "remove_node(4) returned true" \
               || fail "remove_node(4) returned '$r'"
stop_node 4
restart_keeps_members restart_remove 3
leader=$(wait_leader 30 1 2 3) || fail "no leader agreed by nodes 1 2 3"
# The next step starts another node 4 and reads its log.
mv "$WORKDIR/node4.log" "$WORKDIR/node4-restart.log"

# ---------------------------------------------------------------------------
log "9. store file that cannot be written"
# A directory in the place of the temporary file makes every save fail, for
# root too.
blocker="$(datadir "$leader")/pgraft/kv_store.dat.tmp"
logged=$(wc -l < "$WORKDIR/node$leader.log")
# shellcheck disable=SC2329  # called through wait_for
save_failed() {
    awk -v start="$logged" \
        'NR > start && /could not apply raft entry/ { found = 1 } END { exit !found }' \
        "$WORKDIR/node$leader.log"
}
wait_for 15 "the temporary store file to go" test ! -e "$blocker"
if mkdir "$blocker"; then
    q "$leader" "SELECT pgraft.kv_put('save_retry', 'yes')" \
        > "$WORKDIR/save_retry.out" 2>&1 &
    put_job=$!
    wait_for 8 "the save to fail" save_failed \
        && pass "the worker reports that the entry could not be applied" \
        || fail "no failed save in the log of node$leader"
    rmdir "$blocker"
    wait "$put_job"
    r=$(cat "$WORKDIR/save_retry.out")
    [ "$r" = "t" ] && pass "kv_put returned true once the store could be saved" \
                   || fail "kv_put with a failed save returned '$r'"
    grep -q save_retry "$(datadir "$leader")/pgraft/kv_store.dat" \
        && pass "the store file has the entry" \
        || fail "the store file does not have the entry"
else
    fail "could not block the store file of node$leader"
fi

# ---------------------------------------------------------------------------
log "10. peer authentication"
# Peers with the lower raft ID dial the higher ones, so the impostor lists
# itself first: as ID 1 it dials nodes 2 and 3 claiming to be node 1, with
# the wrong token.
term_before=$(q "$leader" "SELECT pgraft.get_term()")
create_node 4
configure 4 new wrong-token 4 2 3
echo "log_min_messages = debug1" >> "$(datadir 4)/postgresql.conf"
start_node 4
sleep 5
# The handshake is mutual, so whichever side checks the other's proof first
# drops the connection: usually the impostor, which logs that nodes 2 and 3
# failed authentication.  Either way the connection never carries raft
# traffic, which the membership and term checks below confirm.
# grep the files directly: with pipefail, "cat | grep -q" fails whenever
# grep stops reading before cat has written everything.
if grep -E -q "failed authentication|rejecting peer connection" \
        "$WORKDIR"/node[234].log; then
    pass "the handshake between the impostor and the cluster failed"
else
    fail "no authentication failure logged for the impostor"
fi
stop_node 4
members_are "$leader" 3 && pass "membership unchanged" || fail "membership changed"
l=$(wait_leader 30 1 2 3) && [ "$l" = "$leader" ] \
    && pass "node$leader is still the leader" || fail "leadership changed to '$l'"
[ "$(q "$leader" "SELECT pgraft.get_term()")" = "$term_before" ] \
    && pass "term unchanged" || fail "term changed"

# The impostor logged at the debug level.
if grep -F -q -e "$TOKEN" -e wrong-token "$WORKDIR"/node[1234].log; then
    fail "a cluster token is in a server log"
else
    pass "no cluster token is in a server log"
fi

# ---------------------------------------------------------------------------
log "11. write without a majority"
# shellcheck disable=SC2329  # called through wait_for
not_leader() { [ "$(q "$1" "SELECT pgraft.is_leader()")" = "f" ]; }
workers=""
for n in $(others "$leader"); do
    workers="$workers $(worker_pid "$n")"
done
if [ "$(wc -w <<<"$workers")" -eq 2 ]; then
    # Suspended, they keep their connections but answer nothing.
    # shellcheck disable=SC2086
    kill -STOP $workers
    q "$leader" "SELECT coalesce(pgraft.kv_put('no_majority', 'x')::text, 'null')" \
        >"$WORKDIR/no_majority" &
    writer=$!
    wait_for 6 "node$leader to step down" not_leader "$leader" \
        && pass "node$leader stopped leading while the write waited" \
        || fail "node$leader still says that it leads"
    wait "$writer"
    r=$(cat "$WORKDIR/no_majority")
    [ "$r" = "null" ] && pass "the write is reported as unknown" \
                      || fail "the write without a majority returned '$r'"
    # shellcheck disable=SC2086
    kill -CONT $workers
    leader=$(wait_leader 60 1 2 3) && pass "all three agree on node$leader again" \
        || fail "no leader after the followers resumed"
    r=$(q "$leader" "SELECT pgraft.kv_put('majority', 'x')")
    [ "$r" = "t" ] && pass "kv_put returned true again" || fail "kv_put returned '$r'"
else
    fail "could not find the background workers of the followers"
fi

# ---------------------------------------------------------------------------
log "12. startup errors"
# refused MESSAGE SETTING: start node 4 with SETTING; its log must have MESSAGE
# and raft must not run.
refused() {
    echo "$2" >> "$(datadir 4)/postgresql.conf"
    : > "$WORKDIR/node4.log"
    start_node 4
    wait_for 30 "the message \"$1\"" grep -F -q "$1" "$WORKDIR/node4.log" \
        && pass "the log says: $1" || fail "the log does not say: $1"
    [ "$(q 4 "SELECT 1")" = "1" ] && pass "PostgreSQL runs" || fail "PostgreSQL does not run"
    grep -q "worker status set to RUNNING" "$WORKDIR/node4.log" \
        && fail "raft runs all the same" || pass "raft does not run"
    stop_node 4
}
create_node 4
configure 4 new "$TOKEN" 4
refused 'invalid member "node4" in pgraft.initial_cluster' \
    "pgraft.initial_cluster = 'node4'"
refused "invalid member \"node4=127.0.0.1:$(peerport 4)\" in pgraft.initial_cluster" \
    "pgraft.initial_cluster = 'node4=127.0.0.1:$(peerport 4)'"
# The peer port of a node that runs.
echo "pgraft.initial_cluster = 'node4=http://127.0.0.1:$(peerport 1)'" \
    >> "$(datadir 4)/postgresql.conf"
refused "could not listen for peers on 127.0.0.1:$(peerport 1)" \
    "pgraft.listen_peer_urls = 'http://127.0.0.1:$(peerport 1)'"

# The default token works, with one warning at the start.
create_node 4
configure 4 new "$TOKEN" 4
sed -i.bak '/^pgraft.initial_cluster_token/d' "$(datadir 4)/postgresql.conf"
: > "$WORKDIR/node4.log"
start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
wait_for 30 "node4 to lead" is_leader 4 \
    && pass "raft runs with the default token" || fail "raft does not run with the default token"
r=$(grep -c "WARNING:.*initial_cluster_token has its default value" "$WORKDIR/node4.log")
[ "$r" = 1 ] && pass "one warning about the default token" \
             || fail "$r warnings about the default token"
grep -q "etcd-cluster" "$WORKDIR/node4.log" \
    && fail "the log shows the default token" || pass "the log does not show the default token"
grep -q "initial_cluster_token has its default value" "$WORKDIR"/node[123].log \
    && fail "a token of its own gives the warning too" || pass "no warning with a token of its own"
stop_node 4

# ---------------------------------------------------------------------------
log "shutting down"
for n in 1 2 3; do
    stop_node "$n"
done
started=()

if [ "$failures" -eq 0 ]; then
    log "all cluster tests passed"
    [ -n "$keep_workdir" ] || rm -rf "$WORKDIR"
    exit 0
fi
log "$failures check(s) failed; logs are in $WORKDIR"
exit 1
