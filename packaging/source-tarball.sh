#!/bin/bash
#
# Make the release source tarball pgraft-VERSION.tar.gz from a git revision,
# VERSION being that revision's default_version in pgraft.control.  The
# tarball holds the tracked files under pgraft-VERSION/.
#
#   packaging/source-tarball.sh [REV [OUTDIR]]      (default: HEAD, dist)
#
# Prints the path of the tarball.
#
set -euo pipefail

rev=${1:-HEAD}
outdir=${2:-dist}
version=$(git show "$rev:pgraft.control" |
    sed -n "s/^default_version *= *'\([^']*\)'.*/\1/p")
if [ -z "$version" ]; then
    echo "no default_version in pgraft.control at $rev" >&2
    exit 1
fi

mkdir -p "$outdir"
tarball="$outdir/pgraft-$version.tar.gz"
git archive --format=tar --prefix="pgraft-$version/" "$rev" | gzip -n > "$tarball"
echo "$tarball"
