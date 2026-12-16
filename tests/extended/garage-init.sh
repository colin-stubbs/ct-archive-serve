#!/bin/sh
# Configures the single-node Garage in compose-test.yml and uploads archive
# parts to it. Runs in the garage service's network namespace, so the garage
# CLI reaches its RPC port on 127.0.0.1 and the S3 API is on 127.0.0.1:3900.
# Safe to run again: existing layout, bucket and key are kept.
#
# Uploads every /archive/<folder>/NNN.zip as <prefix>/<folder>/NNN.zip.
set -eu

: "${CT_ARCHIVE_S3_BUCKET:?}" "${CT_ARCHIVE_S3_REGION:?}"
: "${CT_ARCHIVE_S3_ACCESS_KEY_ID:?}" "${CT_ARCHIVE_S3_SECRET_ACCESS_KEY:?}"
PREFIX="$(echo "${CT_ARCHIVE_S3_PREFIX:-}" | sed 's#^/*##; s#/*$##')"
[ -n "$PREFIX" ] && PREFIX="$PREFIX/"
S3="http://127.0.0.1:3900"
export RUST_LOG="${RUST_LOG:-warn}"

echo "garage-init: waiting for Garage"
node=""
i=0
while [ -z "$node" ]; do
	node="$(garage node id -q 2>/dev/null | cut -d@ -f1 || true)"
	i=$((i + 1))
	[ "$i" -gt 120 ] && { echo "garage-init: Garage did not answer" >&2; exit 1; }
	[ -z "$node" ] && sleep 0.5
done

if garage layout show 2>/dev/null | grep -q "$(echo "$node" | cut -c1-16)"; then
	echo "garage-init: layout already applied"
else
	garage layout assign -z dc1 -c 1G "$node" >/dev/null
	garage layout apply --version 1 >/dev/null
	echo "garage-init: applied a one-node layout"
fi

if garage bucket info "$CT_ARCHIVE_S3_BUCKET" >/dev/null 2>&1; then
	echo "garage-init: bucket $CT_ARCHIVE_S3_BUCKET exists"
else
	garage bucket create "$CT_ARCHIVE_S3_BUCKET" >/dev/null
	echo "garage-init: created bucket $CT_ARCHIVE_S3_BUCKET"
fi

if ! garage key info "$CT_ARCHIVE_S3_ACCESS_KEY_ID" >/dev/null 2>&1; then
	garage key import --yes -n ct-archive-serve "$CT_ARCHIVE_S3_ACCESS_KEY_ID" "$CT_ARCHIVE_S3_SECRET_ACCESS_KEY" >/dev/null
	echo "garage-init: imported key $CT_ARCHIVE_S3_ACCESS_KEY_ID"
fi
garage bucket allow --read --write --owner "$CT_ARCHIVE_S3_BUCKET" --key "$CT_ARCHIVE_S3_ACCESS_KEY_ID" >/dev/null

put() { # key, file
	i=0
	until curl -fsS -o /dev/null --aws-sigv4 "aws:amz:$CT_ARCHIVE_S3_REGION:s3" \
		--user "$CT_ARCHIVE_S3_ACCESS_KEY_ID:$CT_ARCHIVE_S3_SECRET_ACCESS_KEY" \
		-H "x-amz-content-sha256: UNSIGNED-PAYLOAD" \
		-T "$2" "$S3/$CT_ARCHIVE_S3_BUCKET/$1"; do
		i=$((i + 1))
		[ "$i" -gt 30 ] && { echo "garage-init: upload of $1 failed" >&2; exit 1; }
		sleep 1
	done
	echo "garage-init: uploaded s3://$CT_ARCHIVE_S3_BUCKET/$1"
}

found=0
for part in /archive/*/[0-9][0-9][0-9].zip; do
	[ -f "$part" ] || continue
	folder="$(basename "$(dirname "$part")")"
	put "$PREFIX$folder/$(basename "$part")" "$part"
	found=$((found + 1))
done
[ "$found" -gt 0 ] || { echo "garage-init: no /archive/<folder>/NNN.zip parts to upload" >&2; exit 1; }

# Objects the server's discovery must ignore, for the extended tests.
if [ "${GARAGE_INIT_DECOYS:-0}" = 1 ]; then
	tmp="$(mktemp)"
	echo "not a part" >"$tmp"
	put "${PREFIX}ct_extended_sample/README.txt" "$tmp"
	put "${PREFIX}not_a_log/000.zip" "$tmp"
	put "outside-prefix/ct_extended_sample/001.zip" "$tmp"
	rm -f "$tmp"
fi
echo "garage-init: done"
