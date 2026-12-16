#!/bin/sh
# Fibre Recorder: installs a new image, but not while the recorder is busy;
# then it tries again next time. Keep it next to compose.yaml and run it once
# a day as a scheduled task, as root. Without a new image it changes nothing.
# Usage: update.sh [FOLDER WITH compose.yaml]
# Guide: https://github.com/ralph/fibre-recorder/blob/main/docs/guide/docker.md#updates
set -eu
PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin:$PATH # scheduled tasks have hardly one
unset CDPATH
cd -P "${1:-$(dirname "$0")}"
log() { echo "$(date '+%Y-%m-%d %H:%M:%S') update: $*"; }
# Compose 2.20 or later, as DSM 7.4 has it (decision 36).
docker compose version >/dev/null 2>&1 || { log "needs Docker Compose 2.20 or later (\"docker compose\")"; exit 1; }

service=fibre-recorder
lock=/tmp/fibre-recorder-update.lock # gone after a restart, if a run was cut short
mkdir "$lock" 2>/dev/null || { log "another update is running"; exit 0; }
trap 'rmdir "$lock"' EXIT

# On a Synology, Container Manager sends an email for every stop it didn't make
# itself: "stopped unexpectedly". So it stops the recorder, through its own API,
# before Compose replaces it (decision 39): the service's container as it runs
# now, as a name may change; one that has exited needs no stop. dsm is the name
# of the one it stopped.
synowebapi=/usr/syno/bin/synowebapi
dsm_stop() {
	[ -x "$synowebapi" ] || return 0
	current=$(docker compose ps --quiet "$service")
	[ -n "$current" ] || return 0
	name=$(docker inspect --format '{{.Name}}' "$current")
	dsm=${name#/}
	dsm_follow
	dsm_call stop "$dsm" | grep -q '"success" *: *true' ||
		log "Container Manager didn't stop it; Compose does (an email may follow)"
}
# Once it's healthy again: Container Manager would take it for stopped on
# purpose and keep quiet about a crash (decision 39).
dsm_running() {
	[ -n "${dsm:-}" ] || return 0
	dsm_follow
	dsm_call start "$dsm" | grep -q '"success" *: *true' ||
		log "Container Manager may not report a crash: stop and start it there once"
}
# Container Manager keeps the container's id, and doesn't follow when Compose
# replaces it: it can't stop or start it then, nor see it crash. So its profile
# gets the id of the one that runs now. Without one, it makes one itself.
dsm_follow() {
	profile=/var/packages/ContainerManager/etc/$dsm.config
	[ -f "$profile" ] || return 0
	id=$(docker inspect --format '{{.Id}}' "$dsm" 2>/dev/null) && [ -n "$id" ] || return 0
	sed -i "s/\"id\" *: *\"[0-9a-f]*\"/\"id\":\"$id\"/" "$profile" 2>/dev/null || true
	grep -q "\"id\":\"$id\"" "$profile" ||
		log "can't tell Container Manager the new container: it can't stop or start it, nor see it crash"
}
dsm_call() {
	timeout 120 "$synowebapi" --exec api=SYNO.Docker.Container method="$1" version=1 name="\"$2\"" 2>&1
}

# healthy waits up to three minutes for the container to be healthy, and
# gives up at once when it isn't.
healthy() {
	i=0
	while [ "$i" -lt 90 ]; do
		case $(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$(docker compose ps --all --quiet "$service")" 2>/dev/null) in
		"running healthy" | "running ") return 0 ;; # "running ": without a health check
		"running unhealthy" | exited* | dead*) return 1 ;;
		esac
		i=$((i + 1))
		sleep 2
	done
	return 1
}

container=$(docker compose ps --all --quiet "$service")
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
image=$(docker compose config --images | head -n 1) # as compose.yaml has it now

# A name of its own keeps the running image, so it can come back.
previous=fibre-recorder:previous
docker tag "$old" "$previous" 2>/dev/null || previous= # it has no name any more
docker compose pull --quiet "$service"
if [ "$old" = "$(docker image inspect --format '{{.Id}}' "$image")" ]; then
	[ -z "$previous" ] || docker image rm "$previous" >/dev/null
	log "up to date: $(docker exec "$container" fibre-recorder version 2>/dev/null || echo "$image")"
	case ${image##*:} in
	latest) ;;
	*[!0-9]*) log "compose.yaml names this version, so it stays: for another, change it in image: there" ;;
	esac # a major version alone (:1) moves on too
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

dsm_stop
if docker compose up --detach "$service" && healthy; then
	[ -z "$previous" ] || docker image rm "$previous" >/dev/null 2>&1 || true # and the old image, unless it has other names
	log "updated: $(docker compose exec -T "$service" fibre-recorder version || echo "$image")"
	dsm_running
	exit 0
fi
log "the new version doesn't start properly. Its log:"
docker compose logs --tail 50 "$service" || true
# Stopped, but not replaced: Compose didn't get that far.
if docker start "$container" >/dev/null 2>&1 && healthy; then
	log "the old version runs again"
	dsm_running
	exit 1
fi
if [ -n "$previous" ]; then
	docker tag "$previous" "$image"
	dsm_stop
	if docker compose up --detach "$service" && healthy; then
		log "the old version runs again"
		dsm_running
		exit 1
	fi
fi
log "the old version doesn't run either. Restore the snapshot from before the update, $snapshot (in the data folder: backups/${snapshot##*/}), as in docs/guide/backup.md, Restoring"
exit 1
