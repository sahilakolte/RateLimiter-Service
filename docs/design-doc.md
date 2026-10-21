# Design Doc: RateLimiter-as-a-Service

## 1. Context and problem

Backend APIs need to cap how many requests each client can make over time:
to protect downstream resources, keep usage fair between tenants, and
blunt abuse. Embedding a limiter in each service duplicates logic, and an
in-process limiter breaks as soon as a service runs more than one
instance: each instance counts separately, so a client gets its limit once
per instance.

This project builds the limiter as a **standalone HTTP service**. An
application calls `POST /check` before doing work for a client and gets
back allowed/denied plus standard rate-limit metadata. The service runs as
any number of stateless instances over shared state in Redis.

## 2. Goals and non-goals

**Goals**

- Correct limits under concurrency, across multiple service instances.
- Two algorithms with different burst behavior, selectable per request.
- Different limits per client.
- Low decision latency: target **< 10 ms** server-side.
- Defined, observable behavior when the state store fails.
- Operable: metrics, dashboard, structured logs, one-command local stack.

**Non-goals**

- Authenticating callers (assumed to sit behind a gateway).
- Changing limits at runtime without a restart.
- Multi-region deployment.
- Weighted requests (cost > 1) over the API.

## 3. Requirements

| # | Requirement | How it's met |
|---|---|---|
| F1 | Decide allow/deny for a client key | `POST /check` |
| F2 | Token bucket and sliding window counter | Two packages, chosen by the `algorithm` field |
| F3 | Per-client limits | JSON config with per-algorithm overrides |
| F4 | Return `allowed`, `remaining`, `reset_at` | Response body; 429 when denied |
| N1 | No over-allow under concurrency, across instances | Atomic Redis Lua scripts; verified by tests and load tests (§8) |
| N2 | Decision latency < 10 ms | Not yet shown: the only measurement was under full CPU saturation, where queueing dominates |
| N3 | Defined behavior when Redis fails | Configurable fail-open / fail-closed |
| N4 | Observable | Prometheus metrics, Grafana dashboard, JSON logs |

## 4. API

### `POST /check`

```json
{ "client_key": "alice", "algorithm": "token_bucket" }
```

| Status | Body | When |
|---|---|---|
| 200 | `{"allowed":true,"remaining":4,"reset_at":"2026-10-22T10:15:30Z"}` | Allowed |
| 429 | `{"allowed":false,"remaining":0,"reset_at":"..."}` | Over the limit |
| 400 | `{"error":"..."}` | Invalid JSON, missing `client_key`, unknown `algorithm` |
| 200 + `X-RateLimit-Fallback: open` | allowed | Redis unavailable, fail-open |
| 503 + `X-RateLimit-Fallback: closed`, `Retry-After: 1` | denied | Redis unavailable, fail-closed |

`algorithm` is a per-request choice and each algorithm keeps independent
state per client, which makes the behavioral difference directly
observable on the same client.

### `GET /healthz`, `GET /metrics`

Liveness (no dependency checks) and Prometheus metrics.

## 5. Architecture

```
   clients ──POST /check──► app1 ┐
                                 ├──EVALSHA──► Redis (tb:{client}, sw:{client})
   clients ──POST /check──► app2 ┘
   Prometheus ──scrape──► app1, app2 ──► Grafana
```

Inside an instance:

```
internal/server (HTTP, fail mode, logs, metrics)
   └─► manager (resolves the client's limits from config)
         └─► limiter: RedisBucket / RedisCounter
               └─► Redis: one Lua script per decision
```

Instances are stateless; all shared state is in Redis. Each algorithm
package also has an in-memory implementation behind the same `Limiter`
interface. It serves as the reference implementation of the math and lets
the HTTP-layer tests run without Redis.

## 6. Detailed design

### 6.1 Token bucket

State per client: `tokens`, `last_refill`. On each request:

```
tokens = min(capacity, tokens + (now - last_refill) * refill_per_sec)
if tokens >= 1: tokens -= 1; allow   else: deny
```

Bursts up to `capacity`, then a steady `refill_per_sec`. `reset_at` is when
the next whole token arrives.

### 6.2 Sliding window counter

State per client: `curr_start`, `curr_count`, `prev_count`. The window
start advances one window at a time: after one window the current count
becomes the previous one; after two or more idle windows both reset. The
estimate of requests in the trailing window is:

```
estimate = prev_count * (1 - elapsed_in_curr / window) + curr_count
allow if estimate + 1 <= limit
```

O(1) memory per client. It's an approximation of a true sliding window
(it assumes the previous window's requests were evenly spread), traded for
not storing a timestamp per request as a sliding window *log* would.

### 6.3 Atomicity across instances

**Failure mode of the obvious design.** `HGETALL` → compute in Go → `HSET`
is three steps. Concurrent requests for one key read the same state and
all allow. A mutex fixes this in one process, not across instances.

**Chosen design.** Each algorithm's full read → update → decide → write
runs as a Lua script via `EVALSHA` (falling back to `EVAL` when the script
isn't cached, e.g. after a Redis restart). Redis runs scripts atomically.
The caller passes `now` and the client's limits as arguments, so:

- every instance uses one clock source per decision (its own), and the
  script stays deterministic;
- limit changes take effect on the next call with no stored-config
  migration.

Each write sets a TTL (time to refill fully, or two windows, plus a margin)
so idle clients don't accumulate keys.

**Alternatives considered**

| Option | Why not |
|---|---|
| `WATCH`/`MULTI`/`EXEC` (optimistic locking) | Retries on conflict; conflicts grow with contention, which is the limiter's normal case |
| Distributed lock (e.g. Redlock) per key | Extra round trips and lock-expiry edge cases for what one script does atomically |
| Per-instance memory + sync | Over-allows between syncs; complexity grows with instance count |
| `INCR` + `EXPIRE` fixed window | Atomic, but allows up to 2× the limit around window boundaries |

**Numeric precision.** Lua 5.1 numbers are doubles. Unix-nanosecond
timestamps (~1.8e18) exceed 2^53, so they carry ~0.1 ms of error, which is
irrelevant for windows measured in seconds. The script writes them in
scientific notation, which the Go read path parses explicitly (an earlier
integer-only parser silently broke `remaining`/`reset_at`; a regression
test now covers it).

**Cluster readiness.** Keys use hash tags (`tb:{alice}`, `sw:{alice}`) and
each script touches exactly one key, so they run unchanged on Redis
Cluster.

### 6.4 Per-client configuration

A JSON file is parsed once at startup into an immutable map.
Resolution is per algorithm: client override → file default → built-in
default (5 requests / 10 s). Validation rejects unknown fields,
non-positive values, empty keys and unit-less windows at startup.

*Why a file, not Redis:* the lookup is on every request's hot path; a map
read costs nothing, a Redis lookup costs a round trip or a cache with
invalidation. *Cost:* changing a limit needs a restart, and all instances
must run the same file. *Upgrade path:* limits in Redis with a short-TTL
local cache. The managers depend only on a resolver function, so this
doesn't touch the algorithms.

### 6.5 Failure handling

Every Redis call is bounded by a 250 ms timeout. The Redis limiters expose
`TryAllow() (bool, error)`. On error, the HTTP layer applies `FAIL_MODE`:

- **open (default):** allow, `200`, `X-RateLimit-Fallback: open`.
- **closed:** deny, `503` + `Retry-After: 1`, `X-RateLimit-Fallback: closed`.

The `remaining`/`reset_at` reads are skipped on this path; with Redis down
each would only wait out its own timeout.

*Why fail-open by default:* the limiter is in front of every request to
every protected API. Fail-closed makes Redis a single point of failure for
all of them. A short period without enforcement is the better trade for
general traffic (and is Envoy's rate-limit filter default). Fail-closed is
for limits protecting expensive or abuse-prone operations.

*Why 503 rather than 429:* the client isn't over its limit; the limiter is
unavailable. Distinct codes let callers and dashboards tell them apart.

*Startup vs runtime:* Redis unreachable at startup exits the process
(almost always misconfiguration; the orchestrator retries). Redis lost at
runtime degrades per request, and `/healthz` stays green on purpose:
failing liveness would get healthy instances restarted, which can't fix
Redis.

The policy lives in the HTTP layer, not the limiter packages. Their
`Allow()` stays conservative (an error counts as "deny"), which is what the
concurrency tests measure.

### 6.6 Observability

| Signal | What |
|---|---|
| `ratelimiter_check_requests_total{algorithm,allowed}` | Decisions, allowed vs rejected |
| `ratelimiter_check_duration_seconds{algorithm}` | Decision latency histogram, 0.25 ms … 1 s buckets (Prometheus' defaults start at 5 ms, which hides everything that matters here) |
| `ratelimiter_check_errors_total{reason}` | Malformed requests: a caller bug, alerted on separately from limit hits |
| `ratelimiter_backend_errors_total{algorithm,fail_mode}` | Decisions made by the fail mode; should be 0 |
| Grafana dashboard | Provisioned from files: throughput, rejection rate, per-instance traffic, latency per algorithm, 400s, Redis failures |
| Logs | JSON (`log/slog`), tagged with instance; one line per 429, 400 and Redis error; none for allowed requests (hot path, already counted) |

## 7. Deployment

- **Image:** multi-stage build to `distroless/static:nonroot`: a static
  binary, no shell, non-root. The binary implements its own `healthcheck`
  subcommand for the Docker `HEALTHCHECK`.
- **Shutdown:** on SIGTERM, stop accepting connections, drain in-flight
  requests (≤ 8 s, inside Docker's 10 s grace period), close Redis.
- **Local stack:** Docker Compose runs Redis, two app instances, Prometheus
  and Grafana. Two instances make cross-instance behavior testable
  locally.

## 8. Testing and validation

| Level | What it shows |
|---|---|
| Unit tests (in-memory) | Refill timing, bursts, exact-limit edges, window rollover, per-client isolation |
| Redis race tests | 300 concurrent goroutines, one key, limit 100 → exactly 100 allowed, for both algorithms |
| Redis-down tests | `TryAllow` errors within the timeout; `Allow` fails closed |
| Handler tests | Status codes, response shape, fail-open/closed responses, log lines, metrics |
| Metadata regression tests | `remaining`/`reset_at` correct after Lua writes |
| `cmd/racecheck`, `cmd/httpracecheck` | The concurrency check on demand, at package level and over HTTP |
| `scripts/smoke.sh` | One limit shared across both running instances |
| k6 correctness test | 200 clients, 20,000 requests across both instances → every key exactly at its limit |
| k6 throughput test | Sustained throughput and latency |

## 9. Results

One laptop (Intel Core i7-1355U, 12 threads, 12 GiB RAM, Linux), with k6,
both instances, Redis, Prometheus and Grafana all in Docker on it.

| Measure | Result |
|---|---|
| Over-allowed requests, 20,000 requests from 200 concurrent clients across 2 instances | **0** (all four keys exactly at their limit of 100 or 1,000) |
| Sustained throughput, 100 clients, 60 s steady state | **6,129 req/s** (6,174 decisions/s server-side) |
| Client-side latency p50 / p95 / p99 | 15.4 / 21.6 / 27.5 ms |
| Error rate | 0% (0 of 367,718 steady-state requests) |
| Fail-mode fallbacks | 0 in both tests |

**On N2.** At 100 clients the CPU is saturated by the load generator and
the services together, so latency is mostly queueing: the server-side
histogram puts most decisions in its 10–25 ms bucket, the same range k6
sees. This shows the system holds 6,100+ req/s with no errors and no
over-allows, but it doesn't isolate the decision's own cost. Validating
N2 needs a run with k6 on a separate machine or at a load below
saturation, ideally after the single-round-trip change in §10.

## 10. Scaling

**Where the limit is today.** Instances are stateless and scale out
freely; the shared bottleneck is Redis, which executes scripts on a single
thread. Each check currently costs three Redis round trips (the script,
then reads for `remaining` and `reset_at`).

**At 10× load**

1. **One round trip per check:** use the post-decision state the scripts
   already return instead of separate reads. That is ~3× fewer Redis
   operations and lower latency, and also makes `remaining`/`reset_at`
   exact.
2. **Redis Cluster:** keys are already hash-tagged and single-key per
   script, so sharding by client key is a deployment change, not a code
   change.
3. **Connection pooling and pipelining** tuned per instance; keep app and
   Redis in the same zone.

**At 100× / global**

4. **Hot keys:** a single very hot client pins one shard. Mitigate with
   local token leasing: an instance takes a batch of tokens from Redis and
   spends them locally, trading a little precision for far fewer calls.
5. **Multi-region:** per-region limits (simple, and usually acceptable), or
   approximate global limits with periodically reconciled counters (e.g.
   CRDT-style G-counters) when a single global number matters.
6. **Config:** move limits to Redis or a config service with a local
   short-TTL cache so they change without a redeploy.

## 11. Limitations and future work

- `client_key` is caller-asserted; production needs authentication (API
  keys or mTLS) or a trusted gateway in front.
- `remaining`/`reset_at` are read after the decision and can be slightly
  stale under concurrency (fixed by §10.1).
- Config changes need a restart (§6.4 upgrade path).
- Single Redis node in the reference setup; production would use Redis
  Sentinel or Cluster.
- Candidates: named tiers, weighted requests, a `/readyz` that checks
  Redis, cloud deployment.
