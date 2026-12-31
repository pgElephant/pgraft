# Build with: rpmbuild --define "pgmajorversion 18" -bb pgraft.spec
# (packaging/rpm/build.sh does this from a source tarball).
%{!?pgmajorversion:%global pgmajorversion 18}
%global pginstdir /usr/pgsql-%{pgmajorversion}
%global sname pgraft

# The Go library is linked with -s -w, so there is no debug information to
# split out.
%global debug_package %{nil}

Name:           %{sname}_%{pgmajorversion}
Version:        2.2
Release:        1%{?dist}
Summary:        Raft consensus for PostgreSQL %{pgmajorversion}
License:        MIT
URL:            https://github.com/pgElephant/pgraft
Source0:        https://github.com/pgElephant/pgraft/releases/download/v%{version}/%{sname}-%{version}.tar.gz

# The Go library needs Go 1.23 or later, from PATH: the go command that
# distributions ship is often older (packaging/README.md explains).
BuildRequires:  postgresql%{pgmajorversion}-devel
BuildRequires:  gcc
BuildRequires:  make
BuildRequires:  pkgconfig
BuildRequires:  json-c-devel

Requires:       postgresql%{pgmajorversion}-server

%description
pgraft runs the Raft consensus algorithm inside PostgreSQL, in a background
worker: leader election among a group of servers, a replicated log, and a
replicated key/value store that SQL functions read and write.

This package is built for PostgreSQL %{pgmajorversion}.  pgraft must be
listed in shared_preload_libraries.

%prep
%autosetup -n %{sname}-%{version}

%build
export GOFLAGS=-buildvcs=false
export GOCACHE=%{_builddir}/%{sname}-%{version}/.gocache
%make_build PG_CONFIG=%{pginstdir}/bin/pg_config with_llvm=no

%install
%make_install PG_CONFIG=%{pginstdir}/bin/pg_config with_llvm=no
install -d -m 700 %{buildroot}%{_sharedstatedir}/%{sname}

%files
%license LICENSE
%doc README.md CHANGELOG.md
%{pginstdir}/lib/pgraft.so
%{pginstdir}/lib/pgraft_go.so
%{pginstdir}/share/extension/pgraft.control
%{pginstdir}/share/extension/pgraft--*.sql
%dir %attr(700,postgres,postgres) %{_sharedstatedir}/%{sname}

%changelog
* Thu Dec 31 2026 pgElephant Team <team@pgelephant.com> - 2.2-1
- pgraft 2.2: a membership change whose caller has given up is not made
  later, and a forwarded proposal cannot stop a node from reading raft
  messages.  See CHANGELOG.md.

* Thu Dec 24 2026 pgElephant Team <team@pgelephant.com> - 2.1-1
- pgraft 2.1: the cluster token is no longer shown to database users or
  written to the server log, and many fixes to replication, membership and
  recovery.  See CHANGELOG.md.

* Fri Dec 18 2026 pgElephant Team <team@pgelephant.com> - 2.0-1
- pgraft 2.0: every SQL object moves into the pgraft schema, raft state is
  persisted completely and safely, and the key/value store travels in raft
  snapshots.  See CHANGELOG.md.

* Wed Oct 29 2025 pgElephant Team <team@pgelephant.com> - 1.0-1
- pgraft 1.0.
