# pgraft build artifacts

The [Build Matrix workflow](../.github/workflows/build-matrix.yml) is run
manually. Its inputs are `pg_versions` (default `16,17,18`), `platforms`
(default `ubuntu,macos,rocky`), `create_release` (default `false`), and
`release_tag`. Select artifacts that match your OS and PostgreSQL **major**
version.

## Choosing an artifact

In the repository's **Actions → Build Matrix** run, find the **Artifacts**
section. For pgraft 2.0 and PostgreSQL 17, the names look like this:

| What you want | Artifact name | File inside |
|---|---|---|
| Ubuntu DEB | `deb-pg17` | `postgresql-17-pgraft_2.0-1_amd64.deb` |
| Rocky Linux 9 RPM | `rpm-pg17` | `pgraft_17-2.0-1.el9.x86_64.rpm` (use the binary RPM, not the source RPM) |
| Staged Ubuntu, Rocky Linux, or macOS install tree | e.g. `pgraft-macos-pg17` | e.g. `pgraft-2.0-macos-pg17.tar.gz` |

`ubuntu` enables the [DEB job](../.github/workflows/reusable-build-deb.yml);
`rocky` enables the [RPM job](../.github/workflows/reusable-build-rpm.yml).
There is no native macOS package in this workflow. The tarball contains the
extension and Go libraries, the control file, and the SQL files at the paths
used by the workflow's PostgreSQL installation. It is not a source archive
or a substitute for a package on a different platform or installation layout.

When `create_release` is enabled and all required builds succeed, the files
inside those artifacts are attached to the release with `SHA256SUMS`. A build
without that option produces Actions artifacts only.

## Inspecting a downloaded artifact

From the repository root:

```sh
./packaging/scripts/verify-package.sh path/to/package.deb deb
./packaging/scripts/verify-package.sh path/to/package.rpm rpm
tar -tzf path/to/pgraft-2.0-macos-pg17.tar.gz
```

These commands list package metadata and/or contents; they do not install
anything. For installation and configuration, see the
[installation guide](../docs/getting-started/installation.md).

The packaging sources are [`rpm/pgraft.spec`](rpm/pgraft.spec) and the
[`deb/`](deb/) templates. The reusable workflows show how the spec and
templates are populated before building.
