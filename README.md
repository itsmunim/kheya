# Kheya

![Kheya logo](docs/logo.svg)

![Coverage](docs/coverage.svg)

> **খেয়া (kheya)** — Bengali for "ferry" or "ferryboat": a small boat that carries you across the river and on to where you are going.

Kheya is a small, stateless static-site server for private S3-compatible object storage (Cloudflare R2 included). It maps Host headers to sites in a bucket, serves objects through signed upstream requests, and never exposes bucket credentials or listing to clients.

## Table of Contents

- [Features](#features)
- [Get started](#get-started)
- [Local demo](#local-demo)
- [Configuration](#configuration)
- [Request semantics](#request-semantics)
- [Upstream operations](#upstream-operations)
- [Benchmark report](#benchmark-report)
- [Operations](#operations)
- [Integration test and R2 setup](#integration-test-and-r2-setup)
- [Scope](#scope)

## Features

- JSON configuration from a local file, a directory of per-site JSON files, or an HTTP(S) URL; atomic reload via `SIGHUP` or optional polling (`-config-refresh`).
- Exact and single-level wildcard (`*.example.com`) host routing, multiple sites per bucket/prefix.
- Directory indexes, custom 404 objects, SPA fallback, permanent redirects, per-path response headers, CORS, forward-auth.
- Optional release pointer manifest (`.kheya/_manifest.json`) for atomic rollout switching and rollback under immutable release prefixes.
- Precompressed `.br`/`.gz` variants when `precompressed` is enabled and the client advertises support.
- Streaming GET/HEAD, single byte ranges, conditional requests, `If-Range` validation, upstream error sanitization.
- Bounded local-disk cache (size, object-size cap, TTL) for GET responses.
- Prometheus text metrics, JSON request logs, request IDs, health/readiness endpoints.
- Graceful shutdown, upstream concurrency limit, TLS verification options and custom CA for upstream.

## Get started

### Use the Docker image

For production, pull an explicit version tag rather than `latest`.

```sh
docker pull ghcr.io/itsmunim/kheya:v0.2.0

cp .env.example .env                 # fill in R2_ACCESS_KEY and R2_ACCESS_SECRET
cp examples/config.json config.json  # set storage.endpoint, bucket, prefix, and hosts

docker run --rm -p 8080:8080 --env-file .env \
  -v "$PWD/config.json:/etc/kheya/config.json:ro" \
  ghcr.io/itsmunim/kheya:v0.2.0 \
  -config /etc/kheya/config.json
```

The image runs as non-root (`65532`) with a writable `/var/cache/kheya` directory for the optional local cache, so the example config works as-is. No writable volume is required; if you run with a read-only root filesystem, mount an `emptyDir`/tmpfs at `cache.dir` (or disable `cache`). Point the hostnames in `config.json` at the container and put TLS in front at your edge, or test locally with `curl -H 'Host: docs.example.com' http://127.0.0.1:8080/`. To mount a directory of per-site configs instead, mount it at `/etc/kheya` and pass `-config /etc/kheya`; see [Directory configuration](#directory-configuration).

### Build from source

Requires Go 1.25 or newer.

```sh
cp .env.example .env   # then fill in real values; .env is gitignored
set -a; . ./.env; set +a
make build
./bin/kheya -config examples/config.json
```

Run tests and coverage:

```sh
make test
make cover
go vet ./...
```

Run the optional benchmarks:

```sh
make bench
```

## Local demo

`examples/local/` contains a four-site demo backed by one shared R2 bucket (`kheya-local-demo` by default). The fixtures are plain files under `examples/local/sites/`; the seed script uploads them under `sites/<site>/` and also generates `.br`/`.gz` siblings for compressible files.

| Host | Site behavior |
| --- | --- |
| `abc.local` | Static site with directory index, custom 404, `/old` redirect, byte-range file, precompressed assets, immutable asset headers. |
| `bbc.local` | SPA fallback for extensionless routes, `/docs` redirect, custom 404 for asset-like paths, CORS preflight, precompressed assets. |
| `k.local`, `www.k.local` | Exact + `*.k.local` wildcard matching, plain text object, custom 404, custom response header. |
| `secure.local` | Forward-auth demo: `401` without `X-Forwarded-User`, `200` with the header. |

### Prerequisites

- Node.js 22+ (`.br`/`.gz` generation and the seed script) and AWS CLI v2 on `PATH`.
- A `.env` in the repo root with the endpoint and keys. Copy `.env.example` and fill it in; `.env` is gitignored:

```sh
R2_ENDPOINT=https://<account-id>.r2.cloudflarestorage.com
R2_ACCESS_KEY=<access-key>
R2_ACCESS_SECRET=<secret-key>
```

The seed script reads this file directly. `make demo-run` also loads it so Kheya can sign upstream requests; if you use separate read-only keys for serving, seed first with write/admin keys, then update `.env` to the read-only keys before starting Kheya.

### Run with the default bucket

```sh
# 1. Map the demo hosts to localhost (idempotent; needs sudo on macOS/Linux)
grep -q 'abc.local' /etc/hosts || sudo tee -a /etc/hosts < examples/local/hosts.txt

# 2. Upload fixtures and render .local/config.json
node examples/local/seed.mjs   # or: make demo-seed

# 3. Build and start Kheya (loads .env and runs in the foreground)
make build
make demo-run
```

Open `http://abc.local:8080`, `http://bbc.local:8080`, `http://k.local:8080`, `http://www.k.local:8080`, or `http://secure.local:8080`. Secure Local requires a header, for example:

```sh
curl -i http://secure.local:8080/ -H 'X-Forwarded-User: demo-user'
```

If `/etc/hosts` is not mapped yet, test with curl `--resolve`:

```sh
curl -i --resolve abc.local:8080:127.0.0.1 http://abc.local:8080/old
curl -i --resolve abc.local:8080:127.0.0.1 -H 'Range: bytes=0-9' http://abc.local:8080/range.txt
curl -i --resolve bbc.local:8080:127.0.0.1 http://bbc.local:8080/dashboard
curl -i --resolve k.local:8080:127.0.0.1 http://k.local:8080/
curl -i --resolve www.k.local:8080:127.0.0.1 http://www.k.local:8080/
curl -i --resolve secure.local:8080:127.0.0.1 http://secure.local:8080/
```

### Use an existing bucket or credentials someone gave you

Set `KHEYA_DEMO_BUCKET` to the bucket you have access to, and optionally set `KHEYA_DEMO_PREFIX` (default `sites`) to choose where the demo objects live inside that bucket:

```sh
KHEYA_DEMO_BUCKET=shared-demo-bucket \
KHEYA_DEMO_PREFIX=demos/kheya \
  node examples/local/seed.mjs

make build
make demo-run
```

- The seed script checks `HeadBucket` first. If the bucket already exists it does **not** call `CreateBucket`; it needs list/put/delete access on the chosen prefix (and `HeadBucket`). Bucket create/delete permission is only needed if the bucket is missing.
- Uploads go only under `<prefix>/<site>/`; the rendered endpoint, bucket, and prefix are written to `.local/config.json` (gitignored) and remembered in `.local/demo.json` for cleanup.
- `make demo-seed` and `make demo-clean` read `.env` directly. To serve with different credentials, update `.env` after seeding; `make demo-run` loads the updated values.

### Cleanup

```sh
node examples/local/seed.mjs --delete   # or: make demo-clean
```

Cleanup removes only objects under the seeded prefix. It deletes the bucket only if the seed script created it and no other objects remain; a pre-existing bucket is left in place. Set `KHEYA_DEMO_BUCKET` / `KHEYA_DEMO_PREFIX` when cleaning if you seeded a non-default target and `.local/demo.json` is unavailable. The seed script needs write/delete permission; use read-only credentials for the running server in production.

## Configuration

The config is strict JSON: unknown fields are rejected. Durations are strings such as `"10s"` or `"1m"`.

`-config` accepts a single JSON file, a directory of per-site JSON files, or an HTTP(S) URL.

### Directory configuration

Point `-config` at a directory, for example a Kubernetes ConfigMap volume mount. Shared settings live in an optional `config.json`; each other `*.json` file directly in the directory is one site definition. A `sites/` subdirectory is also scanned for site files.

```text
/etc/kheya/
  config.json          # optional shared settings: listen, storage, cache, timeouts, ...
  docs.json            # one Site object: id, hosts, bucket, prefix, ...
  blog.json
  sites/               # optional
    extra.json
```

- `config.json` uses the same top-level schema as a single-file config; `sites` may be omitted or empty, and any inline sites are included as well.
- Each site file uses the fields from the [Site fields](#site-fields) table below. Global fields belong in `config.json`.
- Files are loaded in sorted order. Hidden files/directories (including Kubernetes `..data` symlink metadata) and non-`.json` files are ignored; symlinked config files are followed.
- If `config.json` is absent, server-wide defaults apply; at least one site is still required.
- Any invalid config file fails the whole load. Reloads re-scan the directory, so edits, additions, and removals take effect on `SIGHUP` or `-config-refresh` polling, while keeping the last good snapshot on failure.

See `examples/config.d/` for a multi-site directory example. The Kubernetes manifest in `deploy/k8s.yaml` mounts `config.json` plus per-site files as a directory.

Top-level fields:

| Field | Default | Meaning |
| --- | --- | --- |
| `listen` | `":8080"` | TCP listen address. Kheya serves plain HTTP; terminate TLS at the edge. |
| `storage` | required | S3-compatible endpoint and credentials source. |
| `cache` | disabled when `dir` is empty | Local-disk cache settings. |
| `sites` | required in single-file mode | At least one site definition; site files supply entries in directory mode. |
| `shutdownTimeout` | `"10s"` | Graceful HTTP shutdown deadline. |
| `readHeaderTimeout` | `"5s"` | HTTP server header read timeout. |
| `idleTimeout` | `"60s"` | HTTP keep-alive idle timeout. |
| `maxConcurrentUpstreams` | unlimited when `0` | Maximum simultaneous storage operations. |

`storage` fields:

| Field | Meaning |
| --- | --- |
| `endpoint` | S3 API URL, for example `https://<account-id>.r2.cloudflarestorage.com`. |
| `region` | AWS region or `auto` (default). |
| `pathStyle` | Use path-style addressing; defaults to `true` for R2 compatibility. |
| `accessKeyEnv`, `secretKeyEnv` | Environment variables holding static credentials. If omitted, the AWS SDK default chain is used. |
| `credentialsFile`, `credentialsProfile` | Optional shared credentials file/profile. |
| `caFile`, `insecureSkipVerify` | Optional custom CA bundle or upstream TLS verification override. |

`cache` fields: `dir`, `maxBytes` (default 64 MiB), `maxObjectBytes` (default 1 MiB), `ttl` (default `60s`). Objects larger than `maxObjectBytes` are streamed and not cached. Cache entries are reusable across requests and stored atomically.

### Site fields

| Field | Meaning |
| --- | --- |
| `id` | Unique site identifier used in logs. |
| `hosts` | Exact hostnames and/or `*.suffix` wildcard hosts. Overlapping hosts are rejected. |
| `bucket`, `prefix` | Bucket and optional key prefix (leading/trailing slashes trimmed). |
| `index` | Directory index object; default `index.html`. |
| `spaFallback` | Object served when an extensionless path does not exist. |
| `spaFallbackAssets` | When true, SPA fallback also applies to paths that look like files. Default false. |
| `notFoundObject` | Object served as the body for 404 responses when present. |
| `precompressed` | Enables `.br`/`.gz` sibling lookup according to `Accept-Encoding`. Default false. |
| `headers` | Map of path pattern to response headers. Exact paths or a trailing `/*` prefix are supported. |
| `redirects` | Map of clean request paths to redirect targets, returned as `301`. |
| `cors` | Enables `OPTIONS` preflight and `Access-Control-Allow-Origin: *` plus exposure headers on GET/HEAD. |
| `auth` | `{"type":"forward","header":"X-Forwarded-User"}` rejects requests without a non-empty trusted header with `401`. |

See `examples/config.json` for a complete single-file example.

## Request semantics

- Only `GET`, `HEAD`, and `OPTIONS` are accepted. `OPTIONS` is accepted only on CORS-enabled sites.
- Paths are resolved under the site prefix. Traversal (`..`), encoded separators/dots, backslashes, NUL bytes, and malformed encodings are rejected before any upstream request.
- If `<prefix>/.kheya/_manifest.json` exists, its `location` is prepended to every object lookup for the site. Requests to `/.kheya` and its contents are never served.
- A path ending in `/` maps to the index object. A path without an extension also tries a directory index if needed.
- For GET/HEAD misses, Kheya optionally tries the SPA fallback (extensionless paths by default), then the custom 404 object, and otherwise returns a plain 404 without upstream XML details.
- Precompressed variants are selected before serving the original object when enabled and accepted by the client. `Vary: Accept-Encoding` and `Content-Encoding` are set by Kheya.
- Range and conditional headers are forwarded to upstream; only single byte ranges are supported. `If-Range` is validated with an upstream HEAD when necessary. Upstream `4xx` responses that are not safe to expose (for example auth/ACL failures) are mapped to `502`.
- Cacheable GET responses are stored only when allowed by site/config rules; partial or aborted streams are not cached.
- Upstream network/5xx failures return a plain `502` and are logged with request ID and site ID.
- `/healthz`, `/readyz`, and `/metrics` are intentionally unauthenticated and ignore host routing. Restrict them at the network/ingress layer; do not expose `/metrics` publicly.
- Config reload swaps the site snapshot atomically. Invalid reloads keep the previous config and increment the reload-failure metric.

### Release pointer manifest

Kheya supports an optional pointer file at `<prefix>/.kheya/_manifest.json`:

```json
{
  "version": 1,
  "location": "rollouts/01JABC123",
  "previousLocations": ["rollouts/01JABC000"]
}
```

- `location` is a relative object prefix under the site prefix. It must not start or end with `/`, contain `..`/`.` segments, backslashes, NUL/control characters, `?`, or `#`.
- `previousLocations` is optional metadata for publishers; Kheya validates entries but only serves `location`. It never falls back between locations per request.
- If the manifest is absent, Kheya serves from the site prefix root as before.
- If the manifest is invalid or unreadable and no previous pointer has been loaded, Kheya returns `502`. Once a pointer has been loaded, refresh failures keep serving the last known location.
- Parsed pointers are cached in memory for one second per site; the cache is keyed by site ID, bucket, and prefix. A missing manifest is also cached for that interval.
- Object response caching keys include the resolved location prefix, so a pointer switch does not reuse cached objects from another release.

## Upstream operations

Typical R2/S3 operation counts per request (no listing is ever issued):

| Case | Upstream calls |
| --- | --- |
| Cache hit GET | 0 |
| Cache miss GET | 1 `GetObject` |
| HEAD | 1 `HeadObject` |
| Range or conditional GET | 1 `GetObject` |
| Range with `If-Range` | 1 `HeadObject` + 1 `GetObject` |
| SPA/404 fallback hit | 1 try per candidate until found |
| Release manifest lookup | 1 `GetObject` at most once per second per site; cached otherwise |
| Redirect, preflight, unknown host, traversal, `/.kheya/*` | 0 |

The local cache caps object size and never caches partial, private/no-store, authenticated, or aborted streams. The integration test exercises the real R2 path and will fail with a non-zero exit if bucket creation or cleanup fails.

## Benchmark report

Measured on an Apple M1 Pro (10 logical CPUs), Go 1.25, with an in-memory fake upstream and `httptest.ResponseRecorder` as the sink (`-benchtime=100x`). The recorder buffers the response body, so per-op allocations include the body; production streaming writes directly to the network and does not buffer full objects. Run `make bench` to reproduce.

| Benchmark | Time/op | Throughput | Alloc/op |
| --- | --- | --- | --- |
| Object 1 KiB | 5.6 µs | 182 MB/s | 9.4 KB |
| Object 100 KiB | 34 µs | 3.0 GB/s | 239 KB |
| Object 1 MiB | 286 µs | 3.7 GB/s | 2.1 MB |
| Object 10 MiB | 3.10 ms | 3.4 GB/s | 33.5 MB |
| Cache hit, 1 KiB | 66 µs | 16 MB/s | 11.4 KB |
| Cache miss/uncacheable, 1 KiB | 93 µs | 11 MB/s | 11.9 KB |
| Range 1 KiB from 1 MiB | 10.8 µs | 95 MB/s | 10.4 KB |
| Concurrent 100 KiB streams (`RunParallel`) | 43 µs | 2.4 GB/s | 241 KB |
| 100k exact-host config lookup | 142 ns | — | 32 B (1 alloc) |

`TestLargeConfigLookup` compiles and routes 100,000 exact-host sites in about 32 ms (including map construction), and `BenchmarkLookup100k` measures the request-time lookup path with no per-request site list allocation. Benchmark numbers exclude real R2 network latency; the live integration test is the source of truth for end-to-end R2 behavior.

## Operations

- Logs are JSON on stderr and include method, host, path, status, bytes, duration, request ID, and site.
- Prometheus metrics use bounded labels (method, status class/status, site, cache result, upstream result) to avoid cardinality blowups. See the source in `internal/metrics` for exact names.
- `SIGHUP` reloads the config. For file, directory, and HTTP config sources, `-config-refresh 30s` additionally polls/re-scans the config.
- Graceful shutdown waits up to `shutdownTimeout` for active requests.

Docker and Kubernetes examples are provided in `Dockerfile` and `deploy/k8s.yaml`. The Kubernetes manifest mounts a ConfigMap as a directory of separate JSON files (`config.json` plus per-site files) and passes `-config /etc/kheya`. The deployment runs non-root with a read-only root filesystem, mounts config and an `emptyDir` cache, and reads R2 credentials from a Secret via `R2_ACCESS_KEY`/`R2_ACCESS_SECRET`. Replace the placeholder endpoint, bucket, host, and image before applying.

## Integration test and R2 setup

The build-tagged integration test creates a temporary bucket, uploads fixtures across two site prefixes, exercises routing, SPA/404, redirects, precompressed, range, conditionals, CORS, custom headers, traversal protection, cache-after-delete, and metrics, then deletes every object and the bucket in cleanup.

It reads credentials from the process environment or the repo `.env`, and needs an admin-capable R2 token for bucket create/delete. It skips when no endpoint is configured.

```sh
# Add R2_ENDPOINT plus R2_ACCESS_KEY/R2_ACCESS_SECRET to .env,
# or export them before running.
R2_ENDPOINT="https://<account-id>.r2.cloudflarestorage.com" make integration
```

The bucket name is `kheya-it-<timestamp>` and must be globally unique within the account. Cleanup retries bucket deletion and reports any object or bucket that could not be removed.

## Scope

Kheya deliberately stays small: JSON config only, SigV4 S3-compatible storage, read-only serving (the only write behavior is the optional local cache), no TLS listener, no bucket creation in production, and no built-in authentication system beyond trusting a forward-auth header. Use a private bucket and an ingress/proxy you trust to set that header.
