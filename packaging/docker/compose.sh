#!/bin/sh
# Prints compose.yaml for a release: with its version, and the owner's name.
# Usage: packaging/docker/compose.sh OWNER/REPOSITORY TAG
set -eu
version=${2#v}
image=ghcr.io/$(echo "$1" | tr "[:upper:]" "[:lower:]") # registries insist on it
out=$(sed -e "s|image: [^ ]*|image: $image:$version|" -e "s|https://github.com/.*/blob/main/|https://github.com/$1/blob/$2/|" "$(dirname "$0")/../../compose.yaml")
for line in "image: $image:$version " "https://github.com/$1/blob/$2/docs/guide/docker.md"; do
	echo "$out" | grep -qF "$line" || { echo "compose.yaml: there's no \"$line\"" >&2; exit 1; }
done
echo "$out"
