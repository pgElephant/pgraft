# pgraft Package Building

Automated RPM and DEB package building via GitHub Actions.

## Quick Start

Packages are built by the `Build Matrix` workflow
(`.github/workflows/build-matrix.yml`), which is started manually. For
each selected PostgreSQL version it calls `reusable-build-deb.yml`
(when `ubuntu` is selected) and `reusable-build-rpm.yml` (when `rocky` is
selected). With `create_release` set, the packages and the per-platform
binary tarballs are attached to a GitHub release.

## Download Packages

1. Go to [Actions tab](../../actions)
2. Select latest successful build
3. Download artifacts:
   - `rpm-pg16`, `rpm-pg17`, `rpm-pg18`
   - `deb-pg16`, `deb-pg17`, `deb-pg18`

## Package Details

### RPM (RHEL/CentOS/Fedora)
- **Name**: `pgraft_17-1.0.0-1.el9.x86_64.rpm`
- **Requires**: `postgresql17-server`, `json-c`
- **Install**: `sudo dnf install pgraft_17-*.rpm`
- **Path**: `/usr/pgsql-17/lib/pgraft*.so`

### DEB (Ubuntu/Debian)
- **Name**: `postgresql-17-pgraft_1.0.0-1_amd64.deb`
- **Depends**: `postgresql-17`, `libjson-c5`
- **Install**: `sudo dpkg -i postgresql-17-pgraft_*.deb`
- **Path**: `/usr/lib/postgresql/17/lib/pgraft*.so`

## Structure

```
packaging/
├── rpm/
│   └── pgraft.spec              # RPM specification
├── deb/
│   ├── control.template         # DEB metadata
│   ├── rules.template           # Build rules
│   ├── changelog.template       # Changelog
│   ├── postinst.template        # Gives /var/lib/pgraft to postgres
│   └── compat                   # Debhelper v10
├── docker/
│   └── Dockerfile.centos9       # RPM builder (for testing)
└── scripts/
    └── verify-package.sh        # Package verification
```

## Local Testing

```bash
# Verify package
./scripts/verify-package.sh path/to/package.rpm rpm
./scripts/verify-package.sh path/to/package.deb deb
```

## Supported PostgreSQL Versions

| Version | RPM | DEB | Status |
|---------|-----|-----|--------|
| PG 16   | ✅  | ✅  | Tested |
| PG 17   | ✅  | ✅  | Tested |
| PG 18   | ✅  | ✅  | Tested |

## Trigger Manual Build

```bash
gh workflow run build-matrix.yml -f pg_versions=16,17,18 -f platforms=ubuntu,rocky
```

Or use GitHub UI: Actions → Build Matrix → Run workflow

