#!/usr/bin/env bash
# Extended end-to-end tests (make test-extended):
#   1. start Garage, give it a one-node layout, a bucket and an access key
#   2. upload the sample archive part with the seed command
#   3. build and start two ct-archive-serve containers on the S3 backend
#      (gzip data tiles on, and CT_DATA_TILE_GZIP=false)
#   4. run the HTTP tests in this directory against both (go test -tags extended)
#   5. tear everything down, unless KEEP=1
#
# Needs docker (or podman with podman-compose) with compose, curl and Go.
# Environment: GARAGE_IMAGE, GARAGE_PORT, CT_EXTENDED_GZIP_PORT,
# CT_EXTENDED_NOGZIP_PORT, COMPOSE (default: "docker compose"), KEEP=1,
# BUILD=0 to use an existing ct-archive-serve:extended-test image instead of
# building it from the Dockerfile.
set -euo pipefail
cd "$(dirname "$0")"

COMPOSE="${COMPOSE:-docker compose}"
export GARAGE_PORT="${GARAGE_PORT:-3900}"
export CT_EXTENDED_GZIP_PORT="${CT_EXTENDED_GZIP_PORT:-18081}"
export CT_EXTENDED_NOGZIP_PORT="${CT_EXTENDED_NOGZIP_PORT:-18082}"

# Fixed test credentials for a throwaway server bound to 127.0.0.1; not secrets.
# Garage key IDs are GK followed by 24 hex digits.
export CT_ARCHIVE_S3_BUCKET=ct-archive-extended
export CT_ARCHIVE_S3_PREFIX=archive
export CT_ARCHIVE_S3_REGION=garage
export CT_ARCHIVE_S3_ACCESS_KEY_ID=GK0123456789abcdef01234567
export CT_ARCHIVE_S3_SECRET_ACCESS_KEY=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef

compose() { $COMPOSE -f compose.yml "$@"; }
garage() { compose exec -T -e RUST_LOG=warn garage /garage "$@"; }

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

echo "==> Starting Garage"
compose up -d garage
node=""
for _ in $(seq 1 120); do
	node="$(garage node id -q 2>/dev/null | cut -d@ -f1 || true)"
	[ -n "$node" ] && break
	sleep 0.5
done
[ -n "$node" ] || { echo "Garage did not start" >&2; exit 1; }
garage layout assign -z dc1 -c 1G "$node" >/dev/null
garage layout apply --version 1 >/dev/null
garage bucket create "$CT_ARCHIVE_S3_BUCKET" >/dev/null
garage key import --yes -n extended "$CT_ARCHIVE_S3_ACCESS_KEY_ID" "$CT_ARCHIVE_S3_SECRET_ACCESS_KEY" >/dev/null
garage bucket allow --read --write --owner "$CT_ARCHIVE_S3_BUCKET" --key "$CT_ARCHIVE_S3_ACCESS_KEY_ID" >/dev/null

echo "==> Uploading the sample archive"
for attempt in $(seq 1 20); do
	if CT_ARCHIVE_S3_ENDPOINT="http://127.0.0.1:$GARAGE_PORT" go run ./cmd/seed; then break; fi
	[ "$attempt" = 20 ] && exit 1
	sleep 1
done

echo "==> Starting ct-archive-serve (gzip on and off)"
if [ "${BUILD:-1}" = 0 ]; then
	compose up -d --no-build ct-archive-serve-gzip ct-archive-serve-nogzip
else
	compose up -d --build ct-archive-serve-gzip ct-archive-serve-nogzip
fi
wait_for "http://127.0.0.1:$CT_EXTENDED_GZIP_PORT/logs.v3.json" "ct-archive-serve-gzip"
wait_for "http://127.0.0.1:$CT_EXTENDED_NOGZIP_PORT/logs.v3.json" "ct-archive-serve-nogzip"

echo "==> Running extended tests"
CT_EXTENDED_GZIP_URL="http://127.0.0.1:$CT_EXTENDED_GZIP_PORT" \
	CT_EXTENDED_NOGZIP_URL="http://127.0.0.1:$CT_EXTENDED_NOGZIP_PORT" \
	go test -tags extended -count=1 -v ./...
