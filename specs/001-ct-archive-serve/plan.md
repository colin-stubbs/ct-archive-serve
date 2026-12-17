# Implementation Plan: ct-archive-serve (Static CT archive HTTP server)

**Branch**: `001-ct-archive-serve` | **Date**: 2026-01-21 | **Spec**: `specs/001-ct-archive-serve/spec.md`
**Input**: Feature specification from `specs/001-ct-archive-serve/spec.md`

**Note**: This template is filled in by the `/speckit.plan` command. See `.specify/templates/commands/plan.md` for the execution workflow.

## Summary

Implement `ct-archive-serve`, a native `net/http` server that serves Static-CT monitoring endpoints directly from `photocamera-archiver` zip archives, on disk or in an S3-compatible bucket (`CT_ARCHIVE_BACKEND=s3`, `spec.md` `FR-014`). This is intended for archives downloaded via torrents (e.g., `ct_<LOG_NAME>/NNN.zip` folders from `torrents.rss` in `geomys/ct-archive`) so CT readers can consume them without unzipping. The server listens on TCP/8080 by default and uses environment variables for configuration; CLI flags only toggle logging/help. `ct-archive-serve` is intended to be deployed behind a reverse proxy that provides TLS termination and rate limiting. If a required zip part exists but fails structural zip integrity checks (often because it is still downloading), requests return `503` until the zip part passes integrity verification.

## Technical Context

**Language/Version**: Go 1.27.5+  
**Primary Dependencies**: Standard library + Prometheus client (`net/http`, `compress/flate`, `hash/crc32`, `os`, `path/filepath`, `context`, `log/slog`, `github.com/prometheus/client_golang/prometheus/promhttp`) + `github.com/google/certificate-transparency-go/loglist3` (for `/logs.v3.json` validation per spec FR-006) + `github.com/minio/minio-go/v7` (S3 backend)  
**Storage**: Local filesystem or an S3-compatible bucket (read-only archives), behind the `PartStore`/`PartLister` interfaces  
**Testing**: `go test ./...` (unit tests + integration tests using temp dirs, generated zip files and an in-process S3 fake with fault injection); `make test-extended` (end-to-end: containers reading a sample archive from a Garage S3 server, see `compose-test.yml`)  
**CI/CD**: GitHub Actions (public GitHub repo); build outputs published to GHCR  
**Target Platform**: Linux server/container  
**Project Type**: Single project (Go CLI tool under `cmd/`)  
**Performance Goals**: Perform under extreme load such that scaling is primarily constrained by hardware (CPU, memory bandwidth, disk throughput), not avoidable software overhead. Optimize for a **large working set** (requests spread across many zip parts/tiles).  
**Constraints**:
- Must listen on HTTP TCP/8080 by default
- Must be fully configurable via environment variables (no config files)
- Must configure safe HTTP server timeouts/limits to avoid resource exhaustion under slow/abusive clients
- Must rely on a reverse proxy for TLS termination and rate limiting (no in-process rate limiting)
- Must be implemented independently in this repository (no reuse of internal codebases as a dependency; stdlib preferred; upstream CT libraries allowed)
- Must support multiple archived logs under a top-level archive directory
- Must open and serve zip entries via seekable/random-access reads (avoid whole-zip decompression)
- Must enforce HTTP method policy per `spec.md` `FR-002a` (support `GET`+`HEAD`; other methods to supported routes return `405` with `Allow: GET, HEAD`)
- Must return `503` (temporarily unavailable) when a required zip part exists but fails structural zip integrity checks, with cached pass/fail results and a failed TTL per `spec.md` `FR-013`
**Scale/Scope**: 10s–100s of archives; archives may contain 1–1000 zip parts per log

## Implementation Notes

- **Zip entry serving**: Parse each part's central directory once into a compact `PartIndex` (offset, sizes, method, CRC-32 per entry; about 60 B per entry), tested against `archive/zip` and fuzzed. An entry is then read with one random-access read (one ranged GET on S3) of its local header and data. `archive/zip` is not used on the serving path because it does not expose local header offsets, which single-request reads need (`spec.md` `NFR-004`).
- **Compression**: Deflate data tiles are sent as their stored DEFLATE bytes framed as gzip, with the CRC-32 and size from the central directory in the trailer, unless `CT_DATA_TILE_GZIP=false` (`spec.md` `NFR-004a`). Everything else is inflated with `compress/flate` and its size and CRC-32 checked against the central directory. Gzip passthrough does not check the CRC-32 server side; the client's gzip decoder does.
- **`/logs.v3.json` URL formation**: Derive the “public base URL” from incoming request headers. Use `Host` header by default. If `CT_HTTP_TRUSTED_SOURCES` is set (CSV of IP addresses/CIDR ranges), trust `X-Forwarded-Host`/`X-Forwarded-Proto` only when the request source IP matches a trusted source; otherwise, log but ignore these headers. For comma-separated `X-Forwarded-*` values, use the first non-empty element after trimming ASCII whitespace. Lowercase the scheme for URL construction. The server does not validate or require a configured hostname/transport.
- **`/logs.v3.json` output**: Must be deterministic with `tiled_logs` sorted by `<log>` ascending per `spec.md` `FR-006`.
- **`/logs.v3.json` refresh failure**: If the most recent refresh attempt fails, `GET /logs.v3.json` returns `503` (temporarily unavailable) until the next successful refresh per `spec.md` `FR-006`.
- **Refresh concurrency protection**: Both `LogListV3JSONBuilder` and `ArchiveIndex` use mutex protection to serialize refresh operations, preventing concurrent refreshes that could waste resources (e.g., opening the same ZIP files multiple times, scanning disk concurrently).
- **ZIP optimization for logs.v3.json**: When building logs.v3.json snapshots, each `000.zip` is opened only once per log to extract both `log.v3.json` and check for `issuer/` entries, rather than opening the same ZIP file twice. This significantly reduces startup time when processing many logs with large ZIP files.
- **Mtime-based caching for logs.v3.json**: The `LogListV3JSONBuilder` tracks the modification time (mtime) of each `000.zip` file and caches the extracted `log.v3.json` data and `has_issuers` flag. Before opening a zip file during refresh, the implementation checks the file's current mtime. If the mtime matches the cached mtime, cached data is used without opening the ZIP file, avoiding unnecessary ZIP reads for unchanged files. This optimization significantly reduces disk I/O and CPU usage during periodic refreshes when most archive files remain unchanged, which is typical for large, stable archive sets. Cache entries are automatically cleaned up when logs are removed from the archive index to prevent memory leaks.
- **Tile index parsing**: `<N>` must follow the tlog "groups-of-three" decimal path encoding per `spec.md` `FR-008a` (so `<N>` may span multiple path segments).
- **Zip integrity verification**: For torrent-downloaded archives, loading a part's index is the structural check: the end of central directory (and ZIP64 records) and every central directory header must parse. Each entry's local file header is checked against the index when the entry is read. A part that fails is remembered for `CT_ZIP_INTEGRITY_FAIL_TTL` per `spec.md` `FR-013` (`503` until a re-check succeeds); store read errors (I/O, S3 timeouts) answer `503` for that request only.
- **Debug logging for startup**: When `-d/--debug` is enabled, emit detailed debug logs during startup phases (archive discovery, logs.v3.json snapshot building, HTTP listener establishment) to aid in diagnosing startup stalling issues and performance bottlenecks.

## Performance Architecture (Extreme Load)

### Design goals

- **No request-path rescans**: directory walking/globbing is performed at startup and via a periodic refresh loop only.
- **Bounded, reusable zip state**: avoid repeated open+central-directory parse for hot zip parts by caching each open part with its `PartIndex`.
- **Bounded resource usage**: caches are capped and evict (LRU) to handle large working sets without unbounded growth.
- **Low contention**: avoid a single global lock on hot paths; shard caches/index by log and/or zip part.
- **Low-cardinality metrics**: expose Prometheus metrics only for `/logs.v3.json` and per-`<log>` aggregates (no per-path, per-endpoint, or per-status labeling).

### Core components (internal/ct-archive-serve)

- **ArchiveIndex**: in-memory index mapping `<log>` → archive folder path + known zip parts, refreshed periodically (`CT_ARCHIVE_REFRESH_INTERVAL`). Refresh operations are protected by a mutex to prevent concurrent disk scans.
- **LogListV3JSONBuilder**: Builds and refreshes `/logs.v3.json` snapshots by extracting `log.v3.json` and checking for `issuer/` entries from `000.zip` files. Refresh operations are protected by a mutex to prevent concurrent refreshes. When building snapshots, each `000.zip` is opened only once per log to perform both operations, optimizing startup time for large archives. Uses mtime-based caching to avoid re-reading unchanged zip files during periodic refreshes: before opening a `000.zip`, the implementation checks the file's modification time and uses cached data if the mtime is unchanged. Cache entries are automatically cleaned up when logs are removed from the archive index.
- **PartStore / PartLister** (`part_store.go`, `s3_store.go`): where parts are read from and discovered. `LocalPartStore`/`LocalPartLister` use the filesystem under `CT_ARCHIVE_PATH`; `S3Store` implements both with one ranged GET per read pinned to the object's ETag, and a paged listing bounded by `CT_ARCHIVE_S3_LIST_TIMEOUT` (`spec.md` `FR-014`). A part's version (size and mtime, or ETag) keys the `/logs.v3.json` cache.
- **PartIndex** (`part_index.go`): compact parse of a part's central directory, ZIP64 included. Loading it is also the zip integrity check.
- **PartCache** (`part_cache.go`): sharded, reference-counted, bounded cache of open parts and their indexes (`CT_ZIP_CACHE_MAX_OPEN`), with at most `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS` concurrent loads and a TTL for integrity failures (`CT_ZIP_INTEGRITY_FAIL_TTL`). A part is dropped only when a read shows it changed (S3 ETag mismatch, local header mismatch, truncation).
- **ZipReader** (`zip_reader.go`): serves entries from the `PartCache`: `OpenEntryGzip` (gzip passthrough for data tiles), `OpenEntry` (decompressed and CRC-checked), and `StatEntryGzip`/`StatEntry` for `HEAD` from the index alone.
- **EntryContentCache** (`entry_cache.go`): bounded cache of served bytes (`CT_ENTRY_CACHE_MAX_BYTES`): gzip-framed data tiles and decompressed other entries, under separate keys.

### Request hot path (intended)

- Parse + validate request path
- Lookup `<log>` in `ArchiveIndex` (no filesystem traversal)
- Select zip part for the asset (math for tiles/data; prefer `000.zip` for shared metadata)
- Get the zip part from `PartCache` (open + load index on miss; reuse on hit; evict LRU on pressure)
- Stream only the requested entry to the HTTP response writer: Deflate data tiles as their stored DEFLATE stream framed as gzip (no inflate, see `spec.md` `NFR-004a`), everything else decompressed

## Performance Validation Approach

- Add **benchmarks** that simulate a large working set (many distinct tile/data requests across many zip parts) and ensure overhead is not dominated by avoidable work (archive rescans, repeated index parsing, lock contention).
- Use Go profiling (`pprof`) during benchmark runs to confirm the dominant costs are zip decompression, disk reads, and network writes.

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- Use explicit error handling and wrapped errors (`fmt.Errorf("context: %w", err)`).
- Avoid global mutable state; inject dependencies via constructors where practical.
- Prevent path traversal; never serve filesystem paths outside the configured archive root.
- Keep `cmd/ct-archive-serve` thin; core logic in `internal/ct-archive-serve`.
- Provide unit tests for path parsing, routing, zip selection, and 404 behavior.

## Project Structure

### Documentation (this feature)

```text
specs/001-ct-archive-serve/
├── plan.md              # This file (/speckit.plan command output)
├── research.md          # Phase 0 output (/speckit.plan command)
├── data-model.md        # Phase 1 output (/speckit.plan command)
├── quickstart.md        # Phase 1 output (/speckit.plan command)
├── contracts/           # Phase 1 output (/speckit.plan command)
└── tasks.md             # Phase 2 output (/speckit.tasks command - NOT created by /speckit.plan)
```

### Source Code (repository root)
```text
cmd/
└── ct-archive-serve/
    └── main.go

internal/
└── ct-archive-serve/
    ├── config.go
    ├── logger.go
    ├── metrics.go
    ├── server.go
    ├── routing.go
    ├── archive_index.go
    ├── loglistv3_json.go
    ├── entry_cache.go
    ├── part_store.go     # PartStore/PartLister, local filesystem
    ├── s3_store.go       # S3 PartStore/PartLister
    ├── part_index.go     # central directory index
    ├── part_cache.go     # open parts + indexes
    ├── zip_reader.go     # entry serving, gzip passthrough
    └── *_test.go

tests/extended/           # make test-extended: Garage init, sample archive, HTTP tests (build tag extended)
compose-test.yml          # Garage S3 + ct-archive-serve example, used by make test-extended
```

**Structure Decision**: Add a new CLI entrypoint under `cmd/ct-archive-serve/` and implement archive discovery, request routing, and zip-backed content serving in `internal/ct-archive-serve/`.

## Complexity Tracking

> **Fill ONLY if Constitution Check has violations that must be justified**

| Violation | Why Needed | Simpler Alternative Rejected Because |
|-----------|------------|-------------------------------------|
| None | N/A | N/A |
