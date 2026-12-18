#!/bin/bash
#
# Build the RPM of pgraft for one PostgreSQL major version from a source
# tarball made by packaging/source-tarball.sh, using the PGDG layout
# (/usr/pgsql-PG_MAJOR).
#
#   packaging/rpm/build.sh TARBALL PG_MAJOR OUTDIR
#
# The result is pgraft_PG_MAJOR-VERSION-1.DIST.ARCH.rpm in OUTDIR.  Install
# the build dependencies first, e.g. with
#   dnf builddep --define "pgmajorversion PG_MAJOR" packaging/rpm/pgraft.spec
# Go comes from PATH (see packaging/README.md).
#
set -euo pipefail

if [ $# -ne 3 ]; then
    echo "usage: $0 TARBALL PG_MAJOR OUTDIR" >&2
    exit 2
fi
tarball=$(realpath "$1")
pg=$2
mkdir -p "$3"
outdir=$(realpath "$3")
here=$(cd "$(dirname "$0")" && pwd)

version=$(rpmspec -q --srpm --qf '%{version}' "$here/pgraft.spec")
if [ "$(basename "$tarball")" != "pgraft-$version.tar.gz" ]; then
    echo "$tarball does not match the spec's version $version" >&2
    exit 1
fi

top=$(mktemp -d)
trap 'rm -rf "$top"' EXIT
mkdir -p "$top/SOURCES"
cp "$tarball" "$top/SOURCES/"

rpmbuild -bb \
    --define "_topdir $top" \
    --define "pgmajorversion $pg" \
    "$here/pgraft.spec"

cp "$top"/RPMS/*/pgraft_"$pg"-*.rpm "$outdir"/
ls -l "$outdir"
