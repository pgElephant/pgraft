#!/bin/bash
#
# Start a throwaway single-node pgraft server, run a command against it, and
# stop the server again.  The command's exit status is the script's.
#
#   test/single-node.sh [command [args...]]      (default: make installcheck)
#
# The command runs with PGHOST, PGPORT and PGUSER pointing at the server.
#
#   PG_CONFIG   pg_config of the PostgreSQL to use (default: from PATH)
#   PGPORT      port for the server (default 55432)
#   EXTRA_CONF  file appended to postgresql.conf, e.g. to load pgraft from a
#               non-standard location
#
# Run as root (as in a container), the server runs as the postgres user,
# which the PostgreSQL server package creates.
#
set -euo pipefail

PG_CONFIG=${PG_CONFIG:-pg_config}
PGPORT=${PGPORT:-55432}
bindir=$("$PG_CONFIG" --bindir)
peer=$((PGPORT + 2000))
client=$((PGPORT + 3000))

if [ $# -eq 0 ]; then
    set -- make installcheck "PG_CONFIG=$PG_CONFIG"
fi

work=$(mktemp -d)
if [ "$(id -u)" = 0 ]; then
    chown postgres: "$work"
fi

# as_server COMMAND...: run COMMAND as the account the server runs under.
as_server() {
    if [ "$(id -u)" = 0 ]; then
        runuser -u postgres -- "$@"
    else
        "$@"
    fi
}

stop() {
    as_server "$bindir/pg_ctl" -D "$work/data" -m fast -w stop \
        >/dev/null 2>&1 || true
}
cleanup() {
    status=$?
    stop
    if [ "$status" -ne 0 ] && [ -f "$work/server.log" ]; then
        echo "---- server log ----"
        tail -n 100 "$work/server.log"
    fi
    rm -rf "$work"
    exit "$status"
}
trap cleanup EXIT

as_server "$bindir/initdb" -D "$work/data" -U postgres -A trust \
    --no-sync >/dev/null
as_server mkdir "$work/state"
cat >> "$work/data/postgresql.conf" <<EOF
port = $PGPORT
listen_addresses = 'localhost'
unix_socket_directories = '$work'
shared_preload_libraries = 'pgraft'
pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://127.0.0.1:$peer'
pgraft.listen_peer_urls = 'http://127.0.0.1:$peer'
pgraft.initial_advertise_peer_urls = 'http://127.0.0.1:$peer'
pgraft.listen_client_urls = 'http://127.0.0.1:$client'
pgraft.advertise_client_urls = 'http://127.0.0.1:$client'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'single-node-test'
pgraft.data_dir = '$work/state'
EOF
if [ -n "${EXTRA_CONF:-}" ]; then
    cat "$EXTRA_CONF" >> "$work/data/postgresql.conf"
fi

as_server "$bindir/pg_ctl" -D "$work/data" -l "$work/server.log" \
    -w -t 60 start >/dev/null

export PGHOST=localhost PGPORT PGUSER=postgres
"$@"
