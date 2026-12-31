# pgraft Makefile
# PostgreSQL extension using etcd-io/raft for distributed consensus

MODULE_big = pgraft
OBJS = src/pgraft.o src/pgraft_core.o src/pgraft_go.o src/pgraft_state.o src/pgraft_kv.o src/pgraft_kv_v1.o src/pgraft_kv_sql.o src/pgraft_sql.o src/pgraft_guc.o src/pgraft_util.o src/pgraft_apply.o src/pgraft_go_callbacks.o src/pgraft_json.o src/pgraft_stats.o src/pgraft_read.o src/pgraft_client.o src/pgraft_client_kv.o src/pgraft_watch.o src/pgraft_lease.o src/pgraft_version.o src/pgraft_long_keys.o src/pgraft_snapshot.o src/pgraft_auth.o src/pgraft_auth_sql.o

EXTENSION = pgraft
DATA = pgraft--4.0.sql pgraft--1.0--2.0.sql pgraft--2.0--2.1.sql \
	pgraft--2.1--2.2.sql pgraft--2.2--3.0.sql pgraft--3.0--4.0.sql
PGFILEDESC = "pgraft - PostgreSQL extension with etcd-io/raft integration"

# Regression tests, run with "make installcheck" against a server that has
# pgraft in shared_preload_libraries.  test/README.md has the details.
REGRESS = pgraft_objects pgraft_nulls pgraft_privileges pgraft_token pgraft_stats \
	pgraft_kv pgraft_kv_edge pgraft_long_keys pgraft_txn pgraft_watch pgraft_lease pgraft_limits pgraft_snapshot pgraft_auth \
	pgraft_status pgraft_membership \
	pgraft_views pgraft_settings pgraft_guc
REGRESS_OPTS = --inputdir=test --outputdir=test

# PostgreSQL configuration
# Use pg_config from PATH, can be overridden: make PG_CONFIG=/path/to/pg_config
PG_CONFIG ?= pg_config
USE_PGXS = 1
PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)

# Compiler flags
CFLAGS += -std=c99 -Wall -Wextra -Werror

# Override the default CFLAGS to ensure our include path is used
# Add include directory for both regular and bitcode compilation
override CFLAGS += -I./include
override CPPFLAGS += -I./include

# Define pkglibdir as a C macro so the code can use it
# Use CPPFLAGS to ensure it works for both gcc and bitcode compilation
override CPPFLAGS += -DPKGLIBDIR='"$(pkglibdir)"'

# Add json-c include path if available (must be after PGXS include)
ifneq ($(shell pkg-config --exists json-c && echo yes),)
    override CPPFLAGS += $(shell pkg-config --cflags json-c)
endif

# Extension-specific linker flags
# Add PostgreSQL lib directory dynamically
PG_LIB_DIR := $(shell $(PG_CONFIG) --libdir)
SHLIB_LINK += -lpthread -lm -ldl -L$(PG_LIB_DIR) -L./src
# Add json-c library if available
ifneq ($(shell pkg-config --exists json-c && echo yes),)
    SHLIB_LINK += $(shell pkg-config --libs json-c)
else
    SHLIB_LINK += -ljson-c
endif
# Add rpath for macOS (loader_path) and Linux ($ORIGIN)
ifeq ($(shell uname -s),Darwin)
    SHLIB_LINK += -Wl,-rpath,@loader_path
else
    SHLIB_LINK += -Wl,-rpath,'$$ORIGIN'
endif

# Platform detection
UNAME_S := $(shell uname -s)
UNAME_M := $(shell uname -m)

# Go Raft library (platform-specific extension and flags)
ifeq ($(UNAME_S),Darwin)
    GO_RAFT_LIB = src/pgraft_go.dylib
    GO_RAFT_EXT = dylib
    # macOS: Use proper install_name for dylib
    GO_LDFLAGS = '-w -s -extldflags "-install_name @rpath/pgraft_go.dylib"'
else ifeq ($(UNAME_S),Linux)
    GO_RAFT_LIB = src/pgraft_go.so
    GO_RAFT_EXT = so
    # Linux: Set soname for proper library loading
    GO_LDFLAGS = '-w -s -extldflags "-Wl,-soname,pgraft_go.so"'
else
    GO_RAFT_LIB = src/pgraft_go.so
    GO_RAFT_EXT = so
    GO_LDFLAGS = '-w -s'
endif

# Build Go Raft library with platform-specific flags.  -mod=readonly makes
# the build use src/go.mod and src/go.sum exactly as committed: it never
# rewrites them and fails instead of silently resolving new versions.  The
# modules themselves come from the Go module cache, or from GOPROXY when the
# cache is empty; for an offline build, run "cd src && go mod download"
# beforehand while network access is available.
#
# The Go files are named one by one, because the directory also holds the C
# sources, which cgo would otherwise compile into the library.
GO_SOURCES = $(filter-out %_test.go,$(sort $(wildcard src/*.go)))

# Without this tag gRPC brings in a tracing package, with an HTTP server and
# HTML templates of its own, which makes the library larger for nothing.
GO_TAGS ?= grpcnotrace

$(GO_RAFT_LIB): $(GO_SOURCES) src/go.mod src/go.sum include/pgraft_stats_go.h include/pgraft_client_go.h include/pgraft_lease_go.h
	cd src && CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fPIC" CGO_LDFLAGS="-shared -fPIC" \
		go build -mod=readonly -tags '$(GO_TAGS)' -buildmode=c-shared -trimpath -o pgraft_go.$(GO_RAFT_EXT) $(notdir $(GO_SOURCES))

# Dependencies
$(OBJS): $(GO_RAFT_LIB)

# Go libraries for the tests of rolling upgrades.  They have the current code
# but support, and announce, only earlier cluster versions (src/features.go):
# "previous" all but the latest, as the build before it was added did, and
# "oldest" only the first.  They are never installed; a test loads one with
# pgraft.go_library_path.
OLDER_GO_LIBS = test/older/previous/pgraft_go.$(GO_RAFT_EXT) \
	test/older/oldest/pgraft_go.$(GO_RAFT_EXT)

test/older/previous/%: TEST_LATEST_VERSION = -1
test/older/oldest/%: TEST_LATEST_VERSION = 1

$(OLDER_GO_LIBS): $(GO_RAFT_LIB)
	cd src && CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fPIC" CGO_LDFLAGS="-shared -fPIC" \
		go build -mod=readonly -buildmode=c-shared -trimpath \
		-ldflags "-X main.testLatestVersion=$(TEST_LATEST_VERSION)" \
		-o ../$@ $(notdir $(GO_SOURCES))

# TAP tests: clusters of servers that the tests in test/t start themselves,
# from the installed pgraft.  PGXS has a prove_installcheck, but only when
# PostgreSQL was built with --enable-tap-tests, so prove is run directly.
# They need Go, to build the libraries above.
#   PROVE_TESTS  the test files to run (default: all)
#   PROVE_FLAGS  flags for prove, for example "--timer -j 4"
#   GO           the go command that builds a client of etcd (default: go)
#   EXTRA_CONF   file appended to every postgresql.conf, to load pgraft from a
#                non-standard location
# PERL5LIB is passed on as it is.
TAP_DIR = $(CURDIR)/test/tmp_check

tapcheck: $(OLDER_GO_LIBS)
	rm -rf '$(TAP_DIR)'
	$(MKDIR_P) '$(TAP_DIR)/log'
	PATH="$(bindir):$$PATH" PG_REGRESS='$(top_builddir)/src/test/regress/pg_regress' \
		PGRAFT_OLDER_GO_LIBS='$(CURDIR)/test/older' \
		TESTDIR='$(CURDIR)/test' TESTDATADIR='$(TAP_DIR)' TESTLOGDIR='$(TAP_DIR)/log' \
		$(or $(PROVE),prove) -I '$(top_srcdir)/src/test/perl' -I '$(CURDIR)/test/perl' \
		$(PROVE_FLAGS) $(or $(PROVE_TESTS),test/t/*.pl)

# Clean target - ensure it exists
clean: clean-extra

clean-extra:
	rm -f src/*.o
	rm -f src/pgraft_go.dylib src/pgraft_go.so
	rm -f src/pgraft_go.h
	rm -rf test/tmp_check test/older

# Installation directory
DESTDIR ?= 

# Install targets
install: all install-go-lib

# PGXS must create the destination before this parallel install rule runs.
install-go-lib: $(GO_RAFT_LIB) | installdirs
	$(INSTALL_SHLIB) $(GO_RAFT_LIB) '$(DESTDIR)$(pkglibdir)/pgraft_go.$(GO_RAFT_EXT)'

# Development flags
ifeq ($(DEBUG),1)
    CFLAGS += -g -O0 -DDEBUG
else
    CFLAGS += -O2 -DNDEBUG
endif

# PGXS removes its own files, but the Go library is installed separately.
uninstall: uninstall-go-lib

uninstall-go-lib:
	$(RM) '$(DESTDIR)$(pkglibdir)/$(notdir $(GO_RAFT_LIB))'

.PHONY: tapcheck clean clean-extra install install-go-lib uninstall-go-lib
