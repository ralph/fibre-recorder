#!/bin/sh
# Fibre Recorder: installs a new image, but not while the recorder is busy;
# then it tries again next time. Keep it next to compose.yaml and run it once
# a day as a scheduled task, as root. Without a new image it changes nothing.
# Usage: update.sh [FOLDER WITH compose.yaml]
# Guide: https://github.com/OWNER/fibre-recorder/blob/main/docs/guide/docker.md#updates
set -eu
PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin:$PATH # scheduled tasks have hardly one
unset CDPATH
cd -P "${1:-$(dirname "$0")}"
log() { echo "$(date '+%Y-%m-%d %H:%M:%S') update: $*"; }
# From here to the first docker call, keep it the same as in backup.sh.
if docker compose version >/dev/null 2>&1; then
	compose() { docker compose "$@"; }
elif docker-compose version 2>/dev/null | grep -Eq ' v?[2-9]\.'; then
	compose() { docker-compose "$@"; }
else
	log "needs Docker Compose, version 2 or later"
	exit 1
fi

service=fibre-recorder
lock=/tmp/fibre-recorder-update.lock # gone after a restart, if a run was cut short
mkdir "$lock" 2>/dev/null || { log "another update is running"; exit 0; }
trap 'rmdir "$lock"' EXIT

# healthy waits up to three minutes for the container to be healthy. Not
# compose up --wait: older Composes (2.5 in early Container Managers) may
# wait for ever.
healthy() {
	i=0
	while [ "$i" -lt 90 ]; do
		case $(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$(compose ps --all --quiet "$service")" 2>/dev/null) in
		"running healthy" | "running ") return 0 ;; # "running ": without a health check
		"running unhealthy" | exited* | dead*) return 1 ;;
		esac
		i=$((i + 1))
		sleep 2
	done
	return 1
}

container=$(compose ps --all --quiet "$service")
if [ -z "$container" ]; then
	log "there's no Fibre Recorder in $(pwd): start it once with \"docker compose up -d\""
	exit 1
fi
read -r running old <<EOF2
$(docker inspect --format '{{.State.Running}} {{.Image}}' "$container")
EOF2
if [ "$running" != true ]; then
	log "it's stopped, so it stays as it is"
	exit 0
fi
image=$(compose config --images | head -n 1) # as compose.yaml has it now

# A name of its own keeps the running image, so it can come back.
previous=fibre-recorder:previous
docker tag "$old" "$previous" 2>/dev/null || previous= # it has no name any more
compose pull --quiet "$service"
if [ "$old" = "$(docker image inspect --format '{{.Id}}' "$image")" ]; then
	[ -z "$previous" ] || docker image rm "$previous" >/dev/null
	log "up to date"
	exit 0
fi
if ! busy=$(docker exec "$container" fibre-recorder busy); then
	log "can't tell whether it's busy, so it stays as it is"
	exit 1
fi
if [ "$busy" != idle ]; then
	log "busy, next time: $(echo "$busy" | tr '\n' ' ')"
	exit 0
fi
# The new version may change the database; the old one can't read it then.
if ! snapshot=$(docker exec "$container" fibre-recorder backup); then
	log "can't make a snapshot of the database, so it stays as it is"
	exit 1
fi
[ -n "$previous" ] || log "the running version has no image any more, so there's no way back but the snapshot"

if compose up --detach "$service" && healthy; then
	[ -z "$previous" ] || docker image rm "$previous" >/dev/null 2>&1 || true # and the old image, unless it has other names
	log "updated: $(compose exec -T "$service" fibre-recorder version || echo "$image")"
	exit 0
fi
log "the new version doesn't start properly. Its log:"
compose logs --tail 50 "$service"
if [ -n "$previous" ]; then
	docker tag "$previous" "$image"
	if compose up --detach "$service" && healthy; then
		log "the old version runs again"
		exit 1
	fi
fi
log "the old version doesn't run either. Restore the snapshot from before the update, $snapshot (in the data folder: backups/${snapshot##*/}), as in docs/guide/backup.md, Restoring"
exit 1
