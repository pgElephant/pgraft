#!/bin/bash
#
# Upgrade test: install pgraft 1.0 the way a 1.0 package did, upgrade it with
# ALTER EXTENSION UPDATE, and require the result to match a fresh install of
# the current version object for object.  A grant that an administrator made
# on 2.x or 3.0 has to survive the update, while what 2.x granted to PUBLIC on
# keys and values has to go.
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

# The versions from 2.0 on, from the oldest to the latest.  Each has a database
# that is updated from it, called pgraft_grants_2_0 and so on.
releases="2.0 2.1 2.2 3.0"
grants=
for from in $releases; do
    grants="$grants pgraft_grants_${from/./_}"
done

for db in pgraft_upgrade pgraft_fresh $grants; do
    psql -d postgres -c "DROP DATABASE IF EXISTS $db" -c "CREATE DATABASE $db"
done

# 1.0 as its package installed it: its own control file and script.  Its C
# functions name symbols that the current library no longer has, so the
# symbol check is skipped, as it would be for a library that is replaced
# after installation.
$SUDO cp "$here/pgraft-1.0.control" "$EXTDIR/pgraft.control"
$SUDO cp "$top/pgraft--1.0.sql" "$EXTDIR/pgraft--1.0.sql"
for db in pgraft_upgrade $grants; do
    psql -d "$db" -c "SET check_function_bodies = off" \
         -c "CREATE EXTENSION pgraft VERSION '1.0'"
done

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

# may_read DATABASE ROLE: whether it can execute kv_get(), kv_list_keys() and
# kv_exists().
may_read() {
    psql -d "$1" -At -c "
        SELECT string_agg(has_function_privilege('$2', f, 'EXECUTE')::text, ' ' ORDER BY n)
          FROM unnest('{pgraft.kv_get(text),pgraft.kv_list_keys(),pgraft.kv_exists(text)}'::text[])
               WITH ORDINALITY AS u(f, n)"
}
expect() {
    if [ "$2" != "$3" ]; then
        echo "$1: may read: $2, expected: $3"
        status=1
    fi
}
psql -d postgres -c "DROP ROLE IF EXISTS pgraft_upgrade_reader" \
     -c "CREATE ROLE pgraft_upgrade_reader"
# objects_of DATABASE: its objects without the version of the extension.
objects_of() { psql -d "$1" -At -f "$here/objects.sql" | grep -v '^extension|'; }
for from in $releases; do
    db=pgraft_grants_${from/./_}
    psql -d "$db" -c "ALTER EXTENSION pgraft UPDATE TO '$from'"
    public="false false false"
    if [[ $from = 2.* ]]; then
        public="true true true"
        objects_of "$db" > "$work/$from.txt"
        if ! diff -u "$work/2.0.txt" "$work/$from.txt"; then
            echo "the objects of $from differ from those of 2.0"
            status=1
        fi
    fi
    psql -d "$db" -c "GRANT EXECUTE ON FUNCTION pgraft.kv_get(text), pgraft.kv_list_keys()
         TO pgraft_upgrade_reader"
    expect "PUBLIC on $from" "$(may_read "$db" public)" "$public"
    psql -d "$db" -c "ALTER EXTENSION pgraft UPDATE"
    expect "PUBLIC after the update from $from" "$(may_read "$db" public)" \
           "false false false"
    expect "a role with grants after the update from $from" \
           "$(may_read "$db" pgraft_upgrade_reader)" "true true false"
done

for db in pgraft_upgrade pgraft_fresh $grants; do
    psql -d postgres -c "DROP DATABASE $db"
done
psql -d postgres -c "DROP ROLE pgraft_upgrade_reader"

if [ $status -eq 0 ]; then
    echo "upgrade test passed: $(wc -l < "$work/fresh.txt" | tr -d " ") objects identical"
fi
exit $status
