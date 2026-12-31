# Packaging pgraft

pgraft is packaged as one package per PostgreSQL major version, for the
PostgreSQL packages of the PostgreSQL Global Development Group
([apt.postgresql.org](https://wiki.postgresql.org/wiki/Apt) and
[yum.postgresql.org](https://yum.postgresql.org/)).

| Format | Platforms | Package | Installs into |
|---|---|---|---|
| DEB | Ubuntu 22.04, 24.04; amd64, arm64 | `postgresql-18-pgraft_2.2-1.noble_amd64.deb` | `/usr/lib/postgresql/18`, `/usr/share/postgresql/18` |
| RPM | Enterprise Linux 8, 9; x86_64, aarch64 | `pgraft_18-2.2-1.el9.x86_64.rpm` | `/usr/pgsql-18` |

Each release on GitHub carries these packages for PostgreSQL 15 to 18, the
source tarball `pgraft-2.2.tar.gz`, and `SHA256SUMS`.

## Installing

```bash
# Ubuntu
sudo apt install ./postgresql-18-pgraft_2.2-1.noble_amd64.deb

# Enterprise Linux
sudo dnf install ./pgraft_18-2.2-1.el9.x86_64.rpm
```

The package depends on the matching PostgreSQL server package. It creates
`/var/lib/pgraft`, owned by `postgres` with mode 700, as a place for
`pgraft.data_dir`. The setting has no default and must be set, to that
directory or to another absolute path outside the PostgreSQL data
directory; use a directory of its own for each instance on the host.
Then add `pgraft` to `shared_preload_libraries`,
configure the cluster, with a `pgraft.initial_cluster_token` of your own,
restart PostgreSQL and run `CREATE EXTENSION pgraft`;
see the [installation guide](../docs/getting-started/installation.md).

## How the packages are built

The [Packages workflow](../.github/workflows/packages.yml) builds and tests
every package; [Release](../.github/workflows/release.yml) runs it for a
`vX.Y` tag and publishes the result, and CI runs it for one DEB and one RPM
on every change. Each package is built in a clean container from the source
tarball, installed there, and tested with the regression suite against the
installed files.

The same scripts build packages locally:

| Script | Does |
|---|---|
| `source-tarball.sh [REV [OUTDIR]]` | `pgraft-VERSION.tar.gz` from a git revision, VERSION being its `default_version` |
| `deb/build.sh TARBALL PG_MAJOR OUTDIR` | the DEB, with `dpkg-buildpackage`, from `deb/control.in`, `deb/rules.in`, `deb/postinst.in` and `deb/copyright` |
| `third-party-licenses.sh` | the licenses and notices of Go and of the modules in the Go library, on standard output; both builds call it |
| `rpm/build.sh TARBALL PG_MAJOR OUTDIR` | the RPM, with `rpmbuild`, from `rpm/pgraft.spec` |

```bash
tarball=$(packaging/source-tarball.sh)
packaging/deb/build.sh "$tarball" 18 dist     # on Ubuntu
packaging/rpm/build.sh "$tarball" 18 dist     # on Enterprise Linux
```

Install the build dependencies first: on Ubuntu `debhelper`,
`postgresql-server-dev-18`, `libjson-c-dev` and `pkg-config`; on
Enterprise Linux,
`dnf builddep --define "pgmajorversion 18" packaging/rpm/pgraft.spec`.

### Go

The Go library needs Go 1.26 or later (the `go` line of `src/go.mod`).
The `golang-go` of both Ubuntu releases is older, so neither package
declares Go as a build dependency: the build uses the `go` command on
`PATH`. CI installs it from go.dev with `.github/scripts/install-go.sh`.
The Go modules are downloaded during the build, at the versions pinned in
`src/go.sum`.

The Go library contains these modules, which are under the Apache License 2.0
and the BSD 3-clause license; pgraft itself is under the MIT license. The
packages therefore install `THIRD-PARTY-LICENSES` beside their own license
file, and the RPM names all three licenses. The build fails if a module has no
`LICENSE` file.

## Making a release

1. Set the version in `pgraft.control` (`default_version`), the `Version`
   of `rpm/pgraft.spec` with a `%changelog` entry, and a `## [X.Y]` section
   in `CHANGELOG.md`.
2. Push a tag `vX.Y` on that commit. Release checks that all four agree,
   builds and tests every package, and creates the GitHub release with the
   changelog section as its text.

To rebuild the packages of an existing release, run Release by hand on its
branch (for example `V1_STABLE` for `v1.0`) with its tag; with `publish`
set it replaces the release's files and leaves its text alone.
