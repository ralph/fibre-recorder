#!/bin/sh
# Fibre Recorder: packs compose.yaml and the data folder (settings, admin
# token, database snapshots) into a dated archive in DESTINATION, and keeps
# the newest KEEP (14) there. Keep it next to compose.yaml and run it once a
# day as a scheduled task, as root. The recordings aren't in it.
# Usage: backup.sh DESTINATION [KEEP]
# Guide: https://github.com/OWNER/fibre-recorder/blob/main/docs/guide/backup.md
set -eu
PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin:$PATH # scheduled tasks have hardly one
log() { echo "$(date '+%Y-%m-%d %H:%M:%S') backup: $*"; }
[ $# -ge 1 ] && [ $# -le 2 ] || { echo "usage: backup.sh DESTINATION [KEEP]" >&2; exit 2; }
keep=${2:-14}
case $keep in '' | *[!0-9]* | 0) echo "KEEP is a number, at least 1" >&2; exit 2 ;; esac
umask 077 # the archive has the admin token and the playlists' addresses
mkdir -p "$1"
dest=$(cd "$1" && pwd)
cd "$(dirname "$0")"
if docker compose version >/dev/null 2>&1; then
	compose() { docker compose "$@"; }
elif docker-compose version 2>/dev/null | grep -q ' v\?[2-9]\.'; then
	compose() { docker-compose "$@"; }
else
	log "needs Docker Compose, version 2 or later"
	exit 1
fi

service=fibre-recorder
container=$(compose ps --all --quiet "$service")
if [ -z "$container" ]; then
	log "there's no Fibre Recorder in $(pwd)"
	exit 1
fi
data=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/config"}}{{.Source}}{{end}}{{end}}' "$container")
[ -d "$data" ] || { log "can't find the data folder (\"$data\")"; exit 1; }
case $dest/ in "$data"/*) log "DESTINATION can't be in the data folder"; exit 1 ;; esac

# The database itself may be in the middle of a change: a fresh snapshot
# in backups stands in for it. A stopped recorder has its daily ones.
if [ "$(docker inspect --format '{{.State.Running}}' "$container")" = true ]; then
	compose exec -T "$service" fibre-recorder backup >/dev/null
fi

name=fibre-recorder-$(date +%Y-%m-%d-%H%M%S).tar.gz
trap 'rm -f "$dest/.$name"' EXIT
tar -czf "$dest/.$name" --exclude fibre-recorder.db --exclude fibre-recorder.db-wal --exclude fibre-recorder.db-shm \
	-C "$(pwd)" compose.yaml -C "$(dirname "$data")" "$(basename "$data")"
mv "$dest/.$name" "$dest/$name"
set -- "$dest"/fibre-recorder-[0-9]*.tar.gz # oldest first
for old; do
	[ $# -gt "$keep" ] || break
	rm -f "$old"
	shift
done
log "$dest/$name"
