#!/bin/bash
#
# Build the Debian package of pgraft for one PostgreSQL major version from a
# source tarball made by packaging/source-tarball.sh.
#
#   packaging/deb/build.sh TARBALL PG_MAJOR OUTDIR
#
# The result is postgresql-PG_MAJOR-pgraft_VERSION-1~CODENAME_ARCH.deb in
# OUTDIR.  Build dependencies are checked by dpkg-buildpackage; Go comes from
# PATH (see packaging/README.md).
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

name=$(basename "$tarball" .tar.gz)            # pgraft-2.0
version=${name#pgraft-}
codename=$(sed -n 's/^VERSION_CODENAME=//p' /etc/os-release)
debversion="$version-1~$codename"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
ln -s "$tarball" "$work/pgraft_$version.orig.tar.gz"
tar -C "$work" -xzf "$tarball"
src="$work/$name"

gominor=$(awk '$1 == "go" { split($2, v, "."); print v[1] "." v[2]; exit }' \
    "$src/src/go.mod")
subst() {
    sed -e "s/@PG_MAJOR@/$pg/g" -e "s/@GO_MINOR@/$gominor/g" "$1"
}

mkdir -p "$src/debian/source"
subst "$here/control.in" > "$src/debian/control"
subst "$here/rules.in" > "$src/debian/rules"
chmod 755 "$src/debian/rules"
cp "$here/postinst.in" "$src/debian/postinst"
cp "$here/copyright" "$src/debian/copyright"
echo '3.0 (quilt)' > "$src/debian/source/format"
cat > "$src/debian/changelog" <<CHANGELOG
pgraft ($debversion) $codename; urgency=medium

  * pgraft $version for PostgreSQL $pg.  See CHANGELOG.md.

 -- pgElephant Team <team@pgelephant.org>  $(date -R)
CHANGELOG

(cd "$src" && dpkg-buildpackage -us -uc -b)

cp "$work"/postgresql-"$pg"-pgraft_"$debversion"_*.deb "$outdir"/
ls -l "$outdir"
