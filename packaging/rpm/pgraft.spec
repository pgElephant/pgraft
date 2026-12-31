# Build with: rpmbuild --define "pgmajorversion 18" -bb pgraft.spec
# (packaging/rpm/build.sh does this from a source tarball).
%{!?pgmajorversion:%global pgmajorversion 18}
%global pginstdir /usr/pgsql-%{pgmajorversion}
%global sname pgraft

# The Go library is linked with -s -w, so there is no debug information to
# split out.
%global debug_package %{nil}

Name:           %{sname}_%{pgmajorversion}
Version:        4.0
Release:        1%{?dist}
Summary:        Raft consensus for PostgreSQL %{pgmajorversion}
# pgraft is under MIT; the Go library contains the modules in src/go.mod.
License:        MIT AND Apache-2.0 AND BSD-3-Clause
URL:            https://github.com/pgElephant/pgraft
Source0:        https://github.com/pgElephant/pgraft/releases/download/v%{version}/%{sname}-%{version}.tar.gz

# The Go library needs Go 1.26 or later, from PATH: the go command that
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
packaging/third-party-licenses.sh > THIRD-PARTY-LICENSES

%install
%make_install PG_CONFIG=%{pginstdir}/bin/pg_config with_llvm=no
install -d -m 700 %{buildroot}%{_sharedstatedir}/%{sname}

%files
%license LICENSE THIRD-PARTY-LICENSES
%doc README.md CHANGELOG.md
%{pginstdir}/lib/pgraft.so
%{pginstdir}/lib/pgraft_go.so
%{pginstdir}/share/extension/pgraft.control
%{pginstdir}/share/extension/pgraft--*.sql
%dir %attr(700,postgres,postgres) %{_sharedstatedir}/%{sname}

%changelog
* Thu Dec 31 2026 pgElephant Team <team@pgelephant.com> - 4.0-1
- pgraft 4.0, in development.

* Fri Dec 18 2026 pgElephant Team <team@pgelephant.com> - 3.0-1
- pgraft 3.0, in development.

* Fri Dec 18 2026 pgElephant Team <team@pgelephant.com> - 2.0-1
- pgraft 2.0: every SQL object moves into the pgraft schema, raft state is
  persisted completely and safely, and the key/value store travels in raft
  snapshots.  See CHANGELOG.md.

* Wed Oct 29 2025 pgElephant Team <team@pgelephant.com> - 1.0-1
- pgraft 1.0.
