#!/bin/sh
# Fibre Recorder: packs compose.yaml and the data folder (settings, admin
# token, a snapshot of the database and the event log) into a dated archive
# in DESTINATION, and keeps the newest KEEP (14) there. Keep it next to
# compose.yaml and run it once a day as a scheduled task, as root. The
# recordings aren't in it.
# Usage: backup.sh DESTINATION [KEEP]
# Guide: https://github.com/ralph/fibre-recorder/blob/main/docs/guide/backup.md
set -eu
PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin:$PATH # scheduled tasks have hardly one
unset CDPATH
log() { echo "$(date '+%Y-%m-%d %H:%M:%S') backup: $*"; }
case $# in 1 | 2) ;; *) echo "usage: backup.sh DESTINATION [KEEP]" >&2; exit 2 ;; esac
keep=${2:-14}
case $keep in '' | *[!0-9]* | 0) echo "KEEP is a number, at least 1" >&2; exit 2 ;; esac
umask 077 # the archive has the admin token and the playlists' addresses
mkdir -p "$1"
dest=$(cd -P "$1" && pwd)
cd -P "$(dirname "$0")"
# Compose 2.20 or later, as DSM 7.4 has it (decision 36).
docker compose version >/dev/null 2>&1 || { log "needs Docker Compose 2.20 or later (\"docker compose\")"; exit 1; }

service=fibre-recorder
container=$(docker compose ps --all --quiet "$service")
if [ -z "$container" ]; then
	log "there's no Fibre Recorder in $(pwd)"
	exit 1
fi
data=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/config"}}{{.Source}}{{end}}{{end}}' "$container")
[ -n "$data" ] || { log "the container has no folder for /config"; exit 1; }
data=$(cd -P "$data" 2>/dev/null && pwd) || { log "can't find the data folder"; exit 1; }
case $dest/ in "$data"/*) log "DESTINATION can't be in the data folder"; exit 1 ;; esac

# The database and the event log may be in the middle of a change: a fresh
# snapshot of both in backups stands in for them, and it's the only one the
# archive needs. A stopped recorder, or a failed snapshot, leaves the newest
# daily one.
snapshot=
if [ "$(docker inspect --format '{{.State.Running}}' "$container")" = true ]; then
	snapshot=$(docker exec "$container" fibre-recorder backup) || log "no snapshot now, so the newest daily one"
	snapshot=${snapshot##*/}
fi
if [ -z "$snapshot" ]; then # the newest complete pair, else the newest database alone (from before the event log)
	for f in "$data"/backups/fibre-recorder-*.db; do
		[ -e "$f" ] && [ -e "${f%.db}.events" ] && snapshot=${f##*/}
	done
fi
if [ -z "$snapshot" ]; then
	for f in "$data"/backups/fibre-recorder-*.db; do
		[ -e "$f" ] && snapshot=${f##*/}
	done
fi
[ -n "$snapshot" ] || { log "there's no snapshot of the database, so no archive"; exit 1; }
set -- --exclude fibre-recorder.db --exclude fibre-recorder.db-wal --exclude fibre-recorder.db-shm \
	--exclude events --exclude fibre-recorder.sock
for f in "$data"/backups/*; do
	[ -e "$f" ] || continue # none at all
	case ${f##*/} in "$snapshot" | "${snapshot%.db}.events") ;; *) set -- "$@" --exclude "${f##*/}" ;; esac
done

name=fibre-recorder-$(date +%Y-%m-%d-%H%M%S).tar.gz
trap 'rm -f "$dest/.$name"' EXIT
status=0
tar -czf "$dest/.$name" "$@" compose.yaml -C "$(dirname "$data")" "$(basename "$data")" || status=$?
[ "$status" -le 1 ] || exit "$status" # 1: GNU tar saw a file change while it read it, which is fine
mv "$dest/.$name" "$dest/$name"
set -- "$dest"/fibre-recorder-[0-9]*.tar.gz # oldest first
for old; do
	[ $# -gt "$keep" ] || break
	rm -f "$old"
	shift
done
log "$dest/$name"
