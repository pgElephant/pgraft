# Packaging pgraft 1.0

pgraft is packaged as one package per PostgreSQL major version, for the
PostgreSQL packages of the PostgreSQL Global Development Group
([apt.postgresql.org](https://wiki.postgresql.org/wiki/Apt) and
[yum.postgresql.org](https://yum.postgresql.org/)).

| Format | Platforms | Package | Installs into |
|---|---|---|---|
| DEB | Ubuntu 22.04, 24.04; amd64, arm64 | `postgresql-18-pgraft_1.0-1~noble_amd64.deb` | `/usr/lib/postgresql/18`, `/usr/share/postgresql/18` |
| RPM | Enterprise Linux 8, 9; x86_64, aarch64 | `pgraft_18-1.0-1.el9.x86_64.rpm` | `/usr/pgsql-18` |

The [pgraft 1.0 release](https://github.com/pgElephant/pgraft/releases/tag/v1.0)
carries these packages for PostgreSQL 15 to 18, the source tarball
`pgraft-1.0.tar.gz`, and `SHA256SUMS`.

## Installing

```bash
# Ubuntu
sudo apt install ./postgresql-18-pgraft_1.0-1~noble_amd64.deb

# Enterprise Linux
sudo dnf install ./pgraft_18-1.0-1.el9.x86_64.rpm
```

The package depends on the matching PostgreSQL server package and creates
`/var/lib/pgraft`, owned by `postgres` with mode 700.  Then add `pgraft`
to `shared_preload_libraries`, restart PostgreSQL and run
`CREATE EXTENSION pgraft`.

## How the packages are built

The [Packages workflow](../.github/workflows/packages.yml) builds every
package in a clean container from the source tarball, installs it there,
and runs `test/smoke.sh` against the installed files: the library loads,
the extension installs, and both report version 1.0.
[Release](../.github/workflows/release.yml) runs it for the `v1.0` tag and
attaches the result to the release; CI runs it for one DEB and one RPM on
every change to this branch.

The same scripts build packages locally:

| Script | Does |
|---|---|
| `source-tarball.sh [REV [OUTDIR]]` | `pgraft-VERSION.tar.gz` from a git revision |
| `deb/build.sh TARBALL PG_MAJOR OUTDIR` | the DEB, with `dpkg-buildpackage` |
| `rpm/build.sh TARBALL PG_MAJOR OUTDIR` | the RPM, with `rpmbuild` |

```bash
tarball=$(packaging/source-tarball.sh)
packaging/deb/build.sh "$tarball" 18 dist     # on Ubuntu
packaging/rpm/build.sh "$tarball" 18 dist     # on Enterprise Linux
```

The Go library needs Go 1.23 or later, which is newer than the `golang-go`
of both Ubuntu releases, so neither package declares Go as a build
dependency: the build uses the `go` command on `PATH`, and CI installs it
from go.dev with `.github/scripts/install-go.sh`.  The Go modules are
downloaded during the build.

## Rebuilding the release packages

Run the Release workflow by hand on `V1_STABLE` with the tag `v1.0`.  With
`publish` unset it only builds and tests; with it set it replaces the
release's files and leaves its text alone.
