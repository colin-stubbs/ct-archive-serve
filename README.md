# ct-archive-serve

> **Serve Certificate Transparency log archives directly from zip files—no extraction required.**

`ct-archive-serve` is an HTTP server that provides seamless access to Certificate Transparency (CT) log archives stored in the **Static-CT (tiled)** format. It serves data directly from zip archive parts produced by [`photocamera-archiver`](https://github.com/geomys/ct-archive), eliminating the need to extract or duplicate the very large datasets involved.

**Perfect for**: CT log archives distributed via torrents from the [ct-archive](https://github.com/geomys/ct-archive) repository's [torrents.rss](https://github.com/geomys/ct-archive/blob/main/torrents.rss) feed.

**NOTE**: At present a full download of all available archives requires approximately 10-12TB+ of storage **before** extraction of any content from the zip files representing each archive. Simultaneous storage of torrent data and extracted CT log archive data will require 25TB or more of storage space. `ct-archive-serve` allows you to avoid storing anything more than the zip files themselves.

## Table of Contents

- [Quick Start](#quick-start)
- [Features](#features)
- [Installation & Running](#installation--running)
  - [Docker](#docker)
  - [Docker Compose / Podman Compose](#docker-compose--podman-compose)
  - [Trying the S3 backend](#trying-the-s3-backend)
  - [Systemd Quadlets](#systemd-quadlets)
- [Configuration](#configuration)
  - [Environment Variables](#environment-variables)
  - [S3 Backend](#s3-backend)
  - [CLI Flags](#cli-flags)
  - [Logging](#logging)
- [Running behind a reverse proxy](#running-behind-a-reverse-proxy)
- [API Reference](#api-reference)
  - [Compression: zip, Deflate and gzip](#compression-zip-deflate-and-gzip)
- [Usage Examples](#usage-examples)
- [Development](#development)
- [Security](#security)
- [License](#license)

## Quick Start

Get `ct-archive-serve` running in 30 seconds:

```bash
docker run --rm -p 8080:8080 \
  -v "$(pwd)/archive:/var/log/ct/archive:ro" \
  -e CT_ARCHIVE_PATH=/var/log/ct/archive \
  ghcr.io/colin-stubbs/ct-archive-serve:latest
```

Then access:
- **Log list**: `http://localhost:8080/logs.v3.json`
- **Metrics**: `http://localhost:8080/metrics`

The server automatically discovers CT log archives in folders matching the pattern `ct_*` containing `000.zip`, `001.zip`, etc.

## Features

### Core Capabilities

- **Static-CT Asset Serving**: Serves checkpoint, tiles, issuers, and other Static-CT assets for each archived log under `/<log>/...`
- **Auto-Discovery**: Generates and serves a discovery log list at `GET /logs.v3.json` (compatible with common log list v3 consumers)
- **Observability**: Exposes Prometheus metrics at `GET /metrics` (low-cardinality by design)
- **Torrent Integration**: Includes qBittorrent configuration to automate download of CT archive torrents

### Key Benefits

- **Storage Efficiency**: Avoid copying and unzipping massive datasets (currently 10TB+), more than halving your storage requirements. Serve directly from where torrent downloads land.
- **Compatibility**: Provides a standard HTTP interface for existing CT log monitoring clients without code changes.
- **Frictionless Seeding**: Encourages contributors to remain on the torrent network as seeds by eliminating the need to maintain a separate, extracted copy of the archive data.

### Behavior Notes

- **Incomplete Downloads**: If a zip part exists but fails basic zip integrity checks (common while a torrent download is in progress), `ct-archive-serve` returns HTTP `503` for requests requiring that zip part. Failed zip parts are re-tried after `CT_ZIP_INTEGRITY_FAIL_TTL` (default `5m`).
- **Refresh Failures**: If `/logs.v3.json` refresh fails (e.g., due to unreadable `000.zip` or invalid `log.v3.json`), `ct-archive-serve` returns HTTP `503` for `GET /logs.v3.json` until the next successful refresh.

## Installation & Running

### Docker

Ensure your archive is available on the host (e.g., `./archive/ct_example_log/000.zip`), then run:

```bash
docker run --rm -p 8080:8080 \
  -v "$(pwd)/archive:/var/log/ct/archive:ro" \
  -e CT_ARCHIVE_PATH=/var/log/ct/archive \
  ghcr.io/colin-stubbs/ct-archive-serve:latest
```

To expose on host TCP/80:

```bash
docker run --rm -p 80:8080 \
  -v "$(pwd)/archive:/var/log/ct/archive:ro" \
  -e CT_ARCHIVE_PATH=/var/log/ct/archive \
  ghcr.io/colin-stubbs/ct-archive-serve:latest
```

### Image tags

Images are built by `.github/workflows/image.yml` and pushed to `ghcr.io/colin-stubbs/ct-archive-serve`:

| Tag | Built from |
|-----|------------|
| `1.2.3` and `v1.2.3` | release tag `v1.2.3`; never moves to another build of different code |
| `1.2` | the newest `1.2.x` release |
| `1` | the newest `1.x.y` release |
| `latest` | `main` (latest release-ready code) |
| `test` | `dev` (latest development code, for testing before it reaches `main`) |
| `sha-<full commit sha>` | every pushed commit on `main` or `dev`, and release tags |

Pin a release tag (`1.2.3`), or `1.2`/`1` to follow bug-fix or minor releases, rather than `latest`, which follows `main`. Pre-releases (`v1.3.0-rc.1`) get only their own tag. `ct-archive-serve -version`, the startup log line and the `ct_archive_serve_build_info` metric report the version an image was built as (the release tag, or `<branch>-<commit>` for branch builds), and so does the `org.opencontainers.image.version` label.

Docker and Podman only fetch a tag when it is missing locally, so a tag you pulled earlier is not updated when a newer build is pushed. Pull it again before testing:

```bash
docker pull ghcr.io/colin-stubbs/ct-archive-serve:test
# or, with compose:
IMAGE_TAG=test docker compose pull && IMAGE_TAG=test docker compose up -d
```

To check which commit a local image was built from (compare it with `git rev-parse origin/dev`):

```bash
docker image inspect ghcr.io/colin-stubbs/ct-archive-serve:test \
  --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}'
```

`compose.yml` also has a `build:` section, so `docker compose build` (or `up --build`) builds from your working tree and tags the result with the same `ghcr.io/...` name, hiding the registry image until you pull again.

### Docker Compose / Podman Compose

This repository includes three compose files:

- **`compose.yml`**: Quick-start example for `ct-archive-serve` standalone
- **`compose-test.yml`**: Manual test of the S3 backend: a throwaway [Garage](https://garagehq.deuxfleurs.fr/) S3 server, an init container that uploads archive parts to it, and `ct-archive-serve` with `CT_ARCHIVE_BACKEND=s3` on `http://127.0.0.1:8080` (see [Trying the S3 backend](#trying-the-s3-backend))
- **`compose-all.yml`**: Full stack including:
  1. `ct-archive-serve` (HTTP server)
  2. `qBittorrent` (server only, no X) to download CT archives
  3. `Prometheus` to collect and monitor `ct-archive-serve` metrics

**Docker Compose:**

```bash
# Standalone
docker compose up

# Full stack
docker compose -f ./compose-all.yml up

# Either file, with the dev build (see Image tags)
IMAGE_TAG=test docker compose -f ./compose-all.yml pull
IMAGE_TAG=test docker compose -f ./compose-all.yml up
```

Both files use `ghcr.io/colin-stubbs/ct-archive-serve:${IMAGE_TAG:-latest}`.

**Podman Compose:**

```bash
# Standalone
podman compose up

# Full stack
podman compose -f ./compose-all.yml up
```

**Access Points:**

- `ct-archive-serve`: `http://localhost:8080/logs.v3.json` and `http://localhost:8080/metrics`
- Prometheus UI: `http://localhost:9090` (if Prometheus service is enabled, e.g., `compose-all.yml`)
- qBittorrent UI: `http://localhost:8081` (if qBittorrent service is enabled, e.g., `compose-all.yml`)

The `compose-all.yml` includes an optional Prometheus service that automatically scrapes metrics from `ct-archive-serve`. The Prometheus configuration is located in `prometheus/prometheus.yml` and is automatically loaded when the Prometheus container starts.

### Trying the S3 backend

`compose-test.yml` runs `ct-archive-serve` against a local Garage S3 server, with signed requests and a key-prefixed bucket, as an example and for manual testing:

```bash
docker compose -f compose-test.yml up --build
curl -sI http://127.0.0.1:8080/extended_sample/tile/data/000   # Content-Encoding: gzip
curl -s http://127.0.0.1:8080/logs.v3.json
docker compose -f compose-test.yml down -v
```

By default it uploads a small sample part (`tests/extended/sample-archive`, log `extended_sample`). Set `CT_TEST_ARCHIVE_DIR` to a directory laid out like `CT_ARCHIVE_PATH` (`ct_<log>/000.zip`, ...) to upload and serve your own archive from S3 instead, `CT_DATA_TILE_GZIP=false` to try the opt-out, and `CT_TEST_PORT` / `GARAGE_PORT` to change the host ports. The credentials in the file are fixed test values: do not reuse them. `make test-extended` runs its end-to-end tests against this same stack.

### Systemd Quadlets

Example systemd quadlets, intended for use with Podman-based containers running as an unprivileged non-root user, are available under the `systemd` folder. `systemd/ct-archive-serve.container` uses `:latest`; change `Image=` to `:test` to run the `dev` build.

## Configuration

All configuration is via environment variables; there is no config file. Every variable is optional, and an invalid value (a bad duration, number, boolean or IP/CIDR) stops the server at startup with an error naming the variable. Durations use Go syntax (`30s`, `5m`, `1h`). The table below is the complete list, taken from `internal/ct-archive-serve/config.go`.

### Environment Variables

#### Archive discovery

| Variable | Default | Description |
| --- | --- | --- |
| `CT_ARCHIVE_PATH` | `/var/log/ct/archive` | Directory holding the log folders (local backend). |
| `CT_ARCHIVE_FOLDER_PATTERN` | `ct_*` | Pattern of log folders: `<prefix>*`, with exactly one `*` and it must be last. The prefix is removed to form the log name in URLs, so `ct_digicert_nessie2022/` is served as `/digicert_nessie2022/`. `*` matches every folder. |
| `CT_ARCHIVE_REFRESH_INTERVAL` | `5m` | How often the archive is rescanned for new logs and zip parts. Must be > 0. |
| `CT_LOGLISTV3_JSON_REFRESH_INTERVAL` | `10m` | How often `/logs.v3.json` is rebuilt from each log's `log.v3.json`. Must be > 0. |
| `CT_ARCHIVE_BACKEND` | `local` | `local` reads zip parts from `CT_ARCHIVE_PATH`; `s3` reads them from a bucket configured with the `CT_ARCHIVE_S3_*` variables (see [S3 Backend](#s3-backend)). |

#### Caching and serving

| Variable | Default | Description |
| --- | --- | --- |
| `CT_ZIP_CACHE_MAX_OPEN` | `2048` | Most zip parts kept open with an index of their central directory (about 8 MB for a full part). The cache is sharded 64 ways for concurrency. Must be > 0. |
| `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS` | `64` | Most central-directory loads at once, which limits I/O storms on a cold start. Must be > 0. |
| `CT_ZIP_INTEGRITY_FAIL_TTL` | `5m` | How long a zip part that failed its integrity check (for example a torrent still downloading) answers `503` before it is tried again. Must be > 0. |
| `CT_ENTRY_CACHE_MAX_BYTES` | `268435456` (256 MiB) | Memory for cached entry contents. `0` disables the cache. Data tiles are cached as their gzip-framed bytes, other entries decompressed. |
| `CT_DATA_TILE_GZIP` | `true` | Serve Deflate-stored data tiles as `Content-Encoding: gzip` straight from the zip, without recompressing. `false` inflates them and sends them uncompressed, which also restores the server-side CRC-32 check on every data tile. See [Compression](#compression-zip-deflate-and-gzip). |

#### HTTP server

The server always listens on TCP `:8080` (plain HTTP); publish it on another host port with `-p`.

| Variable | Default | Description |
| --- | --- | --- |
| `CT_HTTP_READ_HEADER_TIMEOUT` | `5s` | Time allowed to read request headers. `0` disables. |
| `CT_HTTP_READ_TIMEOUT` | `0` (disabled) | Time allowed to read the whole request. |
| `CT_HTTP_WRITE_TIMEOUT` | `60s` | Time allowed to write a response, so slow or vanished clients do not hold goroutines. `0` disables. |
| `CT_HTTP_IDLE_TIMEOUT` | `60s` | How long an idle keep-alive connection is kept. `0` disables. |
| `CT_HTTP_MAX_HEADER_BYTES` | `8192` | Largest accepted request header block. Must be > 0. |
| `CT_HTTP_METRICS_ADDR` | empty (`/metrics` on `:8080`) | `host:port` for a separate listener that serves only `/metrics` (for example `127.0.0.1:9090`, or `:9090` inside a container). When set, `/metrics` on `:8080` returns `404`, so metrics need not be reachable wherever the archive is. The same HTTP timeouts apply. |
| `CT_HTTP_TRUSTED_SOURCES` | empty (trust nobody) | Comma-separated IPs and/or CIDRs (IPv4 or IPv6) of reverse proxies whose `X-Forwarded-Host` and `X-Forwarded-Proto` headers are believed when building the URLs in `/logs.v3.json`. A bare IP means that one address. See [Running behind a reverse proxy](#running-behind-a-reverse-proxy). |

#### S3 backend variables

Read only when `CT_ARCHIVE_BACKEND=s3`; see [S3 Backend](#s3-backend) for how it works.

| Variable | Default | Description |
| --- | --- | --- |
| `CT_ARCHIVE_S3_ENDPOINT` | (required) | Endpoint URL; the scheme selects TLS (`https://...`) or plain HTTP. |
| `CT_ARCHIVE_S3_BUCKET` | (required) | Bucket name. |
| `CT_ARCHIVE_S3_PREFIX` | bucket root | Key prefix under which the log folders sit (`<prefix>/<folder>/NNN.zip`). |
| `CT_ARCHIVE_S3_REGION` | empty | Region, if the store needs one. |
| `CT_ARCHIVE_S3_ACCESS_KEY_ID` | empty | Access key. Must be set together with the secret; without both, requests are anonymous, which many stores allow for reads but not for listing. |
| `CT_ARCHIVE_S3_SECRET_ACCESS_KEY` | empty | Secret key. It is redacted in logs. Prefer an env file (`docker run --env-file`, compose `env_file:`, quadlet `EnvironmentFile=`). |
| `CT_ARCHIVE_S3_PATH_STYLE` | `true` | Path-style addressing (`endpoint/bucket/key`). Set `false` for virtual-hosted style (`bucket.endpoint/key`). |
| `CT_ARCHIVE_S3_MAX_CONNS` | `256` | Size of the keep-alive connection pool. Must be > 0. |
| `CT_ARCHIVE_S3_TIMEOUT` | `10s` | Per-request timeout, retries included. Must be > 0. |
| `CT_ARCHIVE_S3_MAX_RETRIES` | `3` | Attempts per request, including the first, with exponential backoff. `1` disables retries. Must be > 0. |
| `CT_ARCHIVE_S3_LIST_TIMEOUT` | `5m` | Timeout for one full listing of the bucket (all pages), at startup and on each archive refresh. A failed listing keeps the previous index; at startup it fails startup. Must be > 0. |
| `CT_ARCHIVE_S3_LOG_PREFIX` | empty | Prefix added to folder names to form log names in URLs. Folders are still matched by `CT_ARCHIVE_FOLDER_PATTERN`; set that to `*` when they carry no prefix. For example `CT_ARCHIVE_FOLDER_PATTERN='*'` and `CT_ARCHIVE_S3_LOG_PREFIX=ipng_` serve folder `gouda2025h2/` as `/ipng_gouda2025h2/`. |

#### Test-only variables

These are read by `compose-test.yml` and `make test-extended`, not by the server: `CT_TEST_ARCHIVE_DIR` (archive to upload to Garage instead of the sample), `CT_TEST_PORT` and `GARAGE_PORT` (host ports), `CT_EXTENDED_NOGZIP_PORT`, `COMPOSE`, `KEEP` and `BUILD`. See [Trying the S3 backend](#trying-the-s3-backend) and [Local Tooling](#local-tooling).

### S3 Backend

With `CT_ARCHIVE_BACKEND=s3` the zip parts are read from an S3-compatible bucket instead of `CT_ARCHIVE_PATH`, as objects `<prefix>/<folder>/NNN.zip`. Each part's central directory index is loaded once (one ranged GET for the tail, a second only if the directory is larger), and each tile is then one ranged GET pinned to the object's ETag. A part replaced in the bucket answers `503` once and is reloaded. Read errors and timeouts answer `503` for that request only. The variables are listed in [S3 backend variables](#s3-backend-variables) above, and `compose-test.yml` is a working example against [Garage](https://garagehq.deuxfleurs.fr/).

```bash
docker run --rm -p 8080:8080 \
  -e CT_ARCHIVE_BACKEND=s3 \
  -e CT_ARCHIVE_S3_ENDPOINT=https://s3.example.net \
  -e CT_ARCHIVE_S3_BUCKET=ct-archive \
  -e CT_ARCHIVE_S3_PREFIX=archive \
  --env-file ./s3.env \
  ghcr.io/colin-stubbs/ct-archive-serve:latest
```

where `s3.env` holds `CT_ARCHIVE_S3_ACCESS_KEY_ID=...` and `CT_ARCHIVE_S3_SECRET_ACCESS_KEY=...`.

### CLI Flags

- `-h`, `--help`: Show help and exit
- `-version`: Print the version (`ct-archive-serve v1.2.3`) and exit
- `-v`, `--verbose`: Also log successful (2xx) HTTP requests; by default only non-2xx requests are logged
- `-d`, `--debug`: Enable debug logging (slog DEBUG level)
- `-healthcheck`: GET `http://127.0.0.1:8080/logs.v3.json` and exit `0` if it answers `200` with a log list, `1` otherwise. The container image uses it as its `HEALTHCHECK`, since the image has no shell or curl

### Logging

Logs are JSON lines (Go `log/slog`): INFO, WARN and DEBUG go to stdout and ERROR to stderr. Each logged HTTP request has `method`, `path` (decoded), `uri` (the request target exactly as the client sent it, still percent-encoded and with its query string), `status`, `duration_ms`, `log` when the path names a log, and `x_forwarded_host` / `x_forwarded_proto` when the client sent them (whether or not they were trusted). 4xx responses log at WARN, 5xx at ERROR, and 2xx at INFO only with `--verbose`.

Every client-supplied value is escaped before it is logged: printable ASCII is kept, a backslash becomes `\\`, and any other byte (control characters, terminal escapes, non-ASCII or invalid UTF-8) becomes `\xHH`, so a request cannot forge log lines or inject terminal escapes. Values over 2048 bytes are cut. The raw `uri` lets you tell a probe such as `/%2e%2e/etc/passwd` apart from its decoded `path`:

```json
{"time":"2026-12-17T09:05:13.93Z","level":"WARN","msg":"HTTP request","method":"GET","path":"/../etc/passwd","uri":"/%2e%2e/etc/passwd?x=1","status":404,"duration_ms":0}
```

## Running behind a reverse proxy

`/logs.v3.json` is the one response that contains absolute URLs: each log's `submission_url` and `monitoring_url` is `<scheme>://<host>/<log>`. Clients follow those URLs, so they must name the hostname and scheme that clients actually use to reach the server, for example `https://ct.example.org/digicert_nessie2022`, and not whatever `ct-archive-serve` sees on its own socket, such as `http://ct-archive-serve:8080/...` (the container name or hostname the proxy forwards to) or `http://127.0.0.1:8080/...`.

The URL is built per request, as follows:

1. If the TCP peer address of the connection (the address that actually connected to `ct-archive-serve`, normally your proxy) is inside one of the `CT_HTTP_TRUSTED_SOURCES` prefixes, the host is taken from `X-Forwarded-Host` and the scheme from `X-Forwarded-Proto`. When a header holds a comma-separated list, the first non-empty value is used. The host is used verbatim, so include the port if clients use a non-default one (`ct.example.org:8443`).
2. Otherwise, or when the trusted proxy did not send that header, the host is the request's `Host` header and the scheme is `http`.

`X-Forwarded-*` headers from any other source are ignored (but still logged), so a client talking to `ct-archive-serve` directly cannot make it advertise someone else's hostname. `X-Forwarded-For` and `Forwarded` (RFC 7239) are not used, and trust is decided only by the address of the immediate peer.

Two consequences matter in practice:

- **HTTPS needs `X-Forwarded-Proto` and a trusted source.** `ct-archive-serve` only speaks plain HTTP, so without a trusted `X-Forwarded-Proto: https` it will always advertise `http://` URLs, even when your proxy passes the original `Host` through.
- **The trusted address is the proxy as `ct-archive-serve` sees it**, which is not always the address you expect. If the proxy is a container on the same compose or Docker network, it is the proxy container's IP on that network. If the proxy runs on the host and connects to a published port, it is usually the bridge gateway (for example `172.17.0.1` or the compose network's `.1` address), not `127.0.0.1`. If they share a host network, or run as native processes, it is `127.0.0.1`. Trust the smallest prefix that covers the proxy, and never a range that untrusted clients can connect from. A whole container network subnet is such a range, because it includes the gateway that host-side connections come from.

### Worked example: nginx and ct-archive-serve in compose

Clients will use `https://ct.example.org/`. nginx terminates TLS and forwards to `ct-archive-serve` on a private compose network. nginx gets a fixed address on that network, and only that one address is trusted:

```yaml
# compose.proxy.yml
services:
  nginx:
    image: nginx:stable
    ports:
      - "443:443"
    volumes:
      - ./nginx.conf:/etc/nginx/conf.d/default.conf:ro
      - ./tls:/etc/nginx/tls:ro
    depends_on: [ct-archive-serve]
    networks:
      ct:
        ipv4_address: 172.31.255.10

  ct-archive-serve:
    image: ghcr.io/colin-stubbs/ct-archive-serve:latest
    # No ports: clients reach it only through nginx.
    environment:
      # Trust X-Forwarded-* only from nginx.
      - CT_HTTP_TRUSTED_SOURCES=172.31.255.10
    volumes:
      - ./archive:/var/log/ct/archive:ro
    networks: [ct]

networks:
  ct:
    ipam:
      config:
        - subnet: 172.31.255.0/24
```

Trust the proxy's own address rather than the whole network subnet: the subnet also contains the network's gateway (`172.31.255.1` here), which is the address that connections from the Docker host, and from anything the host forwards, arrive from.

```nginx
# nginx.conf
server {
    listen 443 ssl;
    server_name ct.example.org;
    ssl_certificate     /etc/nginx/tls/fullchain.pem;
    ssl_certificate_key /etc/nginx/tls/privkey.pem;

    location / {
        proxy_pass http://ct-archive-serve:8080;
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    }
}
```

The log list now advertises the public name:

```bash
$ curl -s https://ct.example.org/logs.v3.json | jq -r '.operators[0].tiled_logs[].monitoring_url'
https://ct.example.org/symantec_sirius
```

Without `CT_HTTP_TRUSTED_SOURCES` the same request would return `http://ct.example.org/symantec_sirius` (the `Host` nginx passed through, but the scheme defaulted to `http`), and without `proxy_set_header Host` it would return `http://ct-archive-serve:8080/symantec_sirius`.

Other proxies set the same headers: Caddy's `reverse_proxy` and Traefik send `X-Forwarded-Host` and `X-Forwarded-Proto` by default, and HAProxy needs `http-request set-header X-Forwarded-Proto https if { ssl_fc }` plus `http-request set-header X-Forwarded-Host %[req.hdr(host)]`. If the proxy runs on the host instead, publish `ct-archive-serve` on `127.0.0.1:8080` only and trust the bridge gateway it will appear from (check with `docker network inspect <network> -f '{{range .IPAM.Config}}{{.Gateway}}{{end}}'`).

### Checking your setup

Send the headers yourself, through the proxy and directly, and compare the URLs:

```bash
# Through the proxy: should show your public scheme and hostname.
curl -s https://ct.example.org/logs.v3.json | jq -r '.operators[0].tiled_logs[0].monitoring_url'

# Directly from an untrusted address: the forwarded headers must be ignored,
# so this shows http:// and the address you connected to, not evil.example.
curl -s -H 'X-Forwarded-Host: evil.example' -H 'X-Forwarded-Proto: https' \
  http://<ct-archive-serve-address>:8080/logs.v3.json | jq -r '.operators[0].tiled_logs[0].monitoring_url'
```

If the proxied request still shows the internal name or `http://`, the proxy's address is not inside `CT_HTTP_TRUSTED_SOURCES` (or the proxy is not sending the headers). Request logs include `x_forwarded_host` and `x_forwarded_proto` for non-2xx responses, or for every request with `--verbose`, which shows what the proxy is sending.

### Gzip data tiles through a proxy

Data tiles are sent with `Content-Encoding: gzip` whether or not the client sends `Accept-Encoding`, as static-ct-api expects (see [Compression](#compression-zip-deflate-and-gzip)). A proxy must pass them through as they are. Check with a client that sends no `Accept-Encoding` (plain `curl`, without `--compressed`):

```bash
curl -s -o /dev/null -D - https://ct.example.org/<log>/tile/data/000 | grep -iE 'content-(encoding|length)'
```

**Traefik** (and other proxies written in Go) unzips them for such clients: Go's HTTP client adds `Accept-Encoding: gzip` to upstream requests that have none, then transparently decompresses the reply and drops `Content-Encoding` and `Content-Length`. Traefik has no `serversTransport` option to turn this off. Setting `Accept-Encoding` on the upstream request yourself stops it, so add a headers middleware to the router. With container labels (Docker or a Podman quadlet):

```
traefik.http.middlewares.ct-archive-gzip.headers.customrequestheaders.Accept-Encoding=gzip
traefik.http.routers.<router>.middlewares=ct-archive-gzip
```

or in a file provider:

```yaml
http:
  middlewares:
    ct-archive-gzip:
      headers:
        customRequestHeaders:
          Accept-Encoding: gzip
```

`ct-archive-serve` only ever gzips data tiles, so forcing the header changes nothing else. nginx passes gzip responses through unchanged unless `gunzip on;` is set.

## API Reference

### Endpoints

- **`GET /logs.v3.json`**: Returns a CT log list v3 compatible JSON document listing all discovered archived logs
- **`GET /metrics`**: Prometheus metrics endpoint (text/plain; version=0.0.4)
- **`GET /<log>/checkpoint`**: Serves the checkpoint for the specified log
- **`GET /<log>/log.v3.json`**: Serves the log's v3 JSON metadata
- **`GET /<log>/tile/<L>/<N>[.p/<W>]`**: Serves hash tiles (level L, index N, optional partial width W)
- **`GET /<log>/tile/data/<N>[.p/<W>]`**: Serves data tiles (index N, optional partial width W)
- **`GET /<log>/issuer/<fingerprint>`**: Serves issuer certificates (fingerprint must be lowercase hex)

All endpoints support both `GET` and `HEAD` methods. Other methods return `405 Method Not Allowed`.

### Response Formats

- **Content Types**: Automatically set based on asset type:
  - JSON: `application/json`
  - Checkpoint: `text/plain; charset=utf-8`
  - Tiles: `application/octet-stream`
  - Issuers: `application/pkix-cert`
- **Compression**: Deflate-stored data tiles are sent with `Content-Encoding: gzip` (unless `CT_DATA_TILE_GZIP=false`); everything else is sent uncompressed. See [Compression: zip, Deflate and gzip](#compression-zip-deflate-and-gzip).
- **Caching**: All archive content responses include `Cache-Control: public, max-age=31536000, immutable` since archive tiles, issuers, and checkpoints are content-addressed and never change.
- **Error Responses**:
  - `404 Not Found`: Invalid path, missing entry, or traversal attempt
  - `503 Service Unavailable`: Zip part temporarily unavailable (integrity check failed) or logs.v3.json refresh failed

### Compression: zip, Deflate and gzip

**How the archives store tiles.** Each `NNN.zip` part holds one file per asset (`checkpoint`, `log.v3.json`, `issuer/<fingerprint>`, `tile/<L>/<N>`, `tile/data/<N>`, ...). Each zip entry is either *Stored* (no compression) or *Deflate*-compressed, and the zip's central directory records, per entry, its method, compressed and uncompressed sizes and the CRC-32 of the uncompressed bytes. `photocamera-archiver` stores data tiles with Deflate, because they compress well (CT entries repeat a lot of structure), and hash tiles, checkpoints, `log.v3.json` and issuers as Stored. The server handles either method for any asset; only encrypted entries and other methods are refused (`503`).

**Data tiles (`/<log>/tile/data/...`, full and partial), `CT_DATA_TILE_GZIP=true` (default):**

- A Deflate entry is sent **as stored**: the server wraps the entry's DEFLATE bytes in a gzip member (RFC 1952: a fixed 10-byte header, the stored bytes, and an 8-byte trailer with the CRC-32 and uncompressed size taken from the central directory) and sends it with `Content-Encoding: gzip`. A gzip member is a DEFLATE stream plus that framing, so nothing is inflated or recompressed: serving a tile costs about 13 µs of CPU instead of about 1.2 ms to inflate a 350 KB tile, and the bytes on the wire are the compressed size plus 18.
- `Accept-Encoding` is **not** consulted, and no `Vary` header is sent: the response is the same for every client. [static-ct-api](https://c2sp.org/static-ct-api) requires clients to accept `Content-Encoding: gzip` on data tiles, and HTTP clients that ask for gzip (as Go's and curl's `--compressed` do) decode it transparently. A client that sends no `Accept-Encoding` still gets gzip.
- A Stored data tile is sent as its plain bytes, with no `Content-Encoding`.
- `Content-Length` is always set: the gzip size (stored size + 18) or the plain size. `HEAD` returns the same headers from the zip index without reading the entry.
- With the entry cache on (`CT_ENTRY_CACHE_MAX_BYTES` > 0) the gzip-framed bytes are what is cached, about 1.8x smaller than decompressed tiles; with it off the tile is streamed from the part (one ranged read on S3).

**Data tiles with `CT_DATA_TILE_GZIP=false`:** every data tile is inflated, checked, and sent as plain bytes with no `Content-Encoding` and an exact `Content-Length`, as before gzip passthrough existed. Use it for clients that cannot handle gzip, at the cost of the CPU to inflate each tile (and cache entries about 1.8x larger).

**All other assets** (hash tiles, checkpoint, `log.v3.json`, issuers) are always sent as plain bytes with no `Content-Encoding`, inflated first if an archive happens to store them with Deflate.

**Integrity checks.** Whenever the server decompresses an entry (other assets, Stored data tiles, and every data tile with `CT_DATA_TILE_GZIP=false`), it checks the size and CRC-32 against the central directory before serving or caching it, and answers `503` if they differ. With gzip passthrough it does **not** inflate the data tile, so it cannot check its CRC-32: a corrupt Deflate data tile is served (and cached) as-is. The check moves to the client: the gzip trailer carries the CRC-32 and size from the central directory, so a client's gzip decoder rejects a corrupt tile (Go's `compress/gzip` returns `gzip: invalid checksum`). The server still checks each entry's local file header against the central directory, so a part that was replaced or truncated is detected and reloaded. If your archives may be corrupt (for example torrent downloads not yet verified), or your clients do not verify gzip checksums, set `CT_DATA_TILE_GZIP=false`.

## Usage Examples

### Basic Discovery

Start the container:

```bash
docker compose -f ./compose.yml up
```

Initially, `logs.v3.json` will be empty:

```bash
$ curl -s http://localhost:8080/logs.v3.json | jq
{
  "version": "3.0",
  "log_list_timestamp": "2026-01-23T11:55:57Z",
  "operators": [
    {
      "name": "ct-archive-serve",
      "email": [],
      "logs": [],
      "tiled_logs": []
    }
  ]
}
```

### Auto-Discovery

`ct-archive-serve` automatically detects CT log archives once a folder named `ct_*` is available with a valid `000.zip` file (at minimum) within it.

**Recommended for Testing**: The two smallest logs to start with are the Symantec "Vega" and "Sirius" logs.

After downloading "Sirius", it's automatically detected:

```bash
$ curl -s http://localhost:8080/logs.v3.json | jq
{
  "version": "3.0",
  "log_list_timestamp": "2026-01-23T11:53:16Z",
  "operators": [
    {
      "name": "ct-archive-serve",
      "email": [],
      "logs": [],
      "tiled_logs": [
        {
          "description": "Symantec 'Sirius' log",
          "log_id": "FZcEiNe5l6Bb61JRKt7o0ui0oxZSZBIan6v71fha2T8=",
          "key": "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEowJkhCK7JewN47zCyYl93UXQ7uYVhY/Z5xcbE4Dq7bKFN61qxdglnfr0tPNuFiglN+qjN2Syxwv9UeXBBfQOtQ==",
          "mmd": 0,
          "log_type": "",
          "state": {
            "retired": {
              "timestamp": "2026-01-23T11:53:16Z"
            }
          },
          "submission_url": "http://localhost:8080/symantec_sirius",
          "monitoring_url": "http://localhost:8080/symantec_sirius",
          "has_issuers": false
        }
      ]
    }
  ]
}
```

### Multiple Logs

As additional logs are downloaded and become available as verified zip files, they're automatically added to the log list:

```bash
$ curl -s http://localhost:8080/logs.v3.json | jq '.operators[0].tiled_logs | length'
3
```

## Development

### Workflow (Spec-Driven)

This repo uses `.specify/` + `specs/<feature>/` for spec-driven development.

**Current feature spec set**: `specs/001-ct-archive-serve/`
- `spec.md`: Requirements and clarifications
- `plan.md`: Implementation plan
- `tasks.md`: Task breakdown
- Supporting docs: `contracts/`, `checklists/`, `quickstart.md`, `research.md`, `data-model.md`

**Speckit Usage**: The `.specify/scripts/bash/check-prerequisites.sh` helper locates the active spec directory based on the **numeric branch prefix** (e.g., branch `001-...` maps to `specs/001-*`).

### Code Structure

```
cmd/ct-archive-serve/        # CLI entrypoint
internal/ct-archive-serve/   # Core implementation (HTTP server, zip part index and cache, local and S3 part stores)
tests/extended/              # End-to-end tests (make test-extended): Garage init, sample archive, HTTP tests
specs/001-ct-archive-serve/  # Specification, plan and HTTP contract
compose*.yml, systemd/       # Container and quadlet examples
```

**Go Version**: Target runtime **Go 1.27.5+**

### Local Tooling

- `make test`: Run tests
- `make test-extended`: Run end-to-end tests in containers (needs Docker with compose, or `COMPOSE="podman compose"`). It starts the `compose-test.yml` stack (a single-node [Garage](https://garagehq.deuxfleurs.fr/) S3 server with the sample archive part uploaded with signed requests) plus a second `ct-archive-serve`, so two `ct-archive-serve` containers on the S3 backend (`CT_DATA_TILE_GZIP` on and off), and checks every asset type over HTTP: gzip data tiles (headers, `Content-Length`, CRC-checked gunzip against the original bytes, HEAD), the opt-out, hash tiles, issuers, `logs.v3.json`, 404s, and the S3 metrics. `KEEP=1` leaves the containers running; `BUILD=0` reuses an existing `ct-archive-serve:test` image. CI runs it as the `test-extended` job.
- `make lint`: Run linters (requires `golangci-lint`)
- `make security`: Run `govulncheck` and `trivy fs` (vulnerabilities, misconfigurations, secrets) on the source tree; fails if either tool is missing
- `make security-image`: Build the container image and scan it with `trivy image`; fails on fixable HIGH/CRITICAL findings
- `make fuzz`: Run each fuzz target (`FuzzParseRoute`, `FuzzLoadPartIndex`, `FuzzZipReaderEntries`) for `FUZZTIME` (default `30s`). Crashing inputs are saved under `internal/ct-archive-serve/testdata/fuzz/` and then run as regression tests with `go test`

### CI/CD

- **CI** (`.github/workflows/ci.yml`, pull requests and pushes to `dev`/`main`): tests with `-race` and a coverage floor, golangci-lint (gosec included), govulncheck, trivy on the source tree, a 30s run of each fuzz target, and a build, smoke test and trivy scan of the container image
- **Container images** (`.github/workflows/image.yml`, pushes to `dev`/`main` and `v*` tags, tagged as in [Image tags](#image-tags)): the amd64 image is scanned with trivy first and nothing is pushed on fixable HIGH/CRITICAL findings; the multi-platform image is then pushed to GHCR (`ghcr.io/colin-stubbs/ct-archive-serve`) with SBOM and SLSA provenance attestations and signed with cosign (keyless). See [SECURITY.md](SECURITY.md) to verify
- **Releases** (`.github/workflows/release.yml`, `v*` tags): builds static binaries for linux and darwin (amd64, arm64), attaches them with `checksums.txt` and SLSA build provenance to the tag's GitHub release, and creates the release with generated notes if it does not exist yet. `image.yml` publishes the release's images on the same tag (see [Image tags](#image-tags)). Both workflows can be run by hand (`workflow_dispatch`) with an existing tag to rebuild that release; that moves only the release's own tags, never `latest` or `test`
- **Scheduled scans** (`.github/workflows/security.yml`, weekly): govulncheck, trivy on the source tree and on the published `latest` and `test` images, reported to code scanning
- **CodeQL** (`.github/workflows/codeql.yml`) for Go and the workflows, and **OpenSSF Scorecard** (`.github/workflows/scorecard.yml`)
- **Dependabot** updates Go modules, workflow actions (pinned by commit SHA) and Dockerfile base images (pinned by digest), with PRs to `dev`

### Releasing

1. Merge `dev` into `main` and add a `## vX.Y.Z (date)` heading to `CHANGES.md` above the entries it releases.
2. Tag `main` and push the tag: `git tag -a vX.Y.Z -m vX.Y.Z origin/main && git push origin vX.Y.Z`.
3. `image.yml` publishes `X.Y.Z`, `vX.Y.Z`, `X.Y` and `X` and `release.yml` attaches the binaries to the GitHub release (creating it if needed; edit its notes afterwards, or create the release yourself before pushing the tag).

Verify a binary with `gh attestation verify ct-archive-serve_vX.Y.Z_linux_amd64.tar.gz --repo colin-stubbs/ct-archive-serve`, and an image as in [SECURITY.md](SECURITY.md).

## Security

`ct-archive-serve` implements multiple layers of security protection. While designed for container-based operation behind a reverse proxy, it includes built-in security measures that protect even when running standalone.

### Security Summary

- ✅ **Path Traversal Protection**: Strict validation prevents directory traversal attacks
- ✅ **Input Validation**: All request parameters validated before processing
- ✅ **Zip Entry Security**: Secure access controls for zip file contents
- ✅ **HTTP Security**: Safe timeouts and limits to prevent resource exhaustion
- ✅ **Trusted Source Validation**: `X-Forwarded-*` headers validated against trusted sources
- ✅ **Container Security**: Non-root user, read-only mounts, secure defaults
- ✅ **Error Handling**: No information leakage, consistent error responses

### Path Traversal Protection

Strict path validation prevents directory traversal attacks:

- **Percent-encoded attacks**: Any request path containing `%` characters is immediately rejected with `404`
- **Directory traversal**: Any request path containing `..` is rejected with `404`
- **Log name validation**: The `<log>` path segment is validated to reject empty strings, `.`, and `..`
- **Control characters**: Any request path containing an ASCII control character (including NUL) or DEL is rejected with `404`
- **EntryPath construction**: Zip entry paths are constructed from validated segments, never from raw user input

### Input Validation

All request parameters are strictly validated:

- **Tile level**: Hash tile level `<L>` must be a base-10 integer in range 0-255
- **Tile index**: Uses C2SP "groups-of-three" decimal encoding with strict format validation
- **Partial tile width**: For `.p/<W>` requests, `<W>` must be 1-255
- **Issuer fingerprint**: Must be non-empty lowercase hexadecimal (`0-9a-f`)
- **HTTP method policy**: Only `GET` and `HEAD` allowed; others return `405 Method Not Allowed`

### Zip Entry Access Security

- **Exact string matching**: Zip entries looked up using exact string matching against validated paths
- **No filesystem access**: Server never constructs filesystem paths from user input
- **Archive namespace isolation**: Requests can only access content within the configured archive directory

### HTTP Security Configuration

Safe HTTP server defaults prevent resource exhaustion:

- `CT_HTTP_READ_HEADER_TIMEOUT` (default: `5s`): Prevents slow clients from holding connections
- `CT_HTTP_IDLE_TIMEOUT` (default: `60s`): Closes idle connections
- `CT_HTTP_MAX_HEADER_BYTES` (default: `8192`): Limits request header size
- `CT_HTTP_WRITE_TIMEOUT` (default: `60s`): Prevents goroutine accumulation from slow or disconnected clients
- `CT_HTTP_READ_TIMEOUT` (default: `0`, disabled): Additional protection for request body reads

### Trusted Source Validation

For `/logs.v3.json` URL formation, `X-Forwarded-*` headers are validated:

- **Untrusted by default**: `X-Forwarded-Host` and `X-Forwarded-Proto` are **ignored** unless `CT_HTTP_TRUSTED_SOURCES` is set
- **Source IP validation**: They are used only when the connection's peer address is inside `CT_HTTP_TRUSTED_SOURCES` (CSV of IPs/CIDRs); `X-Forwarded-For` is never used to decide trust
- **Header logging**: Even when ignored, the headers are logged (escaped) for auditing
- **Comma-separated handling**: The first non-empty value after trimming whitespace is used

See [Running behind a reverse proxy](#running-behind-a-reverse-proxy) for a worked example.

### Container Security Defaults

- **Minimal image**: The runtime image is distroless `static` (no shell, package manager or curl), pinned by digest
- **Non-root user**: Container runs as `nobody/nogroup` by default
- **Signed images**: Published images are signed with cosign and carry SBOM and provenance attestations; see [SECURITY.md](SECURITY.md)
- **Metrics listener**: Set `CT_HTTP_METRICS_ADDR` to serve `/metrics` on a separate (for example internal-only) port instead of the public one
- **Read-only mounts**: Archive directories should be mounted read-only (`:ro`)
- **Port binding**: Listens on TCP/8080; operators can publish to host port 80 via `-p 80:8080`
- **Init container**: The Garage init container used by `compose-test.yml` and `make test-extended` also runs as a non-root user

### Security Responsibilities: Reverse Proxy

`ct-archive-serve` is designed to run behind a reverse proxy that handles edge security controls:

- **TLS termination**: Reverse proxy should terminate TLS/HTTPS (`ct-archive-serve` serves plain HTTP only) if required
- **Rate limiting**: Should be implemented at the reverse proxy level if required
- **WAF rules**: Web Application Firewall rules, if needed, should be applied at the reverse proxy if required
- **Authentication/Authorization**: Should be handled by the reverse proxy if required
- **Request logging**: `ct-archive-serve` logs non-2xx requests (see [Logging](#logging)); `--verbose` adds successful ones. For full access logs (bear in mind they will likely come in high volume bursts), the reverse proxy is usually the better place.

**Important**: When using a reverse proxy, set `CT_HTTP_TRUSTED_SOURCES` to the proxy's address as `ct-archive-serve` sees it, so `X-Forwarded-*` headers are honored only from that boundary and `/logs.v3.json` advertises your public hostname. See [Running behind a reverse proxy](#running-behind-a-reverse-proxy).

### Error Handling

Security-conscious error handling:

- **No information leakage**: Error messages don't expose filesystem paths, internal structure, or sensitive information
- **Consistent 404 responses**: Invalid paths, missing entries, and traversal attempts all return `404 Not Found` without distinguishing between them
- **503 for unavailable content**: When zip parts fail integrity checks, server returns `503 Service Unavailable` (not `404`) to indicate temporary unavailability

## License

This project is licensed under the **GNU General Public License v3.0** (GPL-3.0).

See the [LICENSE](LICENSE) file in this repository for the full license text, or visit [https://www.gnu.org/licenses/gpl-3.0.html](https://www.gnu.org/licenses/gpl-3.0.html) for more information.
