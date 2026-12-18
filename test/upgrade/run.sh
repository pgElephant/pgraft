#!/bin/bash
#
# Upgrade test: install pgraft 1.0 the way a 1.0 package did, upgrade it with
# ALTER EXTENSION UPDATE, and require the result to match a fresh install of
# the current version object for object.
#
# Needs a running server with pgraft in shared_preload_libraries, reachable
# through the usual PGHOST/PGPORT/PGUSER variables, and the current version
# installed with "make install".
#
#   EXTDIR  directory holding pgraft.control (default: pg_config's)
#   SUDO    command prefix for writing to EXTDIR, e.g. "sudo"
#
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
top=$(cd "$here/../.." && pwd)
PG_CONFIG=${PG_CONFIG:-pg_config}
EXTDIR=${EXTDIR:-$("$PG_CONFIG" --sharedir)/extension}
SUDO=${SUDO:-}
bindir=$("$PG_CONFIG" --bindir)
work=$(mktemp -d)

psql() { "$bindir/psql" -X -v ON_ERROR_STOP=1 -q "$@"; }

cp "$EXTDIR/pgraft.control" "$work/pgraft.control"
# shellcheck disable=SC2329  # run by the EXIT trap
restore() { $SUDO cp "$work/pgraft.control" "$EXTDIR/pgraft.control"; rm -rf "$work"; }
trap restore EXIT

for db in pgraft_upgrade pgraft_fresh; do
    psql -d postgres -c "DROP DATABASE IF EXISTS $db" -c "CREATE DATABASE $db"
done

# 1.0 as its package installed it: its own control file and script.  Its C
# functions name symbols that the current library no longer has, so the
# symbol check is skipped, as it would be for a library that is replaced
# after installation.
$SUDO cp "$here/pgraft-1.0.control" "$EXTDIR/pgraft.control"
$SUDO cp "$top/pgraft--1.0.sql" "$EXTDIR/pgraft--1.0.sql"
psql -d pgraft_upgrade -c "SET check_function_bodies = off" \
     -c "CREATE EXTENSION pgraft VERSION '1.0'"

# The current package is installed over it, then the database is upgraded.
$SUDO cp "$work/pgraft.control" "$EXTDIR/pgraft.control"
psql -d pgraft_upgrade -c "ALTER EXTENSION pgraft UPDATE"
psql -d pgraft_fresh -c "CREATE EXTENSION pgraft"

status=0
psql -d pgraft_upgrade -At -f "$here/objects.sql" > "$work/upgrade.txt"
psql -d pgraft_fresh -At -f "$here/objects.sql" > "$work/fresh.txt"
if ! diff -u "$work/fresh.txt" "$work/upgrade.txt"; then
    echo "upgraded objects differ from a fresh install"
    status=1
fi

for db in pgraft_upgrade pgraft_fresh; do
    "$bindir/pg_dump" -d "$db" --schema-only |
        grep -v -E '^(--|SET |SELECT pg_catalog|\\(un)?restrict |$)' > "$work/$db.dump"
done
if ! diff -u "$work/pgraft_fresh.dump" "$work/pgraft_upgrade.dump"; then
    echo "pg_dump of the upgraded database differs from a fresh install"
    status=1
fi

for db in pgraft_upgrade pgraft_fresh; do
    psql -d postgres -c "DROP DATABASE $db"
done

if [ $status -eq 0 ]; then
    echo "upgrade test passed: $(wc -l < "$work/fresh.txt" | tr -d " ") objects identical"
fi
exit $status
