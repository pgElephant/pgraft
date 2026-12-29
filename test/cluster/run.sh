#!/bin/bash
# pass always succeeds, so "check && pass ... || fail ..." is safe.
# shellcheck disable=SC2015
#
# Cluster test: three PostgreSQL servers on this host, each running pgraft,
# exercised through SQL only.
#
#   1. election          exactly one leader, and every node agrees on it
#      cluster ID        every node reports the same one, and still does
#                        after the failover, the snapshot, the rejoin and
#                        the disaster recovery below; a cluster with the
#                        same token has another one; and the token is in no
#                        server log
#   2. replication       kv_put on the leader is readable on every node
#      statistics        the counters in pgraft.stats move with the writes,
#                        the failover and the snapshot below, and the leader
#                        reports its peers in pgraft.peer_stats
#      revisions         kv_put_if and kv_txn: of several sessions racing
#                        kv_put_if on one revision exactly one succeeds, a
#                        transaction that compares two keys and writes
#                        others is applied whole or not at all, and every
#                        node ends up with the same values and revisions,
#                        also after a snapshot, a restart and a crash
#      ranges            kv_get_prefix returns exactly the prefix, in order,
#                        on the leader and on a follower; reads that run
#                        while transactions rewrite the prefix never see
#                        part of one; kv_delete_prefix removes the same keys
#                        on every node, and they stay removed over a restart
#                        and a crash
#   3. follower writes   refused, naming the leader
#   4. failover          the leader stops promptly, a new one is elected, and
#                        the old leader catches up when it returns
#   5. snapshot          a node that misses more entries than the leader
#                        keeps after compacting its log (1000) catches up
#                        from a snapshot, which holds more than 1300 keys
#                        and values of 2 kB and 200 kB, and keeps them over
#                        a restart and a crash
#   6. membership        remove_node and add_node, with the node rejoining
#                        with pgraft.initial_cluster_state = 'existing'
#   7. learners          add_learner and promote_learner: a learner
#                        receives the log, is not counted towards a commit
#                        or the leader's quorum, is promoted only once it
#                        has caught up, and counts as a voter afterwards
#   8. snapshot members  a node that catches up from a snapshot takes over
#                        the membership the snapshot carries
#   9. membership kept   a follower that restarts knows of a node added or
#                        removed after its last snapshot
#  10. peer auth         a node with the wrong cluster token is rejected
#  11. commit waits      pgraft.write_timeout bounds the wait of kv_put and
#                        add_node, and a statement timeout or
#                        pg_cancel_backend() ends it with an error
#  12. transfer          transfer_leadership moves the leader to a named
#                        node or to the most up to date follower, loses no
#                        acknowledged write, and refuses a target that is
#                        not a voting member or not reachable
#  13. disaster recovery two of the three nodes are lost for good, the third
#                        recovers the cluster alone with
#                        pgraft.force_new_cluster, and two fresh nodes are
#                        added back
#  14. TLS               a node with TLS and the nodes without it say why
#                        they cannot connect; with TLS and client certificate
#                        authentication on all three the cluster works, and a
#                        peer whose certificate is from another CA is refused
#  15. data directory    raft does not start, and says what to do, when
#                        pgraft.data_dir is not set, is relative, or is
#                        inside the PostgreSQL data directory, also through
#                        a symbolic link or ".."; nothing is written there
#  16. settings          pgraft.log_level filters the raft layer's messages
#                        and pgraft.max_log_entries sets how much log stays
#                        behind a snapshot, both on a reload; a server with a
#                        removed setting in its configuration does not start,
#                        and a client URL without a client port is warned
#                        about
#  17. member IDs       a cluster whose members were numbered by position,
#                        as 2.0 did, keeps those IDs and then works with the
#                        list in any order; a node whose list gives it
#                        another ID than its raft state refuses to start;
#                        and a new cluster whose lists differ only in order
#                        forms one cluster, with IDs taken from the names
#  18. timing           a reload changes the election timeout and heartbeat
#                        interval of the running nodes, the leader handing
#                        over first; a combination that breaks the ten-times
#                        rule is refused and changes nothing; the next
#                        failover takes as long as the new election timeout
#                        says; and a background worker that fails is
#                        restarted after pgraft.worker_restart_delay
#  19. consistent reads  a follower that lags returns the latest value to a
#                        consistent read and an old one to a plain read; a
#                        consistent read sees the last write on every node,
#                        also right after a membership change or a transfer
#                        of leadership; and on a leader cut off from the
#                        others it fails instead of returning a value
#  20. client port       a health request is answered over HTTP and HTTPS and
#                        refused without a password or certificate; the port
#                        closes with the server, also with a connection open,
#                        and is back after the background worker restarts; an
#                        address in use is reported and raft runs without it
#  21. watches           a watcher on a follower sees every change in order
#                        although the leader crashes; one that was away gets
#                        exactly what it missed, on any node; a waiting watch
#                        is woken and can be cancelled; a listener is
#                        notified; compaction, by hand and by itself, leaves
#                        the same history everywhere, and a watch from before
#                        it fails; and a node restored from a snapshot serves
#                        a watch from before it, also after a crash
#  22. leases           a lease outlives a change of the timing settings, a
#                        failover, a restart of all nodes and a snapshot; an
#                        expired one takes its keys from every node in one
#                        revision, which a watch reports, and after a
#                        failover not before its full time to live has passed
#
# pgraft must already be installed ("make install") in the PostgreSQL that
# PG_CONFIG names.  The TLS and client port steps need the openssl command,
# and the latter curl.
#
#   PG_CONFIG   pg_config of that installation (default: from PATH)
#   WORKDIR     where the servers live (default: a new temporary directory,
#               removed on success)
#   BASEPORT    first of the ports used (default 26400); the test uses
#               BASEPORT+1..4 for PostgreSQL, +101..104 for raft peers and
#               +204 for the client port
#   EXTRA_CONF  file appended to every postgresql.conf, e.g. to load pgraft
#               from a non-standard location
#
set -uo pipefail

PG_CONFIG=${PG_CONFIG:-pg_config}
bindir=$("$PG_CONFIG" --bindir)
BASEPORT=${BASEPORT:-26400}
keep_workdir=${WORKDIR:+1}
WORKDIR=${WORKDIR:-$(mktemp -d)}
TOKEN=pgraft-cluster-test
CERTDIR=$WORKDIR/certs

failures=0
started=()

log()  { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*"; }
pass() { log "ok    $*"; }
fail() { log "FAIL  $*"; failures=$((failures + 1)); }

pgport()   { echo $((BASEPORT + $1)); }
peerport() { echo $((BASEPORT + 100 + $1)); }
datadir()  { echo "$WORKDIR/node$1"; }
# Raft state is kept next to the PostgreSQL data directory, never inside it.
raftdir()  { echo "$WORKDIR/raft$1"; }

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

# The steps before the last take node N to be member N, and some of them
# place an impostor under another member's ID by listing it first.  So the
# lists spell out each member's ID as its position, in the name:id form.
# With MEMBER_IDS=name the list has names alone, as the last step needs.
MEMBER_IDS=position
initial_cluster() {
    local n i=0 id out=""
    for n in "$@"; do
        i=$((i + 1))
        id=":$i"
        [ "$MEMBER_IDS" = position ] || id=""
        out="${out:+$out,}node$n$id=http://127.0.0.1:$(peerport "$n")"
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
pgraft.data_dir = '$(raftdir "$n")'
pgraft.snapshot_count = 100
EOF
    if [ -n "${EXTRA_CONF:-}" ]; then
        cat "$EXTRA_CONF" >> "$(datadir "$n")/postgresql.conf"
    fi
}

# configure_tls NODE CERT: turn on TLS for the peer transport, with client
# certificate authentication, using CERT.crt and CERT.key.  The settings go
# after those configure wrote, and after EXTRA_CONF.
configure_tls() {
    cat >> "$(datadir "$1")/postgresql.conf" <<EOF
pgraft.cert_file = '$CERTDIR/$2.crt'
pgraft.key_file = '$CERTDIR/$2.key'
pgraft.trusted_ca_file = '$CERTDIR/ca.crt'
pgraft.client_cert_auth = on
EOF
}

# make_ca NAME: a self-signed certificate authority, NAME.crt and NAME.key.
make_ca() {
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
        -config "$CERTDIR/openssl.cnf" -extensions v3_ca \
        -subj "/CN=pgraft test $1" \
        -keyout "$CERTDIR/$1.key" -out "$CERTDIR/$1.crt" 2>/dev/null
}

# make_cert CA NAME: NAME.crt and NAME.key, signed by CA, for 127.0.0.1 and
# usable by a listener and by a dialer.
make_cert() {
    openssl req -new -newkey rsa:2048 -nodes \
        -config "$CERTDIR/openssl.cnf" -subj "/CN=$2" \
        -keyout "$CERTDIR/$2.key" -out "$CERTDIR/$2.csr" 2>/dev/null &&
    openssl x509 -req -days 2 -in "$CERTDIR/$2.csr" \
        -CA "$CERTDIR/$1.crt" -CAkey "$CERTDIR/$1.key" -CAcreateserial \
        -extfile "$CERTDIR/openssl.cnf" -extensions v3_peer \
        -out "$CERTDIR/$2.crt" 2>/dev/null &&
    chmod 600 "$CERTDIR/$2.key"
}

make_certs() {
    local n
    mkdir -p "$CERTDIR"
    cat > "$CERTDIR/openssl.cnf" <<EOF
[req]
distinguished_name = dn
prompt = no
[dn]
CN = pgraft test
[v3_ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
[v3_peer]
basicConstraints = CA:FALSE
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth,clientAuth
subjectAltName = IP:127.0.0.1
EOF
    make_ca ca && make_ca otherca || return 1
    for n in 1 2 3; do
        make_cert ca "node$n" || return 1
    done
    make_cert otherca rogue
}

log_lines() { wc -l < "$WORKDIR/node$1.log" | tr -d ' '; }

# logged_since NODE LINE PATTERN: whether the node's log has a line matching
# the extended regular expression PATTERN after line LINE.
# shellcheck disable=SC2329  # called through wait_for
logged_since() {
    awk -v start="$2" -v pattern="$3" \
        'NR > start && $0 ~ pattern { found = 1 } END { exit !found }' \
        "$WORKDIR/node$1.log"
}

create_node() {
    local n=$1
    rm -rf "$(datadir "$n")" "$(raftdir "$n")"
    "$bindir/initdb" -D "$(datadir "$n")" -U postgres --no-sync -A trust >/dev/null
    mkdir -p "$(raftdir "$n")"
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

cluster_id() { q "$1" 'SELECT "clusterID" FROM pgraft.cluster_info'; }
# shellcheck disable=SC2329  # called through wait_for
has_cluster_id() { [ -n "$(cluster_id "$1")" ]; }
# shellcheck disable=SC2329  # called through wait_for
cluster_id_is() { [ "$(cluster_id "$1")" = "$2" ]; }
# same_cluster_id WHEN: every node reports the ID the cluster started with.
same_cluster_id() {
    local n
    for n in 1 2 3; do
        wait_for 30 "the cluster ID on node$n" cluster_id_is "$n" "$cluster_id0" \
            && pass "node$n reports the same cluster ID $1" \
            || fail "node$n reports cluster ID '$(cluster_id "$n")' $1, was '$cluster_id0'"
    done
}

# agreed_leader NODES...: print the leader id if every node reports the
# same one, and it is one of NODES; fail otherwise.
# shellcheck disable=SC2329  # called through wait_for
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

# kv_get_consistent NODE KEY [TIMEOUT]: a consistent read on NODE, waiting at
# most TIMEOUT.
kv_get_consistent() {
    PGOPTIONS="-c pgraft.write_timeout=${3:-20s}" \
        q "$1" "SELECT pgraft.kv_get('$2', consistent => true)"
}
# shellcheck disable=SC2329  # called through wait_for
kv_is()    { [ "$(q "$1" "SELECT pgraft.kv_get('$2')")" = "$3" ]; }
kv_count() { q "$1" "SELECT count(*) FROM json_array_elements_text(pgraft.kv_list_keys()::json) k WHERE k LIKE '$2%'"; }
# shellcheck disable=SC2329  # called through wait_for
kv_count_is() { [ "$(kv_count "$1" "$2")" = "$3" ]; }
# kv_wide NODE: how many of the "wide" keys hold the value written for them.
kv_wide() { q "$1" "SELECT count(*) FROM json_array_elements_text(pgraft.kv_list_keys()::json) k WHERE k LIKE 'wide%' AND pgraft.kv_get(k) = repeat(md5(k), 63)"; }
# shellcheck disable=SC2329  # called through wait_for
kv_wide_is() { [ "$(kv_wide "$1")" = "$2" ]; }
# shellcheck disable=SC2329  # called through wait_for
kv_large_ok() { [ "$(q "$1" "SELECT pgraft.kv_get('blob') = repeat('0123456789', 20000)")" = "t" ]; }
# kv_entry NODE KEY: the key's value, revisions and version on the node.
kv_entry() {
    q "$1" "SELECT concat_ws('|', value, create_revision, mod_revision, version)
            FROM pgraft.kv_get_entry('$2')"
}
# shellcheck disable=SC2329  # called through wait_for
kv_entry_is() { [ "$(kv_entry "$1" "$2")" = "$3" ]; }
# worker_pid NODE: the process ID of the node's pgraft background worker, which
# has no database connection and so is not in pg_stat_activity.
worker_pid() {
    pgrep -P "$(head -n 1 "$(datadir "$1")/postmaster.pid")" -f "pgraft worker" | head -n 1
}

# shellcheck disable=SC2329  # called through wait_for
kv_revision_is() { [ "$(q "$1" "SELECT pgraft.kv_revision()")" = "$2" ]; }
# kv_digest NODE: the store revision and a digest of every key with its
# value, revisions and version.  Equal on two nodes only if their stores are.
kv_digest() {
    q "$1" "SELECT pgraft.kv_revision() || ':' || count(*) || ':' ||
                   coalesce(md5(string_agg(concat_ws('|', k, md5(e.value), e.create_revision,
                                                     e.mod_revision, e.version),
                                           ',' ORDER BY k COLLATE \"C\")), '')
            FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k,
                 pgraft.kv_get_entry(k) AS e"
}
# shellcheck disable=SC2329  # called through wait_for
kv_digest_is() { [ "$(kv_digest "$1")" = "$2" ]; }
# kv_same_everywhere WHAT NODES...: every one of NODES reaches the digest of
# the leader's store.  Nothing may be writing meanwhile.
kv_same_everywhere() {
    local what=$1 digest n
    shift
    digest=$(kv_digest "$leader")
    for n in "$@"; do
        wait_for 60 "node$n to match the leader's store" kv_digest_is "$n" "$digest" \
            && pass "node$n has the leader's values and revisions $what" \
            || fail "node$n: $(kv_digest "$n"), leader: $digest ($what)"
    done
}
# kv_rows NODE PREFIX: the keys under PREFIX with their values, in the order
# kv_get_prefix returns them.
kv_rows() { q "$1" "SELECT string_agg(key || '=' || value, ' ') FROM pgraft.kv_get_prefix('$2')"; }
# shellcheck disable=SC2329  # called through wait_for
kv_rows_are() { [ "$(kv_rows "$1" "$2")" = "$3" ]; }
# stat NODE EXPRESSION: evaluate EXPRESSION over the node's pgraft.stats.
stat() { q "$1" "SELECT $2 FROM pgraft.stats"; }
# shellcheck disable=SC2329  # called through wait_for
stat_is_true() { [ "$(stat "$1" "$2")" = "t" ]; }
# shellcheck disable=SC2329  # called through wait_for
peers_are() { [ "$(q "$1" "SELECT count(*) FROM pgraft.peer_stats WHERE $3")" = "$2" ]; }
# shellcheck disable=SC2329  # called through wait_for
role_is()  { [ "$(q "$1" "SELECT role FROM pgraft.get_nodes() WHERE node_id = $2")" = "$3" ]; }
# shellcheck disable=SC2329  # called through wait_for
not_leader() { ! is_leader "$1"; }
# shellcheck disable=SC2329  # called through wait_for
promoted() { [ "$(q "$1" "SELECT pgraft.promote_learner($2)" 2>/dev/null)" = "t" ]; }
members_are() { [ "$(q "$1" "SELECT json_array_length(pgraft.get_nodes_from_raft()::json)")" = "$2" ]; }

# member_id NODE: the member ID node NODE takes from its name.
member_id() { q 1 "SELECT pgraft.member_id('node$1')"; }
# own_id NODE: the member ID the node runs under.
own_id() { q "$1" "SELECT node_id FROM pgraft.get_cluster_status()"; }
# named_members NODE: the members NODE knows, as "name=id" in name order.
named_members() {
    q "$1" "SELECT string_agg((e->>'name') || '=' || (e->>'id'), ',' ORDER BY e->>'name')
              FROM json_array_elements(pgraft.get_nodes_from_raft()::json) e"
}
# shellcheck disable=SC2329  # called through wait_for
named_members_are() { [ "$(named_members "$1")" = "$2" ]; }
# shellcheck disable=SC2329  # called through wait_for
own_id_is() { [ "$(own_id "$1")" = "$2" ]; }

# named_leader: print the leader's ID if nodes 1 to 3 report the same one.
named_leader() {
    local n l first=""
    for n in 1 2 3; do
        l=$(leader_of "$n") || return 1
        [ -n "$l" ] && [ "$l" -gt 0 ] || return 1
        if [ -z "$first" ]; then first=$l; elif [ "$l" != "$first" ]; then return 1; fi
    done
    echo "$first"
}

others() {
    local n
    for n in 1 2 3; do
        [ "$n" = "$1" ] || printf '%s ' "$n"
    done
}

# xfer_refused NODE TARGET PATTERN: transfer_leadership(TARGET) on NODE
# fails with an error matching PATTERN.
xfer_refused() {
    local err
    err=$(q "$1" "SELECT pgraft.transfer_leadership($2)" 2>&1) && return 1
    grep -q "$3" <<< "$err"
}

# xfer_writer NODE: write keys through NODE one at a time until told to
# stop, recording which writes were acknowledged and which were not.
# shellcheck disable=SC2329  # run in the background
xfer_writer() {
    local i r
    for i in $(seq 1 300); do
        [ -e "$WORKDIR/xfer.stop" ] && break
        r=$(q "$1" "SELECT pgraft.kv_put('xfer_w_$i', 'v')" 2>/dev/null)
        if [ "$r" = "t" ]; then
            echo "$i" >> "$WORKDIR/xfer.acked"
        else
            echo "$i" >> "$WORKDIR/xfer.failed"
        fi
    done
}

# xfer_acked_on NODE: every write xfer_writer saw acknowledged is on NODE.
# shellcheck disable=SC2329  # called through wait_for
xfer_acked_on() {
    local ids
    ids=$(paste -sd, "$WORKDIR/xfer.acked")
    [ "$(q "$1" "SELECT count(*) FROM unnest(ARRAY[$ids]) i
                 WHERE pgraft.kv_get('xfer_w_' || i) = 'v'")" = "$(wc -l < "$WORKDIR/xfer.acked" | tr -d ' ')" ]
}

wait_leader() {
    # The answer that ended the wait: a second look could find an election.
    wait_for "$1" "a leader agreed by nodes ${*:2}" agreed_leader_found "${@:2}" || return 1
    echo "$agreed"
}
# shellcheck disable=SC2329  # called through wait_for
agreed_leader_found() { agreed=$(agreed_leader "$@"); }

# wait_settled_leader TIMEOUT NODES...: like wait_leader, but the leader must
# keep its term for 3 s, longer than the 2 s after which a node that hears
# nothing holds an election.  A leader that was silent for about an election
# timeout can still lose an election that began in that time, although all
# nodes name it at first.
wait_settled_leader() {
    settled=""
    wait_for "$1" "a settled leader of nodes ${*:2}" leader_settled "${@:2}" || return 1
    echo "${settled%% *}"
}
# shellcheck disable=SC2329  # called through wait_for
leader_settled() {
    local l now
    l=$(agreed_leader "$@") || { settled=""; return 1; }
    now="$l $(q "$l" "SELECT pgraft.get_term()")"
    if [ "$now" != "$settled" ]; then
        settled=$now
        settled_since=$(date +%s)
    fi
    # Whole seconds: a difference of 4 is more than 3 s.
    [ $(( $(date +%s) - settled_since )) -ge 4 ]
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
wait_for 30 "the cluster ID" has_cluster_id "$leader" \
    && pass "the cluster has an ID" || fail "the cluster has no ID"
cluster_id0=$(cluster_id "$leader")
same_cluster_id "after the first election"

# ---------------------------------------------------------------------------
log "2. replication"
for n in 1 2 3; do
    applied0[n]=$(stat "$n" entries_applied)
done
proposals0=$(stat "$leader" proposals)
committed0=$(stat "$leader" entries_committed)
timed0=$(stat "$leader" commits_timed)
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
# The worker brings pgraft.stats up to date about twice a second.
wait_for 15 "the leader's counters to move" stat_is_true "$leader" \
    "proposals >= $proposals0 + 2 AND entries_committed >= $committed0 + 2
     AND commits_timed >= $timed0 + 2 AND commit_time > 0" \
    && pass "the leader counted two proposals and timed their commits" \
    || fail "leader counters after two writes: $(q "$leader" "SELECT s FROM pgraft.stats s")"
for n in 1 2 3; do
    wait_for 15 "node$n to count the applied entries" stat_is_true "$n" \
        "entries_applied >= ${applied0[n]} + 2" \
        && pass "node$n counted two applied entries" \
        || fail "node$n entries_applied is $(stat "$n" entries_applied), was ${applied0[n]}"
done
wait_for 15 "the leader to report two caught-up peers" peers_are "$leader" 2 \
    "state = 'replicate' AND lag_entries = 0 AND active AND last_contact_ms IS NOT NULL" \
    && pass "the leader reports both peers caught up" \
    || fail "leader peer_stats: $(q "$leader" "SELECT p FROM pgraft.peer_stats p")"
for n in $(others "$leader"); do
    peers_are "$n" 0 true && pass "follower node$n reports no peers" \
        || fail "follower node$n reports peers"
done

# Revisions and conditional writes.  Four sessions try to replace the value
# they all read at the same revision: one must win, on every node's view.
rev0=$(q "$leader" "SELECT pgraft.kv_revision()")
r=$(q "$leader" "SELECT succeeded, revision FROM pgraft.kv_put_if('cas', 'start', 0)")
[ "$r" = "t|$((rev0 + 1))" ] && pass "kv_put_if created a key at the next revision" \
    || fail "kv_put_if on a new key returned '$r' at revision $rev0"
r=$(q "$leader" "SELECT succeeded, revision FROM pgraft.kv_put_if('cas', 'again', 0)")
[ "$r" = "f|$((rev0 + 1))" ] && pass "kv_put_if does not create a key that exists" \
    || fail "kv_put_if on an existing key with revision 0 returned '$r'"
cas_rev=$(q "$leader" "SELECT mod_revision FROM pgraft.kv_get_entry('cas')")
for w in 1 2 3 4; do
    q "$leader" "SELECT succeeded FROM pgraft.kv_put_if('cas', 'writer$w', $cas_rev)" \
        > "$WORKDIR/cas.$w" 2>&1 &
done
wait
won=$(cat "$WORKDIR"/cas.[1-4] | grep -cx t)
lost=$(cat "$WORKDIR"/cas.[1-4] | grep -cx f)
if [ "$won" = 1 ] && [ "$lost" = 3 ]; then
    pass "of four sessions racing kv_put_if on one revision, one succeeded"
else
    fail "racing kv_put_if: $won succeeded and $lost did not: $(cat "$WORKDIR"/cas.[1-4] | tr '\n' ' ')"
fi
winner=$(grep -lx t "$WORKDIR"/cas.[1-4] | head -n 1)
winner="writer${winner##*.}"
# Written twice in all: created at one revision, replaced at the next.
cas_entry="$winner|$cas_rev|$((cas_rev + 1))|2"
for n in 1 2 3; do
    wait_for 15 "the winning write on node$n" kv_entry_is "$n" cas "$cas_entry" \
        && pass "node$n has the winner's value at version 2" \
        || fail "node$n has '$(kv_entry "$n" cas)' for the raced key, not '$cas_entry'"
done
r=$(q "$leader" "SELECT succeeded FROM pgraft.kv_delete_if('cas', $cas_rev)")
[ "$r" = "f" ] && pass "kv_delete_if refuses a stale revision" \
               || fail "kv_delete_if with a stale revision returned '$r'"

# A transaction that compares two keys and writes two others.
q "$leader" "SELECT pgraft.kv_put('txn_a', '1'), pgraft.kv_put('txn_b', '2')" >/dev/null
txn='{"compare": [{"key": "txn_a", "target": "value", "cmp": "=", "value": "1"},
                  {"key": "txn_b", "target": "value", "cmp": "=", "value": "2"}],
      "success": [{"op": "put", "key": "txn_c", "value": "both"},
                  {"op": "put", "key": "txn_d", "value": "both"}],
      "failure": [{"op": "put", "key": "txn_c", "value": "neither"},
                  {"op": "delete", "key": "txn_d"}]}'
r=$(q "$leader" "SELECT r->>'succeeded', r->>'revision' FROM pgraft.kv_txn('$txn') AS r")
txn_rev=${r#*|}
[ "${r%|*}" = "true" ] && pass "a transaction whose compares hold took the success branch" \
    || fail "the transaction returned '$r'"
for n in 1 2 3; do
    wait_for 15 "the transaction on node$n" kv_revision_is "$n" "$txn_rev" \
        || fail "node$n did not reach revision $txn_rev"
    if [ "$(kv_entry "$n" txn_c)" = "both|$txn_rev|$txn_rev|1" ] &&
       [ "$(kv_entry "$n" txn_d)" = "both|$txn_rev|$txn_rev|1" ]; then
        pass "node$n applied both writes of the transaction at one revision"
    else
        fail "node$n after the transaction: '$(kv_entry "$n" txn_c)' and '$(kv_entry "$n" txn_d)'"
    fi
done
# One compare no longer holds: the other branch, again whole and everywhere.
q "$leader" "SELECT pgraft.kv_put('txn_b', 'changed')" >/dev/null
r=$(q "$leader" "SELECT r->>'succeeded', r->>'revision', r->'responses' FROM pgraft.kv_txn('$txn') AS r")
fail_rev=$(cut -d'|' -f2 <<< "$r")
if [ "$(cut -d'|' -f1 <<< "$r")" = "false" ] && [ "$fail_rev" = $((txn_rev + 2)) ] &&
   [ "$(cut -d'|' -f3 <<< "$r")" = '[{"op": "put"}, {"op": "delete", "deleted": 1}]' ]; then
    pass "a transaction with a compare that fails took the failure branch"
else
    fail "the second transaction returned '$r'"
fi
for n in 1 2 3; do
    wait_for 15 "the second transaction on node$n" kv_revision_is "$n" "$fail_rev" \
        || fail "node$n did not reach revision $fail_rev"
    if [ "$(kv_entry "$n" txn_c)" = "neither|$txn_rev|$fail_rev|2" ] &&
       [ "$(q "$n" "SELECT pgraft.kv_exists('txn_d')")" = "f" ]; then
        pass "node$n applied the failure branch whole"
    else
        fail "node$n after the second transaction: '$(kv_entry "$n" txn_c)'"
    fi
done
kv_same_everywhere "after conditional writes" 1 2 3

# Ranges.  The neighbours of the prefix must not show up in it, and the keys
# are written in another order than they sort in.
q "$leader" "SELECT pgraft.kv_put(k, 'v' || n)
             FROM unnest(ARRAY['rng/b', 'rng0', 'rng/a/2', 'rng', 'rng/c', 'rng/a/1', 'other/a'])
                  WITH ORDINALITY AS t(k, n)" >/dev/null
rng_rows='rng/a/1=v6 rng/a/2=v3 rng/b=v1 rng/c=v5'
rng_rev=$(q "$leader" "SELECT pgraft.kv_revision()")
follower=$(others "$leader" | awk '{print $1}')
for n in "$leader" "$follower"; do
    wait_for 15 "the prefix on node$n" kv_rows_are "$n" rng/ "$rng_rows" \
        && pass "node$n returns exactly the prefix, in order" \
        || fail "node$n returns '$(kv_rows "$n" rng/)' for the prefix, not '$rng_rows'"
    wait_for 15 "revision $rng_rev on node$n" kv_revision_is "$n" "$rng_rev" \
        || fail "node$n did not reach revision $rng_rev"
    r=$(q "$n" "SELECT string_agg(concat_ws('|', key, more, count, revision), ' ')
                FROM pgraft.kv_range('rng/a/2', 'rng/c', 1)")
    [ "$r" = "rng/a/2|t|2|$rng_rev" ] && pass "node$n limits a range and reports what is left" \
        || fail "node$n returned '$r' for a limited range at revision $rng_rev"
    r=$(q "$n" "SELECT count, revision FROM pgraft.kv_count_prefix('rng/')")
    [ "$r" = "4|$rng_rev" ] && pass "node$n counts the prefix" \
        || fail "node$n counts '$r' under the prefix at revision $rng_rev"
done

# A writer replaces five keys at a time, and sometimes deletes them all, while
# the leader and a follower are read.  Every read must find all five keys with
# one value, or none.
mix_writer=$(cat <<'EOF'
DO $body$
DECLARE
    stop timestamptz := clock_timestamp() + interval '8 seconds';
    i int := 0;
BEGIN
    WHILE clock_timestamp() < stop LOOP
        i := i + 1;
        IF i % 5 = 0 THEN
            PERFORM pgraft.kv_delete_prefix('mix/');
        ELSE
            PERFORM pgraft.kv_txn(jsonb_build_object('success',
                (SELECT jsonb_agg(jsonb_build_object('op', 'put', 'key', 'mix/' || k, 'value', i::text))
                   FROM generate_series(1, 5) k)));
        END IF;
    END LOOP;
END
$body$
EOF
)
mix_reader=$(cat <<'EOF'
DO $body$
DECLARE
    stop timestamptz := clock_timestamp() + interval '6 seconds';
    r record;
    torn int := 0;
    states int := 0;
    last_revision bigint := 0;
BEGIN
    WHILE clock_timestamp() < stop LOOP
        SELECT count(*) AS n, count(DISTINCT value) AS vals,
               count(DISTINCT mod_revision) AS revs,
               coalesce(max(revision), 0) AS revision
          INTO r FROM pgraft.kv_get_prefix('mix/');
        IF NOT ((r.n = 5 AND r.vals = 1 AND r.revs = 1) OR r.n = 0) THEN
            torn := torn + 1;
        END IF;
        IF r.revision > last_revision THEN
            states := states + 1;
            last_revision := r.revision;
        END IF;
    END LOOP;
    RAISE NOTICE 'torn=% several_states=%', torn, states > 5;
END
$body$
EOF
)
q "$leader" "$mix_writer" > "$WORKDIR/mix.writer" 2>&1 &
sleep 1
for n in "$leader" "$follower"; do
    q "$n" "$mix_reader" > "$WORKDIR/mix.$n" 2>&1 &
done
wait
for n in "$leader" "$follower"; do
    grep -q "torn=0 several_states=t" "$WORKDIR/mix.$n" \
        && pass "reads of a prefix on node$n never saw part of a write" \
        || fail "reads during writes on node$n: $(cat "$WORKDIR/mix.$n" "$WORKDIR/mix.writer")"
done

# One entry deletes the prefix on every node, and nothing else.
r=$(q "$leader" "SELECT deleted, revision - pgraft.kv_revision() FROM pgraft.kv_delete_prefix('rng/')")
[ "$r" = "4|0" ] && pass "kv_delete_prefix deleted the four keys" \
                 || fail "kv_delete_prefix returned '$r'"
for n in 1 2 3; do
    wait_for 15 "the deleted prefix on node$n" kv_rows_are "$n" rng "rng=v4 rng0=v2" \
        && pass "node$n deleted the prefix and kept its neighbours" \
        || fail "node$n has '$(kv_rows "$n" rng)' after the delete"
done
kv_same_everywhere "after deleting a prefix" 1 2 3
# Straight after another one, one follower is restarted and the other crashes.
q "$leader" "SELECT pgraft.kv_put('gone/' || k, 'x') FROM generate_series(1, 20) k" >/dev/null
r=$(q "$leader" "SELECT deleted FROM pgraft.kv_delete_prefix('gone/')")
[ "$r" = 20 ] && pass "kv_delete_prefix deleted 20 keys" || fail "kv_delete_prefix deleted '$r' of 20 keys"
"$bindir/pg_ctl" -D "$(datadir "$follower")" -m immediate -w stop >/dev/null
start_node "$follower"
kv_same_everywhere "after a crash that followed a prefix delete" "$follower"
other=$(others "$leader" | awk '{print $2}')
stop_node "$other"
start_node "$other"
kv_same_everywhere "after a restart that followed a prefix delete" "$other"
for n in "$follower" "$other"; do
    r=$(q "$n" "SELECT count FROM pgraft.kv_count_prefix('gone/')")
    [ "$r" = 0 ] && pass "the deleted prefix did not come back on node$n" \
                 || fail "node$n has $r keys of the deleted prefix"
done
leader=$(wait_leader 60 1 2 3) || fail "no leader agreed by all three nodes"

# ---------------------------------------------------------------------------
log "3. writes on a follower"
follower=$(others "$leader" | awk '{print $1}')
err=$(q "$follower" "SELECT pgraft.kv_put('nope', 'x')" 2>&1)
if grep -q "only allowed on the leader" <<< "$err" && grep -q "node $leader" <<< "$err"; then
    pass "follower refuses kv_put and names node$leader"
else
    fail "follower kv_put: $err"
fi
err=$(q "$follower" "SELECT pgraft.kv_delete_prefix('nope')" 2>&1)
grep -q "only allowed on the leader" <<< "$err" \
    && pass "follower refuses kv_delete_prefix" || fail "follower kv_delete_prefix: $err"
err=$(q "$follower" "SELECT pgraft.add_node(9, '127.0.0.1', 7999)" 2>&1)
grep -q "only allowed on the leader" <<< "$err" \
    && pass "follower refuses add_node" || fail "follower add_node: $err"

# ---------------------------------------------------------------------------
log "4. failover"
old=$leader
rest=$(others "$old")
for n in $rest; do
    changes0[n]=$(stat "$n" leader_changes)
    elections0[n]=$(stat "$n" elections)
done
stop_node "$old" && pass "leader node$old shut down promptly"
# shellcheck disable=SC2086
if leader=$(wait_leader 60 $rest); then
    pass "node$leader took over from node$old"
else
    fail "no new leader among nodes $rest"
    exit 1
fi
for n in $rest; do
    wait_for 15 "node$n to count the leader change" stat_is_true "$n" \
        "leader_changes > ${changes0[n]}" \
        && pass "node$n counted the leader change" \
        || fail "node$n leader_changes is $(stat "$n" leader_changes), was ${changes0[n]}"
done
wait_for 15 "node$leader to count its election" stat_is_true "$leader" \
    "elections > ${elections0[leader]}" \
    && pass "node$leader counted the election it won" \
    || fail "node$leader elections is $(stat "$leader" elections), was ${elections0[leader]}"
r=$(q "$leader" "SELECT pgraft.kv_put('after_failover', 'yes')")
[ "$r" = "t" ] && pass "kv_put on the new leader returned true" \
               || fail "kv_put on the new leader returned '$r'"
start_node "$old"
wait_for 60 "node$old to catch up" kv_is "$old" after_failover yes \
    && pass "node$old caught up after restarting" || fail "node$old did not catch up"
leader=$(wait_leader 30 1 2 3) && pass "all three agree on node$leader again" \
    || fail "nodes disagree on the leader after the restart"
same_cluster_id "after the failover"

# ---------------------------------------------------------------------------
log "5. snapshot catch-up"
lagger=$(others "$leader" | awk '{print $1}')
stop_node "$lagger"
# 1600 writes from ten sessions at once, each overwriting its own 20 keys
# eight times: enough log for the leader to snapshot and compact past
# everything the stopped node has.
for w in 0 1 2 3 4 5 6 7 8 9; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 8) r, generate_series(1, 20) k
                 WHERE pgraft.kv_put('snap_${w}_' || k, 'r' || r)" >/dev/null &
done
wait
r=$(kv_count "$leader" snap_)
[ "$r" = 200 ] && pass "leader holds 200 keys" || fail "leader holds $r keys"
# A store larger than a fixed table could hold: 1100 more keys with values of
# about 2 kB, and one value of 200 kB, which is larger than a slot of the
# apply queue and than one raft message batch.
for w in 0 1 2 3 4 5 6 7 8 9; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 110) k
                 WHERE pgraft.kv_put('wide${w}x' || k, repeat(md5('wide${w}x' || k), 63))" >/dev/null &
done
wait
r=$(q "$leader" "SELECT pgraft.kv_put('blob', repeat('0123456789', 20000))")
[ "$r" = "t" ] && pass "kv_put of a 200 kB value returned true" \
               || fail "kv_put of a 200 kB value returned '$r'"
r=$(kv_count "$leader" wide)
[ "$r" = 1100 ] && pass "leader holds 1100 more keys" || fail "leader holds $r of 1100 keys"
r=$(q "$leader" "SELECT num_entries > 1300 AND total_bytes > 2400000 FROM pgraft.kv_store_status")
[ "$r" = "t" ] && pass "leader reports the size of the store" \
               || fail "leader's kv_store_status does not show the store's size"
for n in $(others "$lagger"); do
    wait_for 60 "the large value on node$n" kv_large_ok "$n" \
        && pass "node$n holds the 200 kB value" || fail "node$n lacks the 200 kB value"
    wait_for 60 "the wide keys on node$n" kv_wide_is "$n" 1100 \
        && pass "node$n holds all 1100 values of 2 kB" \
        || fail "node$n holds $(kv_wide "$n") of 1100 values of 2 kB"
done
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
grep -q "restored the store from raft snapshot" "$WORKDIR/node$lagger.log" \
    && pass "node$lagger restored its store from a snapshot" \
    || fail "node$lagger never restored its store from a snapshot"
wait_for 60 "the wide keys on node$lagger" kv_wide_is "$lagger" 1100 \
    && pass "node$lagger got all 1100 values of 2 kB from the snapshot" \
    || fail "node$lagger has $(kv_wide "$lagger") of 1100 values of 2 kB"
wait_for 30 "the large value on node$lagger" kv_large_ok "$lagger" \
    && pass "node$lagger got the 200 kB value" || fail "node$lagger lacks the 200 kB value"
# The snapshot carries the revisions: the node that was restored from it
# reports the same ones as the nodes that applied every write.
kv_same_everywhere "after catching up from a snapshot" 1 2 3
r=$(kv_entry "$lagger" cas)
[ "$r" = "$cas_entry" ] && pass "node$lagger has the raced key's revisions from the snapshot" \
    || fail "node$lagger has '$r' for the raced key, not '$cas_entry'"

# The counters start again when the server does, so look before the restarts.
# They are published a little after the fact.
wait_for 10 "node$lagger to count the snapshot" \
    stat_is_true "$lagger" "snapshots_received >= 1" \
    && pass "node$lagger counted the snapshot it received" \
    || fail "node$lagger snapshots_received is $(stat "$lagger" snapshots_received)"

# The store survives a restart.  A fast shutdown saves it, so the node reads
# it back whole; after an immediate one the file is as old as the last
# periodic save, and the raft log supplies the rest.
stop_node "$lagger"
loads=$(grep -c "pgraft_kv: loaded store from" "$WORKDIR/node$lagger.log")
start_node "$lagger"
wait_for 60 "node$lagger to read its store" kv_wide_is "$lagger" 1100 \
    && pass "node$lagger holds all 1100 values after a restart" \
    || fail "node$lagger has $(kv_wide "$lagger") of 1100 values after a restart"
kv_large_ok "$lagger" && pass "node$lagger holds the 200 kB value after a restart" \
    || fail "node$lagger lacks the 200 kB value after a restart"
[ "$(grep -c "pgraft_kv: loaded store from" "$WORKDIR/node$lagger.log")" -gt "$loads" ] \
    && pass "node$lagger read the store from its file" \
    || fail "node$lagger did not read the store from its file"
kv_same_everywhere "after a restart" "$lagger"
r=$(q "$leader" "SELECT pgraft.kv_put('after_restart', 'yes')")
[ "$r" = "t" ] && pass "kv_put after the restart returned true" \
               || fail "kv_put after the restart returned '$r'"
wait_for 60 "node$lagger to apply a new write" kv_is "$lagger" after_restart yes \
    && pass "node$lagger applies new writes" || fail "node$lagger does not apply new writes"
"$bindir/pg_ctl" -D "$(datadir "$lagger")" -m immediate -w stop >/dev/null
start_node "$lagger"
wait_for 60 "node$lagger to recover its store" kv_is "$lagger" after_restart yes \
    && pass "node$lagger recovered its store after a crash" \
    || fail "node$lagger lost a write in a crash"
wait_for 60 "the wide keys on node$lagger" kv_wide_is "$lagger" 1100 \
    && pass "node$lagger holds all 1100 values after a crash" \
    || fail "node$lagger has $(kv_wide "$lagger") of 1100 values after a crash"
kv_same_everywhere "after a crash" "$lagger"
# A conditional write still sees the same revision on the recovered node.
r=$(q "$leader" "SELECT succeeded FROM pgraft.kv_put_if('after_restart', 'again',
                 (SELECT mod_revision FROM pgraft.kv_get_entry('after_restart')))")
[ "$r" = "t" ] && pass "kv_put_if on the revision read back succeeded" \
               || fail "kv_put_if on the revision read back returned '$r'"
kv_same_everywhere "after a conditional write" 1 2 3

# A deleted key is gone everywhere and its space is given back.
before=$(q "$leader" "SELECT total_bytes FROM pgraft.kv_store_status")
r=$(q "$leader" "SELECT pgraft.kv_delete('blob')")
[ "$r" = "t" ] && pass "kv_delete of the 200 kB value returned true" \
               || fail "kv_delete of the 200 kB value returned '$r'"
r=$(q "$leader" "SELECT $before - total_bytes >= 200000 FROM pgraft.kv_store_status")
[ "$r" = "t" ] && pass "the store shrank by the deleted value" \
               || fail "the store did not shrink by the deleted value"
for n in 1 2 3; do
    wait_for 30 "the delete on node$n" kv_is "$n" blob "" \
        && pass "node$n no longer has the 200 kB value" || fail "node$n still has the 200 kB value"
done
wait_for 15 "the snapshot to be counted" stat_is_true "$leader" "snapshots_sent >= 1" \
    && pass "leader counted the snapshot it sent" \
    || fail "leader snapshots_sent is $(stat "$leader" snapshots_sent)"
stat_is_true "$leader" "peer_send_failures >= 1" \
    && pass "leader counted failed sends to the stopped node" \
    || fail "leader peer_send_failures is $(stat "$leader" peer_send_failures)"
same_cluster_id "after the snapshot"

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
rm -rf "$(raftdir "$victim")"
mkdir -p "$(raftdir "$victim")"
configure "$victim" existing "$TOKEN" 1 2 3
r=$(q "$leader" "SELECT pgraft.add_node($victim, '127.0.0.1', $(peerport "$victim"))")
[ "$r" = "t" ] && pass "add_node($victim) returned true" \
               || fail "add_node($victim) returned '$r'"
start_node "$victim"
wait_for 120 "node$victim to rejoin" kv_is "$victim" snap_9_20 r8 \
    && pass "node$victim rejoined and caught up" || fail "node$victim did not catch up"
wait_for 30 "three members" members_are "$leader" 3 \
    && pass "leader lists three members" || fail "leader does not list three members"
same_cluster_id "after the rejoin"

# A cluster of its own that happens to use the same token.
create_node 4
configure 4 new "$TOKEN" 4
echo "log_min_messages = debug1" >> "$(datadir 4)/postgresql.conf"
start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
wait_for 60 "the ID of node4's cluster" has_cluster_id 4 \
    && [ "$(cluster_id 4)" != "$cluster_id0" ] \
    && pass "another cluster with the same token has another ID" \
    || fail "another cluster with the same token has the ID '$(cluster_id 4)'"
stop_node 4

# ---------------------------------------------------------------------------
log "7. learners"
create_node 4
configure 4 existing "$TOKEN" 1 2 3 4
r=$(q "$leader" "SELECT pgraft.add_learner(4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] && pass "add_learner(4) returned true" \
               || fail "add_learner(4) returned '$r'"
wait_for 15 "node4 listed as a learner" role_is "$leader" 4 learner \
    && pass "leader lists node4 as a learner" || fail "leader does not list node4 as a learner"
wait_for 15 "four members" members_are "$leader" 4
r=$(q "$leader" "SELECT \"IsLearner\" FROM pgraft.member_details WHERE \"ID\" = '4'")
[ "$r" = "true" ] && pass "member_details marks node4 as a learner" \
                  || fail "member_details reports IsLearner '$r' for node4"
members_are "$leader" 4 && pass "leader lists four members" \
                        || fail "leader does not list four members"

# The learner has not started yet, so it holds nothing.
r=$(q "$leader" "SELECT pgraft.promote_learner(4)" 2>&1)
if grep -q "has not caught up" <<< "$r" && grep -qx "f" <<< "$r"; then
    pass "promote_learner refuses a learner that has not caught up"
else
    fail "promote_learner before catch-up: $r"
fi
r=$(q "$leader" "SELECT pgraft.add_node(4, '127.0.0.1', $(peerport 4))" 2>&1)
if grep -q "is a learner" <<< "$r" && grep -qx "f" <<< "$r"; then
    pass "add_node does not promote a learner"
else
    fail "add_node on a learner: $r"
fi
role_is "$leader" 4 learner && pass "node4 is still a learner" \
                            || fail "node4 is no longer a learner"

start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
wait_for 120 "node4 to catch up" kv_is 4 snap_9_20 r8 \
    && pass "the learner received the log" || fail "the learner did not catch up"
wait_for 15 "node4 to know its role" role_is 4 4 learner \
    && pass "node4 reports itself as a learner" || fail "node4 does not report itself as a learner"
# shellcheck disable=SC2329  # called through wait_for
progress_shown() {
    [ "$(q "$1" "SELECT match_index > 0 FROM pgraft.get_nodes() WHERE node_id = $2")" = "t" ]
}
wait_for 15 "the progress of node4" progress_shown "$leader" 4 \
    && pass "leader reports the learner's progress" \
    || fail "leader reports no progress for node4"

# With both other voters down, the leader and the learner are two of four
# members but one of three voters: nothing may commit, and the leader may
# not stay in office on the learner's word.
lv1=$(others "$leader" | awk '{print $1}')
lv2=$(others "$leader" | awk '{print $2}')
stop_node "$lv1"
stop_node "$lv2"
r=$(q "$leader" "SELECT pgraft.kv_put('learner_only', 'x')" 2>&1)
grep -qx "t" <<< "$r" && fail "a write committed with only the leader and a learner" \
                      || pass "a write with only the leader and a learner did not commit"
kv_is "$leader" learner_only "" && kv_is 4 learner_only "" \
    && pass "the write is visible on neither node" || fail "the write was applied"
wait_for 60 "node$leader to step down" not_leader "$leader" \
    && pass "the leader stepped down without a quorum of voters" \
    || fail "the leader stayed in office with only a learner"
is_leader 4 && fail "the learner became the leader" || pass "the learner did not become the leader"
start_node "$lv1"
start_node "$lv2"
if leader=$(wait_leader 60 1 2 3); then
    pass "node$leader leads again with the voters back"
else
    fail "no leader after the voters returned"
    exit 1
fi

r=$(q "$leader" "SELECT pgraft.kv_put('before_promote', 'yes')")
[ "$r" = "t" ] && pass "kv_put with the voters back returned true" \
               || fail "kv_put with the voters back returned '$r'"
r=$(kv_get_consistent 4 before_promote 2>&1)
[ "$r" = "yes" ] && pass "a consistent read on the learner returns the last write" \
                 || fail "a consistent read on the learner returned '$r'"
wait_for 60 "before_promote on node4" kv_is 4 before_promote yes \
    && pass "the learner is up to date" || fail "the learner is not up to date"
wait_for 60 "node4 to be promoted" promoted "$leader" 4 \
    && pass "promote_learner(4) returned true" || fail "promote_learner(4) did not succeed"
wait_for 15 "node4 listed as a voter" role_is "$leader" 4 voter \
    && pass "leader lists node4 as a voter" || fail "leader does not list node4 as a voter"
wait_for 15 "node4 to know its role" role_is 4 4 voter \
    && pass "node4 reports itself as a voter" || fail "node4 does not report itself as a voter"

# Four voters need three to commit: with one of the old voters down, a
# write commits only if the promoted node is counted.
lv1=$(others "$leader" | awk '{print $1}')
stop_node "$lv1"
r=$(q "$leader" "SELECT pgraft.kv_put('after_promote', 'yes')")
[ "$r" = "t" ] && pass "a write commits with the promoted node in the quorum" \
               || fail "kv_put after the promotion returned '$r'"
start_node "$lv1"
wait_for 60 "node$lv1 to catch up" kv_is "$lv1" after_promote yes \
    && pass "node$lv1 caught up" || fail "node$lv1 did not catch up"

# Back to three members for the rest of the test.
leader=$(wait_leader 30 1 2 3) || fail "no leader agreed by nodes 1 2 3"
r=$(q "$leader" "SELECT pgraft.remove_node(4)")
[ "$r" = "t" ] && pass "remove_node(4) returned true" \
               || fail "remove_node(4) returned '$r'"
wait_for 15 "three members" members_are "$leader" 3 \
    && pass "leader lists three members" || fail "leader does not list three members"
stop_node 4
# The next step reads node 4's log from the start.
mv "$WORKDIR/node4.log" "$WORKDIR/node4-learner.log"

# ---------------------------------------------------------------------------
log "8. membership from a snapshot"
# A learner joins and every node applies the change.  It is then removed
# while one node is down for longer than the leader keeps its log, so that
# node never sees the removal as a log entry: it has to take the membership
# from the snapshot it catches up from.
create_node 4
configure 4 existing "$TOKEN" 1 2 3 4
r=$(q "$leader" "SELECT pgraft.add_learner(4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] && pass "add_learner(4) returned true" \
               || fail "add_learner(4) returned '$r'"
for n in 1 2 3; do
    wait_for 60 "node4 as a learner on node$n" role_is "$n" 4 learner \
        && pass "node$n lists node4 as a learner" || fail "node$n does not list node4 as a learner"
done
lagger=$(others "$leader" | awk '{print $1}')
installed=$(grep -c "installed snapshot at index" "$WORKDIR/node$lagger.log" || true)
stop_node "$lagger"
r=$(q "$leader" "SELECT pgraft.remove_node(4)")
[ "$r" = "t" ] && pass "remove_node(4) returned true" \
               || fail "remove_node(4) returned '$r'"
wait_for 15 "three members" members_are "$leader" 3 \
    && pass "leader lists three members" || fail "leader does not list three members"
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
leader=$(wait_leader 30 1 2 3) || fail "no leader agreed by nodes 1 2 3"

# ---------------------------------------------------------------------------
log "9. membership after a restart"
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
log "10. peer authentication"
# Peers with the lower raft ID dial the higher ones, so the impostor lists
# itself first: as ID 1 it dials nodes 2 and 3 claiming to be node 1, with
# the wrong token.
term_before=$(q "$leader" "SELECT pgraft.get_term()")
create_node 4
configure 4 new wrong-token 4 2 3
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

# ---------------------------------------------------------------------------
log "11. commit waits"
# With the leader's worker stopped, commands are queued but never proposed,
# so every wait below can only end through the timeout or a cancel.  The
# other nodes may elect a new leader meanwhile; that is settled at the end.
waiter=$leader
member=$(others "$waiter" | awk '{print $1}')
wpid=$(worker_pid "$waiter")
# client_id_in TEXT: the client id a warning or error context names.
client_id_in() { grep -o 'client_id "[^"]*"' <<< "$1" | head -n 1 | cut -d'"' -f2; }
# shellcheck disable=SC2329  # called through wait_for
in_command_status() {
    [ "$(q "$waiter" "SELECT count(*) FROM pgraft.command_status WHERE client_id = '$1'")" = 1 ]
}
# shellcheck disable=SC2329  # called through wait_for
is_waiting() {
    [ "$(q "$waiter" "SELECT count(*) FROM pg_stat_activity
                      WHERE application_name = 'pgraft_wait_cancel'
                        AND wait_event IS NOT NULL
                        AND query LIKE '%wait_cancelled%'")" = 1 ]
}
if [ -n "$wpid" ] && kill -STOP "$wpid"; then
    t0=$(date +%s)
    out=$(PGOPTIONS="-c pgraft.write_timeout=300ms" \
          q "$waiter" "SELECT coalesce(pgraft.kv_put('wait_short', 'x')::text, 'null')" 2>&1)
    took=$(( $(date +%s) - t0 ))
    cid_put=$(client_id_in "$out")
    if grep -q "was not confirmed within 300 ms" <<< "$out" \
            && grep -q "^null$" <<< "$out" && [ "$took" -le 5 ] && [ -n "$cid_put" ]; then
        pass "kv_put gave up after pgraft.write_timeout and returned NULL"
    else
        fail "kv_put with a short pgraft.write_timeout (${took}s): $out"
    fi

    # Adding a node that is already a member changes nothing if it is
    # carried out later.
    out=$(PGOPTIONS="-c pgraft.write_timeout=300ms" \
          q "$waiter" "SELECT coalesce(pgraft.add_node($member, '127.0.0.1', $(peerport "$member"))::text, 'null')" 2>&1)
    cid_add=$(client_id_in "$out")
    if grep -q "was not confirmed within 300 ms" <<< "$out" && grep -q "^null$" <<< "$out" \
            && [ -n "$cid_add" ]; then
        pass "add_node gave up after pgraft.write_timeout and returned NULL"
    else
        fail "add_node with a short pgraft.write_timeout: $out"
    fi

    t0=$(date +%s)
    out=$(PGOPTIONS="-c pgraft.write_timeout=0 -c statement_timeout=300ms" \
          q "$waiter" "SELECT pgraft.kv_put('wait_statement_timeout', 'x')" 2>&1)
    took=$(( $(date +%s) - t0 ))
    cid_st=$(client_id_in "$out")
    if grep -q "canceling statement due to statement timeout" <<< "$out" \
            && grep -q "pgraft.command_status" <<< "$out" \
            && [ "$took" -le 5 ] && [ -n "$cid_st" ]; then
        pass "a statement timeout ended the wait and the error names the command"
    else
        fail "kv_put under statement_timeout (${took}s): $out"
    fi

    PGAPPNAME=pgraft_wait_cancel PGOPTIONS="-c pgraft.write_timeout=0" \
        q "$waiter" "SELECT pgraft.kv_put('wait_cancelled', 'x')" \
        > "$WORKDIR/wait_cancel.out" 2>&1 &
    cancel_job=$!
    if wait_for 15 "the backend to wait for its command" is_waiting; then
        t0=$(date +%s)
        q "$waiter" "SELECT pg_cancel_backend(pid) FROM pg_stat_activity
                     WHERE application_name = 'pgraft_wait_cancel'" >/dev/null
        wait "$cancel_job"
        took=$(( $(date +%s) - t0 ))
        out=$(cat "$WORKDIR/wait_cancel.out")
        cid_cancel=$(client_id_in "$out")
        if grep -q "canceling statement due to user request" <<< "$out" \
                && grep -q "pgraft.command_status" <<< "$out" \
                && [ "$took" -le 5 ] && [ -n "$cid_cancel" ]; then
            pass "pg_cancel_backend() ended the wait and the error names the command"
        else
            fail "cancelled kv_put (${took}s): $out"
        fi
    else
        fail "the backend never waited for its command"
        q "$waiter" "SELECT pg_terminate_backend(pid) FROM pg_stat_activity
                     WHERE application_name = 'pgraft_wait_cancel'" >/dev/null
        wait "$cancel_job"
        cid_cancel=""
    fi

    kill -CONT "$wpid"

    # None of the commands was withdrawn, so each can still be looked up.
    for cid in "$cid_put" "$cid_add" "$cid_st" "$cid_cancel"; do
        if [ -n "$cid" ] && wait_for 15 "command $cid" in_command_status "$cid"; then
            pass "pgraft.command_status shows $cid"
        else
            fail "pgraft.command_status does not show '$cid'"
        fi
    done
    leader=$(wait_settled_leader 60 1 2 3) && pass "all three agree on node$leader afterwards" \
        || fail "nodes disagree on the leader after the worker resumed"
    r=$(q "$leader" "SELECT pgraft.kv_put('after_waits', 'yes')")
    [ "$r" = "t" ] && pass "kv_put with the default timeout returned true" \
                   || fail "kv_put after the wait tests returned '$r'"
else
    fail "could not stop the pgraft worker of node$waiter (pid '$wpid')"
fi

# ---------------------------------------------------------------------------
log "12. leadership transfer"
old=$leader
target=$(others "$old" | awk '{print $1}')

xfer_refused "$target" "$old" "only be transferred from the leader" \
    && pass "follower refuses transfer_leadership" \
    || fail "follower did not refuse transfer_leadership"
xfer_refused "$old" 9 "node 9 is not a voting member" \
    && pass "a node that is not a member is refused as a target" \
    || fail "transfer to node 9 was not refused as expected"
is_leader "$old" && pass "node$old is still the leader after the refusals" \
                 || fail "node$old lost leadership to a refused transfer"

# Writes keep arriving at the leader while it hands over.  Those it
# acknowledged must survive; only writes that meet the transfer may fail.
rm -f "$WORKDIR"/xfer.stop "$WORKDIR"/xfer.acked "$WORKDIR"/xfer.failed
touch "$WORKDIR/xfer.acked" "$WORKDIR/xfer.failed"
xfer_writer "$old" &
writer=$!
wait_for 30 "the writer to get going" test -s "$WORKDIR/xfer.acked"
sleep 1
failed_before=$(wc -l < "$WORKDIR/xfer.failed" | tr -d ' ')
r=$(q "$old" "SELECT pgraft.transfer_leadership($target)")
touch "$WORKDIR/xfer.stop"
wait "$writer"
[ "$r" = "$target" ] && pass "transfer_leadership($target) returned $target" \
                     || fail "transfer_leadership($target) returned '$r'"
if leader=$(wait_leader 30 1 2 3) && [ "$leader" = "$target" ]; then
    pass "all three nodes follow node$target"
else
    fail "leader after the transfer is '$leader', expected $target"
fi
[ "$failed_before" = 0 ] && pass "no write failed before the transfer" \
    || fail "$failed_before writes failed before the transfer"
acked=$(wc -l < "$WORKDIR/xfer.acked" | tr -d ' ')
log "      $acked writes acknowledged, $(wc -l < "$WORKDIR/xfer.failed" | tr -d ' ') met the transfer"
[ "$acked" -gt 0 ] && pass "writes were acknowledged up to the transfer" \
                   || fail "no write was acknowledged before the transfer"
for n in 1 2 3; do
    wait_for 30 "acknowledged writes on node$n" xfer_acked_on "$n" \
        && pass "node$n has every acknowledged write" \
        || fail "node$n is missing acknowledged writes"
done
r=$(q "$target" "SELECT count(*) FROM generate_series(1, 20) k
                 WHERE pgraft.kv_put('xfer_after_' || k, 'v')")
[ "$r" = 20 ] && pass "all 20 writes on the new leader succeeded" \
              || fail "$r of 20 writes on the new leader succeeded"
is_leader "$old" && fail "node$old still reports is_leader()" \
                 || pass "node$old stepped down"

# Without an argument the most up to date follower takes over.
r=$(q "$leader" "SELECT pgraft.transfer_leadership()")
if [ -n "$r" ] && [ "$r" != "$leader" ] && [[ " $(others "$leader")" == *" $r "* ]]; then
    pass "transfer_leadership() handed over to node$r"
else
    fail "transfer_leadership() returned '$r'"
fi
if leader=$(wait_leader 30 1 2 3) && [ "$leader" = "$r" ]; then
    pass "all three nodes follow node$leader"
else
    fail "leader after the transfer is '$leader', expected '$r'"
fi

# A stopped member is refused by name and passed over when none is named.
down=$(others "$leader" | awk '{print $1}')
up=$(others "$leader" | awk '{print $2}')
stop_node "$down"
wait_for 30 "node$down to be seen as unreachable" \
        xfer_refused "$leader" "$down" "node $down is not reachable" \
    && pass "a member that is down is refused as a target" \
    || fail "transfer to stopped node$down was not refused as expected"
is_leader "$leader" && pass "node$leader is still the leader" \
                    || fail "node$leader lost leadership to a refused transfer"
r=$(q "$leader" "SELECT pgraft.transfer_leadership()")
[ "$r" = "$up" ] && pass "transfer_leadership() passed over node$down for node$up" \
                 || fail "transfer_leadership() returned '$r', expected $up"
start_node "$down"
if leader=$(wait_leader 60 1 2 3) && [ "$leader" = "$up" ]; then
    pass "all three nodes follow node$up"
else
    fail "leader after the transfer is '$leader', expected $up"
fi

# ---------------------------------------------------------------------------
log "13. disaster recovery"
# The survivor is a follower, so the leader is among the nodes that are lost.
survivor=$(others "$leader" | awk '{print $1}')
lost1=$(others "$survivor" | awk '{print $1}')
lost2=$(others "$survivor" | awk '{print $2}')
survivor_log="$WORKDIR/node$survivor.log"
r=$(q "$leader" "SELECT pgraft.kv_put('before_disaster', 'kept')")
[ "$r" = "t" ] && pass "kv_put before the disaster returned true" \
               || fail "kv_put before the disaster returned '$r'"
wait_for 15 "before_disaster on node$survivor" kv_is "$survivor" before_disaster kept \
    && pass "node$survivor holds the value" || fail "node$survivor does not hold the value"

# With one of the other members still running, the recovery must be refused.
stop_node "$lost1"
echo "pgraft.force_new_cluster = on" >> "$(datadir "$survivor")/postgresql.conf"
stop_node "$survivor"
start_node "$survivor"
wait_for 30 "the recovery to be refused" grep -q "pgraft.force_new_cluster refused" "$survivor_log" \
    && pass "recovery refused while node$lost2 still answers" \
    || fail "recovery was not refused while node$lost2 still answers"
if grep -q "is now the only member" "$survivor_log"; then
    fail "node$survivor recovered the cluster with node$lost2 still running"
fi

# Now the second node is lost too, and both lose their raft state.
stop_node "$lost2"
rm -rf "$(raftdir "$lost1")" "$(raftdir "$lost2")"
stop_node "$survivor"
start_node "$survivor"
wait_for 60 "node$survivor to lead alone" is_leader "$survivor" \
    && pass "node$survivor leads the recovered cluster" \
    || fail "node$survivor did not become leader after the recovery"
grep -q "is now the only member" "$survivor_log" \
    && pass "the recovery is reported in the server log" \
    || fail "the recovery is not reported in the server log"
grep -q '"pgraft.force_new_cluster" is on' "$survivor_log" \
    && pass "the server log warns that the setting is on" \
    || fail "no warning that the setting is on"
wait_for 15 "one member" members_are "$survivor" 1 \
    && pass "node$survivor lists one member" || fail "node$survivor does not list one member"
kv_is "$survivor" before_disaster kept \
    && pass "the last committed write survived" || fail "the last committed write is gone"
r=$(q "$survivor" "SELECT count(*) FROM json_array_elements_text(pgraft.kv_list_keys()::json) k
                   WHERE k LIKE 'snap_%' AND pgraft.kv_get(k) = 'r8'")
[ "$r" = 200 ] && pass "all 200 earlier values survived" \
    || fail "$r of 200 earlier values survived"
r=$(q "$survivor" "SELECT pgraft.kv_put('after_disaster', 'ok')")
[ "$r" = "t" ] && pass "kv_put on the recovered cluster returned true" \
               || fail "kv_put on the recovered cluster returned '$r'"

# Two fresh nodes take the lost members' places, one at a time: once the
# first is added, nothing commits until it is running.
for n in $lost1 $lost2; do
    mkdir -p "$(raftdir "$n")"
    configure "$n" existing "$TOKEN" 1 2 3
    r=$(q "$survivor" "SELECT pgraft.add_node($n, '127.0.0.1', $(peerport "$n"))")
    [ "$r" = "t" ] && pass "add_node($n) returned true" \
                   || fail "add_node($n) returned '$r'"
    start_node "$n"
    wait_for 120 "node$n to catch up" kv_is "$n" after_disaster ok \
        && pass "fresh node$n joined and caught up" || fail "fresh node$n did not catch up"
done
wait_for 30 "three members" members_are "$survivor" 3 \
    && pass "node$survivor lists three members" \
    || fail "node$survivor does not list three members"
leader=$(wait_leader 60 1 2 3) && pass "all three agree on node$leader" \
    || fail "nodes disagree on the leader after the recovery"
for n in $lost1 $lost2; do
    kv_is "$n" before_disaster kept \
        && pass "node$n holds the write from before the disaster" \
        || fail "node$n does not hold the write from before the disaster"
done

# The setting is still on.  A restart must not remove the new members.
stop_node "$survivor"
start_node "$survivor"
wait_for 30 "the setting to be ignored" grep -q "already recovered the cluster" "$survivor_log" \
    && pass "a restart with the setting left on ignores it" \
    || fail "a restart with the setting left on did not report ignoring it"
leader=$(wait_leader 60 1 2 3) && pass "all three agree on node$leader after the restart" \
    || fail "nodes disagree on the leader after the restart"
members_are "$leader" 3 && pass "membership unchanged" || fail "membership changed"

# Turning it off forgets the recovery, so the setting can be used again.
echo "pgraft.force_new_cluster = off" >> "$(datadir "$survivor")/postgresql.conf"
stop_node "$survivor"
start_node "$survivor"
wait_for 30 "the recovery record to go" test ! -e "$(raftdir "$survivor")/pgraft_recovery.json" \
    && pass "the recovery record is removed once the setting is off" \
    || fail "the recovery record is still there with the setting off"
leader=$(wait_leader 60 1 2 3) && pass "all three agree on node$leader at the end" \
    || fail "nodes disagree on the leader at the end"
same_cluster_id "after the recovery"

# ---------------------------------------------------------------------------
log "14. TLS"
if ! command -v openssl >/dev/null 2>&1; then
    fail "the openssl command is needed to make the test certificates"
elif ! make_certs; then
    fail "could not make the test certificates"
else
    # One node with TLS in a cluster without it.  Which side dials depends on
    # the raft IDs, so each side has two ways to say what is wrong.
    first=$(others "$leader" | awk '{print $1}')
    rest=$(others "$first")
    declare -a mark
    for n in 1 2 3; do
        mark[n]=$(log_lines "$n")
    done
    stop_node "$first"
    configure_tls "$first" "node$first"
    start_node "$first"
    wait_for 30 "node$first to report peers without TLS" logged_since "$first" "${mark[first]}" \
            "does not use TLS, but this node does|connected without TLS, which this node requires" \
        && pass "node$first, with TLS, says its peers do not use it" \
        || fail "node$first did not report that its peers do not use TLS"
    mixed=0
    for n in $rest; do
        wait_for 30 "node$n to report a peer with TLS" logged_since "$n" "${mark[n]}" \
                "requires TLS, but this node does not use it|started a TLS handshake, but this node does not use TLS" \
            && mixed=$((mixed + 1))
    done
    [ "$mixed" = 2 ] && pass "the nodes without TLS say node$first uses it" \
                     || fail "$mixed of 2 nodes without TLS reported that node$first uses it"
    # shellcheck disable=SC2086
    leader=$(wait_leader 30 $rest) && pass "node$leader leads the two nodes without TLS" \
        || fail "no leader among nodes $rest"

    # TLS with client certificate authentication on all three.
    for n in $rest; do
        stop_node "$n"
        configure_tls "$n" "node$n"
    done
    for n in $rest; do
        start_node "$n"
    done
    if leader=$(wait_leader 60 1 2 3); then
        pass "node$leader elected with TLS on all three nodes"
    else
        fail "no leader agreed by all three nodes with TLS"
        exit 1
    fi
    tls_nodes=0
    for n in 1 2 3; do
        grep -q "peer transport uses TLS with client certificate authentication" \
            "$WORKDIR/node$n.log" && tls_nodes=$((tls_nodes + 1))
    done
    [ "$tls_nodes" = 3 ] && pass "all three nodes report TLS with client certificates" \
                         || fail "$tls_nodes of 3 nodes report TLS with client certificates"
    if grep -E -q '"pgraft\.(cert_file|key_file|trusted_ca_file|client_cert_auth)" is set but has no effect' \
            "$WORKDIR"/node[123].log; then
        fail "a TLS setting is reported as having no effect"
    else
        pass "no TLS setting is reported as having no effect"
    fi
    r=$(q "$leader" "SELECT pgraft.kv_put('over_tls', 'yes')")
    [ "$r" = "t" ] && pass "kv_put on the leader returned true" \
                   || fail "kv_put on the leader returned '$r'"
    for n in 1 2 3; do
        wait_for 15 "over_tls on node$n" kv_is "$n" over_tls yes \
            && pass "node$n reads the value" || fail "node$n does not read the value"
    done

    # A peer with the right token whose certificate is signed by another CA.
    # As in step 8 it lists itself first, so that it dials nodes 2 and 3; it
    # trusts the cluster's CA, so it is the cluster that turns it away.
    term_before=$(q "$leader" "SELECT pgraft.get_term()")
    for n in 2 3; do
        mark[n]=$(log_lines "$n")
    done
    create_node 4
    configure 4 new "$TOKEN" 4 2 3
    configure_tls 4 rogue
    start_node 4
    refused=0
    for n in 2 3; do
        wait_for 30 "node$n to refuse the certificate" logged_since "$n" "${mark[n]}" \
                "rejecting peer connection from .*TLS handshake failed" \
            && refused=$((refused + 1))
    done
    [ "$refused" = 2 ] && pass "nodes 2 and 3 refuse the peer with the untrusted certificate" \
                       || fail "$refused of 2 nodes refused the peer with the untrusted certificate"
    stop_node 4
    members_are "$leader" 3 && pass "membership unchanged" || fail "membership changed"
    l=$(wait_leader 30 1 2 3) && [ "$l" = "$leader" ] \
        && pass "node$leader is still the leader" || fail "leadership changed to '$l'"
    [ "$(q "$leader" "SELECT pgraft.get_term()")" = "$term_before" ] \
        && pass "term unchanged" || fail "term changed"
fi

# ---------------------------------------------------------------------------
log "15. data directory"

# refused_data_dir VALUE PATTERN WHAT: start node 4 with pgraft.data_dir set
# to VALUE and expect its log to match PATTERN.  PostgreSQL itself starts;
# only raft does not.
refused_data_dir() {
    local mark
    echo "pgraft.data_dir = '$1'" >> "$(datadir 4)/postgresql.conf"
    mark=$(log_lines 4 2>/dev/null || echo 0)
    start_node 4
    wait_for 30 "node4 to refuse its data directory" logged_since 4 "$mark" "$2" \
        && pass "$3 is refused" || fail "$3 is not refused"
    if logged_since 4 "$mark" "background worker raft initialization successful"; then
        fail "raft started with $3"
    fi
    stop_node 4
}

"$bindir/pg_ctl" -D "$(datadir 4)" -m immediate stop >/dev/null 2>&1
create_node 4
rm -f "$WORKDIR/node4.log"
configure 4 new "$TOKEN" 4
pgdata4=$(cd "$(datadir 4)" && pwd -P)

refused_data_dir "" "pgraft.data_dir is not set" "an unset pgraft.data_dir"
logged_since 4 0 "Set pgraft.data_dir to an absolute path outside the PostgreSQL data directory" \
    && pass "the error says what to set" || fail "the error does not say what to set"

# A key/value function says the same instead of reading a file.
start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
r=$(q 4 "SELECT pgraft.kv_get('k')" 2>&1)
case "$r" in
    *"pgraft.data_dir is not set"*) pass "kv_get reports the unset pgraft.data_dir" ;;
    *) fail "kv_get with an unset pgraft.data_dir said '$r'" ;;
esac
stop_node 4

# A node that relied on the old default has its raft state inside the data
# directory, and is told to move it.
mkdir "$(datadir 4)/default.etcd"
mark=$(log_lines 4)
refused_data_dir "" "pgraft.data_dir is not set" "an unset pgraft.data_dir with old state"
logged_since 4 "$mark" "raft state is in \".*/default.etcd\". Stop the server, move that directory" \
    && pass "the error says to move the old default directory" \
    || fail "the error does not say to move the old default directory"
[ -z "$(ls -A "$(datadir 4)/default.etcd")" ] \
    && pass "nothing was written to the old default directory" \
    || fail "something was written to the old default directory"
rmdir "$(datadir 4)/default.etcd"

refused_data_dir "raftstate" "pgraft.data_dir \"raftstate\" is a relative path" \
    "a relative pgraft.data_dir"
refused_data_dir "$(datadir 4)/raftstate" "is inside the PostgreSQL data directory" \
    "a pgraft.data_dir inside the data directory"
mkdir "$(datadir 4)/raftstate"
ln -s "$(datadir 4)/raftstate" "$WORKDIR/raftlink4"
refused_data_dir "$WORKDIR/raftlink4" "is inside the PostgreSQL data directory" \
    "a symbolic link into the data directory"
refused_data_dir "$WORKDIR/raftlink4/sub" "is inside the PostgreSQL data directory" \
    "a path through a symbolic link into the data directory"
rmdir "$(datadir 4)/raftstate"
refused_data_dir "$WORKDIR/raftlink4" "could not resolve pgraft.data_dir" \
    "a symbolic link that leads nowhere"
rm -f "$WORKDIR/raftlink4"
refused_data_dir "$(raftdir 4)/../node4/raftstate" "is inside the PostgreSQL data directory" \
    "a path that reaches the data directory through .."
refused_data_dir "$WORKDIR/missing4/../node4/raftstate" "could not resolve pgraft.data_dir" \
    "a path with .. below a directory that does not exist"
[ ! -e "$(datadir 4)/raftstate" ] && [ ! -e "$WORKDIR/missing4" ] \
        && [ -z "$(find "$pgdata4" -name 'kv_store.dat*' -o -name 'node_*.wal' \
                        -o -name 'pgraft_identity.json' -o -name 'cluster_state.json*')" ] \
    && pass "no raft file was written inside the data directory" \
    || fail "a raft file was written inside the data directory"

# With a directory outside the data directory raft starts.
echo "pgraft.data_dir = '$(raftdir 4)'" >> "$(datadir 4)/postgresql.conf"
mark=$(log_lines 4)
start_node 4
wait_for 30 "raft to start on node4" logged_since 4 "$mark" \
        "background worker raft initialization successful" \
    && pass "raft starts with pgraft.data_dir outside the data directory" \
    || fail "raft did not start with pgraft.data_dir outside the data directory"
stop_node 4

# ---------------------------------------------------------------------------
log "16. settings"
if leader=$(wait_leader 60 1 2 3); then
    # pgraft.log_level filters the raft layer's messages and follows a
    # reload.  With pgraft.snapshot_count = 100, 250 writes take at least two
    # snapshots, each of which logs a line at level info.
    q "$leader" "ALTER SYSTEM SET pgraft.log_level = 'error'" >/dev/null
    q "$leader" "SELECT pg_reload_conf()" >/dev/null
    sleep 3
    lvl_mark=$(log_lines "$leader")
    r=$(q "$leader" "SELECT count(*) FROM generate_series(1, 250) k
                     WHERE pgraft.kv_put('lvl_quiet_' || k, 'x')")
    [ "$r" = 250 ] && pass "250 writes with pgraft.log_level = error" \
                   || fail "$r of 250 writes with pgraft.log_level = error"
    sleep 2
    if logged_since "$leader" "$lvl_mark" "snapshotted at index"; then
        fail "an info message was logged with pgraft.log_level = error"
    else
        pass "no info message is logged with pgraft.log_level = error"
    fi

    # Back to info, and keep 10 entries behind a snapshot instead of 1000.
    q "$leader" "ALTER SYSTEM RESET pgraft.log_level" >/dev/null
    q "$leader" "ALTER SYSTEM SET pgraft.max_log_entries = 10" >/dev/null
    q "$leader" "SELECT pg_reload_conf()" >/dev/null
    sleep 3
    lvl_mark=$(log_lines "$leader")
    q "$leader" "SELECT count(*) FROM generate_series(1, 250) k
                 WHERE pgraft.kv_put('lvl_loud_' || k, 'x')" >/dev/null
    wait_for 30 "a snapshot to be logged" logged_since "$leader" "$lvl_mark" \
            "snapshotted at index [0-9]+ .* and compacted log to [0-9]+" \
        && pass "info messages are logged again after the reload" \
        || fail "no snapshot was logged after pgraft.log_level was reset"
    line=$(awk -v start="$lvl_mark" 'NR > start && /compacted log to/' \
               "$WORKDIR/node$leader.log" | tail -n 1)
    snap_index=$(sed -E 's/.*snapshotted at index ([0-9]+).*/\1/' <<< "$line")
    compact_index=$(sed -E 's/.*compacted log to ([0-9]+).*/\1/' <<< "$line")
    if [[ "$snap_index" =~ ^[0-9]+$ && "$compact_index" =~ ^[0-9]+$ ]] \
            && [ $((snap_index - compact_index)) = 10 ]; then
        pass "the log keeps pgraft.max_log_entries = 10 entries behind the snapshot"
    else
        fail "snapshot at '$snap_index' compacted the log to '$compact_index', not 10 behind"
    fi
    q "$leader" "ALTER SYSTEM RESET pgraft.max_log_entries" >/dev/null
    q "$leader" "SELECT pg_reload_conf()" >/dev/null
    for n in 1 2 3; do
        wait_for 30 "lvl_loud_250 on node$n" kv_is "$n" lvl_loud_250 x \
            && pass "node$n holds the last write" || fail "node$n lacks the last write"
    done
else
    fail "no leader agreed by all three nodes before the settings test"
fi

# A server whose configuration sets removed settings does not start, and the
# error names all of them.  Node 4 is a cluster of its own here.
create_node 4
configure 4 new settings-test 4
cat >> "$(datadir 4)/postgresql.conf" <<EOF
pgraft.max_snapshots = 5
pgraft.metrics = 'basic'
EOF
set_mark=0
[ -f "$WORKDIR/node4.log" ] && set_mark=$(log_lines 4)
if "$bindir/pg_ctl" -D "$(datadir 4)" -l "$WORKDIR/node4.log" -w -t 30 start >/dev/null 2>&1; then
    fail "the server started with removed settings in its configuration"
    "$bindir/pg_ctl" -D "$(datadir 4)" -m immediate stop >/dev/null 2>&1
else
    pass "the server refuses to start with removed settings"
fi
logged_since 4 "$set_mark" \
        'parameters "pgraft.metrics", "pgraft.max_snapshots" are set, but pgraft no longer has them' \
    && pass "the error names both removed settings" \
    || fail "the error does not name the removed settings"

# Without them it starts.  A client URL to advertise is warned about when
# there is no client port, and a name
# pgraft does not define is discarded with a warning.
grep -v -E '^pgraft\.(max_snapshots|metrics) ' "$(datadir 4)/postgresql.conf" \
    > "$WORKDIR/node4.conf"
mv "$WORKDIR/node4.conf" "$(datadir 4)/postgresql.conf"
cat >> "$(datadir 4)/postgresql.conf" <<EOF
pgraft.advertise_client_urls = 'http://127.0.0.1:2379'
pgraft.no_such_setting = 1
EOF
set_mark=$(log_lines 4)
start_node 4
if q 4 "SELECT 1" >/dev/null 2>&1; then
    pass "the server starts once the removed settings are gone"
    wait_for 30 "the warning about the client URL" logged_since 4 "$set_mark" \
            'pgraft.listen_client_urls is empty, so no client port is opened' \
        && pass "a client URL without a client port is reported" \
        || fail "a client URL without a client port is not reported"
    logged_since 4 "$set_mark" 'invalid configuration parameter name "pgraft.no_such_setting"' \
        && pass "a setting pgraft does not define is reported" \
        || fail "a setting pgraft does not define is not reported"
    err=$(q 4 "SET pgraft.cipher_suites = 'x'" 2>&1)
    grep -q 'invalid configuration parameter name "pgraft.cipher_suites"' <<< "$err" \
        && pass "setting a removed setting in a session is an error" \
        || fail "setting a removed setting in a session gave '$err'"
    stop_node 4
else
    fail "the server does not start once the removed settings are gone"
fi

# ---------------------------------------------------------------------------
log "17. member IDs"
# Nodes 1 to 3 are members 1 to 3.  Without the identity record their data
# directories are what 2.0 leaves behind: raft state named after a member
# ID that came from the position in the list, and nothing that says so.
MEMBER_IDS=name
for n in 1 2 3; do
    stop_node "$n"
    rm -f "$(raftdir "$n")/pgraft_identity.json"
done

# The first start must find the list in the order the IDs came from.
mark[3]=$(log_lines 3)
configure 3 new "$TOKEN" 2 3 1
start_node 3
wait_for 30 "node3 to refuse the reordered list" logged_since 3 "${mark[3]}" \
        "cannot start raft: .*holds raft state of member 3" \
    && pass "the first start with a reordered list is refused, naming the member" \
    || fail "node3 did not refuse a reordered list on its first start"
stop_node 3

for n in 1 2 3; do
    mark[n]=$(log_lines "$n")
    configure "$n" new "$TOKEN" 1 2 3
    start_node "$n"
done
if leader=$(wait_leader 60 1 2 3); then
    pass "the members keep their position IDs; node$leader is the leader"
else
    fail "no leader with the position IDs kept"
    leader=1
fi
kept=0
for n in 1 2 3; do
    logged_since "$n" "${mark[n]}" "numbered its members by their position" &&
        grep -q '"scheme":"position"' "$(raftdir "$n")/pgraft_identity.json" &&
        [ "$(own_id "$n")" = "$n" ] && kept=$((kept + 1))
done
[ "$kept" = 3 ] && pass "all three nodes recorded the position IDs" \
                || fail "$kept of 3 nodes recorded the position IDs"
r=$(q "$leader" "SELECT pgraft.kv_put('ids_kept', 'yes')")
[ "$r" = "t" ] && pass "kv_put on the leader returned true" \
               || fail "kv_put on the leader returned '$r'"

# From here on the order of the list is free, and differs on every node.
for n in 1 2 3; do
    stop_node "$n"
done
configure 1 new "$TOKEN" 3 1 2
configure 2 new "$TOKEN" 2 3 1
configure 3 new "$TOKEN" 3 2 1
for n in 1 2 3; do
    start_node "$n"
done
if leader=$(wait_leader 60 1 2 3); then
    pass "the cluster forms again with the lists reordered; node$leader is the leader"
else
    fail "no leader with the lists reordered"
    leader=1
fi
for n in 1 2 3; do
    wait_for 15 "ids_kept on node$n" kv_is "$n" ids_kept yes \
        && [ "$(own_id "$n")" = "$n" ] \
        && pass "node$n is still member $n and reads the value" \
        || fail "node$n is member '$(own_id "$n")' or does not read the value"
done
wait_for 15 "the member names on the leader" \
        named_members_are "$leader" "node1=1,node2=2,node3=3" \
    && pass "the members have their names and IDs" \
    || fail "the leader reports the members as '$(named_members "$leader")'"

# A list that gives a node another ID than its raft state has is refused.
victim=$(others "$leader" | awk '{print $1}')
stop_node "$victim"
mark[victim]=$(log_lines "$victim")
echo "pgraft.initial_cluster = 'node$victim:7=http://127.0.0.1:$(peerport "$victim")'" \
    >> "$(datadir "$victim")/postgresql.conf"
start_node "$victim"
wait_for 30 "node$victim to refuse the changed ID" logged_since "$victim" "${mark[victim]}" \
        "cannot start raft: .*was member $victim .*member ID 7.*node$victim:$victim" \
    && pass "a changed member ID is refused, naming the old and the new ID" \
    || fail "node$victim did not refuse a changed member ID"
members_are "$leader" 3 && pass "membership unchanged" || fail "membership changed"
stop_node "$victim"
r=$(q "$leader" "SELECT pgraft.kv_put('ids_refused', 'yes')")
[ "$r" = "t" ] && pass "kv_put with the node away returned true" \
               || fail "kv_put with the node away returned '$r'"
configure "$victim" new "$TOKEN" 1 2 3
start_node "$victim"
wait_for 30 "ids_refused on node$victim" kv_is "$victim" ids_refused yes \
    && pass "node$victim returns with its own ID and catches up" \
    || fail "node$victim did not catch up"

# A new cluster: three fresh nodes whose lists differ only in order.  Each
# takes its ID from its name, so they agree without any ID being written.
for n in 1 2 3; do
    stop_node "$n"
    create_node "$n"
done
configure 1 new "$TOKEN" 1 2 3
configure 2 new "$TOKEN" 3 1 2
configure 3 new "$TOKEN" 2 3 1
for n in 1 2 3; do
    start_node "$n"
done
for n in 1 2 3; do
    q "$n" "CREATE EXTENSION pgraft" >/dev/null
done
if wait_for 60 "a leader agreed by the three nodes" named_leader; then
    lid=$(named_leader)
    leader=""
    for n in 1 2 3; do
        [ "$(member_id "$n")" = "$lid" ] && leader=$n
    done
else
    lid=""
    leader=""
fi
if [ -n "$leader" ] && is_leader "$leader"; then
    pass "lists that differ only in order form one cluster; node$leader is the leader"
else
    fail "no agreed leader among nodes with differently ordered lists (leader ID '$lid')"
    leader=1
fi
want=""
for n in 1 2 3; do
    id=$(member_id "$n")
    want="${want:+$want,}node$n=$id"
    wait_for 15 "node$n to report its ID" own_id_is "$n" "$id" \
        && [ "$id" -ge 1073741824 ] \
        && pass "node$n has the ID taken from its name" \
        || fail "node$n is member '$(own_id "$n")', not '$id'"
done
for n in 1 2 3; do
    wait_for 15 "the member names on node$n" named_members_are "$n" "$want" \
        && pass "node$n reports the three members by name and ID" \
        || fail "node$n reports the members as '$(named_members "$n")'"
done
r=$(q "$leader" "SELECT pgraft.kv_put('named', 'yes')")
[ "$r" = "t" ] && pass "kv_put on the leader returned true" \
               || fail "kv_put on the leader returned '$r'"
for n in 1 2 3; do
    wait_for 15 "named on node$n" kv_is "$n" named yes \
        && pass "node$n reads the value" || fail "node$n does not read the value"
done
wait_for 15 "the leader to see two active peers" peers_are "$leader" 2 "active" \
    && pass "the leader reports both peers in pgraft.peer_stats" \
    || fail "the leader does not report two active peers"

# The functions that take a member ID take these IDs too.
target=$(others "$leader" | awk '{print $1}')
tid=$(member_id "$target")
r=$(q "$leader" "SELECT pgraft.transfer_leadership($tid)")
[ "$r" = "$tid" ] && pass "transfer_leadership to node$target returned its ID" \
                  || fail "transfer_leadership($tid) returned '$r'"
wait_for 30 "node$target to lead" is_leader "$target" \
    && pass "node$target is the leader" || fail "node$target did not become the leader"
leader=$target

# A member joins under the ID taken from its name, first as a learner.
create_node 4
configure 4 existing "$TOKEN" 4 3 2 1
id4=$(member_id 4)
r=$(q "$leader" "SELECT pgraft.add_learner($id4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] && pass "add_learner with the ID of node4 returned true" \
               || fail "add_learner($id4) returned '$r'"
start_node 4
q 4 "CREATE EXTENSION pgraft" >/dev/null
wait_for 60 "named on node4" kv_is 4 named yes \
    && [ "$(own_id 4)" = "$id4" ] \
    && pass "node4 joins under the ID taken from its name" \
    || fail "node4 did not join as member $id4 (it is '$(own_id 4)')"
wait_for 60 "node4 to be promoted" promoted "$leader" "$id4" \
    && pass "promote_learner with the ID of node4 returned true" \
    || fail "promote_learner($id4) did not succeed"
wait_for 15 "node4 to be a voter" role_is "$leader" "$id4" voter \
    && pass "node4 is a voter" || fail "node4 is not a voter"
r=$(q "$leader" "SELECT pgraft.remove_node($id4)")
[ "$r" = "t" ] && pass "remove_node with the ID of node4 returned true" \
               || fail "remove_node($id4) returned '$r'"
stop_node 4

# ---------------------------------------------------------------------------
log "18. timing settings on a reload"

# set_timing NODE ELECTION HEARTBEAT: change the node's timing settings and
# reload.  The last setting of a name in postgresql.conf is the one used.
set_timing() {
    cat >> "$(datadir "$1")/postgresql.conf" <<EOF
pgraft.election_timeout = $2
pgraft.heartbeat_interval = $3
EOF
    "$bindir/pg_ctl" -D "$(datadir "$1")" reload >/dev/null
}

# shellcheck disable=SC2329  # called through wait_for
worker_replaced() {
    local pid
    pid=$(worker_pid "$1")
    [ -n "$pid" ] && [ "$pid" != "$2" ]
}

# shellcheck disable=SC2329  # called through wait_for
some_leader() {
    local n
    for n in "$@"; do
        is_leader "$n" && return 0
    done
    return 1
}

# agreed_node NODES...: print the node that says it is the leader, if every
# node names the same leader.  Unlike agreed_leader it does not assume that
# a node's member ID is its number.
# shellcheck disable=SC2329  # called through wait_for
agreed_node() {
    local n l first="" who=""
    for n in "$@"; do
        l=$(leader_of "$n") || return 1
        [ -n "$l" ] && [ "$l" -gt 0 ] || return 1
        if [ -z "$first" ]; then first=$l; elif [ "$l" != "$first" ]; then return 1; fi
        is_leader "$n" && who=$n
    done
    [ -n "$who" ] && echo "$who"
}

wait_node_leader() {
    # The answer that ended the wait: a second look could find an election.
    wait_for "$1" "a leader agreed by nodes ${*:2}" agreed_node_found "${@:2}" || return 1
    echo "$agreed"
}
# shellcheck disable=SC2329  # called through wait_for
agreed_node_found() { agreed=$(agreed_node "$@"); }
# wait_node_leader_after SECONDS NODE NODES...: the same, for a leader other
# than NODE, which has just handed leadership over.
# shellcheck disable=SC2329  # called through wait_for
other_node_found() { agreed_node_found "${@:2}" && [ "$agreed" != "$1" ]; }
wait_node_leader_after() {
    wait_for "$1" "a leader other than node$2" other_node_found "$2" "${@:3}" || return 1
    echo "$agreed"
}

if leader=$(wait_node_leader 60 1 2 3); then
    pass "node$leader leads before the timing is changed"
else
    fail "no leader agreed by all three nodes before the timing is changed"
    exit 1
fi
declare -a tmark

# An election timeout of five heartbeat intervals is refused, and the node
# carries on with the timing it has.
first=$(others "$leader" | awk '{print $1}')
term_before=$(q "$leader" "SELECT pgraft.get_term()")
tmark[first]=$(log_lines "$first")
set_timing "$first" 1000 200
wait_for 15 "node$first to refuse the timing settings" logged_since "$first" "${tmark[first]}" \
        "the new timing settings were not applied" \
    && pass "node$first refuses an election timeout of five heartbeat intervals" \
    || fail "node$first did not refuse an election timeout of five heartbeat intervals"
logged_since "$first" "${tmark[first]}" "must be at least ten times" \
    && pass "node$first names the rule that was broken" \
    || fail "node$first does not name the rule that was broken"
logged_since "$first" "${tmark[first]}" "\"pgraft.election_timeout\" = 1000, \"pgraft.heartbeat_interval\" = 100 .* remain in force" \
    && pass "node$first says which values remain in force" \
    || fail "node$first does not say which values remain in force"
if logged_since "$first" "${tmark[first]}" "raft timing changed"; then
    fail "node$first changed its timing all the same"
else
    pass "node$first left its timing as it was"
fi
sleep 3
l=$(wait_node_leader 30 1 2 3) && [ "$l" = "$leader" ] \
    && [ "$(q "$leader" "SELECT pgraft.get_term()")" = "$term_before" ] \
    && pass "node$leader is still the leader, in the same term" \
    || fail "the refused settings disturbed the cluster (leader '$l')"

# An election timeout of 8 s and a heartbeat interval of 800 ms on all three,
# the followers first.  The leader hands leadership over before it changes.
for n in 1 2 3; do
    tmark[n]=$(log_lines "$n")
done
old=$leader
retimed=0
for n in $(others "$old") $old; do
    set_timing "$n" 8000 800
    wait_for 60 "node$n to change its timing" logged_since "$n" "${tmark[n]}" \
            "raft timing changed: election timeout 8s .was 1s., heartbeat interval 800ms .was 100ms." \
        && retimed=$((retimed + 1))
done
[ "$retimed" = 3 ] && pass "all three nodes changed their timing without a restart" \
                   || fail "$retimed of 3 nodes changed their timing"
applied=0
for n in 1 2 3; do
    logged_since "$n" "${tmark[n]}" "\"pgraft.election_timeout\" changed from 1000 to 8000" \
        && logged_since "$n" "${tmark[n]}" "\"pgraft.heartbeat_interval\" changed from 100 to 800" \
        && applied=$((applied + 1))
done
[ "$applied" = 3 ] && pass "all three nodes log the old and new values" \
                   || fail "$applied of 3 nodes log the old and new values"
logged_since "$old" "${tmark[old]}" "handing leadership to node [0-9]+ before changing the raft timing" \
    && pass "node$old handed leadership over before changing its timing" \
    || fail "node$old did not hand leadership over before changing its timing"
if grep -q "takes effect only after a restart" "$WORKDIR"/node[123].log; then
    fail "a node says that a timing setting needs a restart"
else
    pass "no node says that a timing setting needs a restart"
fi
# The nodes may still name the old leader for a moment.
if leader=$(wait_node_leader_after 90 "$old" 1 2 3); then
    pass "node$leader leads with the new timing"
else
    fail "no leader agreed by all three nodes with the new timing"
    exit 1
fi
r=$(q "$leader" "SELECT pgraft.kv_put('after_retiming', 'yes')")
[ "$r" = "t" ] && pass "kv_put on the leader returned true" \
               || fail "kv_put on the leader returned '$r'"
for n in 1 2 3; do
    wait_for 30 "after_retiming on node$n" kv_is "$n" after_retiming yes \
        && pass "node$n reads the value" || fail "node$n does not read the value"
done

# The new election timing, observed.  The leader is cut off at once, so its
# last heartbeat is at most 800 ms old.  A follower starts an election only
# after 8 s without one, so no leader can appear for 7 s; with the timing
# the nodes were started with one appeared within 2 s.
sleep 5
old=$leader
rest=$(others "$old")
t0=$(date +%s)
"$bindir/pg_ctl" -D "$(datadir "$old")" -m immediate stop >/dev/null 2>&1
# shellcheck disable=SC2086
if wait_for 90 "a new leader among nodes $rest" some_leader $rest; then
    took=$(( $(date +%s) - t0 ))
    [ "$took" -ge 6 ] \
        && pass "the failover took ${took}s, as an election timeout of 8 s requires" \
        || fail "the failover took only ${took}s with an election timeout of 8 s"
else
    fail "no new leader among nodes $rest"
    exit 1
fi
start_node "$old"
if leader=$(wait_node_leader 90 1 2 3); then
    pass "all three agree on node$leader after the failover"
else
    fail "nodes disagree on the leader after the failover"
    exit 1
fi

# A background worker that fails is restarted after
# pgraft.worker_restart_delay, 5 s by default, instead of after a minute.
first=$(others "$leader" | awk '{print $1}')
pid=$(worker_pid "$first")
if [ -z "$pid" ]; then
    fail "cannot find the background worker of node$first"
else
    t0=$(date +%s)
    kill -TERM "$pid"
    if wait_for 40 "node$first to restart its background worker" worker_replaced "$first" "$pid"; then
        took=$(( $(date +%s) - t0 ))
        [ "$took" -ge 4 ] && [ "$took" -le 30 ] \
            && pass "node$first restarted its background worker after ${took}s" \
            || fail "node$first restarted its background worker after ${took}s, want about 5s"
    else
        fail "node$first did not restart its background worker within 40s"
    fi
    r=$(q "$leader" "SELECT pgraft.kv_put('after_worker_restart', 'yes')")
    [ "$r" = "t" ] && pass "kv_put on the leader returned true" \
                   || fail "kv_put on the leader returned '$r'"
    wait_for 90 "node$first to catch up" kv_is "$first" after_worker_restart yes \
        && pass "node$first caught up after its worker restarted" \
        || fail "node$first did not catch up after its worker restarted"
fi
leader=$(wait_node_leader 90 1 2 3) && pass "all three agree on node$leader at the end" \
    || fail "nodes disagree on the leader at the end"

# ---------------------------------------------------------------------------
log "19. consistent reads"

# consistent_everywhere KEY VALUE WHEN: a consistent read of KEY returns
# VALUE on all three nodes, without waiting for them to catch up first.
consistent_everywhere() {
    local n got
    for n in 1 2 3; do
        got=$(kv_get_consistent "$n" "$1" 2>&1)
        [ "$got" = "$2" ] && pass "node$n: a consistent read returns the last write $3" \
                          || fail "node$n: a consistent read $3 returned '$got', expected '$2'"
    done
}

# shellcheck disable=SC2329  # called through wait_for
read_is_waiting() {
    [ "$(q "$1" "SELECT count(*) FROM pg_stat_activity
                 WHERE application_name = 'pgraft_consistent_read'
                   AND state = 'active' AND wait_event IS NOT NULL")" = 1 ]
}

if leader=$(wait_node_leader 90 1 2 3); then
    pass "node$leader leads"
else
    fail "no leader agreed by all three nodes before the consistent reads"
    exit 1
fi
lagging=$(others "$leader" | awk '{print $1}')

# Every write is read back at once on every node.
stale=0
for i in $(seq 1 20); do
    r=$(q "$leader" "SELECT pgraft.kv_put('cr_loop', 'v$i')")
    [ "$r" = "t" ] || log "      write $i returned '$r'"
    for n in 1 2 3; do
        r=$(kv_get_consistent "$n" cr_loop 2>&1)
        [ "$r" = "v$i" ] || { stale=$((stale + 1)); log "      node$n returned '$r' for v$i"; }
    done
done
[ "$stale" = 0 ] && pass "60 consistent reads, each right after a write, returned that write" \
                 || fail "$stale of 60 consistent reads did not return the last write"

# A follower whose worker is stopped receives and applies nothing.
r=$(q "$leader" "SELECT pgraft.kv_put('cr_lag', 'old')")
wait_for 30 "cr_lag on node$lagging" kv_is "$lagging" cr_lag old \
    || fail "node$lagging does not read cr_lag (kv_put returned '$r')"
wpid=$(worker_pid "$lagging")
if [ -n "$wpid" ] && kill -STOP "$wpid"; then
    r=$(q "$leader" "SELECT pgraft.kv_put('cr_lag', 'new')")
    [ "$r" = "t" ] && pass "a write commits without node$lagging" \
                   || fail "kv_put without node$lagging returned '$r'"
    r=$(q "$lagging" "SELECT pgraft.kv_get('cr_lag')")
    [ "$r" = "old" ] && pass "a plain read on the lagging node$lagging returns the old value" \
                     || fail "a plain read on the lagging node$lagging returned '$r'"
    r=$(kv_get_consistent "$lagging" cr_lag 500ms 2>&1)
    if grep -q "consistent read failed: no leader confirmed it within 500 ms" <<< "$r"; then
        pass "a consistent read there fails while the node hears nothing"
    else
        fail "a consistent read on the lagging node$lagging returned '$r'"
    fi

    PGAPPNAME=pgraft_consistent_read kv_get_consistent "$lagging" cr_lag 60s \
        > "$WORKDIR/consistent_read.out" 2>&1 &
    reader=$!
    wait_for 15 "the consistent read to wait" read_is_waiting "$lagging" \
        && pass "a consistent read with more time waits" \
        || fail "the consistent read did not wait"
    kill -CONT "$wpid"
    wait "$reader"
    r=$(cat "$WORKDIR/consistent_read.out")
    [ "$r" = "new" ] && pass "it returns the latest value once node$lagging catches up" \
                     || fail "the waiting consistent read returned '$r', expected 'new'"
else
    fail "could not stop the pgraft worker of node$lagging (pid '$wpid')"
fi

# Many readers at once.
readers=()
rm -f "$WORKDIR"/consistent_many.*
for i in $(seq 1 20); do
    kv_get_consistent "$lagging" cr_lag > "$WORKDIR/consistent_many.$i" 2>&1 &
    readers+=("$!")
done
wait "${readers[@]}"
r=$(cat "$WORKDIR"/consistent_many.* | grep -cx new)
[ "$r" = 20 ] && pass "20 consistent reads at once all return the latest value" \
              || fail "$r of 20 consistent reads at once returned the latest value"

# The last log entry is now a membership change and then, after a transfer,
# the empty entry of a new term.  Neither touches the store, and no write
# follows that would move its applied index.
leader=$(wait_node_leader 60 1 2 3) || fail "no leader agreed by all three nodes"
id4=$(member_id 4)
r=$(q "$leader" "SELECT pgraft.add_learner($id4, '127.0.0.1', $(peerport 4))")
[ "$r" = "t" ] || fail "add_learner($id4) returned '$r'"
consistent_everywhere cr_lag new "after a membership change"
r=$(q "$leader" "SELECT pgraft.remove_node($id4)")
[ "$r" = "t" ] || fail "remove_node($id4) returned '$r'"
r=$(q "$leader" "SELECT pgraft.transfer_leadership()")
[ -n "$r" ] || fail "transfer_leadership() returned nothing"
consistent_everywhere cr_lag new "after a transfer of leadership"

# A leader cut off from both followers cannot know whether another one has
# taken over, so it must not answer.
if leader=$(wait_node_leader 60 1 2 3); then
    stopped_workers=()
    for n in $(others "$leader"); do
        wpid=$(worker_pid "$n")
        [ -n "$wpid" ] && kill -STOP "$wpid" && stopped_workers+=("$wpid")
    done
    [ "${#stopped_workers[@]}" = 2 ] || fail "could not stop the workers of both followers"
    r=$(kv_get_consistent "$leader" cr_lag 2s 2>&1)
    if grep -q "consistent read failed: no leader confirmed it within 2000 ms" <<< "$r"; then
        pass "a consistent read on the isolated leader fails"
    else
        fail "a consistent read on the isolated leader returned '$r'"
    fi
    r=$(q "$leader" "SELECT pgraft.kv_get('cr_lag')")
    [ "$r" = "new" ] && pass "a plain read on it still works" \
                     || fail "a plain read on the isolated leader returned '$r'"
    t0=$(date +%s)
    r=$(PGOPTIONS="-c pgraft.write_timeout=0 -c statement_timeout=300ms" \
        q "$leader" "SELECT pgraft.kv_exists('cr_lag', consistent => true)" 2>&1)
    took=$(( $(date +%s) - t0 ))
    if grep -q "canceling statement due to statement timeout" <<< "$r" && [ "$took" -le 5 ]; then
        pass "a statement timeout ends the wait"
    else
        fail "a consistent read under statement_timeout (${took}s): $r"
    fi
    for wpid in ${stopped_workers[@]+"${stopped_workers[@]}"}; do
        kill -CONT "$wpid"
    done
    if leader=$(wait_node_leader 90 1 2 3); then
        pass "all three agree on node$leader afterwards"
    else
        fail "nodes disagree on the leader after the workers resumed"
    fi
    consistent_everywhere cr_lag new "once the nodes are connected again"
else
    fail "no leader agreed by all three nodes after the transfer"
fi

# ---------------------------------------------------------------------------
log "20. client port"
# Node 4 is a cluster of its own again.
CLIENTPORT=$((BASEPORT + 204))
PASSWORDS=$WORKDIR/client_passwords

# client_status CURL_ARGS...: the HTTP status of a request, 000 if there was
# no answer.
client_status() {
    curl -s -o /dev/null -w '%{http_code}' --max-time 15 "$@"
}
# shellcheck disable=SC2329  # called through wait_for
client_status_is() {
    local want=$1
    shift
    [ "$(client_status "$@")" = "$want" ]
}
# client_node SETTINGS...: configure and start a fresh node 4 with SETTINGS.
client_node() {
    create_node 4
    configure 4 new client-test 4
    printf '%s\n' "$@" >> "$(datadir 4)/postgresql.conf"
    client_mark=0
    [ -f "$WORKDIR/node4.log" ] && client_mark=$(log_lines 4)
    start_node 4
    q 4 "CREATE EXTENSION pgraft" >/dev/null
}

if ! command -v curl >/dev/null 2>&1; then
    fail "the curl command is needed to test the client port"
elif [ ! -f "$CERTDIR/node1.crt" ]; then
    fail "there are no certificates to test the client port with"
else
    printf 'patroni:client secret\n' > "$PASSWORDS"
    chmod 600 "$PASSWORDS"
    health="http://127.0.0.1:$CLIENTPORT/health"

    client_node "pgraft.listen_client_urls = 'http://127.0.0.1:$CLIENTPORT'" \
                "pgraft.client_api_password_file = '$PASSWORDS'"
    wait_for 60 "a health answer over HTTP" \
            client_status_is 200 -u 'patroni:client secret' "$health" \
        && pass "a health request is answered over HTTP" \
        || fail "no health answer over HTTP"
    r=$(client_status "$health")
    [ "$r" = 401 ] && pass "a client without a password is refused" \
                   || fail "a client without a password got status $r"
    r=$(client_status -u patroni:wrong "$health")
    [ "$r" = 401 ] && pass "a client with a wrong password is refused" \
                   || fail "a client with a wrong password got status $r"
    logged_since 4 "$client_mark" 'client secret' \
        && fail "the password is in the server log" \
        || pass "the password is not in the server log"

    # Each request goes through the background worker, which must wake for it
    # and not at the end of its 100 ms sleep.
    t0=$(date +%s)
    curl -s -o /dev/null --max-time 30 -u 'patroni:client secret' "$health?n=[1-100]"
    took=$(( $(date +%s) - t0 ))
    [ "$took" -le 4 ] && pass "100 requests in turn took ${took}s" \
                      || fail "100 requests in turn took ${took}s"

    # The port is back once the worker is.
    pid=$(worker_pid 4)
    kill -TERM "$pid"
    wait_for 15 "the client port to close with the worker" \
            client_status_is 000 "$health" \
        && pass "the port closes when the worker ends" \
        || fail "the port is open without the worker"
    wait_for 60 "the client port to come back" \
            client_status_is 200 -u 'patroni:client secret' "$health" \
        && pass "the port is back after the worker restarted" \
        || fail "the port is not back after the worker restarted"

    # A connection that says nothing must not hold up the shutdown.
    exec 9<> "/dev/tcp/127.0.0.1/$CLIENTPORT"
    t0=$(date +%s)
    stop_node 4
    took=$(( $(date +%s) - t0 ))
    exec 9>&-
    [ "$took" -le 10 ] && pass "the server stopped in ${took}s with a client connected" \
                       || fail "the server took ${took}s to stop with a client connected"
    r=$(client_status "$health")
    [ "$r" = 000 ] && pass "the port is closed after the shutdown" \
                   || fail "the port answered $r after the shutdown"

    # HTTPS with client certificates.
    client_node "pgraft.listen_client_urls = 'https://127.0.0.1:$CLIENTPORT'" \
                "pgraft.client_api_cert_file = '$CERTDIR/node1.crt'" \
                "pgraft.client_api_key_file = '$CERTDIR/node1.key'" \
                "pgraft.client_api_trusted_ca_file = '$CERTDIR/ca.crt'" \
                "pgraft.client_api_cert_auth = on"
    health="https://127.0.0.1:$CLIENTPORT/health"
    wait_for 60 "a health answer over HTTPS" \
            client_status_is 200 --cacert "$CERTDIR/ca.crt" \
            --cert "$CERTDIR/node2.crt" --key "$CERTDIR/node2.key" "$health" \
        && pass "a health request is answered over HTTPS" \
        || fail "no health answer over HTTPS"
    r=$(client_status --cacert "$CERTDIR/ca.crt" "$health")
    [ "$r" = 000 ] && pass "a client without a certificate is refused" \
                   || fail "a client without a certificate got status $r"
    r=$(client_status --cacert "$CERTDIR/ca.crt" \
            --cert "$CERTDIR/rogue.crt" --key "$CERTDIR/rogue.key" "$health")
    [ "$r" = 000 ] && pass "a client with a certificate from another CA is refused" \
                   || fail "a client with a certificate from another CA got status $r"
    stop_node 4

    # The raft port of node 1 is taken.
    client_node "pgraft.listen_client_urls = 'http://127.0.0.1:$(peerport 1)'"
    wait_for 60 "the address in use to be reported" logged_since 4 "$client_mark" \
            'could not open the client port: .*address already in use' \
        && pass "an address in use is reported" \
        || fail "an address in use is not reported"
    wait_for 60 "node4 to lead without its client port" is_leader 4 \
        && [ "$(q 4 "SELECT pgraft.kv_put('no_port', 'yes')")" = t ] \
        && pass "raft runs without the client port" \
        || fail "raft does not run without the client port"
    stop_node 4
fi

# ---------------------------------------------------------------------------
log "21. watches"

# watch_rows NODE AFTER ARGS: the changes under watch/ after revision AFTER,
# one per line as "revision type key value".
watch_rows() {
    q "$1" "SELECT concat(revision, ' ', type, ' ', key, ' ', value)
            FROM pgraft.kv_watch_prefix('watch/', $2${3:+, $3})"
}
# watcher NODE AFTER FILE: follow watch/ on NODE from revision AFTER on, a few
# changes at a time, and write them to FILE, until $WORKDIR/watch.stop exists
# and there is nothing more to read.
# shellcheck disable=SC2329  # run in the background
watcher() {
    local n=$1 after=$2 out=$3 rows events stopping
    while :; do
        stopping=
        [ -e "$WORKDIR/watch.stop" ] && stopping=1
        if ! rows=$(watch_rows "$n" "$after" "10, 1000, true" 2>&1); then
            echo "failed: $rows" >> "$out"
            return 1
        fi
        after=$(awk '$2 == "progress" { print $1 }' <<< "$rows")
        events=$(awk '$2 != "progress"' <<< "$rows")
        if [ -n "$events" ]; then
            echo "$events" >> "$out"
        elif [ -n "$stopping" ]; then
            return 0
        fi
    done
}
# watch_puts NODE FROM TO: put v<i> for i in FROM..TO, one write each, going
# round five keys.  Prints how many were acknowledged.
watch_puts() {
    q "$1" "SELECT count(*) FROM generate_series($2, $3) AS i
            WHERE pgraft.kv_put('watch/k' || i % 5, 'v' || i)"
}
# history_digest NODE: what the node's history holds, and a digest of every
# change in it.
history_digest() {
    q "$1" "SELECT concat_ws('|', h.oldest_revision, h.revision, h.num_events, h.total_bytes,
                             (SELECT md5(string_agg(w::text, ',' ORDER BY w.n))
                                FROM pgraft.kv_watch_range('', '', h.oldest_revision - 1)
                                     WITH ORDINALITY AS w(revision, type, key, value,
                                                          create_revision, mod_revision, version,
                                                          prev_value, prev_revision, n)))
            FROM pgraft.kv_history() AS h"
}
# shellcheck disable=SC2329  # called through wait_for
history_digest_is() { [ "$(history_digest "$1")" = "$2" ]; }
# history_same WHAT NODES...: every one of NODES reaches the leader's history.
history_same() {
    local what=$1 digest n
    shift
    digest=$(history_digest "$leader")
    for n in "$@"; do
        wait_for 60 "node$n to match the leader's history" history_digest_is "$n" "$digest" \
            && pass "node$n has the leader's history $what" \
            || fail "node$n: $(history_digest "$n"), leader: $digest ($what)"
    done
}
# shellcheck disable=SC2329  # called through wait_for
watch_is_waiting() {
    [ "$(q "$1" "SELECT count(*) FROM pg_stat_activity
                 WHERE application_name = 'pgraft_watch'
                   AND state = 'active' AND wait_event IS NOT NULL")" = 1 ]
}
# shellcheck disable=SC2329  # called through wait_for
history_is_short() {
    [ "$(q "$1" "SELECT revision - oldest_revision < 110 FROM pgraft.kv_history()")" = t ]
}

# Notifications need a restart; a short log makes snapshots cheap to provoke.
for n in 1 2 3; do
    cat >> "$(datadir "$n")/postgresql.conf" <<EOF_CONF
pgraft.notify_database = 'postgres'
pgraft.max_log_entries = 50
pgraft.election_timeout = 1000
pgraft.heartbeat_interval = 100
EOF_CONF
    stop_node "$n"
done
for n in 1 2 3; do
    start_node "$n"
done
if leader=$(wait_node_leader 90 1 2 3); then
    pass "node$leader leads"
else
    fail "no leader agreed by all three nodes before the watches"
    exit 1
fi
r=$(q "$leader" "SELECT pgraft.kv_put('watch_ready', 'yes')")
[ "$r" = "t" ] || fail "kv_put before the watches returned '$r'"
kv_same_everywhere "before the watches" 1 2 3

# A watcher on a follower sees every change, in order and once, although the
# leader crashes half way.  Nothing else writes, so the revisions are known.
old=$leader
rest=$(others "$old")
follower=$(awk '{print $1}' <<< "$rest")
from=$(q "$leader" "SELECT pgraft.kv_revision()")
expected=$(for i in $(seq 1 40); do
               echo "$((from + i)) put watch/k$((i % 5)) v$i"
           done
           echo "$((from + 41)) delete watch/k0 ")
rm -f "$WORKDIR/watch.stop"
: > "$WORKDIR/watch.out"
watcher "$follower" "$from" "$WORKDIR/watch.out" &
watcher_pid=$!
r=$(watch_puts "$leader" 1 20)
[ "$r" = 20 ] && pass "20 writes through node$leader" || fail "$r of 20 writes through node$leader"
"$bindir/pg_ctl" -D "$(datadir "$old")" -m immediate -w stop >/dev/null 2>&1
# shellcheck disable=SC2086
if wait_for 90 "a new leader among nodes $rest" some_leader $rest; then
    for n in $rest; do
        is_leader "$n" && leader=$n
    done
    pass "node$leader leads after node$old crashed"
else
    fail "no new leader among nodes $rest"
    exit 1
fi
r=$(watch_puts "$leader" 21 40)
[ "$r" = 20 ] && pass "20 writes through node$leader" || fail "$r of 20 writes through node$leader"
r=$(q "$leader" "SELECT pgraft.kv_delete('watch/k0')")
[ "$r" = "t" ] || fail "kv_delete of a watched key returned '$r'"
wait_for 60 "node$follower to apply the writes" kv_revision_is "$follower" "$((from + 41))" \
    || fail "node$follower is at revision $(q "$follower" "SELECT pgraft.kv_revision()"), not $((from + 41))"
touch "$WORKDIR/watch.stop"
wait "$watcher_pid"
if [ "$(cat "$WORKDIR/watch.out")" = "$expected" ]; then
    pass "the watcher on node$follower saw all 41 changes in order"
else
    fail "the watcher on node$follower saw something else:"
    diff <(echo "$expected") "$WORKDIR/watch.out" | head -n 20
fi

# A watcher that was away gets exactly what it missed, on whichever node it
# comes back, also the one that crashed.
start_node "$old"
leader=$(wait_node_leader 90 1 2 3) || fail "no leader agreed by all three nodes after the crash"
for n in 1 2 3; do
    wait_for 60 "node$n to apply the writes" kv_revision_is "$n" "$((from + 41))"
    r=$(watch_rows "$n" "$((from + 30))")
    [ "$r" = "$(tail -n 11 <<< "$expected")" ] \
        && pass "node$n returns exactly the 11 changes after a revision" \
        || fail "node$n returned these changes after revision $((from + 30)): $r"
done
history_same "after a crash" 1 2 3

# A waiting watch is woken by the change, and ended by a cancel request.
follower=$(others "$leader" | awk '{print $1}')
PGAPPNAME=pgraft_watch q "$follower" "SELECT type || ' ' || value
    FROM pgraft.kv_watch('watch/wait', pgraft.kv_revision(), wait_ms => 60000)" \
    > "$WORKDIR/watch_wait.out" 2>&1 &
waiter=$!
wait_for 15 "the watch to wait" watch_is_waiting "$follower" || fail "the watch does not wait"
q "$leader" "SELECT pgraft.kv_put('watch/other', 'x')" >/dev/null
t0=$(date +%s)
q "$leader" "SELECT pgraft.kv_put('watch/wait', 'woken')" >/dev/null
wait "$waiter"
took=$(( $(date +%s) - t0 ))
r=$(cat "$WORKDIR/watch_wait.out")
[ "$r" = "put woken" ] && [ "$took" -le 10 ] \
    && pass "a waiting watch returned the change after ${took}s" \
    || fail "a waiting watch returned '$r' after ${took}s"
PGAPPNAME=pgraft_watch q "$follower" "SELECT *
    FROM pgraft.kv_watch('watch/wait', pgraft.kv_revision(), wait_ms => -1)" \
    > "$WORKDIR/watch_wait.out" 2>&1 &
waiter=$!
wait_for 15 "the watch to wait" watch_is_waiting "$follower" || fail "the watch does not wait"
q "$follower" "SELECT pg_cancel_backend(pid) FROM pg_stat_activity
               WHERE application_name = 'pgraft_watch'" >/dev/null
wait "$waiter"
grep -q "canceling statement due to user request" "$WORKDIR/watch_wait.out" \
    && pass "a waiting watch can be cancelled" \
    || fail "a cancelled watch returned '$(cat "$WORKDIR/watch_wait.out")'"

# A session on a follower is notified of what the leader writes.  psql shows
# notifications when a statement ends.
wait_for 60 "the notify worker on node$follower" \
    grep -q "sending notifications of key/value changes" "$WORKDIR/node$follower.log" \
    || fail "the notify worker of node$follower does not run"
"$bindir/psql" -X -At -h "$WORKDIR" -p "$(pgport "$follower")" -U postgres -d postgres \
    -c "LISTEN pgraft_kv" -c "SELECT pg_sleep(6)" > "$WORKDIR/watch_notify.out" 2>&1 &
listener=$!
sleep 2
rev=$(q "$leader" "SELECT pgraft.kv_revision()")
q "$leader" "SELECT pgraft.kv_put('watch/notify', 'x')" >/dev/null
q "$leader" "SELECT pgraft.kv_txn('{\"success\": [
    {\"op\": \"put\", \"key\": \"watch/notify\", \"value\": \"y\"},
    {\"op\": \"put\", \"key\": \"watch/notify2\", \"value\": \"y\"}]}')" >/dev/null
wait "$listener"
grep -qF "{\"revision\": $((rev + 1)), \"changes\": 1}" \
        "$WORKDIR/watch_notify.out" \
    && grep -qF "{\"revision\": $((rev + 2)), \"changes\": 2}" "$WORKDIR/watch_notify.out" \
    && pass "node$follower notified a listener of both writes" \
    || fail "a listener on node$follower got: $(cat "$WORKDIR/watch_notify.out")"

# Compaction is the same on every node, and only the leader takes it.
q "$follower" "SELECT pgraft.kv_compact($((from + 31)))" >/dev/null 2>&1 \
    && fail "a follower accepted kv_compact" || pass "a follower refuses kv_compact"
r=$(q "$leader" "SELECT pgraft.kv_compact($((from + 31)))")
[ "$r" = "t" ] && pass "kv_compact on the leader returned true" \
               || fail "kv_compact on the leader returned '$r'"
history_same "after a compaction" 1 2 3
r=$(watch_rows "$follower" "$((from + 30))" 1)
[ "$r" = "$((from + 31)) put watch/k1 v31" ] \
    && pass "a watch from the oldest revision works" \
    || fail "a watch from the oldest revision returned '$r'"
r=$(watch_rows "$follower" "$((from + 29))" 2>&1)
if grep -q "the changes after revision $((from + 29)) have been compacted" <<< "$r" &&
   grep -q "still available is $((from + 31))\." <<< "$r"; then
    pass "a watch from a compacted revision fails and names the oldest one"
else
    fail "a watch from a compacted revision returned '$r'"
fi

# A node restored from a snapshot serves a watch from before the snapshot, and
# from before it was stopped, and still does after a restart and a crash.
lagger=$follower
kv_same_everywhere "before node$lagger is stopped" "$lagger"
from=$(q "$leader" "SELECT pgraft.kv_revision()")
stop_node "$lagger"
restore_mark=$(log_lines "$lagger")
writers=()
for w in 0 1 2 3 4 5; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 60) i
                 WHERE pgraft.kv_put('watch/s$w', 'v' || i)" >/dev/null &
    writers+=("$!")
done
wait "${writers[@]}"
r=$(q "$leader" "SELECT pgraft.kv_revision() - $from")
[ "$r" = 360 ] && pass "360 writes without node$lagger" || fail "$r of 360 writes without node$lagger"
start_node "$lagger"
wait_for 120 "node$lagger to catch up" kv_revision_is "$lagger" "$((from + 360))"
logged_since "$lagger" "$restore_mark" "restored the store from raft snapshot" \
    && pass "node$lagger was restored from a snapshot" \
    || fail "node$lagger was not restored from a snapshot"
missed=$(watch_rows "$leader" "$from")
[ "$(wc -l <<< "$missed" | tr -d ' ')" = 360 ] || fail "the leader does not return 360 changes"
[ "$(watch_rows "$lagger" "$from")" = "$missed" ] \
    && pass "node$lagger serves a watch from before the snapshot" \
    || fail "node$lagger does not return the changes the leader does"
history_same "from a snapshot" "$lagger"
stop_node "$lagger"
start_node "$lagger"
history_same "after a restart" "$lagger"
r=$(watch_puts "$leader" 1 5)
[ "$r" = 5 ] || fail "$r of 5 writes"
wait_for 60 "node$lagger to apply the writes" kv_revision_is "$lagger" "$((from + 365))"
"$bindir/pg_ctl" -D "$(datadir "$lagger")" -m immediate -w stop >/dev/null
start_node "$lagger"
history_same "after a snapshot and a crash" "$lagger"

# The leader compacts by itself, here on a reload with a smaller limit.
for n in 1 2 3; do
    echo "pgraft.history_revisions = 100" >> "$(datadir "$n")/postgresql.conf"
    "$bindir/pg_ctl" -D "$(datadir "$n")" reload >/dev/null
done
wait_for 30 "the leader to compact its history" history_is_short "$leader" \
    && pass "the leader compacted the history by itself" \
    || fail "the leader did not compact its history: $(history_digest "$leader")"
r=$(watch_puts "$leader" 1 40)
[ "$r" = 40 ] || fail "$r of 40 writes"
wait_for 30 "the history to stay short" history_is_short "$leader" \
    && pass "the history stays within its limit" \
    || fail "the history outgrew its limit: $(history_digest "$leader")"
history_same "after an automatic compaction" 1 2 3

# ---------------------------------------------------------------------------
log "22. leases"

# lease_grant ID TTL KEY...: grant a lease on the leader and attach the keys.
lease_grant() {
    local id=$1 ttl=$2 key r
    shift 2
    r=$(q "$leader" "SELECT pgraft.lease_grant($ttl, $id)")
    [ "$r" = "$id" ] || { fail "lease_grant($ttl, $id) returned '$r'"; return 1; }
    for key in "$@"; do
        r=$(q "$leader" "SELECT pgraft.kv_put('$key', 'v', $id)")
        [ "$r" = "t" ] || { fail "kv_put('$key') with lease $id returned '$r'"; return 1; }
    done
}
# lease_kept ID TTL: whether a keepalive on whichever node leads returns TTL.
# shellcheck disable=SC2329  # called through wait_for
lease_kept() {
    local on
    on=$(agreed_node 1 2 3) &&
    [ "$(q "$on" "SELECT pgraft.lease_keepalive($1)" 2>/dev/null)" = "$2" ]
}
# lease_digest NODE: the node's leases with their times to live and keys.
lease_digest() {
    q "$1" "SELECT string_agg(concat_ws(':', l.lease_id, l.granted_ttl, l.grant_keys), ' ')
            FROM (SELECT l.lease_id, l.granted_ttl, t.keys::text AS grant_keys
                    FROM pgraft.lease_list() AS l,
                         pgraft.lease_time_to_live(l.lease_id) AS t
                   ORDER BY l.lease_id) AS l"
}
# shellcheck disable=SC2329  # called through wait_for
lease_digest_is() { [ "$(lease_digest "$1")" = "$2" ]; }
# leases_same WHAT NODE...: the nodes have the leader's leases.
leases_same() {
    local what=$1 digest n
    shift
    digest=$(lease_digest "$leader")
    for n in "$@"; do
        wait_for 60 "node$n to match the leader's leases" lease_digest_is "$n" "$digest" \
            && pass "node$n has the leader's leases $what" \
            || fail "node$n: $(lease_digest "$n"), leader: $digest ($what)"
    done
}
# shellcheck disable=SC2329  # called through wait_for
key_gone() { [ "$(q "$1" "SELECT pgraft.kv_exists('$2')")" = "f" ]; }

leader=$(wait_node_leader 90 1 2 3) || fail "no leader agreed by all three nodes"
lease_grant 9001 600 lease/long1 lease/long2

# New timing replaces the raft node, with the leases still counting.
for n in 1 2 3; do
    set_timing "$n" 1000 100
done
wait_for 90 "a keepalive with the new timing" lease_kept 9001 600 \
    && pass "a lease outlives a change of the timing" \
    || fail "no keepalive after a change of the timing"

leader=$(wait_node_leader 60 1 2 3) || fail "no leader agreed by all three nodes"
t0=$(date +%s)
lease_grant 9002 4 lease/short1 lease/short2
from=$(q "$leader" "SELECT pgraft.kv_revision()")
wait_for 60 "the lease to expire" key_gone "$leader" lease/short1
took=$(( $(date +%s) - t0 ))
[ "$took" -ge 4 ] && pass "a lease of 4s expired after ${took}s" \
                  || fail "a lease of 4s expired after ${took}s"
# shellcheck disable=SC2046  # one word per node
kv_same_everywhere "after an expiry" $(others "$leader")
for n in 1 2 3; do
    r=$(q "$n" "SELECT string_agg(concat(revision - $from, ' ', type, ' ', key), ', ')
                FROM pgraft.kv_watch_prefix('lease/', $from)")
    [ "$r" = "1 delete lease/short1, 1 delete lease/short2" ] \
        && pass "a watch on node$n reports the expiry as one revision" \
        || fail "a watch on node$n returned '$r' for the expiry"
done

# The time to live counts from the election, so it is over no sooner than that
# long after the old leader was stopped.
lease_grant 9003 8 lease/failover
sleep 4
old=$leader
t0=$(date +%s)
stop_node "$old"
# shellcheck disable=SC2046  # one word per node
if leader=$(wait_node_leader 60 $(others "$old")); then
    wait_for 60 "the lease to expire under the new leader" key_gone "$leader" lease/failover
    took=$(( $(date +%s) - t0 ))
    if key_gone "$leader" lease/failover && [ "$took" -ge 8 ]; then
        pass "a lease of 8s expired ${took}s after the failover"
    else
        fail "a lease of 8s: ${took}s after the failover its key is '$(q "$leader" "SELECT pgraft.kv_get('lease/failover')")'"
    fi
    r=$(q "$leader" "SELECT pgraft.lease_keepalive(9001)")
    [ "$r" = 600 ] && pass "the new leader keeps a lease of the old one alive" \
                   || fail "a keepalive on the new leader returned '$r'"
else
    fail "no new leader after the failover"
fi
start_node "$old"
leader=$(wait_node_leader 60 1 2 3) || fail "no leader agreed by all three nodes"
# shellcheck disable=SC2046  # one word per node
kv_same_everywhere "after the failover" $(others "$leader")
leases_same "after the failover" 1 2 3

for n in 1 2 3; do stop_node "$n"; done
for n in 1 2 3; do start_node "$n"; done
wait_for 90 "a keepalive after the restart" lease_kept 9001 600 \
    && pass "a lease outlives a restart of all nodes" \
    || fail "no keepalive after a restart of all nodes"
leader=$(wait_node_leader 60 1 2 3) || fail "no leader agreed by all three nodes"
r=$(lease_digest "$leader")
[ "$r" = "9001:600:{lease/long1,lease/long2}" ] \
    && pass "with its keys" || fail "the leases after the restart are '$r'"

# A node restored from a snapshot has the leases that came and went meanwhile.
lagger=$(others "$leader" | cut -d' ' -f1)
stop_node "$lagger"
restore_mark=$(log_lines "$lagger")
r=$(q "$leader" "SELECT pgraft.lease_revoke(9001)")
[ "$r" = "t" ] && pass "lease_revoke(9001) returned true" || fail "lease_revoke(9001) returned '$r'"
lease_grant 9004 600 lease/snap1 lease/snap2
writers=()
for w in 0 1 2 3 4 5; do
    q "$leader" "SELECT count(*) FROM generate_series(1, 60) i
                 WHERE pgraft.kv_put('lease_filler/$w', 'v' || i)" >/dev/null &
    writers+=("$!")
done
wait "${writers[@]}"
start_node "$lagger"
kv_same_everywhere "from a snapshot with leases" "$lagger"
logged_since "$lagger" "$restore_mark" "restored the store from raft snapshot" \
    && pass "node$lagger was restored from a snapshot" \
    || fail "node$lagger was not restored from a snapshot"
leases_same "from a snapshot" "$lagger"
"$bindir/pg_ctl" -D "$(datadir "$lagger")" -m immediate -w stop >/dev/null
start_node "$lagger"
leases_same "after a snapshot and a crash" "$lagger"

# The logs hold every start above, one of them at the debug level.
if grep -F -q -- "$TOKEN" "$WORKDIR"/node[1234].log; then
    fail "the cluster token is in a server log"
else
    pass "the cluster token is in no server log"
fi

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
