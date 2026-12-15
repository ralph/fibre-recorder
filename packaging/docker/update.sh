#!/bin/sh
# Fibre Recorder: installs a new image, but not while the recorder is busy;
# then it tries again next time. Keep it next to compose.yaml and run it once
# a day as a scheduled task, as root. Without a new image it changes nothing.
# Usage: update.sh [FOLDER WITH compose.yaml]
# Guide: https://github.com/OWNER/fibre-recorder/blob/main/docs/guide/docker.md#updates
set -eu
PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin:$PATH # scheduled tasks have hardly one
cd "${1:-$(dirname "$0")}"
log() { echo "$(date '+%Y-%m-%d %H:%M:%S') update: $*"; }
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
	log "there's no Fibre Recorder in $(pwd): start it once with \"docker compose up -d\""
	exit 1
fi
if [ "$(docker inspect --format '{{.State.Running}}' "$container")" != true ]; then
	log "it's stopped, so it stays as it is"
	exit 0
fi

compose pull --quiet "$service"
old=$(docker inspect --format '{{.Image}}' "$container")
new=$(docker image inspect --format '{{.Id}}' "$(compose config --images | head -n 1)")
if [ "$old" = "$new" ]; then
	log "up to date"
	exit 0
fi
if ! busy=$(compose exec -T "$service" fibre-recorder busy); then
	log "can't tell whether it's busy, so it stays as it is"
	exit 1
fi
if [ "$busy" != idle ]; then
	log "busy, next time: $(echo "$busy" | paste -sd ';' -)"
	exit 0
fi

compose up --detach "$service"
container=$(compose ps --all --quiet "$service")
i=0
while :; do
	health=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$container")
	case $health in
	healthy) break ;;
	running) [ "$i" -lt 5 ] || break ;; # without a health check
	esac
	if [ "$i" -ge 180 ]; then
		log "the new version isn't healthy ($health). Its log:"
		compose logs --tail 50 "$service"
		exit 1
	fi
	i=$((i + 1))
	sleep 1
done
docker image rm "$old" >/dev/null 2>&1 || true # still tagged, or in use elsewhere
log "updated: $(compose exec -T "$service" fibre-recorder version)"
