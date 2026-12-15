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
container=$(compose ps --all --quiet "$service")
if [ -z "$container" ]; then
	log "there's no Fibre Recorder in $(pwd): start it once with \"docker compose up -d\""
	exit 1
fi
read -r running old image <<EOF2
$(docker inspect --format '{{.State.Running}} {{.Image}} {{.Config.Image}}' "$container")
EOF2
if [ "$running" != true ]; then
	log "it's stopped, so it stays as it is"
	exit 0
fi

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

wait=--wait
if compose up --help 2>/dev/null | grep -q -- --wait-timeout; then wait="--wait --wait-timeout 180"; fi
# shellcheck disable=SC2086 # two words, or one
if ! compose up --detach $wait "$service"; then
	log "the new version doesn't start properly. Its log:"
	compose logs --tail 50 "$service"
	if [ -n "$previous" ]; then
		log "so the old one comes back. If it doesn't start either, it may need the database from before: see Restoring in docs/guide/backup.md"
		docker tag "$previous" "$image"
		compose up --detach "$service"
	fi
	exit 1
fi
[ -z "$previous" ] || docker image rm "$previous" >/dev/null 2>&1 || true # and the old image, unless it has other names
log "updated: $(compose exec -T "$service" fibre-recorder version || echo "$image")"
