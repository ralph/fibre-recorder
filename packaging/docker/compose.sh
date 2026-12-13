#!/bin/sh
# Prints compose.yaml for a release: with its version, and the owner's name.
# Usage: packaging/docker/compose.sh OWNER/REPOSITORY TAG
set -eu
owner=${1%/*} version=${2#v}
out=$(sed -e "s|OWNER|$owner|g" -e "s|^\( *image: [^ ]*\):latest |\1:$version |" -e "s|/blob/main/|/blob/$2/|" "$(dirname "$0")/../../compose.yaml")
for line in "image: ghcr.io/$1:$version " "https://github.com/$1/blob/$2/docs/guide/docker.md"; do
	echo "$out" | grep -qF "$line" || { echo "compose.yaml: there's no \"$line\"" >&2; exit 1; }
done
echo "$out"
