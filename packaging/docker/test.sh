#!/bin/sh
# Starts an image with compose.yaml as it is, except for the image, the user
# and the port, and checks what a new user would do.
# Usage: packaging/docker/test.sh IMAGE
set -eu
image=$1
root=$(cd "$(dirname "$0")/../.." && pwd)
dir=$(mktemp -d)
cd "$dir"
export COMPOSE_PROJECT_NAME=fibre-recorder-test
finish() {
	code=$?
	[ $code -eq 0 ] || docker compose logs || true
	docker compose down --timeout 5 >/dev/null 2>&1 || true
	rm -rf "$dir"
	exit $code
}
trap finish EXIT
fail() { echo "FAILED: $1" >&2; exit 1; }

cp "$root/compose.yaml" "$root/packaging/docker/backup.sh" .
cat >compose.override.yaml <<YAML
services:
  fibre-recorder:
    image: $image
    container_name: fibre-recorder-test
    user: "$(id -u):$(id -g)"
    environment:
      FIBRE_RECORDER_LISTEN: ":18080"
YAML
run() { docker compose exec -T fibre-recorder "$@"; }

mkdir config recordings
docker compose up --detach --wait --wait-timeout 90 # healthy, on another port
run fibre-recorder version
run fibre-recorder pair | grep -q '^Pairing code: [0-9]\{6\}$' || fail "pair"
run fibre-recorder backup | grep -q '^/config/backups/' || fail "backup"
run date +%Z | grep -q '^CES\?T$' || fail "time zone"
for f in fibre-recorder.toml fibre-recorder.db admin-token; do
	[ -f "config/$f" ] || fail "config/$f is missing"
done
docker compose logs | grep -q 'enter this pairing code' || fail "no pairing code in the log"
docker compose logs | grep -q 'level=\(WARN\|ERROR\)' && fail "there are warnings"
run fibre-recorder busy | grep -qx idle || fail "busy"
sh backup.sh archives >/dev/null || fail "backup.sh"
archive=$(ls archives/fibre-recorder-*.tar.gz)
tar -tzf "$archive" >list
for want in '^compose\.yaml$' '^config/admin-token$' '^config/backups/fibre-recorder-.*\.db$' '^config/backups/fibre-recorder-.*\.events$'; do
	grep -q "$want" list || { cat list; fail "the archive has no $want"; }
done
grep -qx config/fibre-recorder.db list && fail "the archive has the live database"
grep -q '^config/events/' list && fail "the archive has the live event log"
grep -q 'fibre-recorder\.sock' list && fail "the archive has the socket"
snapshot=$(grep '^config/backups/fibre-recorder-.*\.db$' list)

docker compose stop
code=$(docker inspect --format '{{.State.ExitCode}}' fibre-recorder-test)
[ "$code" = 0 ] || fail "exit code $code after a stop"
[ -e config/fibre-recorder.sock ] && fail "the socket stayed"
# Only what is in the archive: its pair, no live database or event log.
rm -rf config/backups config/events config/fibre-recorder.db*
tar -xzf "$archive" config/backups
docker compose run --rm -T fibre-recorder restore "${snapshot##*/}" | grep -q '^restored ' || fail "restore"
[ -d config/events ] || fail "restore made no event log"
docker compose up --detach --wait --wait-timeout 90 || fail "no start after a restore"
docker compose stop

# A folder that belongs to somebody else: the log says what to do.
if docker run --rm --user 4711:4711 "$image" serve >log 2>&1; then fail "it runs without a place to write"; fi
grep -q 'user 4711:4711' log || { cat log; fail "no hint about the user"; }
echo "ok"
