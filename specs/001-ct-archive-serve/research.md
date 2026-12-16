# Research: ct-archive-serve

## Source archive format

`ct-archive-serve` targets zip archives produced by `photocamera-archiver` (Sunlight), which creates a set of zip files containing Static-CT monitoring assets:

- `checkpoint`
- `log.v3.json`
- `issuer/<sha256hex>`
- `tile/<L>/<N>[.p/<W>]` (where `<N>` uses tlog "groups-of-three" decimal path encoding and may span multiple path segments)
- `tile/data/<N>[.p/<W>]` (where `<N>` uses tlog "groups-of-three" decimal path encoding and may span multiple path segments)

The archiver splits a log into subtree zip files. Each zip contains one level-2 tile (and everything below it), plus shared metadata (checkpoint/log info/issuers/high-level tiles).

## Seekable zip access requirement

`photocamera-archiver` intentionally creates seekable zip files so consumers can retrieve individual entries without reading or decompressing the entire zip.

`ct-archive-serve` must therefore:

- open zip parts from a seekable backing store (random access),
- use zip metadata to locate the entry,
- read/decompress only the bytes for the requested entry (plus required metadata).

Go's standard-library `archive/zip` supports this pattern (`zip.OpenReader`/`zip.NewReader` over an `io.ReaderAt` map entry names to offsets through the central directory, and `(*zip.File).Open()` decompresses one entry). The first implementation used it.

The current implementation parses the central directory itself into a compact `PartIndex` instead (`part_index.go`), because:

- `archive/zip` does not expose each entry's local header offset, which is needed to read an entry's local header and data in **one** request when the part is an S3 object (`spec.md` `FR-014`), rather than several small reads.
- Its per-entry `*zip.File` costs several hundred bytes; a full part has about 132k entries, so `PartIndex` (about 60 B per entry) cuts index memory several times over.
- Serving a Deflate data tile as gzip (`spec.md` `NFR-004a`) needs the raw stored bytes, the CRC-32 and the sizes, which the index has directly.

`PartIndex` is tested against `archive/zip` on the same archives (an oracle test) and fuzzed. Deflate entries are inflated with `compress/flate` and checked against the central directory's size and CRC-32; data tiles sent as gzip are not inflated, and their CRC-32 is checked by the client's gzip decoder.

## Zip integrity verification during torrent downloads

Because archive zip parts may be **present but incomplete** while a torrent client is still downloading, `ct-archive-serve` treats zip integrity as a structural validity problem (not content verification):

- Loading the part's `PartIndex` parses the end-of-central-directory record (and ZIP64 records) and every central directory header; any inconsistency fails the part.
- Each entry's local file header is checked against the index when the entry is read, which also catches a part replaced or truncated after its index was loaded.

This is fast relative to full extraction/decompression, and it detects truncated/cut-off zips reliably, because the central directory is written last. A part that fails is remembered for `CT_ZIP_INTEGRITY_FAIL_TTL` per `spec.md` `FR-013` so the server retries once a download completes. Errors reading from the store (I/O, S3 timeouts) are not integrity failures: they answer `503` for that request only.

## Zip selection for tile requests

Static-CT tiles use tile height 8, width 256. For hash tiles:

- A tile at level \(L\) and index \(N\) covers leaf range:
  - start = \(N \cdot 256^{L+1}\)
  - end   = \((N+1) \cdot 256^{L+1}\)

`photocamera-archiver` splits the log by level-2 tiles, each spanning \(256^3\) leaves.

Therefore, for requests where \(L \le 2\) (and for data tiles), the subtree zip index can be derived from the leaf start:

- `zipIndex = floor(leafStart / 256^3)`
- equivalently:
  - for data tiles (`tile/data/<N>`): `zipIndex = N / 65536`
  - for level 0 tiles: `zipIndex = N / 65536`
  - for level 1 tiles: `zipIndex = N / 256`
  - for level 2 tiles: `zipIndex = N`

For \(L \ge 3\), `photocamera-archiver` includes those tiles in every zip, so `ct-archive-serve` can serve them from any zip (prefer `000.zip` when present).

## Real-world directory layout

An observed archive layout is:

- `CT_ARCHIVE_PATH/<logFolder>/000.zip`
- `CT_ARCHIVE_PATH/<logFolder>/001.zip`
- …

There may also be non-zip files (e.g. `*_meta.sqlite`, `*_meta.xml`, padding files). These should be ignored by archive discovery.

## logs.v3.json generation

`ct-archive-serve` also exposes `GET /logs.v3.json` as a generated log list for the archives currently present on disk.

The intended output shape matches a CT log list v3 schema used by Static-CT tooling, at minimum:

- `operators[0].logs` = `[]`
- `operators[0].tiled_logs` populated from each discovered archive folder’s `000.zip` → `log.v3.json`, with:
  - `submission_url` and `monitoring_url` set to `<publicBaseURL>/<log>` where `<publicBaseURL>` is derived from the incoming `/logs.v3.json` request headers (`Host`, and `X-Forwarded-Host`/`X-Forwarded-Proto` when present)
  - `<log>` derived by stripping the `CT_ARCHIVE_FOLDER_PATTERN` prefix (e.g. `ct_*` → strip `ct_`)

Operator identity fields (`operators[].name`, `operators[].email`) are informational for this use-case; consumer validation focuses on log entry URL fields and key/log_id consistency.

A reference example exists in `testing/ct-monitor-archive.json`.

### has_issuers rule

For parity with the proof-of-concept script, `has_issuers` is derived from the `000.zip` contents:

- `has_issuers = true` if and only if `000.zip` contains at least one entry with name prefix `issuer/`
- otherwise `has_issuers = false`

## Performance under extreme load (large working set)

The performance goal for `ct-archive-serve` is to remain “hardware-limited” under extreme load (primarily constrained by disk throughput, zip decompression CPU, and network writes), including **large working-set** access patterns where requests are spread across many zip parts and many distinct tiles.

Implications for design:

- **No request-path rescans**: archive discovery and zip part enumeration must happen outside the request hot path (startup and periodic refresh), so serving a request does not perform directory walking/globbing.
- **Bounded zip state reuse**: repeatedly opening zip parts and re-parsing central directories can become an avoidable bottleneck; cache (bounded/LRU) the open zip parts and their entry indices to reduce per-request overhead.
- **Bounded resources**: any caching must be capped (e.g., maximum open zip parts) and must evict cleanly to support large working sets without unbounded growth.

