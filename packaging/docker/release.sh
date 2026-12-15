#!/bin/sh
# Prints a file that a release has next to its archives (compose.yaml,
# update.sh, backup.sh) as it is for that release: with links to the docs of
# its tag, and in compose.yaml with its image.
# Usage: packaging/docker/release.sh OWNER/REPOSITORY TAG FILE
set -eu
version=${2#v}
image=ghcr.io/$(echo "$1" | tr "[:upper:]" "[:lower:]") # registries insist on it
file=$(dirname "$0")/../../$3
[ "$3" = compose.yaml ] || file=$(dirname "$0")/$3
out=$(sed -e "s|https://github.com/.*/blob/main/|https://github.com/$1/blob/$2/|" "$file")
want="https://github.com/$1/blob/$2/docs/guide/"
if [ "$3" = compose.yaml ]; then
	out=$(echo "$out" | sed -e "s|image: [^ ]*|image: $image:$version|")
	echo "$out" | grep -qF "image: $image:$version " || { echo "$3: there's no \"image: $image:$version\"" >&2; exit 1; }
fi
echo "$out" | grep -qF "$want" || { echo "$3: there's no \"$want\"" >&2; exit 1; }
echo "$out"
