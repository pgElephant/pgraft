
# Installation

This page describes how to build and install **pgraft** from source.

## Prerequisites

- **PostgreSQL** 14, 15, 16, 17 or 18, with its server development
  files (`pg_config` and the server headers)
- **Go** 1.23 or later, with cgo enabled
- A C compiler, `make` and `pkg-config`
- **json-c** development files

### System-Specific Prerequisites

The examples install PostgreSQL 17; substitute your major version.

=== "Ubuntu/Debian"
    ```bash
    # PostgreSQL from the PGDG apt repository (apt.postgresql.org)
    sudo apt-get install postgresql-17 postgresql-server-dev-17 \
        build-essential libjson-c-dev pkg-config
    ```
    Install Go 1.23 or later from <https://go.dev/dl/> if your
    distribution's `golang-go` package is older.

=== "Rocky/RHEL"
    ```bash
    # PostgreSQL from the PGDG yum repository
    sudo dnf install postgresql17-server postgresql17-devel \
        gcc make redhat-rpm-config json-c-devel pkg-config golang
    ```

=== "macOS"
    ```bash
    brew install postgresql@17 go json-c pkg-config
    ```

## Build from Source

### 1. Clone the Repository

```bash
git clone https://github.com/pgelephant/pgraft.git
cd pgraft
```

### 2. Build the Extension

Point `PG_CONFIG` at the `pg_config` of the PostgreSQL installation you
are building for. If the right `pg_config` is first in your `PATH`, you
can leave it out.

```bash
make PG_CONFIG=/usr/lib/postgresql/17/bin/pg_config
```

The build compiles the C extension (`pgraft.so`, or `pgraft.dylib` on
macOS) and the Go raft library (`src/pgraft_go.so` or
`src/pgraft_go.dylib`). The Go build uses the module versions pinned in
`src/go.mod` and `src/go.sum` and does not modify them. It downloads the
modules unless they are already in the Go module cache; to build
without network access, run `cd src && go mod download` beforehand on a
machine that has it.

### 3. Install the Extension

```bash
sudo make install PG_CONFIG=/usr/lib/postgresql/17/bin/pg_config
```

`make install` puts both libraries in PostgreSQL's package library
directory (`pg_config --pkglibdir`) and the control file and SQL
scripts in `$(pg_config --sharedir)/extension`. Do not copy files by
hand: pgraft looks for the Go library in the package library directory.

## Verify Installation

```bash
PG_CONFIG=/usr/lib/postgresql/17/bin/pg_config
ls -l $($PG_CONFIG --pkglibdir)/pgraft*
ls -l $($PG_CONFIG --sharedir)/extension/pgraft*
```

You should see `pgraft.so` and `pgraft_go.so` (`.dylib` on macOS),
`pgraft.control`, and the `pgraft--*.sql` scripts.

## Load the Extension

pgraft must be loaded when the server starts. Add it to
`shared_preload_libraries` in `postgresql.conf` (this is mandatory) and
restart PostgreSQL:

```ini
shared_preload_libraries = 'pgraft'
```

Then, as a superuser, create the extension in the database you will use
to manage the cluster:

```sql
CREATE EXTENSION pgraft;
```

pgraft also needs its own configuration before it can form a cluster;
the [Quick Start](quick-start.md) shows a complete working setup.

## Next Steps

- [Set up your first cluster](quick-start.md)
- [Learn about configuration options](../user-guide/configuration.md)
- [Follow the complete tutorial](../user-guide/tutorial.md)

## Troubleshooting

### PostgreSQL Development Headers Not Found

Install the server development package for your PostgreSQL version
(`postgresql-server-dev-17` on Debian and Ubuntu, `postgresql17-devel`
on Rocky and RHEL), and make sure `PG_CONFIG` points at that version's
`pg_config`.

### Go Not Found or Too Old

```bash
go version  # Must report go1.23 or later
```

### json-c Not Found

Install `libjson-c-dev` (Debian/Ubuntu), `json-c-devel` (Rocky/RHEL) or
`json-c` (Homebrew), together with `pkg-config`.

### Permission Denied

`make install` writes to PostgreSQL's installation directories; run it
with `sudo` (or as the user that owns them).
