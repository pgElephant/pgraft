#!/bin/bash
#
# Write the licenses and copyright notices of everything the Go library
# contains besides pgraft: the Go runtime and standard library, and the modules
# whose packages are linked in.  The Apache and BSD licenses ask for them to
# accompany a binary, so the packages install this list.
#
#   packaging/third-party-licenses.sh > THIRD-PARTY-LICENSES
#
# Needs the go command and the modules, as the build does, and the source
# directory it is in.
#
set -euo pipefail

cd "$(dirname "$0")/../src"
sources=()
for file in *.go; do
    if [[ $file != *_test.go ]]; then
        sources+=("$file")
    fi
done

modules=$(go list -mod=readonly -tags "${GO_TAGS:-grpcnotrace}" -deps \
    -f '{{with .Module}}{{if .Version}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' \
    "${sources[@]}" | sort -u)
if [ -z "$modules" ]; then
    echo "no module found" >&2
    exit 1
fi

show() {
    printf '\n%s\n%s\n\n' "$(printf '=%.0s' {1..78})" "$1"
    shift
    cat "$@"
}

echo "The library pgraft_go contains the following software."
# Homebrew has the license of Go beside the directory of GOROOT.
goroot=$(go env GOROOT)
go_license=$goroot/LICENSE
if [ ! -f "$go_license" ]; then
    go_license=$goroot/../LICENSE
fi
show "The Go runtime and standard library, $(go env GOVERSION)" "$go_license"
while read -r path version dir; do
    files=()
    for file in "$dir"/LICENSE* "$dir"/NOTICE*; do
        if [ -f "$file" ]; then
            files+=("$file")
        fi
    done
    # A module without a license must not go into a package unnoticed.
    if [ ! -f "$dir/LICENSE" ]; then
        echo "$path $version has no LICENSE" >&2
        exit 1
    fi
    show "$path $version" "${files[@]}"
done <<< "$modules"
