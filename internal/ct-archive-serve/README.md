# ct-archive-serve Internal Package

This package contains the core implementation of `ct-archive-serve`, an HTTP server for serving Static-CT assets directly from `photocamera-archiver` zip archives.

## Environment Variables

See the top-level `README.md` for a complete list of environment variables. Key variables include:

- `CT_ARCHIVE_PATH`: Path to the archive directory containing log folders
- `CT_ARCHIVE_FOLDER_PATTERN`: Pattern for matching log folders (e.g., `ct_*`)
- `CT_LOGLISTV3_JSON_REFRESH_INTERVAL`: Interval for refreshing `/logs.v3.json` (default: 10m)
- `CT_ARCHIVE_REFRESH_INTERVAL`: Interval for refreshing archive index (default: 5m)
- `CT_ZIP_CACHE_MAX_OPEN`: Maximum number of zip parts kept open with their central directory index (default: 2048)
- `CT_ZIP_CACHE_MAX_CONCURRENT_OPENS`: Maximum concurrent index loads (default: 64)
- `CT_ENTRY_CACHE_MAX_BYTES`: Maximum bytes of entry content to cache (default: 256MiB, set to 0 to disable). Data tiles are cached gzip-encoded, other entries decompressed.
- `CT_ZIP_INTEGRITY_FAIL_TTL`: TTL for failed zip integrity checks (default: 5m)
- `CT_DATA_TILE_GZIP`: Serve Deflate data tiles gzip-encoded without recompressing (default: true). Set to false to send them decompressed.
- `CT_ARCHIVE_BACKEND`: `local` (default) or `s3`; the `s3` backend is configured with `CT_ARCHIVE_S3_*` (see the top-level `README.md`)
- `CT_HTTP_*`: HTTP server timeout and limit configuration

## Routing Summary

The server supports the following routes:

- `GET /logs.v3.json`: CT log list v3 compatible JSON
- `GET /metrics`: Prometheus metrics
- `GET /<log>/checkpoint`: Log checkpoint (text/plain)
- `GET /<log>/log.v3.json`: Log metadata (application/json)
- `GET /<log>/tile/<L>/<N>[.p/<W>]`: Hash tiles (application/octet-stream)
- `GET /<log>/tile/data/<N>[.p/<W>]`: Data tiles (application/octet-stream)
- `GET /<log>/issuer/<fingerprint>`: Issuer certificates (application/pkix-cert)

All routes support `GET` and `HEAD` methods. Other methods return `405 Method Not Allowed`.

## Zip Integrity Behavior

When a zip part exists but its central directory cannot be loaded (e.g., still downloading via torrent), the server returns HTTP `503` (Service Temporarily Unavailable). Parts that fail these checks are remembered for `CT_ZIP_INTEGRITY_FAIL_TTL` (default: 5 minutes) and retried after that, so a part becomes available once it is complete. If an entry's local header no longer matches the index, or an S3 object's ETag changed (the part was replaced), the request gets `503` and the part's index is reloaded on the next request. Errors reading from the store (I/O errors, S3 timeouts) answer `503` for that request only, and keep the part's index.

## Serving Entries: Deflate and gzip

The top-level `README.md` ("Compression: zip, Deflate and gzip") documents the behaviour for operators. In code:

- `part_index.go` parses a part's central directory into a `PartIndex` (offset, sizes, method, CRC-32 per entry); `part_cache.go` keeps indexes of open parts; `part_store.go` (local files) and `s3_store.go` (S3 ranged GETs) read the bytes.
- `ZipReader.OpenEntryGzip` (data tiles, `CT_DATA_TILE_GZIP=true`): for a Deflate entry it reads the local header and stored bytes (`readRaw`, or `streamGzip` when there is no entry cache) and frames them as a gzip member: `gzipHeader`, the stored DEFLATE bytes, then the CRC-32 and size from the index. It does not inflate, so it does not check the CRC-32; the client's gzip decoder does. Stored entries fall back to the decompressed path. Gzip-framed bytes are cached under `entryName + gzipCacheKeySuffix`, apart from decompressed copies.
- `ZipReader.OpenEntry` (every other asset, and data tiles with `CT_DATA_TILE_GZIP=false`): `readDecompressed` inflates Deflate entries and checks the size and CRC-32 against the index; a mismatch is `ErrZipTemporarilyUnavailable` (`503`) and drops the part.
- `StatEntryGzip` and `StatEntry` answer `HEAD` from the index alone. Both paths check the local file header against the index (`checkLocalHeader`).
- `Server.openDataTile` and `Server.statDataTile` pick the path from `Config.DisableDataTileGzip`. `Accept-Encoding` is never consulted.

## Logging Policy

- **Non-2xx responses**: Always logged (INFO for 3xx/4xx, WARN for 4xx, ERROR for 5xx)
- **2xx responses**: Logged only when verbose mode is enabled (`-v`/`--verbose` flag)
- **Log format**: Structured JSON with fields: method, path (decoded), uri (raw request target as sent, still percent-encoded and with the query; client-supplied values are escaped by `sanitizeLogValue` in logsafe.go: non-printable and non-ASCII bytes become `\xHH`, max 2048 bytes), status, duration_ms, log (when applicable), x_forwarded_host, x_forwarded_proto

## Metrics Policy

Metrics are low-cardinality to avoid metric explosion:

- `/logs.v3.json` requests: Aggregate counters and histograms (no labels)
- `/<log>/...` requests: Per-log aggregates (labeled by `log` only)
- Resource observability: Gauges for discovered logs/zip parts, cache size, integrity pass/fail counts (no per-request labels)

## Performance Tuning

### Benchmarks

Run performance benchmarks:

```bash
go test -bench=. ./internal/ct-archive-serve
```

### Profiling

Profile CPU usage:

```bash
go test -bench=BenchmarkZipReader_OpenEntry -cpuprofile=cpu.prof ./internal/ct-archive-serve
go tool pprof cpu.prof
```

Profile memory allocations:

```bash
go test -bench=BenchmarkZipReader_OpenEntry -memprofile=mem.prof ./internal/ct-archive-serve
go tool pprof mem.prof
```

Profile mutex contention:

```bash
go test -bench=BenchmarkZipReader_OpenEntry -mutexprofile=mutex.prof ./internal/ct-archive-serve
go tool pprof mutex.prof
```

### Cache Architecture

Zip parts are read through a `PartStore` (local files today). `PartCache` keeps opened parts with a compact index of their central directory: entries sorted by name, about 40 bytes plus the name per entry, so roughly 8 MB for a full 132k-entry part. Loading the index takes two reads (the end of the part, then the central directory); serving an entry then takes one read of its local header and data. Parts are reference counted, so a part evicted from the cache is closed only after in-flight reads finish.

Both `PartCache` and `EntryContentCache` are internally sharded (64 shards by default) using FNV-1a hashing. Under high concurrency (e.g., 45+ simultaneous log downloads), each goroutine almost always hits a distinct shard, reducing lock contention to near zero compared to a single global lock.

### Cache Tuning

Adjust `CT_ZIP_CACHE_MAX_OPEN` based on:
- Available file descriptors
- Working set size (number of distinct zip parts accessed)
- Memory constraints

Higher values improve performance for hot zip parts but increase memory and file descriptor usage.

Adjust `CT_ENTRY_CACHE_MAX_BYTES` based on:
- Available memory
- Working set size (number of frequently accessed decompressed entries)
- Set to `0` to disable entry caching entirely

The memory budget is distributed evenly across all 64 shards (e.g., 256MiB total = 4MiB per shard).
