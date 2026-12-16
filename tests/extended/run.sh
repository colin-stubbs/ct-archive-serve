#!/usr/bin/env bash
# Extended end-to-end tests (make test-extended), on the compose-test.yml
# stack plus tests/extended/compose.yml:
#   1. Garage S3 server; garage-init gives it a layout, bucket and key and
#      uploads the sample archive part (tests/extended/sample-archive) and a
#      few objects discovery must ignore
#   2. two ct-archive-serve containers on the S3 backend, gzip data tiles on
#      (ct-archive-serve) and off (ct-archive-serve-nogzip)
#   3. the HTTP tests in this directory against both (go test -tags extended)
#   4. tear down, unless KEEP=1
#
# Needs docker (or podman) with compose, curl and Go.
# Environment: GARAGE_IMAGE, GARAGE_PORT, CT_TEST_PORT (default 18081),
# CT_EXTENDED_NOGZIP_PORT (default 18082), COMPOSE (default "docker compose"),
# KEEP=1, BUILD=0 to use an existing ct-archive-serve:test image instead of
# building it from the Dockerfile.
set -euo pipefail
cd "$(dirname "$0")"
ROOT="$(cd ../.. && pwd)"

COMPOSE="${COMPOSE:-docker compose}"
export GARAGE_PORT="${GARAGE_PORT:-3900}"
export CT_TEST_PORT="${CT_TEST_PORT:-18081}"
export CT_EXTENDED_NOGZIP_PORT="${CT_EXTENDED_NOGZIP_PORT:-18082}"
export GARAGE_INIT_DECOYS=1
unset CT_TEST_ARCHIVE_DIR CT_DATA_TILE_GZIP # the tests expect the sample part, gzip on

compose() { $COMPOSE -f "$ROOT/compose-test.yml" -f "$ROOT/tests/extended/compose.yml" "$@"; }

cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		compose logs --no-color --tail=100 >&2 || true
	fi
	if [ "${KEEP:-0}" != 1 ]; then
		compose down -v --remove-orphans >/dev/null 2>&1 || true
	fi
	exit "$status"
}
trap cleanup EXIT

wait_for() { # url, what
	for _ in $(seq 1 120); do
		if curl -fsS -o /dev/null "$1" 2>/dev/null; then return 0; fi
		sleep 0.5
	done
	echo "timed out waiting for $2 ($1)" >&2
	return 1
}

echo "==> Building images"
if [ "${BUILD:-1}" = 0 ]; then
	compose build garage-init
else
	compose build
fi

echo "==> Starting Garage, uploading the sample archive, starting ct-archive-serve"
compose up -d --no-build
wait_for "http://127.0.0.1:$CT_TEST_PORT/logs.v3.json" "ct-archive-serve"
wait_for "http://127.0.0.1:$CT_EXTENDED_NOGZIP_PORT/logs.v3.json" "ct-archive-serve-nogzip"
compose logs --no-color garage-init

echo "==> Running extended tests"
CT_EXTENDED_GZIP_URL="http://127.0.0.1:$CT_TEST_PORT" \
	CT_EXTENDED_NOGZIP_URL="http://127.0.0.1:$CT_EXTENDED_NOGZIP_PORT" \
	go test -tags extended -count=1 -v ./...
