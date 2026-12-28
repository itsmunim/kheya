# Kheya — Static Server over Private S3-Compatible Buckets

Status: Draft requirements  
Date: 2026-12-28  
Scope: Generic OSS product requirements; implementation and consumer-specific planning live outside this document.

## 1. Purpose

Kheya is a lightweight, high-performance, stateless HTTP server that serves static web content from **private** S3-compatible object storage buckets such as Cloudflare R2, AWS S3, MinIO, Hetzner Object Storage, Backblaze B2, and Garage.

It is intended to sit behind an existing edge/gateway for TLS, custom domains, CDN caching, and optionally authentication, while Kheya owns the static-site semantics:

- Map incoming host/path to a bucket and object prefix.
- Fetch and stream private objects using S3 SigV4.
- Apply index, SPA fallback, 404, redirects, headers, MIME, range, conditional requests, and optional compression.
- Serve many sites/tenants from one shared deployment with no per-site pod, volume, or process.
- Stay stateless and horizontally scalable with bounded memory and CPU per request.

## 2. Product context

Many static hosting platforms deploy a web server per site, which scales with the number of sites rather than with traffic. Kheya exists to serve many small static sites from shared private object-storage buckets using a small number of stateless replicas.

The primary use case is which inspired Kheya is a multi-tenant platform serving many sites under wildcard subdomains and, where supported by an upstream gateway, customer custom domains. This drives these requirements:

- Very low cost per site, independent of site count.
- Support for large numbers of logical sites with a small number of serving replicas.
- Hostname/wildcard routing to bucket and prefix.
- Private S3-compatible storage compatibility, including path-style addressing and `region: auto`.
- SPA/static-site features and per-site configuration without a database in the request hot path.
- Deployment behind a TLS-terminating gateway, reverse proxy, or CDN.

Kheya is independent of any specific platform: platform-specific concepts such as projects, rollouts, domains, namespaces, CORS policies, and Basic Auth enforcement are supplied by configuration, not compiled into the server.

## 3. Goals

### G1. Private object storage only

- Kheya is the authorized reader of private buckets.
- Public bucket access is not required and must not be assumed.
- Access uses S3-compatible SigV4 (AWS Signature Version 4).

### G2. One deployment serves many sites

- A single Kheya deployment can serve thousands to hundreds of thousands of logical sites.
- Each site maps to a bucket and prefix (and possibly a bucket account/provider).
- Site count must not imply one process, pod, or volume per site.

### G3. High performance and bounded resources

- Object bodies are streamed, never fully buffered in memory.
- Memory usage is roughly constant per active stream plus bounded buffers/cache.
- Kheya scales horizontally by adding stateless replicas.
- Request overhead is small relative to object-storage latency.
- Warm/cached small-object throughput and large-object streaming throughput are benchmarked and documented.

### G4. Generic static-site semantics

Support the behavior users expect from a static host:

- `index.html` resolution.
- Optional SPA fallback.
- Custom 404 object/status.
- Redirects.
- Response headers.
- Correct MIME types.
- `GET`, `HEAD`, and optional `OPTIONS` for CORS.
- Byte-range requests and conditional requests.
- Optional gzip/brotli handling, preferably precompressed variants.

### G5. Stateless and operationally simple

- No durable local state.
- Restarting a replica loses nothing.
- Optional caches are explicitly disposable.
- Configuration is declarative and reloadable.
- Single small binary/container is preferred.
- Runs well standalone, in systemd, and in Kubernetes.

### G6. Fail closed and tenant-isolated

- Paths cannot escape a site's configured prefix.
- Unknown hosts/sites do not fall back to another site or bucket.
- Storage credentials and provider errors are never leaked to clients.
- Public access is limited to configured sites and read-only methods.

## 4. Non-goals

Kheya is not:

- An upload/write API or S3 API gateway.
- A Git/build/deploy pipeline.
- A CMS, database, or metadata service.
- A full CDN, WAF, or DDoS protection layer.
- A DNS/ACME/certificate manager (TLS may be terminated upstream).
- A serverless/FaaS runtime.
- A general reverse proxy to arbitrary origins.
- A per-tenant process manager or per-site container orchestrator.
- A bucket browser with public directory listing enabled by default.

## 5. Target users and use cases

1. **PaaS/static hosting platform**: many tenant sites under wildcard subdomains and custom domains, artifacts in private object storage.
2. **Single team with many static sites**: docs, marketing sites, SPAs, preview builds in one or more buckets.
3. **Edge/origin static server**: sits behind Cloudflare or an Istio/Envoy gateway and serves private bucket content.
4. **Self-hosted minimal static host**: serves one or a few private MinIO/R2/S3 buckets with TLS at a reverse proxy.

## 6. Functional requirements

### 6.1 Configuration and routing

- **MUST** support declarative configuration (YAML and/or JSON) loaded from a file or mounted ConfigMap.
- **MUST** support multiple sites, each with:
  - one or more host patterns: exact host and wildcard host patterns.
  - a storage provider/bucket reference.
  - an object key prefix/root.
  - static-site behavior: default index, SPA fallback, 404 object, redirects, headers.
  - optional caching policy.
  - optional Basic Auth or external-auth integration.
- **MUST** support multiple storage providers/buckets in one instance or make that a documented single-provider deployment option.
- **MUST** reject ambiguous host/site mappings and fail closed for unknown hosts.
- **MUST** support configuration reload without dropping in-flight requests; invalid reload must preserve the last-known-good configuration and report an error.
- **SHOULD** support host-based prefix templates or explicit per-site prefixes so `host -> prefix` can be generated by an external control plane.
- **MUST NOT** require a per-request database query for site lookup; configuration may be cached in memory.
- **MAY** support an external control-plane/config API adapter, but the core must be usable without one.

Generic config sketch:

```yaml
sites:
  - id: docs
    hosts:
      - docs.example.com
    bucket: static-prod
    prefix: projects/alpha/docs
    index: index.html
    spaFallback: index.html
    notFoundObject: 404.html
    headers:
      /assets/*:
        Cache-Control: public, max-age=31536000, immutable
    redirects:
      /old: /new
    auth:
      type: none
```

### 6.2 Storage compatibility

- **MUST** support SigV4 signing for private buckets.
- **MUST** support AWS S3 and Cloudflare R2; **SHOULD** support MinIO, Hetzner Object Storage, Backblaze B2, and Garage via configurable endpoints.
- **MUST** support path-style and virtual-hosted-style addressing.
- **MUST** support custom endpoint URL, TLS verification, and optional custom CA bundle.
- **MUST** support R2-style `region: auto` and S3 region values.
- **MUST** support credential providers:
  - environment variables.
  - mounted credential files/secrets.
  - standard cloud/workload identity chains where applicable (IRSA, instance role, web identity).
- **MUST NOT** bake credentials into the binary, image, or logs.
- **MUST** perform only read operations (`GetObject`/`HeadObject`, and optional `ListObjects` only when directory listing is explicitly enabled).
- **MUST** handle storage `404`/`403` without leaking S3 XML error bodies, bucket names, access keys, or request IDs.
- **SHOULD** reuse upstream connections and avoid unnecessary `HeadObject` or `ListObjects` calls.
- **SHOULD** support bounded retries/timeouts with fail-fast behavior on upstream outage.

### 6.3 Static HTTP semantics

- **MUST** support `GET` and `HEAD`; other methods return `405` unless explicitly enabled (e.g., `OPTIONS` for CORS).
- **MUST** resolve `/` and directory paths to configured index object(s).
- **MUST** support SPA fallback for missing paths without turning missing static assets into HTML when configured not to.
- **MUST** support a custom 404 object and status behavior.
- **MUST** preserve correct `Content-Type`, `Content-Length`, `Content-Encoding`, `ETag`, `Last-Modified`, and caching headers.
- **MUST** support conditional requests (`If-None-Match`, `If-Modified-Since`, `If-Range`) and return correct `304`/`412`.
- **MUST** support byte-range requests (`Range`, `206`, `416`) and stream efficiently.
- **MUST** support per-site/per-path response headers and redirects.
- **SHOULD** support precompressed `.br`/`.gz` variants selected by `Accept-Encoding`, including correct `Vary` behavior.
- **MAY** support dynamic compression, disabled by default because of CPU cost.
- **MUST** stream response bodies with backpressure; **MUST NOT** buffer full objects in memory.
- **MUST** stop upstream fetches promptly when the client disconnects.
- **SHOULD** handle HTTP/1.1 keep-alive in all deployments and HTTP/2 where the listener supports it.
- **MUST** support health endpoints (`/healthz`, `/readyz`) and metrics without exposing bucket contents.

### 6.4 Caching

- **MUST** be correct without any local cache; caching is an optimization.
- **SHOULD** support a bounded optional in-memory cache for hot small objects and/or metadata.
- **MAY** support a disposable local-disk cache (for example an `emptyDir`) with explicit size/eviction bounds.
- Cache keys **MUST** include all dimensions that affect the response (at minimum bucket/key and content-encoding/range handling) and must not collide across sites.
- Cache **MUST** not serve stale content incorrectly for mutable HTML unless configured; immutable hashed assets may use long TTLs.
- **SHOULD** expose cache hit/miss and upstream fetch metrics.
- **MUST NOT** cache authenticated responses unless explicitly configured and correctly varied.

### 6.5 Security

- **MUST** prevent path traversal, absolute-key escape, encoded traversal, backslash/special-character bypasses, and prefix escape.
- **MUST** normalize and validate URL paths before constructing object keys.
- **MUST** restrict serving to configured sites/hosts and configured prefixes; unknown hosts return 404/421/403 without fallback.
- **MUST** validate `Host`/`:authority` against configured host patterns.
- **MUST** hide upstream provider error bodies and sensitive headers; strip `x-amz-*` provider headers unless explicitly allowed.
- **MUST** avoid logging secrets, `Authorization`, query signatures, or sensitive headers.
- **MUST** enforce configurable request/upstream timeouts, header limits, and maximum concurrent upstream requests.
- **SHOULD** support request rate limiting or leave it to the edge with documented guidance.
- **SHOULD** support optional per-site Basic Auth or delegate auth to upstream/forward-auth; if built in, store only hashes and never log credentials.
- **MUST** document that TLS is normally terminated by a trusted gateway/CDN; direct TLS is optional.

### 6.6 Operations and observability

- **MUST** run as a non-root container with a read-only root filesystem and no required writable volume.
- **SHOULD** provide a distroless/minimal image and a single static binary where practical.
- **MUST** support graceful shutdown/draining of in-flight streams.
- **MUST** expose structured access/error logs with configurable verbosity.
- **MUST** expose Prometheus metrics with bounded cardinality, including:
  - requests by status/method,
  - bytes served,
  - cache hits/misses,
  - upstream storage errors/latency,
  - active connections/streams,
  - config reload status.
- **SHOULD** support request IDs/trace propagation.
- **MUST** fail fast on invalid configuration at startup; on reload, keep last good config.
- **SHOULD** expose build version/commit metadata.

### 6.7 Scalability and performance

- **MUST** remain stateless across replicas; no sticky sessions required.
- **MUST** support horizontal scaling behind a Kubernetes Service/gateway.
- **MUST** handle 100k+ site definitions in memory efficiently (config load time, reload time, request lookup).
- **MUST** stream arbitrarily large objects with near-constant memory.
- **SHOULD** avoid per-request object listing and excessive S3 calls.
- Benchmark targets (to validate, not hard contractual guarantees):
  - no full-object buffering for objects up to at least 1 GiB;
  - idle RSS under ~64 MB for compiled implementations (or <150 MB if a managed runtime is chosen), with memory remaining bounded under concurrency;
  - cached small-object throughput target of several thousand req/s per vCPU, linear with replicas;
  - large-object throughput near node/network line rate for a single vCPU;
  - server overhead target p50 < 5 ms / p99 < 20 ms excluding origin and client network time.
- **SHOULD** include benchmarks for 1 KiB, 100 KiB, 1 MiB, and 10+ MiB objects, cache hit/miss, range requests, and concurrent streams.

## 7. Configuration and control-plane model

- The core product must be usable with a single static config file.
- For dynamic platforms, an external controller/API owns site metadata and generates a validated config snapshot (or calls an optional config API).
- Site identity/status changes should be possible by config reload; active-version switching should not require restarting pods.
- For very large configs, support atomic snapshot replacement and efficient lookup (mapping by exact host then wildcard suffix).

## 8. Deployment models

### Model A: Kubernetes behind gateway (primary for multi-tenant platforms)

```text
client → TLS gateway/CDN → Kheya replicas (HTTP) → private R2/S3
```

- Istio/Envoy/Cloudflare/nginx handles TLS, wildcard certificates, custom domains, external auth, CORS, and optional edge caching.
- Kheya handles static semantics and private storage access.
- Kheya can run with 2+ replicas, HPA, PodDisruptionBudget, read-only rootfs.

### Model B: Standalone/systemd

```text
client → reverse proxy/TLS → Kheya → private bucket
```

- Single binary/container with config file.
- Optional direct TLS only if explicitly configured.

### Model C: Edge Worker (not Kheya's server binary, but an alternative implementation path)

- A Cloudflare Worker with an R2 binding is a low-ops option for wildcard subdomain platforms.
- Kheya's requirements and config/artifact contract should remain compatible with a future edge implementation.

## 9. Separation from consumer control planes

Kheya is a serving component, not a hosting platform.

Consumer responsibilities outside Kheya:

- Build pipeline uploads artifacts to private object-storage prefixes and writes active version/rollout metadata.
- Control plane stores site metadata (hostnames, prefix, version pointer, headers, auth flags).
- Gateway/CDN handles wildcard/custom-domain TLS and optional edge auth/CDN caching.
- Control plane generates Kheya config snapshots.

Kheya owns:

- Authoritative private-bucket static serving.
- Host/prefix routing from config.
- HTTP static semantics and safe streaming.
- Metrics, health, graceful lifecycle.

## 10. Acceptance criteria

At minimum, verify:

1. Private bucket with public access disabled serves files only through Kheya.
2. R2 with path-style addressing, `region: auto`, and read-only credentials works.
3. Two sites with different prefixes and same bucket are isolated; traversal attempts fail.
4. Unknown host returns 404 without exposing bucket/provider errors.
5. Index, SPA fallback, custom 404, headers, redirects, MIME, range, conditional requests all work.
6. Precompressed `.br`/`.gz` works with correct `Vary`.
7. 1 GiB object streams with bounded memory and client disconnect cancels upstream.
8. 100k synthetic site mappings load and route correctly; reload is atomic and preserves last good config on failure.
9. Multiple replicas serve behind a gateway with no sticky sessions.
10. Metrics include status, bytes, cache, upstream latency/errors; logs redact credentials.
11. Graceful shutdown finishes/drains in-flight requests within configured timeout.
12. Benchmark report covers object sizes, cache hit/miss, concurrency, CPU/memory, and R2 operation counts.

## 11. Decisions

- Implementation language/runtime: Go.
- Built-in caching - local-disk.
- Config source: HTTP control-plane API, accepting the config shape.
- Exact auth support: forward-auth header contract (gateway communicating with this service must present access credentials for destination bucket).
- Multi-tenant hostname mapping model: explicit per-site config.
- Directory listing support - off.
- Packaging and release artifacts; docker container & Kubernetes manifests.
- Whether Kheya itself ever terminates TLS in standalone mode - it can, but not in first version.

