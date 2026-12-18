#!/bin/bash
#
# Smoke test for an installed pgraft 1.0: the server has loaded the library,
# the extension can be created, and the library and the SQL script agree on
# the version.  Run it against a server with pgraft preloaded, such as the
# one test/single-node.sh starts.
#
set -euo pipefail

PG_CONFIG=${PG_CONFIG:-pg_config}
bindir=$("$PG_CONFIG" --bindir)
psql() { "$bindir/psql" -X -A -t -v ON_ERROR_STOP=1 -d postgres "$@"; }

expect() {
    if [ "$2" != "$3" ]; then
        echo "FAIL  $1: got '$2', expected '$3'" >&2
        exit 1
    fi
    echo "ok    $1"
}

expect "pgraft is preloaded" \
    "$(psql -c "SELECT 'pgraft' = ANY (string_to_array(current_setting('shared_preload_libraries'), ','))")" t
psql -q -c "CREATE EXTENSION pgraft"
expect "extension version" \
    "$(psql -c "SELECT extversion FROM pg_extension WHERE extname = 'pgraft'")" 1.0
expect "library version" "$(psql -c "SELECT pgraft_get_version()")" pgraft-1.0
psql -q -c "DROP EXTENSION pgraft"
echo "smoke test passed"
