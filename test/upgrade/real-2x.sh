#!/bin/bash
#
# Upgrade from 2.x with real data: build and install release 2.1, run a cluster
# of three nodes with it, install the current version over it, and start the
# nodes again on what 2.1 left.  Every node must have the keys and values that
# the 2.1 leader had, and the same revision.
#
# The nodes leave 2.1 in different states: the log has been compacted and one
# node has started from a snapshot; one has crashed; and one has been down
# while the others went on.  test/t/050_upgrade_2x.pl has many more such states,
# with files that a module of the test writes; this shows that what a real
# cluster writes is no different.
#
# THE INSTALLED pgraft IS REPLACED for the time of the test, so do not run it
# with a PostgreSQL that is in use.  The current version must have been built
# ("make"); it is installed again at the end, whatever happens.
#
#   PG_CONFIG   pg_config of the PostgreSQL to use (default: from PATH)
#   SUDO        command prefix for "make install", e.g. "sudo"
#   REF_2X      the commit of 2.x to build (default: v2.1); a shallow clone has
#               to fetch it first
#   SOURCE_2X   directory with the source of 2.x, instead of REF_2X
#   WORKDIR     where the servers live (default: a new temporary directory,
#               removed on success)
#   BASEPORT    first of the ports used (default 26700); the test uses
#               BASEPORT+1..3 for PostgreSQL and +101..103 for raft peers
#
set -euo pipefail

top=$(cd "$(dirname "$0")/../.." && pwd)
PG_CONFIG=${PG_CONFIG:-pg_config}
SUDO=${SUDO:-}
REF_2X=${REF_2X:-v2.1}
BASEPORT=${BASEPORT:-26700}
bindir=$("$PG_CONFIG" --bindir)
keep_workdir=${WORKDIR:+1}
WORKDIR=${WORKDIR:-$(mktemp -d)}
mkdir -p "$WORKDIR"

started=()
replaced=

log()  { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*"; }
die()  { log "FAIL  $*"; exit 1; }

install_from() {
    $SUDO make -C "$1" install PG_CONFIG="$PG_CONFIG" > "$WORKDIR/install.log" 2>&1 || {
        cat "$WORKDIR/install.log"
        return 1
    }
}

# shellcheck disable=SC2329  # run by the EXIT trap
cleanup() {
    local status=$? n
    for n in ${started[@]+"${started[@]}"}; do
        "$bindir/pg_ctl" -D "$WORKDIR/node$n" -m immediate stop >/dev/null 2>&1 || true
    done
    if [ -n "$replaced" ]; then
        log "installing the current version again"
        install_from "$top" || status=1
    fi
    if [ "$status" -ne 0 ]; then
        for n in 1 2 3; do
            if [ -f "$WORKDIR/node$n.log" ]; then
                echo "---- node$n ----"
                tail -n 60 "$WORKDIR/node$n.log"
            fi
        done
        log "the logs are in $WORKDIR"
    elif [ -z "$keep_workdir" ]; then
        rm -rf "$WORKDIR"
    fi
    exit "$status"
}
trap cleanup EXIT

# q NODE SQL: run SQL on a node and print the unaligned result.
q() {
    "$bindir/psql" -X -At -h "$WORKDIR" -p $((BASEPORT + $1)) -U postgres \
        -d postgres -v ON_ERROR_STOP=1 -c "$2"
}

# wait_for DESCRIPTION COMMAND...: retry COMMAND for two minutes.
wait_for() {
    local what=$1 deadline=$((SECONDS + 120))
    shift
    until "$@" >/dev/null 2>&1; do
        [ "$SECONDS" -lt "$deadline" ] || die "timed out waiting for $what"
        sleep 0.5
    done
}

start_node() {
    "$bindir/pg_ctl" -D "$WORKDIR/node$1" -l "$WORKDIR/node$1.log" -w -t 60 start >/dev/null
    started+=("$1")
}
stop_node() {
    "$bindir/pg_ctl" -D "$WORKDIR/node$1" -m "${2:-fast}" -w -t 60 stop >/dev/null
}

# leader_among NODES...: print the node that leads, if all of them say so.  The
# members have the IDs that pgraft.initial_cluster gives them or takes from
# their names, so ask each node about itself.
leader_among() {
    local n ids leader=''
    ids=$(for n in "$@"; do q "$n" "SELECT pgraft.get_leader()" || echo down; done | sort -u)
    [[ $ids =~ ^[1-9][0-9]*$ ]] || return 1
    for n in "$@"; do
        if [ "$(q "$n" "SELECT pgraft.is_leader()")" = t ]; then
            [ -z "$leader" ] || return 1
            leader=$n
        fi
    done
    [ -n "$leader" ] && echo "$leader"
}
wait_leader() {
    wait_for "a leader among nodes $*" leader_among "$@"
    leader_among "$@"
}

# Every key and value of a node, in an order that no locale changes.
contents() {
    q "$1" "SELECT k || '=' || pgraft.kv_get(k)
              FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k
             ORDER BY k COLLATE \"C\""
}
# shellcheck disable=SC2329  # called through wait_for
has_contents() { [ "$(contents "$1")" = "$(cat "$2")" ]; }

# put LEADER PREFIX FROM TO KEYS: write that many times, to KEYS keys in turn.
put() {
    local n
    n=$(q "$1" "SELECT count(*) FILTER (WHERE pgraft.kv_put('$2' || i % $5, 'value ' || i))
                  FROM generate_series($3, $4) AS i")
    [ "$n" = $(($4 - $3 + 1)) ] || die "$n of the writes $3 to $4 were acknowledged"
}

# ---------------------------------------------------------------------------
log "building 2.x"
if [ -z "${SOURCE_2X:-}" ]; then
    SOURCE_2X=$WORKDIR/source-2x
    mkdir -p "$SOURCE_2X"
    git -C "$top" archive "$REF_2X" | tar -xf - -C "$SOURCE_2X"
fi
grep -q "^default_version = '2\." "$SOURCE_2X/pgraft.control" ||
    die "$SOURCE_2X is not a release 2.x"
make -C "$SOURCE_2X" PG_CONFIG="$PG_CONFIG" > "$WORKDIR/build.log" 2>&1 || {
    tail -n 50 "$WORKDIR/build.log"
    die "2.x does not build"
}
replaced=1
install_from "$SOURCE_2X"

members=
for n in 1 2 3; do
    members="${members:+$members,}node$n=http://127.0.0.1:$((BASEPORT + 100 + n))"
done
for n in 1 2 3; do
    "$bindir/initdb" -D "$WORKDIR/node$n" -U postgres --encoding=UTF8 \
        --locale=C --no-sync -A trust >/dev/null
    mkdir "$WORKDIR/raft$n"
    cat >> "$WORKDIR/node$n/postgresql.conf" <<CONF
port = $((BASEPORT + n))
listen_addresses = ''
unix_socket_directories = '$WORKDIR'
shared_preload_libraries = 'pgraft'
fsync = off
pgraft.name = 'node$n'
pgraft.initial_cluster = '$members'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'pgraft-real-2x-test'
pgraft.listen_peer_urls = 'http://127.0.0.1:$((BASEPORT + 100 + n))'
pgraft.data_dir = '$WORKDIR/raft$n'
pgraft.snapshot_count = 100
CONF
    start_node "$n"
    q "$n" "CREATE EXTENSION pgraft" >/dev/null
done

log "writing data with $(q 1 "SELECT extversion FROM pg_extension WHERE extname = 'pgraft'")"
leader=$(wait_leader 1 2 3)
# shellcheck disable=SC2046  # two words are wanted
set -- $(for n in 1 2 3; do [ "$n" = "$leader" ] || echo "$n"; done)
one=$1 two=$2
put "$leader" app/ 1 300 200

# 2.1 keeps 1000 entries behind a snapshot, so this node gets one.
stop_node "$one"
put "$leader" app/ 301 1700 350
start_node "$one"
[ "$(wait_leader 1 2 3)" = "$leader" ] || leader=$(wait_leader 1 2 3)
q "$leader" "SELECT count(pgraft.kv_delete('app/' || i)) FROM generate_series(0, 90, 3) AS i" >/dev/null
contents "$leader" > "$WORKDIR/before.txt"
wait_for "node$one to catch up" has_contents "$one" "$WORKDIR/before.txt"

# The last writes: one node has crashed before them and the other sees them.
if [ "$leader" = "$one" ] || [ "$leader" = "$two" ]; then
    for n in 1 2 3; do
        [ "$n" = "$leader" ] || two=$n
    done
fi
stop_node "$two" immediate
put "$leader" late/ 1 150 40
q "$leader" "SELECT pgraft.kv_put('text', E'quote \" backslash \\\\ and \u00e9')" >/dev/null
contents "$leader" > "$WORKDIR/before.txt"
keys=$(q "$leader" "SELECT json_array_length(pgraft.kv_list_keys()::json)")
for n in 1 2 3; do
    [ "$n" = "$two" ] || stop_node "$n"
done
log "2.x left $keys keys"

# ---------------------------------------------------------------------------
log "installing the current version"
install_from "$top"
replaced=
for n in 1 2 3; do
    wc -c < "$WORKDIR/node$n.log" > "$WORKDIR/node$n.position"
    start_node "$n"
done
leader=$(wait_leader 1 2 3)

# taken_over NODE: what the node logged when it took the store over.
taken_over() {
    tail -c "+$(($(cat "$WORKDIR/node$1.position") + 1))" "$WORKDIR/node$1.log" |
        sed -n 's/.*of the earlier release has been taken over at //p' | grep .
}
for n in 1 2 3; do
    wait_for "node$n to take the store over" taken_over "$n"
    [ "$(taken_over "$n")" = "$(taken_over 1)" ] ||
        die "node$n: $(taken_over "$n"), but node1: $(taken_over 1)"
    q "$n" "ALTER EXTENSION pgraft UPDATE" >/dev/null
    contents "$n" > "$WORKDIR/after.txt"
    diff -u "$WORKDIR/before.txt" "$WORKDIR/after.txt" ||
        die "node$n does not have the keys and values of 2.x"
done
grep -q ": $keys keys," <<< "$(taken_over 1)" || die "not $keys keys: $(taken_over 1)"
log "ok    every node took over revision and keys alike: $(taken_over 1)"

# The cluster goes on, at the latest cluster version.
# shellcheck disable=SC2329  # called through wait_for
version_raised() { [ "$(q "$1" "SELECT pgraft.get_cluster_version() > 1")" = t ]; }
for n in 1 2 3; do
    wait_for "the cluster version on node$n" version_raised "$n"
done
leader=$(wait_leader 1 2 3)
[ "$(q "$leader" "SELECT pgraft.kv_put('after', 'the upgrade')")" = t ] || die "a write failed"
contents "$leader" > "$WORKDIR/before.txt"
for n in 1 2 3; do
    wait_for "the new key on node$n" has_contents "$n" "$WORKDIR/before.txt"
done
[ "$(for n in 1 2 3; do q "$n" "SELECT pgraft.kv_revision()"; done | sort -u | wc -l)" -eq 1 ] ||
    die "the revisions differ"
log "ok    writes go on, with the same revision on every node"
for n in 1 2 3; do
    stop_node "$n"
done
log "upgrade from 2.x passed"
