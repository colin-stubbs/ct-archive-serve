# Quickstart: ct-archive-serve

## Environment variables

- `CT_ARCHIVE_PATH` (default: `/var/log/ct/archive`)
  - Top-level directory containing per-log archive folders.
- `CT_ARCHIVE_FOLDER_PATTERN` (default: `ct_*`)
  - Glob pattern (matched within `CT_ARCHIVE_PATH`) selecting folders to treat as individual log archives.
- `CT_ARCHIVE_BACKEND` (default: `local`)
  - `local` reads `CT_ARCHIVE_PATH`; `s3` reads parts from a bucket as `<prefix>/<folder>/NNN.zip` (spec `FR-014`), configured with:
    - `CT_ARCHIVE_S3_ENDPOINT` and `CT_ARCHIVE_S3_BUCKET` (required), `CT_ARCHIVE_S3_PREFIX`, `CT_ARCHIVE_S3_REGION`
    - `CT_ARCHIVE_S3_ACCESS_KEY_ID` and `CT_ARCHIVE_S3_SECRET_ACCESS_KEY`: credentials (anonymous without them; listing usually needs them)
    - `CT_ARCHIVE_S3_PATH_STYLE` (default `true`), `CT_ARCHIVE_S3_MAX_CONNS` (default `256`), `CT_ARCHIVE_S3_TIMEOUT` (default `10s`)
    - `CT_ARCHIVE_S3_MAX_RETRIES` (default `3`; `1` disables retries), `CT_ARCHIVE_S3_LIST_TIMEOUT` (default `5m`)
    - `CT_ARCHIVE_S3_LOG_PREFIX`: prepended to folder names to form `<log>`; pair it with `CT_ARCHIVE_FOLDER_PATTERN=*` for unprefixed folders
- `CT_LOGLISTV3_JSON_REFRESH_INTERVAL` (default: `10m`)
  - How often to regenerate `GET /logs.v3.json` from each discovered log’s `000.zip` → `log.v3.json`.
- `CT_ZIP_CACHE_MAX_OPEN` (default: `2048`)
  - Maximum number of simultaneously-open zip parts, each with its central directory index, across all logs (bounded cache for extreme-load performance).
- `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS` (default: `64`)
  - Maximum concurrent central directory loads (limits I/O storms on cold start).
- `CT_ENTRY_CACHE_MAX_BYTES` (default: `268435456`, 256 MiB; `0` disables)
  - In-memory cache of served entries: data tiles as their gzip-framed bytes, other entries decompressed.
- `CT_DATA_TILE_GZIP` (default: `true`)
  - Send Deflate-stored data tiles as `Content-Encoding: gzip` without inflating them (spec `NFR-004a`; the client's gzip decoder checks the CRC-32). `false` inflates and CRC-checks them and sends plain bytes.
- `CT_ARCHIVE_REFRESH_INTERVAL` (default: `5m`)
  - How frequently to refresh the archive folder/zip-part index (directory walk or bucket listing) (must not run on the request hot path).
- `CT_ZIP_INTEGRITY_FAIL_TTL` (default: `5m`)
  - How long to cache a zip part integrity failure before re-testing it. When a required zip part exists but fails basic zip integrity checks (often because a torrent download is still in progress), requests return HTTP `503` until the zip passes integrity checks.
- `CT_HTTP_READ_HEADER_TIMEOUT` (default: `5s`)
  - Maximum time to read request headers (slowloris protection).
- `CT_HTTP_IDLE_TIMEOUT` (default: `60s`)
  - Keep-alive idle timeout.
- `CT_HTTP_MAX_HEADER_BYTES` (default: `8192`)
  - Maximum size of request headers.
- `CT_HTTP_WRITE_TIMEOUT` (default: `0`)
  - Response write timeout (`0` = no explicit write timeout).
- `CT_HTTP_READ_TIMEOUT` (default: `0`)
  - Full-request read timeout (`0` = no explicit read timeout).
- `CT_HTTP_TRUSTED_SOURCES` (default: empty)
  - CSV list of trusted request source IPs and/or CIDR ranges (e.g., `127.0.0.1,10.0.0.0/8`).
  - When empty/unset, `X-Forwarded-Host` and `X-Forwarded-Proto` are logged but ignored for `/logs.v3.json` URL formation.

## Folder layout example

```text
/var/log/ct/archive/
├── ct_venafi_ctlog_gen2/
│   ├── 000.zip
│   ├── 001.zip
│   └── ...
└── ct_trustasia_log2024/
    ├── 000.zip
    ├── 001.zip
    └── ...
```

## Run

`ct-archive-serve` listens on TCP/8080 by default.

All runtime behavior is configured via environment variables; CLI flags are limited to help output and logging verbosity/debug (`-h/-v/-d`).

When serving from torrent-downloaded archives, zip parts may be present but incomplete. If a required zip part fails basic zip integrity checks, `ct-archive-serve` returns HTTP `503` (temporarily unavailable) and will re-test that zip part after `CT_ZIP_INTEGRITY_FAIL_TTL` (default `5m`).

`GET /logs.v3.json` URL formation derives `<publicBaseURL>` from the incoming request headers. `X-Forwarded-Host`/`X-Forwarded-Proto` are only honored when the request source IP matches `CT_HTTP_TRUSTED_SOURCES`; otherwise they are logged but ignored. In production, run `ct-archive-serve` behind a reverse proxy that performs TLS termination and rate limiting and forwards the appropriate `X-Forwarded-*` headers from a trusted source IP/CIDR.

```bash
CT_ARCHIVE_PATH=/var/log/ct/archive \
CT_ARCHIVE_FOLDER_PATTERN='ct_*' \
CT_LOGLISTV3_JSON_REFRESH_INTERVAL='10m' \
CT_ZIP_CACHE_MAX_OPEN='2048' \
CT_ARCHIVE_REFRESH_INTERVAL='5m' \
CT_ZIP_INTEGRITY_FAIL_TTL='5m' \
CT_HTTP_READ_HEADER_TIMEOUT='5s' \
CT_HTTP_IDLE_TIMEOUT='60s' \
CT_HTTP_MAX_HEADER_BYTES='8192' \
ct-archive-serve -v
```

## Example requests

- `GET /logs.v3.json`
- `GET /metrics`
- `GET /trustasia_log2024/checkpoint`
- `GET /trustasia_log2024/tile/0/000`
- `GET /trustasia_log2024/tile/data/000`
- `GET /trustasia_log2024/issuer/<sha256hex>`

