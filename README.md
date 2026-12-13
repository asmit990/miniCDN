

# Mini CDN

A distributed Content Delivery Network built from scratch — no CDN libraries, no shortcuts.

---

## What It Does

3 edge nodes (Mumbai, London, NYC) sit behind a TypeScript API Gateway that routes requests by region, runs health checks every 5 seconds, and automatically fails over if a node goes down. Each edge node uses a hand-rolled **16-shard L1 RAM LRU cache** backed by an **L2 disk spill/promotion cache** (`X-Cache-Tier: L1 | L2 | ORIGIN`). When files are uploaded, rolled back, or deleted, Redis Pub/Sub invalidates stale entries across all edges in under 5ms.

---

## Architecture

```
                        [ USER ]
                           |
                           | HTTP request
                           v
              +---------------------------+
              |       API GATEWAY         |
              |  - GeoIP routing          |
              |  - Health checks          |
              |  - Rate limiting          |
              |  - Auto failover          |
              +---------------------------+
                /           |           \
               /            |            \
              v             v             v
   +----------+      +----------+      +----------+
   |  EDGE    |      |  EDGE    |      |  EDGE    |
   |  Mumbai  |      |  London  |      |  NYC     |
   |  :8081   |      |  :8082   |      |  :8083   |
   +----------+      +----------+      +----------+
   | L1 Shards|      | L1 Shards|      | L1 Shards|
   | + L2 Disk|      | + L2 Disk|      | + L2 Disk|
   +----+-----+      +----+-----+      +----+-----+
        |                 |                 |
        +-----------------+-----------------+
                          |  cache miss
                          v
             +-------------------+
             |   ORIGIN SERVER   |
             |  - file uploads   |
             |  - serve files    |
             +--------+----------+
                      |
                      v
             +-------------------+
             |   MinIO / S3      |
             |  object storage   |
             +-------------------+

     INVALIDATION
     +-----------------+
     |  Redis Pub/Sub  |  <-- origin publishes PURGE on upload
     +-----------------+
        |         |
     Edge A    Edge B
     (deletes   (deletes
     stale)     stale)
```

---



``` mermaid 
    
    graph TB
    subgraph Clients["Clients / Users"]
        C1["Client (India)"]
        C2["Client (UK / Europe)"]
        C3["Client (US / Americas)"]
    end

    subgraph GatewayLayer["API Gateway (TypeScript / Express)"]
        GW["API Gateway :8080<br/>• GeoIP Routing<br/>• Distributed Tracing (X-Trace-ID)<br/>• Rate Limiting & Failover<br/>• Graceful Shutdown"]
    end

    subgraph EdgeLayer["Edge PoP Layer (Go)"]
        subgraph EdgeMumbai["Edge Mumbai :8081"]
            EM_LRU["16-Shard L1 LRU + L2 Disk<br/>TTL + 404 Neg Cache"]
            EM_IMG["Image Optimizer (?w,h,q,fmt)"]
            EM_RNG["HTTP Range (206 Partial)"]
            EM_SIGN["Signed URL Validator (HMAC)"]
            EM_ETag["ETag & 304 Validation"]
            EM_CB["Circuit Breaker"]
            EM_SF["Singleflight & Reval Dedup"]
            EM_GZIP["Gzip Compression"]
            EM_Warm["Cache Warmer (pkg)"]
        end

        subgraph EdgeLondon["Edge London :8082"]
            EL_LRU["16-Shard L1 LRU + L2 Disk<br/>TTL + Variants"]
            EL_CB["Circuit Breaker"]
            EL_GZIP["Gzip Compression"]
        end

        subgraph EdgeNYC["Edge NYC :8083"]
            EN_LRU["16-Shard L1 LRU + L2 Disk<br/>TTL + Variants"]
            EN_CB["Circuit Breaker"]
            EN_GZIP["Gzip Compression"]
        end
    end

    subgraph OriginLayer["Origin Server (TypeScript / Node.js) :3000"]
        API_Fetch["GET /origin/:file(?v=n)"]
        API_Upload["POST /upload"]
        API_Delete["DELETE /file/:id(?v=n)"]
        API_Sign["POST /admin/sign"]
        API_Admin["GET /admin/files<br/>GET /admin/versions/:file<br/>POST /admin/rollback/:file"]
        VerModule["Versioning Module"]
        PurgePub["Purge Publisher"]
    end

    subgraph StorageLayer["Data & Messaging Infrastructure"]
        MinIO[("MinIO (S3 Object Storage) :9000<br/>• latest: file.ext<br/>• versioned: file.ext.v.timestamp")]
        Redis[("Redis :6379<br/>• Pub/Sub: cdn:invalidation<br/>• Lists: versions:key")]
        Prometheus["Prometheus Metrics :9090"]
    end

    %% Client to Gateway
    C1 -->|HTTP Req| GW
    C2 -->|HTTP Req| GW
    C3 -->|HTTP Req| GW

    %% Gateway to Edge
    GW -->|Geo: IN| EdgeMumbai
    GW -->|Geo: GB| EdgeLondon
    GW -->|Geo: US| EdgeNYC

    %% Edge to Origin & Redis
    EM_CB -->|Cache Miss| API_Fetch
    EL_CB -->|Cache Miss| API_Fetch
    EN_CB -->|Cache Miss| API_Fetch

    Redis -.->|PURGE Event Pub/Sub| EM_LRU
    Redis -.->|PURGE Event Pub/Sub| EL_LRU
    Redis -.->|PURGE Event Pub/Sub| EN_LRU

    EM_Warm -->|Startup GET /admin/files| API_Admin

    %% Origin internals
    API_Upload --> VerModule
    VerModule -->|1. Store latest & snapshot| MinIO
    VerModule -->|2. RPUSH timestamp| Redis
    API_Upload --> PurgePub
    PurgePub -->|3. PUBLISH PURGE| Redis

    API_Fetch -->|Read version metadata| Redis
    API_Fetch -->|Fetch object data| MinIO

    %% Metrics
    EdgeMumbai -.->|Scrape /metrics| Prometheus

```


## Request Lifecycle
``` mermaid 
sequenceDiagram
    autonumber
    actor Client
    participant GW as API Gateway
    participant Edge as Edge Node (Go)
    participant Origin as Origin (TypeScript)
    participant Redis as Redis (ioredis)
    participant MinIO as MinIO Storage

    Client->>GW: GET /images/cat.png (If-None-Match: "etag123")
    GW->>Edge: Route to nearest PoP (X-Request-ID attached)

    alt Cache Fresh (age <= TTL)
        Edge->>Edge: Check L1 Sharded LRU (then L2 Disk, promoting to L1)
        alt ETag matches (If-None-Match)
            Edge-->>Client: 304 Not Modified
        else Content fresh
            Edge->>Edge: Gzip Compress (if Accept-Encoding: gzip)
            Edge-->>Client: 200 OK (X-Cache: HIT, X-Cache-Tier: L1 | L2)
        end
    else Cache Stale (TTL < age <= TTL + StaleDuration)
        Edge-->>Client: 200 OK (X-Cache: STALE) [Sub-millisecond response]
        par Background Async Revalidation
            Edge->>Origin: Singleflight GET /origin/cat.png
            Origin-->>Edge: Fresh Binary Data
            Edge->>Edge: Update LRU with fresh data & reset TTL
        end
    else Cache Miss (not in cache or expired beyond stale window)
        Edge->>Edge: Singleflight (collapse duplicate concurrent requests)
        Edge->>Edge: Check Circuit Breaker State (Closed / Open / Half-Open)
        
        alt Circuit Breaker is OPEN
            Edge-->>Client: 503 Service Unavailable (Circuit Open)
        else Circuit Breaker is CLOSED / HALF-OPEN
            alt Request with ?v=1 (Versioned Fetch)
                Edge->>Origin: GET /origin/cat.png?v=1
                Origin->>Redis: LINDEX versions:cat.png (version - 1)
                Redis-->>Origin: timestamp "1788535528543"
                Origin->>MinIO: GET cat.png.v.1788535528543
                MinIO-->>Origin: Binary data
                Origin-->>Edge: 200 OK
            else Normal Fetch (Latest)
                Edge->>Origin: GET /origin/cat.png
                Origin->>MinIO: GET cat.png
                MinIO-->>Origin: Binary data
                Origin-->>Edge: 200 OK
            end

            Edge->>Edge: Calculate MD5 ETag + Store in L1 LRU
            Edge->>Edge: Optional Gzip Encoding
            Edge-->>Client: 200 OK (X-Cache: MISS, X-Cache-Tier: ORIGIN)
        end
    end

```
## File Upload


``` mermaid

sequenceDiagram
    autonumber
    actor Admin as Admin / Content Publisher
    participant Origin as Origin Server
    participant MinIO as MinIO Storage
    participant Redis as Redis
    participant Edge as Edge Nodes

    Admin->>Origin: POST /upload (file: cat.png)
    Note over Origin: Generate Version Timestamp Date.now()

    Origin->>MinIO: 1. Put latest "cat.png"
    Origin->>MinIO: 2. Put snapshot "cat.png.v.<timestamp>"
    MinIO-->>Origin: Stored successfully

    Origin->>Redis: 3. RPUSH versions:cat.png <timestamp>
    Redis-->>Origin: Stored in version list

    Origin->>Redis: 4. PUBLISH cdn:invalidation {"key": "cat.png", "action": "PURGE"}
    
    par Edge Node Mumbai
        Redis-->>Edge: Receive PURGE "cat.png"
        Edge->>Edge: Evict "cat.png" from LRU Cache
    and Edge Node London
        Redis-->>Edge: Receive PURGE "cat.png"
        Edge->>Edge: Evict "cat.png" from LRU Cache
    and Edge Node NYC
        Redis-->>Edge: Receive PURGE "cat.png"
        Edge->>Edge: Evict "cat.png" from LRU Cache
    end

    Origin-->>Admin: 200 OK { key: "cat.png", version: timestamp }

```

## cache warming Lifecycle

``` mermaid 

sequenceDiagram
    autonumber
    participant Edge as Edge Node (Warmup Goroutine)
    participant Origin as Origin Server (/admin/files)
    participant MinIO as MinIO Storage

    Note over Edge: Edge service boots up
    Edge->>Edge: Launch go warmer.Warm() (non-blocking)
    Edge->>Origin: GET /admin/files
    Origin->>MinIO: List all objects in bucket
    MinIO-->>Origin: ["cat.png", "logo.png", ...]
    Origin-->>Edge: { files: [...], count: N }

    loop For each file (up to maxFiles)
        Edge->>Origin: GET /origin/<file>
        Origin->>MinIO: Fetch object
        MinIO-->>Origin: Binary data
        Origin-->>Edge: 200 OK
        Edge->>Edge: cache.Set(file, data)
    end
    Note over Edge: Cache Warmup Complete (0 cold start misses for hot files)

```

## Stale-While-Revalidate Lifecycle (RFC 5861)

``` mermaid
sequenceDiagram
    autonumber
    actor Client as User / Browser
    participant Edge as Edge Node (Go)
    participant LRU as In-Memory LRU Cache
    participant Origin as Origin Server (:3000)

    Note over Client,Edge: Asset age: TTL < age <= TTL + StaleDuration (Within Stale Window)
    Client->>Edge: GET /file/bundle.js
    Edge->>LRU: GetWithStale("bundle.js")
    LRU-->>Edge: Stale Data, ETag, StateStale

    Note over Edge,Client: Zero user latency (immediate sub-millisecond response)
    Edge-->>Client: 200 OK (X-Cache: STALE, Cache-Control: stale-while-revalidate=60)

    par Background Revalidation (Non-Blocking Goroutine)
        Edge->>Origin: Singleflight GET /origin/bundle.js
        Origin-->>Edge: Fresh Binary Data
        Edge->>LRU: cache.Set("bundle.js", freshData)
        Note over LRU: Cache refreshed & TTL reset for subsequent users
    end
```

## Instant Version Rollback Lifecycle

``` mermaid
sequenceDiagram
    autonumber
    actor Admin as Admin / Deployer
    participant Origin as Origin Server (:3000)
    participant MinIO as MinIO Storage (:9000)
    participant Redis as Redis (:6379)
    participant Edge as Edge Nodes (Mumbai, London, NYC)

    Admin->>Origin: POST /admin/rollback/app.js?v=1
    Origin->>Redis: LINDEX versions:app.js (version 1)
    Redis-->>Origin: timestamp "1788535528543"
    
    Origin->>MinIO: GET app.js.v.1788535528543 (read historical snapshot)
    MinIO-->>Origin: Snapshot Binary Buffer

    Origin->>MinIO: 1. Put active "app.js" (restored content)
    Origin->>MinIO: 2. Put snapshot "app.js.v.<new_timestamp>"
    Origin->>Redis: 3. RPUSH versions:app.js <new_timestamp>
    Origin->>Redis: 4. PUBLISH cdn:invalidation {"key": "app.js", "action": "PURGE"}

    par Edge Invalidation Broadcast (~5ms)
        Redis-->>Edge: Broadcast PURGE "app.js"
        Edge->>Edge: cache.Delete("app.js")
    end

    Origin-->>Admin: 200 OK { success: true, rolledBackToVersion: 1 }
```

## Tech Stack

| Layer | Tech | Why |
|-------|------|-----|
| API Gateway | TypeScript (Express) | GeoIP routing, rate limiting, health checks, failover |
| Edge Nodes | Go | Goroutines, fast HTTP, low memory |
| Tiered Cache | Go (hand-rolled) | 16-shard L1 RAM LRU (O(1)) + L2 Disk spill/promotion |
| Origin Server | TypeScript (Express) | File uploads, versioning, MinIO integration |
| Object Storage | MinIO | S3-compatible, runs in Docker |
| Cache Invalidation | Redis Pub/Sub | Fast, reliable, simple |
| Metrics | Prometheus | Industry standard |
| Containers | Docker Compose | One command startup |

---

## Features

- **16-Shard L1 RAM + L2 Disk Tiered Cache** — Hand-rolled HashMap + Doubly Linked List LRU partitioned across 16 shards via zero-alloc FNV-1a on the base asset key, with byte-capacity eviction, automatic spill to L2 disk (`SHA-256` filenames + atomic temp-rename writes), automatic L2 $\to$ L1 promotion preserving `createdAt`, and `X-Cache-Tier` (`L1`, `L2`, `ORIGIN`) visibility
- **Stale-While-Revalidate (RFC 5861)** — Serves stale content immediately while asynchronously refreshing fresh content from Origin in the background
- **Revalidation Deduplication & Negative Caching** — Deduplicates concurrent `StateStale` background refreshes (`sync.Map`) and caches `404` responses (`15s` TTL, cleared on `PURGE`/`DELETE`)
- **Edge Image Optimization** — On-the-fly bilinear resizing and format conversion via `?w=`, `?h=`, `?q=`, `?fmt=jpeg|png|webp` (pure-Go fallback to JPEG for WebP) with isolated variant caching and purge support
- **HTTP Range Requests (`206 Partial Content`)** — Supports `Range: bytes=start-end`, `bytes=start-`, and `bytes=-suffix` with `Accept-Ranges: bytes`, `Content-Range`, and `416` handling
- **Signed URLs (HMAC-SHA256)** — Time-limited signed URL generation (`POST /admin/sign`) and edge token/expiry verification via `CDN_SIGNING_SECRET`
- **Distributed Request Tracing** — Propagates `X-Trace-ID` across Gateway $\to$ Edge $\to$ Origin and returns `X-Gateway-Timing`, `X-Edge-Timing`, `X-Origin-Timing`, `X-Edge-Status`, and `X-Trace-Timing`
- **Instant Version Rollback & Deletion** — `/admin/rollback/:file?v=N` restores any historical snapshot, and `DELETE /file/:id(?v=N)` removes individual versions or the entire asset + edge variants via Redis `DELETE` broadcast
- **3 Edge Nodes** — Mumbai, London, NYC with shared-nothing architecture
- **Singleflight** — Collapses concurrent cache misses into exactly 1 origin request
- **Circuit Breaker** — Trips Open on upstream origin failures to prevent cascading latency spikes
- **ETag & 304 Not Modified** — Automatic MD5 ETag hashing and conditional validation for client-side bandwidth savings
- **Gzip Compression** — Dynamic compression for text, JSON, HTML, CSS, JS, and SVG payloads
- **Cache Invalidation** — Redis Pub/Sub `PURGE` & `DELETE` events, ~5ms propagation to all edges (evicts unversioned image variants while preserving `?v=N` snapshots)
- **Health Checks & Failover** — Gateway polls every 5s, auto-failover across fallback chain (`IN` $\to$ `GB` $\to$ `US`)
- **Graceful Shutdown** — Handles `SIGTERM`/`SIGINT` across Edge, Gateway, and Origin with `503` drain responses and in-flight connection draining
- **Fault Tolerance** — Edge dies? Rerouted. Redis dies? Cache still works. Origin dies? Cached files still served.
- **Prometheus Metrics** — Thread-safe hit rate, L1/L2 hit counters, L1/L2 byte usage, latency histograms, evictions, and active connections per edge
- **Rate Limiting & Upload Caps** — Per-IP Redis fixed-window rate limiting (`RATE_LIMIT_MAX`, `X-RateLimit-*` headers) at the gateway and configurable upload size limits (`MAX_UPLOAD_SIZE_MB`, `413` on overflow) at origin

---

## Project Structure

```
mini-cdn/
├── gateway/                  # TypeScript — routing, tracing, health checks, proxy
│   └── src/
│       ├── index.ts          # Express entrypoint + graceful shutdown
│       ├── router.ts         # GeoIP logic, edge selection
│       ├── healthcheck.ts    # polls /health every 5s
│       ├── ratelimiter.ts    # Redis fixed-window rate limiter
│       ├── tracing.ts        # X-Trace-ID & X-Gateway-Timing middleware
│       ├── proxy.ts          # forwards requests, Range/304/416, trace headers
│       └── config.ts
│
├── origin/                   # TypeScript — uploads, versioning, MinIO, Redis publish
│   └── src/
│       ├── index.ts          # Express entrypoint + graceful shutdown
│       ├── middleware/
│       │   └── tracing.ts    # X-Origin-Timing & X-Trace-ID middleware
│       ├── routes/
│       │   ├── upload.ts     # POST /upload
│       │   ├── fetch.ts      # GET /origin/:file
│       │   ├── delete.ts     # DELETE /file/:id
│       │   ├── admin.ts      # /admin/files, /admin/versions, /admin/rollback
│       │   └── sign.ts       # POST /admin/sign (HMAC-SHA256 URL signer)
│       ├── versioning/
│       │   └── versions.ts   # Redis version list management
│       ├── storage/
│       │   └── minio.ts      # MinIO client
│       └── invalidation/
│           └── publisher.ts  # Redis PURGE/DELETE publish
│
├── edge/                     # Go — LRU cache, imaging, range, singleflight, Redis subscribe
│   ├── main.go               # HTTP server + graceful shutdown (SIGTERM/SIGINT)
│   ├── server.go             # HTTP handlers, SWR, revalidation dedup, image opt
│   ├── server_test.go        # Handler tests (range, tracing, image opt, 404 cache, dedup)
│   ├── range.go              # HTTP Range parser & 206/416 response writer
│   ├── range_test.go
│   ├── compression.go        # Dynamic Gzip compression
│   ├── config.go
│   ├── cache/
│   │   ├── lru.go            # 16-shard L1 LRU core, L2 wiring, negative cache, variant purge
│   │   ├── disk.go           # L2 disk spill/promotion cache (SHA-256 keys, atomic writes)
│   │   ├── node.go           # Node struct + MD5 ETag
│   │   └── lru_test.go       # Unit tests for L1 sharding, L2 spill/promotion, SWR, purges
│   ├── imaging/
│   │   ├── optimizer.go      # Bilinear resize & JPEG/PNG/GIF encoding
│   │   └── optimizer_test.go
│   ├── signing/
│   │   └── validator.go      # HMAC-SHA256 signed URL validator
│   ├── tracing/
│   │   └── tracer.go         # Span & timing tracker
│   ├── origin/
│   │   ├── fetcher.go        # singleflight + circuit breaker + trace forwarding
│   │   ├── fetcher_test.go
│   │   ├── circuit_breaker.go
│   │   └── circuit_breaker_test.go
│   ├── invalidation/
│   │   └── subscriber.go     # Redis PURGE/DELETE listener
│   ├── warmup/
│   │   └── warmer.go         # Startup cache warmer
│   └── metrics/
│       └── prometheus.go     # atomic hit/miss counters, gauges, histograms
│
├── config/
│   ├── prometheus.yml        # scrape config
│   └── regions.yml           # region → edge mapping
├── scripts/                  # integration & k6 load test scripts
└── docker-compose.yml
```

---

## Getting Started

### Prerequisites

- Docker + Docker Compose
- Go 1.24+
- Node.js 20+

### Run Everything

```bash
git clone https://github.com/asmit990/miniCDN.git
cd miniCDN
docker compose up -d
```

### Services

| Service | URL |
|---------|-----|
| Gateway | http://localhost:8080 |
| Edge Mumbai | http://localhost:8081 |
| Edge London | http://localhost:8082 |
| Edge NYC | http://localhost:8083 |
| Origin | http://localhost:3000 |
| MinIO Console | http://localhost:9001 |
| Prometheus | http://localhost:9090 |

### Configuration (Environment Variables)

| Service | Variable | Default | Description |
|---|---|---|---|
| Edge | `PORT` | `:8081` | HTTP listen address |
| Edge | `ORIGIN_URL` | `http://localhost:3000` | Upstream origin base URL |
| Edge | `REDIS_URL` | `localhost:6379` | Redis address for `cdn:invalidation` Pub/Sub |
| Edge | `CACHE_SIZE_MB` | `500` | L1 in-memory LRU capacity (MB) |
| Edge | `L2_CACHE_DIR` | `/tmp/mini-cdn-l2` | L2 disk cache directory (empty string disables L2) |
| Edge | `L2_CACHE_SIZE_MB` | `2048` | L2 disk cache capacity in MB (`0` disables L2) |
| Edge | `CACHE_TTL_SECONDS` | `300` | Fresh TTL before entering stale window |
| Edge | `CACHE_STALE_SECONDS` | `60` | Stale-while-revalidate window duration |
| Edge / Origin | `CDN_SIGNING_SECRET` | — | Shared HMAC-SHA256 secret for signed URLs |
| Gateway | `PORT` | `8080` | Gateway HTTP port |
| Gateway | `EDGE_IN` / `EDGE_GB` / `EDGE_US` | `http://edge-*:8081..8083` | Upstream edge URLs by region |
| Gateway | `RATE_LIMIT_MAX` | `100` | Max requests per IP per 60s window |
| Origin | `MAX_UPLOAD_SIZE_MB` | `50` | Max multipart upload size before `413` |
| Origin | `TEST_MODE` | `false` | Enables `/_test/origin-fetches` instrumentation |

---

## Usage

### Upload a file
```bash
curl -X POST http://localhost:3000/upload \
  -F "file=@cat.png"

# response
{
  "message": "File uploaded and purge published",
  "key": "cat.png",
  "version": "1795153135085"
}
```

### Fetch a file (via gateway)
```bash
# Indian user → Mumbai edge
curl -H "X-Region: IN" http://localhost:8080/file/cat.png

# London user → London edge
curl -H "X-Region: GB" http://localhost:8080/file/cat.png

# NYC user → NYC edge
curl -H "X-Region: US" http://localhost:8080/file/cat.png

# Fetch historical version 1 (immutable CDN caching)
curl -H "X-Region: IN" http://localhost:8080/file/cat.png?v=1

# Resize and re-encode image at the edge (cached separately per variant)
curl -i "http://localhost:8080/file/cat.png?w=400&h=300&q=85&fmt=jpeg"
# Header: X-Image-Optimized: true

# Fetch partial byte range (video/audio seeking, 206 Partial Content)
curl -i -H "Range: bytes=0-1023" http://localhost:8080/file/video.mp4
# Status: 206 Partial Content, Header: Content-Range: bytes 0-1023/...
```

### Generate & use a Signed URL
```bash
# 1. Generate a time-limited HMAC-SHA256 signed URL on origin
curl -X POST http://localhost:3000/admin/sign \
  -H "Content-Type: application/json" \
  -d '{"path": "cat.png", "expiresIn": 3600}'

# response
# { "url": "/file/cat.png?expires=1795156735&token=...", "expires": 1795156735 }

# 2. Fetch via gateway (validated at the edge; invalid/expired tokens return 403)
curl -i "http://localhost:8080/file/cat.png?expires=1795156735&token=..."
# Headers: X-Signed: true, X-Signed-Expires: 1795156735
```

### Inspect distributed tracing headers
```bash
curl -i -H "X-Trace-ID: demo-trace-001" http://localhost:8080/file/cat.png
# Headers:
#   X-Trace-ID: demo-trace-001
#   X-Edge-Status: MISS
#   X-Trace-Timing: gateway=12ms, edge=10.45ms, origin=8.2ms
```

### Rollback to previous version
```bash
# Instantly restore cat.png to version 1 and broadcast purge to all edges
curl -X POST "http://localhost:3000/admin/rollback/cat.png?v=1"

# response
{
  "success": true,
  "message": "Successfully rolled back cat.png to version 1",
  "file": "cat.png",
  "rolledBackToVersion": 1,
  "newVersionTimestamp": "1795153135085"
}
```

### Watch cache states (MISS → HIT → STALE)
```bash
# 1. First request — cache miss (fetches from origin)
curl -v http://localhost:8080/file/cat.png
# Headers: X-Cache: MISS, X-Cache-Tier: ORIGIN

# 2. Second request — cache hit (served from edge L1 RAM in <1ms; L2 disk hits show X-Cache-Tier: L2 and promote to L1)
curl -v http://localhost:8080/file/cat.png
# Headers: X-Cache: HIT, X-Cache-Tier: L1

# 3. Request after TTL expires (during stale window)
curl -v http://localhost:8080/file/cat.png
# Header: X-Cache: STALE (served instantly while background goroutine refreshes from Origin)

# 4. Upload new version or Rollback
curl -X POST http://localhost:3000/upload -F "file=@new_cat.png"
# Redis Pub/Sub PURGE published → invalidated across all 3 edges in ~5ms
```

### Delete a file or specific version
```bash
# Delete a specific version snapshot
curl -X DELETE "http://localhost:3000/file/cat.png?v=1"

# Delete asset + all version snapshots and broadcast DELETE invalidation to all edges
curl -X DELETE "http://localhost:3000/file/cat.png"
```

### View metrics
```bash
curl http://localhost:8081/metrics

# output
cdn_cache_hits_total 42
cdn_l2_cache_hits_total 4
cdn_cache_misses_total 5
cdn_cache_hit_rate 0.894
cdn_cache_size_bytes 486539264
cdn_l2_cache_size_bytes 104857600
cdn_evictions_total 3
```

---

## Running Tests

### 1. Unit Tests (Go)
```bash
cd edge
go test -race -v ./...
```
Tests:
- **`edge` (`server_test.go`, `range_test.go`)**: HTTP Range parsing (`206`/`416`), distributed trace forwarding (`X-Trace-ID`, `X-Edge-Timing`, `X-Origin-Timing`), edge image optimization caching, 404 negative caching, concurrent stale revalidation deduplication, and tiered L1/L2 cache promotion (`X-Cache-Tier`).
- **`cache` (`lru_test.go`)**: 16-shard routing & co-location, LRU order, capacity evictions & callbacks, L2 disk spill & promotion (including oversized-for-L1 items), TTL expirations, prefix/variant purging with version isolation, negative cache entries, and `stale-while-revalidate` state transitions (`StateFresh` $\to$ `StateStale` $\to$ `StateMiss`).
- **`imaging`**: Query param parsing, MIME type detection, deterministic variant cache keys, bilinear image resizing, and JPEG/WebP-fallback format encoding.
- **`origin`**: Circuit breaker state machine (Closed $\to$ Open $\to$ HalfOpen), failure threshold trips, and origin HTTP fetcher with versioning.

### 2. End-to-End Integration Tests
Run the entire cluster and execute the complete test suite:

```bash
docker compose up -d

./scripts/integration_test.sh && \
./scripts/test_versioning.sh && \
./scripts/test_hit.sh && \
./scripts/test_miss.sh && \
./scripts/test_invalidation.sh
```

| Script | What It Tests |
|---|---|
| `integration_test.sh` | MISS $\to$ HIT, cross-edge invalidation, Gateway failover (Mumbai $\to$ London fallback), singleflight under 50 concurrent requests (1 origin fetch). |
| `test_versioning.sh` | Multi-version uploads, unversioned vs versioned cache isolation (`?v=1`), snapshot storage, version rollback, and purge cleanup. |
| `test_hit.sh` | Cache warming, sub-millisecond response validation, and byte payload integrity. |
| `test_miss.sh` | 404 response handling for non-existent assets and initial cache MISS headers. |
| `test_invalidation.sh` | Cache priming across all 3 PoPs (8081, 8082, 8083), file update triggering Redis Pub/Sub, and synchronized edge eviction. |

### 3. Load & Performance Benchmarks (k6)
```bash
./scripts/load_test.sh --quick    # Quick benchmark (~8s)
./scripts/load_test.sh            # Standard benchmark (~22s)
./scripts/load_test.sh --stress   # High concurrency stress test
```

---

## What This Demonstrates

- LRU Cache from scratch (not just "used Redis")
- Concurrency in Go (goroutines, mutexes, atomics, singleflight, revalidation dedup)
- Distributed systems thinking (fault tolerance, eventual consistency, graceful shutdown)
- Event-driven architecture (pub/sub invalidation across PoPs)
- Edge compute capabilities (on-the-fly image optimization, HMAC signed URLs, 206 byte-range serving)
- Observability & tracing (Prometheus metrics, end-to-end `X-Trace-ID` & per-hop timing)
- Infrastructure design (stateless compute, stateful storage)
- Networking (HTTP proxying, conditional caching, compression)

---

## License

MIT
