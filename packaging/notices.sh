#!/bin/sh
# Writes the licenses of everything compiled into the binary besides our own
# code: Go's standard library and the modules the build uses. The archives and
# the image carry the result as THIRD_PARTY_NOTICES; CI checks that it's current:
#
#   packaging/notices.sh > THIRD_PARTY_NOTICES
set -eu
cd "$(dirname "$0")/.."

section() { # name, folder
	printf '================================================================================\n%s\n\n' "$1"
	found=false
	for f in "$2"/LICENSE* "$2"/LICENCE* "$2"/COPYING* "$2"/NOTICE* "$2"/PATENTS*; do
		[ -f "$f" ] || continue
		cat "$f"
		printf '\n'
		found=true
	done
	$found || { echo "no license file in $2" >&2; exit 1; }
}

echo "Fibre Recorder contains the following software. Its own license is in LICENSE."
echo
section "Go standard library" "$(go env GOROOT)"
# Every module of the build for Linux and macOS, ours left out. The list doesn't
# depend on the machine: GOOS and GOARCH pick the files, as the release does.
for os in linux darwin; do
	GOOS=$os GOARCH=amd64 CGO_ENABLED=0 go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}' ./cmd/fibre-recorder
done | sort -u | while read -r path version; do
	section "$path $version" "$(go mod download -json "$path@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')"
done
