#!/bin/sh
# Writes the licenses of everything compiled into the binary besides our own
# code: Go's standard library and the modules the build uses. The archives and
# the image carry the result as THIRD_PARTY_NOTICES; CI checks that it's current:
#
#   packaging/notices.sh > THIRD_PARTY_NOTICES
set -eu
cd "$(dirname "$0")/.."

section() { # name, folder, [another folder]
	name=$1
	shift
	printf '================================================================================\n%s\n\n' "$name"
	found=false
	for kind in LICENSE LICENCE COPYING NOTICE PATENTS; do
		for dir in "$@"; do
			for f in "$dir/$kind"*; do
				[ -f "$f" ] || continue
				cat "$f"
				printf '\n'
				[ "$kind" = PATENTS ] || [ "$kind" = NOTICE ] || found=true
			done
		done
	done
	$found || { echo "no license file in $*" >&2; exit 1; }
}

echo "Fibre Recorder contains the following software. Its own license is in LICENSE."
echo
# Homebrew keeps Go's LICENSE one folder above GOROOT, the official download in it.
goroot=$(go env GOROOT)
if [ -f "$goroot/LICENSE" ]; then section "Go standard library" "$goroot"; else section "Go standard library" "$goroot/.." "$goroot"; fi
# Every module of the build for Linux and macOS, ours left out. The list doesn't
# depend on the machine: GOOS and GOARCH pick the files, as the release does.
# Into a file first: in a pipeline, set -e wouldn't see go list fail.
modules=$(mktemp)
trap 'rm -f "$modules"' EXIT
for os in linux darwin; do
	GOOS=$os GOARCH=amd64 CGO_ENABLED=0 go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}' ./cmd/fibre-recorder >>"$modules"
done
sort -u "$modules" | while read -r path version; do
	dir=$(go mod download -json "$path@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')
	section "$path $version" "$dir"
done
