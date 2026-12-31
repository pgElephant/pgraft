# Building from Source

This guide covers building pgraft from source for development and contributing.

## Prerequisites

Ensure you have all required dependencies:

- **PostgreSQL 15 – 18**: With development headers
- **Go 1.26+**: For Raft implementation
- **GCC or Clang**: C compiler
- **Make** and **pkg-config**: Build system
- **json-c**: Development files

See [Installation](../getting-started/installation.md) for system-specific installation instructions.

## Build Process

### 1. Clone Repository

```bash
git clone https://github.com/pgelephant/pgraft.git
cd pgraft
```

### 2. Build

```bash
make clean
make PG_CONFIG=/path/to/pg_config
```

The build process:

1. **Builds the Go library** (`src/*.go`) into `src/pgraft_go.so`
   (`src/pgraft_go.dylib` on macOS), with `-mod=readonly` so that
   `src/go.mod` and `src/go.sum` are used exactly as committed
2. **Compiles the C sources** (`src/*.c`) to object files
3. **Links** them into `pgraft.so` (`pgraft.dylib` on macOS)

### 3. Install

```bash
sudo make install PG_CONFIG=/path/to/pg_config
```

This installs `pgraft.so` and `pgraft_go.so` into
`pg_config --pkglibdir`, and `pgraft.control` with the SQL scripts
listed in the Makefile's `DATA` (`pgraft--4.0.sql` and the upgrade
scripts `pgraft--1.0--2.0.sql`, `pgraft--2.0--2.1.sql`,
`pgraft--2.1--2.2.sql`, `pgraft--2.2--3.0.sql` and
`pgraft--3.0--4.0.sql`) into `$(pg_config --sharedir)/extension`.
Do not copy the files by hand.

## Build Targets

### Clean Build

```bash
make clean
make
```

### Install After Build

```bash
make install
```

### Build with Debugging

```bash
make clean
make DEBUG=1 PG_CONFIG=/path/to/pg_config
```

This adds `-g -O0 -DDEBUG` to the C compiler flags.

## Verifying Build

### Check for Errors

```bash
# Should have no errors
make 2>&1 | grep -i error

# Should have no warnings
make 2>&1 | grep -i warning
```

### Check Binary

```bash
# macOS
otool -L pgraft.dylib

# Linux
ldd pgraft.so

# Should show dependencies on libpq, PostgreSQL, etc.
```

### Test Extension

Start a server with `shared_preload_libraries = 'pgraft'` (and the
`pgraft.*` settings from the [Quick Start](../getting-started/quick-start.md)),
then:

```bash
psql -c "CREATE EXTENSION pgraft;"
psql -c "SELECT pgraft.get_version();"
```

## Development Workflow

### Edit-Compile-Test Cycle

```bash
# 1. Edit source files
vim src/pgraft_core.c

# 2. Rebuild
make clean && make

# 3. Reinstall
sudo make install

# 4. Restart PostgreSQL (the libraries are loaded at server start)
pg_ctl restart -D /path/to/data

# 5. Test
psql -c "SELECT pgraft.get_worker_state();"
```

### Incremental Builds

For faster development, you can rebuild only changed files:

`make` rebuilds only what changed. The Go library is rebuilt when
a Go file, `src/go.mod` or `src/go.sum` changes, and every C
object depends on it, so a Go change also recompiles the C sources.

## Code Organization

### C Source Files (`src/`)

| File | Purpose |
|------|---------|
| `pgraft.c` | Main extension entry point, background worker |
| `pgraft_core.c` | Core Raft interface to Go layer |
| `pgraft_sql.c` | SQL function implementations |
| `pgraft_guc.c` | GUC (configuration) parameters |
| `pgraft_state.c` | State management, shared memory |
| `pgraft_kv.c` | Key-value store implementation |
| `pgraft_kv_sql.c` | KV SQL interface |
| `pgraft_version.c` | The cluster version in the store, and the check that this build supports it |
| `pgraft_lease.c` | Lease SQL functions, and requests to the Go layer |
| `pgraft_util.c` | Utility functions |
| `pgraft_go.c` | CGO wrapper for Go library |
| `pgraft_client.c` | Serves requests from the client port in the worker |
| `pgraft_auth.c`, `pgraft_auth_sql.c` | Client users and roles in the store, and their SQL functions |
| `pgraft_client_kv.c` | Key/value requests of the client port, and the outcome of its writes |

### Header Files (`include/`)

| File | Purpose |
|------|---------|
| `pgraft_core.h` | Core function declarations |
| `pgraft_go.h` | Go library interface |
| `pgraft_guc.h` | GUC declarations |
| `pgraft_sql.h` | SQL function declarations |
| `pgraft_state.h` | State structures |
| `pgraft_kv.h` | KV store declarations |

### Go Implementation

- `src/pgraft_go.go` - Raft and the peer transport
- `src/lease.go` - Time to live of the leases on the leader
- `src/lease_export.go` - Connects it to raft and the worker
- `src/client_config.go` - Settings, TLS and authentication of the client port
- `src/client_server.go` - HTTP server: endpoints, limits, streams, shutdown
- `src/client_grpc.go` - gRPC server: connections, authentication, limits,
  shutdown
- `src/client_grpc_etcd.go` - The calls of the etcd API over gRPC
- `src/client_queue.go` - Queue from HTTP requests to the background worker
- `src/client_export.go` - Functions the worker calls to run the client port
- `src/client_etcd.go` - Endpoints of the etcd API for keys, members and status
- `src/client_lease.go`, `src/client_watch.go` - Those for leases and watches
- `src/client_message.go` - Reads, checks and builds the JSON messages
- `src/client_access.go` - What a client may do
- `src/client_auth_store.go` - Users and roles of the store, and passwords
- `src/client_auth.go`, `src/client_auth_etcd.go` - Managing them, and the
  endpoints for it
- `src/client_worker.go` - Binary form of what goes to and from the worker
- `src/client_write.go` - Proposes writes and waits for their outcome
- `src/client_peer.go` - Forwards writes to the leader, and learns the
  other members' client URLs

`src/features.go` has the cluster versions: what each one adds, which of them
this build supports, and when the leader raises the version. A new kind of raft
entry, a new message between members or anything new in a snapshot needs a new
version at the end of that list. Whatever writes the entry checks
`membersLacking()` first, in SQL functions `pgraft_version_require()`, and
whatever sends the message `memberSupports()`.

Goroutines run on threads PostgreSQL does not know and must not call any
PostgreSQL function. Code that serves HTTP therefore does not import
`"C"`: what needs the key/value store is put in the queue with
`workerQueue.do()`, and the worker serves it on its own thread, in
`src/pgraft_client.c`. A pipe that the worker waits on together with its
latch wakes it. The JSON API and gRPC share the functions that do the work;
each has only the conversion of its messages. To add a gRPC call, add a method to
the service in `client_grpc_etcd.go`, whose embedded `Unimplemented...Server`
answers for those that are missing, and a line in `grpcMethods` if it can be
called without authentication or before the member has caught up. To add an endpoint, add a route in `clientRoutes()`, and,
if it needs the store, a `PGRAFT_CLIENT_REQ_*` constant and a handler in
`pgraft_client.c`. `go test` fails if an HTTP file imports `"C"` or if
the Go layer calls a C function that is not one of the `*_from_go`
callbacks, or one that uses `elog`, `palloc`, locks or the like.

## Coding Standards

pgraft follows **PostgreSQL C coding standards**:

### C89/C90 Compliance

```c
/* Correct: Variables at function start */
void my_function(void)
{
    int result;
    char *message;
    
    result = 0;
    message = "Hello";
    /* ... function code ... */
}

/* Wrong: Variables declared in middle */
void bad_function(void)
{
    int result = 0;
    /* some code */
    char *message = "Hello";  /* NOT at start */
}
```

### Comments

```c
/* Correct: C-style comments */
/* This is a proper comment */

// Wrong: C++ style comments
// This is not allowed
```

### Indentation

- **Tabs only** (not spaces)
- Tab width: 4 spaces
- Opening brace on same line:

```c
/* Correct */
if (condition)
{
    /* code */
}

/* Wrong */
if (condition) {
    /* code */
}
```

## Testing

See [Testing](testing.md).

### Manual Testing

```sql
-- On a server started with shared_preload_libraries = 'pgraft'
-- and the pgraft.* settings from the Quick Start
SELECT pgraft.get_worker_state();
SELECT pgraft.is_leader();
SELECT * FROM pgraft.get_nodes();
SELECT * FROM pgraft.get_cluster_status();
```

## Debugging

### Enable Debug Output

```sql
ALTER SYSTEM SET pgraft.log_level = 'debug';
SELECT pg_reload_conf();
```

### Check Logs

```bash
tail -f $PGDATA/log/postgresql-*.log | grep pgraft
```

### Use GDB

```bash
# Start PostgreSQL with gdb
gdb --args postgres -D /path/to/data

# Set breakpoints
(gdb) break pgraft_init
(gdb) run

# When breakpoint hit
(gdb) backtrace
(gdb) print variable_name
```

### Common Debug Points

```c
/* Add logging in C code */
elog(LOG, "pgraft: Debug point reached, value=%d", value);

/* Add error logging */
elog(ERROR, "pgraft: Error occurred: %s", error_message);
```

## Contributing

See [Contributing](contributing.md) for guidelines on:
- Code style
- Pull request process
- Testing requirements
- Documentation

## Performance Profiling

### CPU Profiling

```bash
# Use perf on Linux
perf record -g postgres
perf report

# Use Instruments on macOS
instruments -t "Time Profiler" postgres
```

### Memory Profiling

```bash
# Valgrind
valgrind --leak-check=full postgres -D /path/to/data

# macOS Instruments
instruments -t "Leaks" postgres
```

## Troubleshooting Build Issues

### PostgreSQL Headers Not Found

```bash
# Set PG_CONFIG explicitly
export PG_CONFIG=/usr/local/pgsql/bin/pg_config
make clean && make
```

### Go Build Fails

```bash
# Ensure Go modules are downloaded
cd src
go mod download
```

The build uses `-mod=readonly` and fails rather than change `go.mod` or
`go.sum`. If you changed the Go imports, run `go mod tidy` in `src/`
yourself and commit the result.

### Go Dependencies

`src/go.mod` names the modules that go into the library. gRPC takes two:

| Module | For |
|---|---|
| `go.etcd.io/etcd/api/v3` | the messages and services of etcd |
| `google.golang.org/grpc` | the gRPC server |

They bring in others from `golang.org/x`, `google.golang.org/genproto` and
`google.golang.org/protobuf`. All are under the Apache License 2.0 or the BSD
3-clause license; `packaging/third-party-licenses.sh` lists them with their
license texts. etcd's client is a dependency of the test program in
`test/etcd/client` only, which is a module of its own.

Go 1.26.0 is the oldest version that the current releases of these modules
build with; earlier ones have known vulnerabilities. The `toolchain` line of
`src/go.mod` names a later patch release, because the Go library also contains
Go's own HTTP server. An older `go` command fetches that release by itself,
unless `GOTOOLCHAIN=local` is set. To check what is linked in:

```bash
cd src
go run golang.org/x/vuln/cmd/govulncheck@latest ./*.go
```

The size of `pgraft_go.dylib`, built by `make` with Go 1.27.1 on macOS arm64:

| | Bytes |
|---|---|
| before gRPC | 12,573,506 |
| with gRPC | 14,104,802 |
| with gRPC, without the tag `grpcnotrace` | 17,540,434 |

`GO_TAGS` in the Makefile holds the build tags. `grpcnotrace` leaves out
gRPC's tracing pages, which pgraft does not serve.

### Link Errors

```bash
# Check library paths
export DYLD_LIBRARY_PATH=/usr/local/pgsql/lib  # macOS
export LD_LIBRARY_PATH=/usr/local/pgsql/lib    # Linux
```

## Build System Details

The `Makefile` uses PostgreSQL's PGXS build system:

```makefile
PG_CONFIG ?= pg_config
PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)
```

This automatically handles:
- Finding PostgreSQL headers
- Setting correct compiler flags
- Linking with PostgreSQL libraries
- Installing to correct directories

