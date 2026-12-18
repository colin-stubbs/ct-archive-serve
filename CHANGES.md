## Unreleased

* 2026-12-18 - Versioned releases: semver image tags, release binaries, version string

- `ct-archive-serve -version` prints the version; it is also logged at startup and exported as `ct_archive_serve_build_info{version}`. Set at build time with `-ldflags "-X main.version=..."` (the image's `VERSION` build arg, `make build` uses `git describe`); falls back to the module version for `go install ...@vX.Y.Z` or `devel-<commit>`
- image.yml: release tags `vX.Y.Z` now publish `X.Y.Z`, `X.Y` and `X` as well as `vX.Y.Z` (pre-releases only their own tag) and set `org.opencontainers.image.version`; `latest` stays `main` and is no longer moved by anything else. Can be run by hand with an existing tag to rebuild that release
- New release.yml: on `v*` tags, builds static linux/darwin amd64/arm64 binaries, attaches them with `checksums.txt` and SLSA build provenance to the GitHub release (creating it if needed). Can be run by hand for an existing tag
- SECURITY.md: supported versions table; README: release image tags and a Releasing section

## v1.0.0 (2026-12-18)

* 2026-12-18 - README: keeping gzip data tiles intact behind Traefik

- New "Gzip data tiles through a proxy" section: Traefik (Go's HTTP client) gunzips data tiles for clients that send no `Accept-Encoding`, dropping `Content-Encoding` and `Content-Length`; a headers middleware setting `Accept-Encoding: gzip` on the upstream request stops it (labels and file-provider examples)

* 2026-12-17 - Document image tags and how to test the dev build

- README: new "Image tags" section (`latest` = `main`, `test` = `dev`, `sha-<commit>` per push, `v*` releases), why a previously pulled tag stays stale until `docker pull`, how to read the image's `org.opencontainers.image.revision` label, and that `docker compose build` shadows the registry image
- `compose-all.yml` now honours `IMAGE_TAG` like `compose.yml` (`IMAGE_TAG=test` runs the `dev` build); the quadlet notes which tag maps to which branch

* 2026-12-17 - Security testing: image scanning, signing, fuzzing, CodeQL, Scorecard

- Container image: the runtime stage is now distroless `static-debian13` (no shell, package manager or curl) instead of `debian:trixie-slim` with curl, still running as `65534:65534`. Base images are pinned by digest. The `HEALTHCHECK` runs the new `-healthcheck` flag, which GETs `http://127.0.0.1:8080/logs.v3.json` and exits 0 on a 200 log list
- New `CT_HTTP_METRICS_ADDR` (`host:port`): serve `/metrics` on its own listener instead of `:8080`, where it then returns 404. Unset keeps the old behaviour. Either listener failing stops the server
- Request paths containing ASCII control characters or DEL now return 404 (`/\x00/log.v3.json` was routed as log `"\x00"`, found by the new route fuzzer; harmless since such logs never exist, and net/http rejects most of them first)
- Fuzzing: new `FuzzParseRoute` (accepted routes have no `..`, `%`, control characters or slashes in the log name) and `FuzzZipReaderEntries` (stat, read, inflate and gzip passthrough of every entry of a hostile zip part stay within `maxEntryBytes` and their declared length). `make fuzz` runs all three fuzz targets; CI runs each for 30s
- CI: pushes to `dev` also run CI; new `image-scan` job builds the image, smoke-tests `-healthcheck` in it, and fails on fixable HIGH/CRITICAL trivy findings; golangci-lint pinned to v2.16.0; every action pinned by commit SHA
- image.yml: scans the amd64 image with trivy before pushing, pushes with SBOM and `provenance: mode=max` attestations, and signs the pushed digest with cosign keyless signing (see SECURITY.md to verify)
- New workflows: `security.yml` (weekly govulncheck, trivy on the source tree and on the published `latest`/`test` images, SARIF to code scanning), `codeql.yml` (Go and Actions), `scorecard.yml` (OpenSSF Scorecard)
- Dependabot also updates GitHub Actions and Dockerfile base images, groups updates, and targets `dev`
- Makefile: `make security` no longer passes when trivy is missing (the `exit 1` was inside the echo's quotes); new `make security-image` and `make fuzz`
- New SECURITY.md: private vulnerability reporting, supported versions, scope, and how to verify image signatures and SBOMs

* 2026-12-17 - Unit test coverage from 80% to 90%, and the bugs the new tests found

- Request metrics were never recorded: `ct_archive_serve_http_log_requests_total`, `..._log_request_duration_seconds`, `..._loglistv3_json_requests_total` and `..._loglistv3_json_request_duration_seconds` were registered but always read 0. `Server.ServeHTTP` now records them (all statuses, 405 included). The `log` label is only set for logs in the archive index, so made-up log names in URLs create no series
- Entry cache gauges: `ct_archive_serve_entry_cache_bytes` was not updated when an entry was replaced in place, and the totals behind both gauges were read from other shards without their locks (a data race under `-race`). The cache now keeps atomic totals and moves the gauges by deltas
- `cmd/ct-archive-serve`: `main()` is split into `run()` (flags, config, backend selection, listener, graceful shutdown on cancel) and helpers, so startup and shutdown are tested. Startup errors are returned and printed instead of `log.Fatalf`/`os.Exit` from inside. `-h` now lists `CT_DATA_TILE_GZIP` and the right defaults for `CT_ZIP_CACHE_MAX_OPEN` (2048) and `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS` (64); a test fails if a variable read by config.go is missing from `-h`
- Handlers for checkpoint, log.v3.json, hash tiles and issuers use `writeZipError` instead of four copies of the same error mapping
- New tests: every config variable's override, bounds and error message, and `LoadConfig`; 404/503/500 and HEAD for every asset route, including that no error is sent with an immutable `Cache-Control`; tiles in missing parts; `/logs.v3.json` before refresh, after a failed refresh and once refreshed; the cache, integrity, discovery and request metrics; archive index refresh (added and removed logs and parts, first discovery time, failed listing keeps the last snapshot, the refresh loop); logs.v3.json builder skipping unusable logs, its cache, state from log.v3.json, and its refresh loop; the split stdout/stderr logger
- CI: the race test job writes a coverage profile, uploads it, and fails below 85% total coverage. `make coverage` prints per-function coverage and writes coverage.html

* 2026-12-17 - README: full configuration reference and reverse proxy guide

- Configuration is now a complete table of every environment variable read by config.go (defaults, limits and what each does), grouped as archive discovery, caching and serving, HTTP server, S3 backend, and the test-only variables used by compose-test.yml and `make test-extended`
- New "Running behind a reverse proxy" section: how `/logs.v3.json` builds `submission_url` / `monitoring_url`, how `CT_HTTP_TRUSTED_SOURCES` gates `X-Forwarded-Host` / `X-Forwarded-Proto` on the connection's peer address, why HTTPS needs a trusted `X-Forwarded-Proto`, which address the proxy appears from under Docker, a tested nginx + compose example, and how to check a setup
- New "Logging" section (JSON lines, the `uri` field, escaping of client values); S3 backend run example; Garage init container runs as non-root
- compose.yml and compose-all.yml: corrected `CT_ZIP_CACHE_MAX_OPEN` (2048) and `CT_HTTP_WRITE_TIMEOUT` (60s) defaults, added `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS` and `CT_ENTRY_CACHE_MAX_BYTES`

* 2026-12-17 - Log the raw request URI (issue #4)

- HTTP request logs now include `uri`, the request target exactly as the client sent it (`r.RequestURI`: still percent-encoded, with the query string). `path` stays the decoded path, so a probe such as `/%2e%2e/%2e%2e/etc/passwd?x=1` was logged only as `/../../etc/passwd`
- Client-supplied values in request logs (`path`, `uri`, `log`, `x_forwarded_host`, `x_forwarded_proto`) are sanitized so URL input cannot be used for log injection or terminal escape attacks: printable ASCII is kept, every other byte (CR, LF, ESC and other control characters, DEL, non-ASCII and invalid UTF-8) is written as `\xHH`, a backslash as `\\`, and each value is cut at 2048 bytes
- spec.md NFR-010 and the internal README list the new field and the escaping rules

* 2026-12-17 - Fix `make test-extended` failing after an earlier compose-test.yml session

- Garage refused to start ("Could not find expected marker file `garage-marker`") when the `garage-meta` volume survived from an earlier run (`docker compose -f compose-test.yml down` without `-v`, `KEEP=1`, or an interrupted run) but its data directory was new. `compose-test.yml` now keeps Garage's data directory in a `garage-data` volume alongside the metadata, and `tests/extended/run.sh` removes any leftover stack and volumes before starting

* 2026-12-16 - Bring the documentation up to date with the S3 backend and gzip passthrough

- README: new "Compression: zip, Deflate and gzip" section (how parts store tiles, when data tiles are sent as gzip, `CT_DATA_TILE_GZIP`, no `Accept-Encoding` negotiation, `Content-Length` and `HEAD`, caching, and that gzip passthrough leaves the CRC-32 check to the client); table of contents and code structure updated
- spec.md: `CT_ARCHIVE_S3_MAX_RETRIES` and `CT_ARCHIVE_S3_LIST_TIMEOUT` in FR-014, with S3 error and failed-listing behaviour; the CRC-32 rules in NFR-004a; `compose-test.yml` in NFR-014; the Garage end-to-end tests in SC-007. contracts/http.md: data tile `Content-Length`, `HEAD`, no `Vary`, CRC-32 checking
- plan.md and research.md describe the PartStore, PartIndex and PartCache design instead of `archive/zip`, ZipIntegrityCache and ZipPartCache; quickstart.md has the right `CT_ZIP_CACHE_MAX_OPEN` default (2048) and the missing cache, gzip and S3 settings; the internal README maps the gzip and decompressed paths to the code
- compose.yml, compose-all.yml and systemd/ct-archive-serve.container: commented S3 backend examples

* 2026-12-16 - Add compose-test.yml to try the S3 backend against Garage

- `compose-test.yml`: Garage S3 server, a `garage-init` container (garage CLI and curl, `tests/extended/Dockerfile.garage-init`) that configures it and uploads archive parts with SigV4, and `ct-archive-serve` on the S3 backend. Uploads the committed sample part (`tests/extended/sample-archive`) or any archive directory given in `CT_TEST_ARCHIVE_DIR`; re-running the init is safe
- `make test-extended` now runs on this stack (plus a gzip-off server from `tests/extended/compose.yml`) instead of its own compose file and Go seed command
- The sample part is committed, and a test keeps it in step with the generator (`go test ./tests/extended/sample -update` regenerates it)
- Makefile: `make clean` no longer deletes files under `qbittorrent/`; removed the `docs/` trivy skip and semgrep install (unused), and fixed `install-tools` on apt and the Docker Hub push tag

* 2026-12-16 - Merge the S3 backend (PR #13) into dev, and test it end to end

- Merged pimvanpelt's PartStore and S3 backend on top of the gzip data tile opt-out and the EntryContentCache race fix. `CT_DATA_TILE_GZIP=false` still works with the new ZipReader; data tiles sent decompressed now carry `Content-Length` on GET and HEAD alike (new ZipReader.StatEntry)
- Added `CT_ARCHIVE_S3_MAX_RETRIES` (default `3`; minio-go retried 10 times) and `CT_ARCHIVE_S3_LIST_TIMEOUT` (default `5m`; bucket listings at startup and refresh had no deadline)
- Added fault-injection tests for the S3 store: endpoint and credential validation, env vars wired through to the requests sent (path style, prefix, SigV4 key and region, anonymous), timeouts and 5xx answers (503 to clients, retried as configured, part index kept), listings failing on any page or by timeout (no partial result, previous index kept), and 403 not reported as not found
- Added `make test-extended` (tests/extended): Garage S3 server with a sample archive part, two ct-archive-serve containers on the S3 backend (gzip on and off), and HTTP tests of data tile compression, other assets, 404s, `logs.v3.json` and S3 metrics. CI runs it as a separate job

* 2026-12-14 - Read zip parts through a PartStore, with an S3 backend

- Parse each part's central directory into a compact PartIndex (about 60 B per entry, versus several hundred for archive/zip), read entries with ReadAt, and cache open parts in a sharded, reference-counted PartCache
- Discover log folders and parts through a PartLister
- Added the S3 backend (CT_ARCHIVE_BACKEND=s3, CT_ARCHIVE_S3_*) using minio-go: one ranged GET per tile, pinned to the object's ETag
- Fixed /metrics, which served the default Prometheus registry and so exposed none of the ct_archive_serve_* metrics; it now serves the app registry with the Go and process collectors
- Added metrics: s3_requests_total{op,result}, s3_request_duration_seconds{op}, s3_bytes_read_total, part_index_load_duration_seconds, part_index_bytes
- Only zip integrity failures are remembered for CT_ZIP_INTEGRITY_FAIL_TTL; store read errors (I/O, S3 timeouts) answer 503 for that request only, and keep the part's index. A part is reloaded only when a read shows it changed (S3 ETag mismatch, or a truncated file)
- Spec: FR-003 and the new FR-003c and FR-014 (S3 backend), FR-013 (store errors), NFR-002, NFR-009 (new metrics) and the new SC-007 (local and S3 serve identically); quickstart and the HTTP contract updated
- Tests: an archive/zip oracle and fuzzing for the index parser, PartCache concurrency, and local and S3 (gofakes3) backends serving every route identically

* 2026-12-16 - Fix data race in EntryContentCache.Get

- Get now looks up, promotes and reads an entry under one shard write lock. Before, it read item.data after releasing the lock, racing with Put replacing the data in place (found by `go test -race` in TestServer_DataTileGzip_Concurrent)

* 2026-12-16 - Make gzip data tile serving configurable

- Added `CT_DATA_TILE_GZIP` (default `true`). Setting it to `false` inflates data tiles and sends them without `Content-Encoding`, as before the gzip passthrough change
- Config.DisableDataTileGzip is the opt-out flag, so a zero-value Config keeps gzip on
- Invalid values fail startup
- Added config and server tests for the toggle (GET and HEAD, with and without caches), and updated spec.md (NFR-004a), contracts/http.md and the READMEs
- Added end-to-end gzip tests: real HTTP client round trip, partial tiles, 404s, corrupt entries with gzip on and off, concurrent requests
- CI: pinned aquasecurity/trivy-action to v0.36.0 by commit SHA (the 0.33.1 tag no longer exists) and switched tests to context-taking requests for the latest golangci-lint noctx check

* 2026-12-14 - Serve data tiles gzip-encoded straight from the zip, and update Go and dependencies

- Added ZipReader.OpenEntryGzip: for Deflate entries it frames the stored DEFLATE stream as a gzip member (fixed header, (*zip.File).OpenRaw bytes, then a CRC-32/ISIZE trailer from the central directory), with no inflate or recompression
- handleDataTile now sends `Content-Encoding: gzip` for Deflate data tiles, without Accept-Encoding negotiation (static-ct-api: clients MUST support gzip on data tiles), and always sets `Content-Length`. Stored entries are sent as before
- Hash tiles, checkpoint, log.v3.json and issuers are unchanged
- The entry content cache keeps gzip-framed data tiles under a separate key, so they take about 1.8x less memory than decompressed tiles
- Refactored ZipReader so OpenEntry and OpenEntryGzip share one lookup path (lookupFile, finish, invalidate)
- Added tests (Deflate and Stored entries with every cache combination, byte-for-byte gzip framing, errors, cache key separation, HTTP headers and HEAD) and BenchmarkZipReader_DataTile (inflate about 1.2 ms vs passthrough about 13 µs for a 350 KB tile)
- Updated spec.md (NFR-003, SC-002, new NFR-004a), contracts/http.md, plan.md and the READMEs
- Bumped Go from 1.25.7 to 1.27.5 (go.mod, Dockerfile, CI, docs): Go 1.25 is out of support, and the latest dependencies require Go 1.26 or later
- Upgraded dependencies to their latest versions: certificate-transparency-go v1.5.0, prometheus/client_golang v1.25.0, client_model v0.6.3, x/sync v0.25.0, x/crypto v0.61.0, x/sys v0.51.0, protobuf v1.36.12

* 2026-02-20 - Add dev branch container image builds with "test" tag

- Updated `.github/workflows/image.yml` to trigger on pushes to the `dev` branch in addition to `main`
- Added conditional `test` tag via `docker/metadata-action` so dev branch builds produce `:test` tagged images
- Main branch continues to produce `:latest` tagged images
- Utilise environment variable in compose.yml to select image tag, defaults to latest

* 2026-02-16 - Bump Go to 1.25.7 to fix crypto/tls vulnerability GO-2026-4337

- Updated go.mod from `go 1.25` to `go 1.25.7` to pick up the fix for GO-2026-4337 (unexpected session resumption in crypto/tls)
- Updated Dockerfile base image from `golang:1.25.6-bookworm` to `golang:1.25.7-bookworm`
- Updated CI workflow go-version from `1.25.5` to `1.25.7`
- Updated Go version references across README.md, constitution.md, plan.md, .golangci.yml, and specify-rules.mdc to `1.25.7+`

* 2026-02-16 - Fix CI lint stage: use official golangci-lint-action for v2 config compatibility

- Replaced `go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest` (which installs v1.x) with `golangci/golangci-lint-action@v7` (which supports golangci-lint v2 configs)
- The v1 module path does not resolve to v2; the `.golangci.yml` uses `version: "2"` format with `formats:` map under `output`, which v1 cannot parse ("the format is required" error)

* 2026-02-16 - Concurrent throughput overhaul: shard caches to eliminate lock contention

- Refactored ZipPartCache into 64 internal shards (zipPartShard struct with own Mutex, LRU, entries map, singleflight group) to eliminate global lock contention under concurrent access
- Refactored EntryContentCache into 64 internal shards (entryContentShard struct with own RWMutex, LRU, items map, per-shard memory budget) for the same reason
- Fixed ZipIntegrityCache.Check() hot-path write-lock: added RLock guard so exclusive write-lock is only acquired when the path is actually in the failed map
- Updated default ZipCacheMaxOpen from 256 to 2048 (config.go and zip_cache.go)
- Updated default ZipCacheMaxConcurrentOpens from 8 to 64 (config.go and zip_cache.go)
- Added TestZipPartCache_ShardedEviction test verifying per-shard capacity enforcement with 64 shards
- Added TestZipPartCache_ConcurrentMultiLogStress test simulating 45 concurrent logs with 3 parts each
- Updated TestZipPartCache_LRUEviction for sharded architecture (pigeonhole eviction verification)
- Added comprehensive EntryContentCache test suite: GetPut, Disabled, PerShardBudget, Eviction, Invalidate, UpdateInPlace, ConcurrentAccess, NilReceiver
- Added BenchmarkZipPartCache_ConcurrentContention benchmark (45 logs x 3 parts, RunParallel)
- Added BenchmarkEntryContentCache_ConcurrentContention benchmark (500 entries, RunParallel)
- Added BenchmarkZipPartCache_GetParallel_GOMAXPROCS scaling benchmark (1/4/16/64 goroutines)
- Fixed syntax error in metrics.go (missing newline between SetEntryCacheBytes and SetEntryCacheItems)
- Updated README.md with new default values and cache sharding documentation

* 2026-01-30 - Comprehensive performance overhaul for zip file serving

- Reordered ZipReader.OpenEntry to try entry content cache first, then zip part cache (skip os.Stat and integrity check on cache hits)
- Replaced O(n) slice-based LRU in ZipPartCache with container/list.List for O(1) update/evict/remove operations
- Switched ZipIntegrityCache.mu from sync.Mutex to sync.RWMutex with RLock on the read-heavy fast path
- Created EntryContentCache: memory-budgeted LRU cache for decompressed zip entry content (eliminates repeated decompression)
- Added CT_ENTRY_CACHE_MAX_BYTES environment variable (default: 256MiB, set to 0 to disable)
- Reduced verifyZipStructural to central-directory-only validation (removed O(N) per-entry Open loop that caused 65K+ I/O operations per zip)
- Added sync.Pool for io.CopyBuffer to eliminate 32KB heap allocation per response on the hot path
- Replaced linear scan in SelectZipPart with sort.SearchInts binary search (O(log n) vs O(n))
- Added semaphore (golang.org/x/sync/semaphore) to limit concurrent zip.OpenReader calls and prevent I/O storms
- Added CT_ZIP_CACHE_MAX_CONCURRENT_OPENS environment variable (default: 8)
- Added HTTP Cache-Control headers (public, max-age=31536000, immutable) for all archive content responses
- Added Prometheus metrics for entry content cache: hits, misses, evictions, bytes, items
- Updated help text and README.md with new environment variables

* 2026-01-30 - Fix critical performance bugs causing memory explosion and thread starvation

- Fixed ZipPartCache holding global mutex during disk I/O by using singleflight for concurrent zip opens
- Fixed ZipIntegrityCache thundering herd by using singleflight for concurrent integrity verifications
- Removed redundant os.Open file descriptor leak in ZipPartCacheEntry (was holding 2 fds per cached zip)
- Changed default CT_HTTP_WRITE_TIMEOUT from 0 (disabled) to 60s to prevent goroutine accumulation
- Added golang.org/x/sync dependency for singleflight
- Added TestZipPartCache_SingleflightDeduplication test verifying concurrent cache misses are deduplicated
- Added TestZipIntegrityCache_ThunderingHerd test verifying concurrent verifications are deduplicated

* 2026-01-30 - Spec analysis fixes: Go version 1.25.6+, plan dependencies

- Decided documented Go runtime as **Go 1.25.6+** (constitution, plan, README) for consistency (I1)
- Added `github.com/google/certificate-transparency-go/loglist3` to plan "Primary Dependencies" for FR-006 validation traceability (U1)

* 2026-01-21 - Add Prometheus configuration for metrics collection

- Created `prometheus/prometheus.yml` configuration file that automatically discovers and scrapes metrics from ct-archive-serve
- Updated `compose.yml` Prometheus service configuration (fixed duplicate comment, verified service connectivity)
- Updated `spec.md` NFR-014 to document Prometheus integration in compose.yml
- Updated `README.md` to mention Prometheus UI access and configuration

* 2026-01-21 - Rename MONITOR_JSON references to LOGLISTV3_JSON throughout codebase

- Renamed environment variable `CT_MONITOR_JSON_REFRESH_INTERVAL` to `CT_LOGLISTV3_JSON_REFRESH_INTERVAL`
- Renamed config field `MonitorJSONRefreshInterval` to `LogListV3JSONRefreshInterval`
- Renamed types: `MonitorJSONBuilder` → `LogListV3JSONBuilder`, `MonitorJSONSnapshot` → `LogListV3JSONSnapshot`, `MonitorJSONOperator` → `LogListV3JSONOperator`, `MonitorJSONTiledLog` → `LogListV3JSONTiledLog`
- Renamed function `NewMonitorJSONBuilder` → `NewLogListV3JSONBuilder`
- Renamed metrics: `monitorJSONRequestsTotal` → `logListV3JSONRequestsTotal`, `monitorJSONRequestDuration` → `logListV3JSONRequestDuration`
- Renamed metric method `ObserveMonitorJSONRequest` → `ObserveLogListV3JSONRequest`
- Updated all variable names from `monitorJSON` to `logListV3JSON`
- Renamed files: `monitor_json.go` → `loglistv3_json.go`, `monitor_json_test.go` → `loglistv3_json_test.go`
- Renamed test functions: `TestMonitorSnapshotBuilder_*` → `TestLogListV3JSONBuilder_*`
- Renamed test helper: `mustCreateZipForMonitor` → `mustCreateZipForLogListV3`
- Updated all file references in `specs/001-ct-archive-serve/tasks.md` and `plan.md`
- Updated documentation (spec.md, plan.md, tasks.md, README.md, quickstart.md, compose.yml)
- Updated terminology: "monitor JSON" → "loglist v3 JSON" throughout

* 2026-01-21 - Add loglist3 validation requirement and tests for logs.v3.json

- Updated `spec.md` `FR-006` to require validation of generated `/logs.v3.json` output using the `loglist3` library from `github.com/google/certificate-transparency-go/loglist3`
- Added `TestLogListV3JSONBuilder_LogListV3Validation` test that validates generated logs.v3.json can be parsed by loglist3 library
- Updated `TestCompatibility_SmokeTest` to use loglist3 validation for logs.v3.json endpoint
- Updated test data to use valid base64-encoded values for `log_id` and `key` fields (required by loglist3 schema)
- Added dependency on `github.com/google/certificate-transparency-go` v1.3.2

* 2026-01-21 - Align ZIP integrity verification scope; document trusted forwarded headers

- Updated `spec.md` `FR-013` to require ZIP structural validity checks including central directory/EOCD and local file header verification (without reading entry bodies)
- Updated `specs/001-ct-archive-serve/contracts/http.md` to document `CT_HTTP_TRUSTED_SOURCES` gating for `X-Forwarded-*` in `/logs.v3.json` URL formation

* 2026-01-21 - Clarify forwarded-header trust gating; specify issuer fingerprint validation

- Updated `specs/001-ct-archive-serve/plan.md` to explicitly describe `CT_HTTP_TRUSTED_SOURCES` gating for `X-Forwarded-*` during `/logs.v3.json` URL formation
- Updated `specs/001-ct-archive-serve/spec.md` Edge Cases to specify issuer `<fingerprint>` validation (non-empty lowercase hex; otherwise `404`)

* 2026-01-22 - Complete Phase 4-5 implementation: tile/issuer handlers, request logging, compatibility tests, ZipPartCache performance optimization

- Implemented hash tile handler `/<log>/tile/<L>/<N>[.p/<W>]` (T031): supports all tile levels, partial tiles, correct zip selection math
- Implemented data tile handler `/<log>/tile/data/<N>[.p/<W>]` (T032): correct zip selection, partial tile support
- Implemented issuer handler `/<log>/issuer/<fingerprint>` (T034): validation, correct Content-Type, 404/503 handling
- Implemented HTTP request logging (T035): structured JSON logs, verbose mode for 2xx, always log non-2xx, includes X-Forwarded-* headers
- Added compatibility smoke test (T036): verifies all major endpoints work correctly
- Implemented ZipPartCache (T037-T038): bounded LRU cache for open zip handles and entry indices, avoids repeated central directory parsing
- Added concurrent cache tests with race detection (T039): verifies thread-safety under concurrent access
- Added performance benchmarks (T040): zip reader and cache benchmarks with pprof guidance
- Updated internal README.md (T041): comprehensive documentation of env vars, routing, logging, metrics, performance tuning
- Updated top-level README.md (T042): added CLI flags section, improved development documentation

* 2026-01-21 - Implement Phase 2-3 core functionality: HTTP server, monitor.json, checkpoint/log.v3.json handlers

- Implemented HTTP method policy enforcement (T017-T018): GET/HEAD support, 405 for unsupported methods, 404 for unknown routes
- Implemented CLI flags and process wiring (T019): -h/--help, -v/--verbose, -d/--debug, HTTP server timeouts/limits configuration
- Implemented publicBaseURL derivation (T020-T021): trusted-source gating, X-Forwarded-* header handling, comma-separated list parsing
- Implemented logs.v3.json builder (T022-T025): extract log.v3.json, check has_issuers, deterministic sort, periodic refresh loop, 503 on refresh failure
- Implemented zip selection math (T026-T027): hash tiles (L=0/1/2), data tiles, shared metadata (L>=3) selection
- Implemented checkpoint and log.v3.json handlers (T028-T029): serve from 000.zip with correct Content-Type, 404/503 handling, HEAD support
- Added GetAllLogs() method to ArchiveIndex for logs.v3.json building
- Added SelectZipPart() method to ArchiveIndex for tile zip selection

* 2026-01-21 - Clean up plan.md: reduce duplication and clarify implementation notes

- Consolidated duplicate zip integrity descriptions across Summary, Constraints, Implementation Notes, and Core components sections
- Clarified X-Forwarded-* header trust mechanism in Implementation Notes (explains `CT_HTTP_TRUSTED_SOURCES` IP matching)
- Improved formatting and consistency in Implementation Notes section (added bold labels for each note)
- Made zip integrity verification description more concise while maintaining clarity

* 2026-01-21 - Enhance LoadConfig documentation with usage pattern

- Enhanced `LoadConfig()` function documentation in `internal/ct-archive-serve/config.go` with detailed usage example, error handling guidance, and clarification on when to use it vs `parseConfigFromMap` for testing

* 2026-01-21 - Recreate missing zip_reader.go; add public LoadConfig API

- Recreated `internal/ct-archive-serve/zip_reader.go` with `NewZipReader` and `OpenEntry` implementation matching test API (fixes blocking tasks T015/T016/T031/T032/T038)
- Added public `LoadConfig()` function in `internal/ct-archive-serve/config.go` for production use (reads from `os.LookupEnv`)

* 2026-01-21 - Complete API requirements checklist; clarify archive layout and request→zip entry mapping

- Updated `specs/001-ct-archive-serve/spec.md` to clarify: `NNN.zip` naming convention, startup refresh expectation for `/monitor.json`, tile level `<L>` bounds, and explicit request-suffix → zip-entry mapping for `/<log>/...` endpoints
- Completed `specs/001-ct-archive-serve/checklists/api.md` (PR gate) with notes linking each checklist item to the relevant spec sections

* 2026-01-21 - Clarify monitor.json refresh and log collision behavior; add observability tasks

- Updated `spec.md` to define `/monitor.json` refresh failure behavior (`503` until the next successful refresh) and to define `<log>` collision handling as a startup configuration error
- Updated `plan.md` and `tasks.md` to add explicit tasks for resource observability gauges and for tests covering refresh failures and `<log>` collisions
- Updated CI to run `go test -race ./...` to align with concurrency-safety verification in the task plan

* 2026-01-21 - Enforce Trivy scanning in CI and close NFR-013/014/015 task gaps

- Updated `.github/workflows/ci.yml` to run Trivy (`aquasecurity/trivy-action`) as part of CI, alongside `golangci-lint` and `govulncheck` (NFR-011)
- Updated `specs/001-ct-archive-serve/tasks.md` to explicitly track/verify existing CI workflows and container artifacts (NFR-013/014/015)

* 2026-01-21 - Clean up constitution scope for ct-archive-serve

- Updated `.specify/memory/constitution.md` to align “integrity verification” with `ct-archive-serve` (ZIP structural integrity checks only; Merkle/inclusion verification is out of scope for serving paths)
- Made outbound network-call guidance conditional to avoid imposing CT-client retry/backoff requirements on a filesystem-backed HTTP server
- Deleted legacy `.speckit.constitution` (unused by speckit commands and contained ctlogtools-specific placeholders/guidance)

* 2026-01-21 - Regenerate implementation task list for ct-archive-serve

- Rewrote `specs/001-ct-archive-serve/tasks.md` to be dependency-ordered by phase/user story, with strictly sequential task IDs and required `[P]`/`[US#]` labels
- Added/clarified tasks to align with current `spec.md` and `contracts/http.md` (method policy, trusted forwarded headers, zip integrity 503 behavior, and low-cardinality metrics)

* 2026-01-21 - Restore plan.md alignment with latest spec decisions

- Restored missing `plan.md` details for HTTP method policy (`FR-002a`), deterministic `/monitor.json` ordering, tile `<N>` encoding (`FR-008a`), and zip-integrity-driven `503` behavior (`FR-013`)
- Updated the planned source file list in `plan.md` to include `zip_cache.go`, `metrics.go`, and `logger.go`
- Updated the `plan.md` Summary to explicitly mention the `503` behavior for incomplete zip parts

* 2026-01-21 - Define zip integrity verification and 503 behavior for in-progress torrent downloads

- Added `FR-013` zip integrity rules (passed/failed caches, 5m failed TTL via `CT_ZIP_INTEGRITY_FAIL_TTL`, 503 on integrity failure)
- Updated HTTP contract and checklist to document 503 behavior for temporarily unavailable zip parts
- Added tasks to implement and test zip integrity caching and expiry semantics
- Updated spec docs (`plan.md`, `research.md`, `quickstart.md`) to describe the structural validity check approach for zip integrity

* 2026-01-21 - Define HTTP method policy and reduce task duplication

- Added explicit HTTP method policy (`GET`/`HEAD`; other methods return `405` with `Allow: GET, HEAD`)
- Deduplicated tasks by making `T013` and `T031` focus on wiring/usage rather than env var definition/parsing

* 2026-01-21 - Clarify Static-CT tile URL encoding and deterministic monitor.json output

- Made `/monitor.json` output deterministic by requiring a stable `tiled_logs` ordering
- Fixed `/monitor.json` example URLs to match the specified `publicBaseURL + "/<log>"` rule
- Specified the standard tlog "groups-of-three" tile index path encoding and aligned contracts/tasks/checklist

* 2026-01-21 - Default container port 8080 and non-root runtime

- Updated `ct-archive-serve` container defaults to listen on TCP/8080 and run as `nobody/nogroup`
- Updated `Dockerfile` to `EXPOSE 8080` and set `USER 65534:65534`
- Updated `compose.yml`, `README.md`, and spec/plan/tasks docs to reflect port publishing (e.g. `-p 80:8080`)

* 2026-01-21 - Migrate ct-archive-serve spec set into ct-archive-serve repo

- Relocated the ct-archive-serve specification, plan, tasks, and supporting docs into `specs/001-ct-archive-serve/`
- Updated internal references from the prior `007-*` naming to `001-ct-archive-serve` across spec artifacts
- Aligned requirements to permit upstream CT libraries for Static-CT/C2SP interactions while keeping stdlib-first guidance
- Added `go.mod`, `.golangci.yml`, and a minimal `Makefile` to support `go test`, `golangci-lint`, and optional `govulncheck`/`trivy` checks in this repository
- Updated documented Go target/runtime to Go 1.25.5+ (spec plan, constitution, README, tooling comments)
- Added GitHub Actions workflows to validate/test/lint and to build+publish a container image to GHCR
- Added a `Dockerfile` and minimal placeholder `cmd/` + `internal` scaffolding to support early CI and image builds
- Added `compose.yml` and documented container-based operation in `README.md` (docker run + docker/podman compose examples)
- Updated repo `README.md` to describe purpose and spec-driven workflow

