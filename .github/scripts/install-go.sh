#!/bin/bash
#
# Install the newest Go release of the minor version src/go.mod asks for, from
# go.dev, into /usr/local/go, with go and gofmt linked into /usr/local/bin.
#
# This is for jobs that run in a container, where actions/setup-go cannot be
# used.  Like anything else that adds to GITHUB_PATH there, it leaves later
# steps with a PATH that lacks the container's own directories, so they can
# no longer find a shell; hence the links.  Elsewhere, use actions/setup-go
# with go-version-file.
#
#   .github/scripts/install-go.sh [path/to/go.mod]     (default: src/go.mod)
#
set -euo pipefail

gomod=${1:-src/go.mod}
minor=$(awk '$1 == "go" { split($2, v, "."); print v[1] "." v[2]; exit }' "$gomod")
if [ -z "$minor" ]; then
    echo "no go directive in $gomod" >&2
    exit 1
fi

case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

# The release list is ordered newest first; take the first stable go1.N.x.
# (Read all of it: a reader that stops early, like head, would kill the
# writer with SIGPIPE, which pipefail turns into a failure.)
releases=$(curl -fsSL --retry 5 'https://go.dev/dl/?mode=json&include=all')
version=$(grep -o "\"version\": *\"go${minor}\.[0-9]*\"" <<< "$releases" |
    sed -n '1s/.*"go\(.*\)"/\1/p')
if [ -z "$version" ]; then
    echo "no Go release found for $minor" >&2
    exit 1
fi

echo "installing Go $version for $arch (src/go.mod asks for $minor)"
rm -rf /usr/local/go
archive=$(mktemp)
curl -fsSL --retry 5 -o "$archive" "https://go.dev/dl/go${version}.linux-${arch}.tar.gz"
tar -C /usr/local -xzf "$archive"
rm -f "$archive"

ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
go version
