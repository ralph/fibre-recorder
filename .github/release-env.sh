#!/bin/sh
# What the release's jobs call it, from the tag, each job anew (decision 40):
# IMAGE, STABLE, VERSION and NEWEST, into $GITHUB_ENV. Not job outputs: GitHub
# drops one that contains a secret's value, as a Docker Hub name may.
set -eu
case $GITHUB_REF_NAME in *-*) stable=false ;; *) stable=true ;; esac
# "latest" and the formula never go back to an older version, neither for a fix
# of one nor when its run is repeated. Needs all tags (fetch-depth: 0).
newest=false
[ "$(git tag --list 'v*' | grep -v -e - | sort -V | tail -1)" != "$GITHUB_REF_NAME" ] || newest=true
{
	echo "IMAGE=ghcr.io/$(echo "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')"
	echo "STABLE=$stable"
	echo "VERSION=${GITHUB_REF_NAME#v}"
	echo "NEWEST=$newest"
} >>"$GITHUB_ENV"
