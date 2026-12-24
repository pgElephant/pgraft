#!/bin/bash
#
# Install an earlier release of pgraft next to the current one, for the TAP test
# that upgrades a cluster.  A server finds its libraries and extensions in fixed
# places next to its own programs, so the release goes into a copy of the
# PostgreSQL installation.
#
#   test/upgrade/install-old.sh SOURCE PREFIX
#
#   SOURCE     the source tree of the release, which is built there
#   PREFIX     an empty directory for the copy
#   PG_CONFIG  pg_config of the PostgreSQL to copy (default: from PATH)
#
# Prints the directory to set PGRAFT_OLD_INSTALL to; everything else that make
# says goes to stderr.
#
set -euo pipefail

if [ $# -ne 2 ]; then
    echo "usage: $0 SOURCE PREFIX" >&2
    exit 2
fi

PG_CONFIG=${PG_CONFIG:-pg_config}
source=$(cd "$1" && pwd)
mkdir -p "$2"
prefix=$(cd "$2" && pwd -P)
bindir=$("$PG_CONFIG" --bindir)
sharedir=$("$PG_CONFIG" --sharedir)

for dir in "$bindir" "$("$PG_CONFIG" --pkglibdir)" "$sharedir"; do
    mkdir -p "$prefix$(dirname "$dir")"
    cp -a "$dir" "$prefix$(dirname "$dir")/"
done
rm -f "$prefix$sharedir"/extension/pgraft*

make -C "$source" PG_CONFIG="$PG_CONFIG" >&2
make -C "$source" PG_CONFIG="$PG_CONFIG" DESTDIR="$prefix" install >&2

dirname "$prefix$bindir"
