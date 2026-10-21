# RateLimiter-as-a-Service

A distributed rate limiter exposed as an HTTP API, written in Go. Any
number of service instances share one limit per client through Redis, and
every allow/deny decision is made atomically inside Redis by a Lua script,
so concurrent requests for the same client can't slip past the limit, even
when they land on different instances.

- **Two algorithms:** token bucket (allows bursts) and sliding window counter (smooth), chosen per request
- **Distributed and correct under concurrency:** atomic Redis Lua scripts; 0 over-allowed requests in load tests across two instances
- **Per-client limits** from a validated JSON config
- **Survives Redis outages:** configurable fail-open / fail-closed, with every fallback counted and logged
- **Observable:** Prometheus metrics, a provisioned Grafana dashboard, structured JSON logs
- **Load tested with k6:** about 6,100 req/s sustained at p99 27 ms with 0 errors, on one laptop running everything
- **One command to run:** Docker Compose brings up Redis, two app instances, Prometheus and Grafana

![Grafana dashboard during a load test](docs/images/grafana-dashboard.png)

## Contents

- [Quick start](#quick-start)
- [API](#api)
- [Architecture](#architecture)
- [How it works](#how-it-works)
- [Observability](#observability)
- [Load test results](#load-test-results)
- [Configuration](#configuration)
- [Development](#development)
- [Project layout](#project-layout)
- [Design decisions](#design-decisions)
- [Limitations and future work](#limitations-and-future-work)

Full design write-up: [`docs/design-doc.md`](docs/design-doc.md).

---

## Quick start

Requires Docker with Docker Compose.

```bash
git clone <this repo> && cd <repo>
docker compose up -d --build
docker compose ps                  # app1 and app2 should become "healthy"
```

| Service | URL |
|---|---|
| Rate limiter, instance 1 | http://localhost:8081 |
| Rate limiter, instance 2 | http://localhost:8082 |
| Grafana (dashboard "RateLimiter", no login) | http://localhost:3000 |
| Prometheus | http://localhost:9090 |

Make a request:

```bash
curl -s -X POST localhost:8081/check \
  -d '{"client_key":"alice","algorithm":"token_bucket"}'
# {"allowed":true,"remaining":4,"reset_at":"2026-10-22T10:15:30Z"}
```

Check that the limit is shared across both instances. The script sends
10 requests for one client, alternating between app1 and app2, and expects
exactly 5 through (the default limit), not 5 per instance:

```bash
./scripts/smoke.sh
# allowed: 5 / 10
# PASS: limit enforced once across both instances
```

Stop everything with `docker compose down` (add `-v` to also wipe Redis,
Prometheus and Grafana data).

---

## API

### `POST /check`

Asks whether one request from `client_key` is allowed right now, and
records it if it is.

```json
{ "client_key": "alice", "algorithm": "token_bucket" }
```

`algorithm` is `"token_bucket"` or `"sliding_window"`. Each algorithm keeps
its own independent state per client.

| Status | Body | Meaning |
|---|---|---|
| `200` | `{"allowed": true, "remaining": 4, "reset_at": "..."}` | Allowed |
| `429` | `{"allowed": false, "remaining": 0, "reset_at": "..."}` | Over the limit; `reset_at` is when the next request can succeed |
| `400` | `{"error": "..."}` | Invalid JSON, missing `client_key`, or unknown `algorithm` |
| `200` + header `X-RateLimit-Fallback: open` | `{"allowed": true, ...}` | Redis unavailable; allowed by the fail-open policy |
| `503` + headers `X-RateLimit-Fallback: closed`, `Retry-After: 1` | `{"allowed": false, ...}` | Redis unavailable; rejected by the fail-closed policy |

`remaining` is a floor of the requests left; `reset_at` is RFC 3339.

### `GET /healthz`

Liveness: `{"status":"ok"}`. Deliberately doesn't check Redis (see
[Failure handling](#failure-handling)).

### `GET /metrics`

Prometheus metrics (see [Observability](#observability)).

---

## Architecture

```
                    POST /check
   clients ────────────┬─────────────────┐
                       ▼                 ▼
                 ┌──────────┐        ┌──────────┐
                 │   app1   │        │   app2   │   stateless Go services,
                 │  (Go)    │        │  (Go)    │   scale horizontally
                 └────┬─────┘        └─────┬────┘
                      │  EVALSHA allow.lua │        one atomic script
                      └────────┬───────────┘        per decision
                               ▼
                        ┌─────────────┐
                        │    Redis    │  per-client state:
                        └─────────────┘  tb:{client}, sw:{client}

        Prometheus ── scrapes /metrics on app1, app2 ──► Grafana
```

Inside each instance, a request flows through:

```
HTTP handler ──► manager (limits for this client) ──► limiter ──► Redis Lua script
 (internal/server)      (tokenbucket / slidingwindow + config)
```

The app instances hold no limiter state; everything that has to be shared
lives in Redis. That's what lets them scale horizontally without a client
getting its limit once per instance.

---

## How it works

### Algorithms

| | Token bucket | Sliding window counter |
|---|---|---|
| Model | A bucket holds up to `capacity` tokens and refills at `refill_per_sec`; each request spends one | Counts requests in the current fixed window plus a weighted share of the previous one |
| Bursts | Allowed, up to `capacity`, then throttled to the refill rate | Not beyond the limit |
| State per client | 2 values (tokens, last refill time) | 3 values (window start, current count, previous count) |
| Exactness | Exact | Approximation of a true sliding window |
| Good for | APIs where short bursts are fine | Smooth, predictable enforcement |

The sliding window **counter** was chosen over a sliding window **log**
(one entry per request): the log is exact but costs O(requests) memory per
client; the counter is O(1) and close enough in practice.

### Distributed correctness

**The problem.** The obvious Redis implementation reads the client's state
(`HGETALL`), does the math in Go, and writes it back (`HSET`). Under
concurrency, many requests for the same client read the same starting
state, all see a token left, and all get allowed. Across several instances
there's no shared lock to prevent it.

**The fix.** Each algorithm's whole read → update → decide → write sequence
is a Lua script (`tokenbucket/lua/allow.lua`, `slidingwindow/lua/allow.lua`)
run with `EVALSHA`. Redis executes a script atomically, so no other request
can observe or modify the key in between. Scripts are embedded in the
binary with `go:embed`.

**Why not `WATCH`/`MULTI`/`EXEC`?** Optimistic locking retries on every
conflict, and conflicts get *more* frequent the more traffic a key gets,
which is exactly the situation a rate limiter exists for. A script never
retries.

**How it's verified**, at three levels:

1. **Unit tests:** `redis_bucket_race_test.go` and `redis_counter_race_test.go`
   release 300 goroutines at once against one key with a limit of 100 and
   require exactly 100 allowed. A read-modify-write implementation fails
   this reliably.
2. **Tools:** `cmd/racecheck` (package level) and `cmd/httpracecheck` (over
   real HTTP, through the actual handler) repeat the experiment on demand.
3. **Load test:** 200 concurrent clients, 20,000 requests spread across both
   instances: every key gets exactly its limit (see
   [Load test results](#load-test-results)).

Redis keys use hash tags (`tb:{alice}`), and each script touches exactly
one key, so the scripts work unchanged on Redis Cluster.

### Per-client limits

Limits come from a JSON file (`CONFIG_FILE`) loaded at startup:

```json
{
  "default": {
    "token_bucket":   { "capacity": 5, "refill_per_sec": 0.5 },
    "sliding_window": { "limit": 5, "window": "10s" }
  },
  "clients": {
    "free-tier-app": { "token_bucket": { "capacity": 2, "refill_per_sec": 0.1 } },
    "premium-app":   { "token_bucket": { "capacity": 100, "refill_per_sec": 20 } }
  }
}
```

Resolution is per algorithm: **client override → file `default` →
built-in default** (5 requests per 10s). Validation is strict: unknown
fields, zero or negative values, empty client keys and windows without a
unit all stop the server at startup, so a typo can't silently put a client
on the wrong limit.

Limits are passed into the Lua script on every call rather than stored in
Redis, so a changed limit applies on the next request with no data
migration. With Docker Compose, edit `clients.example.json` and run
`docker compose restart app1 app2`.

### Failure handling

Every Redis call has a 250 ms timeout. If Redis can't decide (down, timed
out, script error), the server neither crashes nor hangs; `FAIL_MODE` does:

| `FAIL_MODE` | Response | Trade-off |
|---|---|---|
| `open` *(default)* | `200`, allowed, `X-RateLimit-Fallback: open` | Limits are briefly unenforced, but every API behind the limiter stays up |
| `closed` | `503`, `Retry-After: 1`, `X-RateLimit-Fallback: closed` | Nothing gets through unchecked, but a Redis outage takes down every API behind the limiter |

**Fail-open is the default** because the limiter sits in front of every
request. Failing closed would make Redis a single point of failure for
every API behind it. `closed` is for limits that protect something costly
or abuse-prone (logins, SMS sends, paid third-party calls). Envoy's rate
limit filter makes the same default choice.

**503, not 429, when failing closed:** the client isn't over its limit;
the limiter is unavailable, and callers should be able to tell the two
apart.

Every fallback is counted in `ratelimiter_backend_errors_total` and logged
at `WARN`, and limiting resumes on the next request after Redis recovers.
Startup, by contrast, is strict: if Redis is unreachable at boot, the
process exits (usually a configuration error), and the container restart
policy retries.

Try it:

```bash
docker compose stop redis
curl -si -X POST localhost:8081/check -d '{"client_key":"alice","algorithm":"token_bucket"}'
#   HTTP/1.1 200 OK
#   X-Ratelimit-Fallback: open
docker compose start redis
```

To try the fail-closed policy, run `FAIL_MODE=closed docker compose up -d app1 app2`, stop
Redis, and expect `503`. Run `docker compose up -d app1 app2` again to go back.

---

## Observability

### Metrics

| Metric | Type | Labels | Answers |
|---|---|---|---|
| `ratelimiter_check_requests_total` | counter | `algorithm`, `allowed` | Decisions made, allowed vs rejected |
| `ratelimiter_check_duration_seconds` | histogram | `algorithm` | Decision latency (buckets 0.25 ms … 1 s) |
| `ratelimiter_check_errors_total` | counter | `reason` | Requests rejected as malformed (400s): a broken caller, not a client over its limit |
| `ratelimiter_backend_errors_total` | counter | `algorithm`, `fail_mode` | Decisions made by `FAIL_MODE` because Redis couldn't answer; should be 0 |

Prometheus adds the `instance` label (`app1`, `app2`) at scrape time.

### Dashboard

Grafana's data source and the "RateLimiter" dashboard are provisioned from
`deploy/grafana/`, so they appear with no setup. Panels: instances up,
decisions/sec, rejected %, p99 decision latency, allowed vs rejected over
time, traffic per instance, p50/p99 latency per algorithm, 400s by reason,
and Redis failures by fail mode.

### Logs

Structured JSON on stdout (`log/slog`), every line tagged with `instance`:

| Event | Level | Fields |
|---|---|---|
| Request rejected (429) | `INFO` | `client_key`, `algorithm`, `remaining`, `reset_at`, `duration_ms` |
| Bad request (400) | `INFO` | `reason`, `client_key`, `algorithm` |
| Redis error, fail mode applied | `WARN` | `client_key`, `algorithm`, `fail_mode`, `allowed`, `duration_ms`, `error` |

Allowed requests aren't logged: they're the hot path, and the metrics
already count them. `LOG_LEVEL=warn` also drops the 429 lines.

```bash
docker compose logs app1 app2 | grep '"request rejected"'
```

---

## Load test results

Measured with [k6](https://k6.io) against the Docker Compose stack (two app
instances, one Redis), with everything (including k6) on one machine.
Method, raw output and how to reproduce: [`loadtest/README.md`](loadtest/README.md).
Run it yourself with `./loadtest/run.sh`.

**Machine:** laptop with an Intel Core i7-1355U (12 threads) and 12 GiB
RAM, Linux, Docker 29.1. k6, both app instances, Redis, Prometheus and
Grafana all ran as containers on it, sharing the same CPU.

**Correctness under load: PASS.** 200 concurrent clients sent 20,000
requests in 3.6 s, randomly split across both instances, to four keys with
fixed limits that can't refill during the test. The only correct result is
exactly the limit, and every key hit it, with both instances contributing:

| Key | Algorithm | Limit | Requests | Allowed | Allowed via app1 / app2 | Over-allowed |
|---|---|---|---|---|---|---|
| hot-tb-100 | token bucket | 100 | 5,000 | 100 | 46 / 54 | 0 |
| hot-tb-1000 | token bucket | 1,000 | 5,000 | 1,000 | 482 / 518 | 0 |
| hot-sw-100 | sliding window | 100 | 5,000 | 100 | 44 / 56 | 0 |
| hot-sw-1000 | sliding window | 1,000 | 5,000 | 1,000 | 526 / 474 | 0 |

No fail-mode fallbacks and no unexpected status codes.

**Throughput and latency: PASS.** 100 virtual users with no think time, a
30 s ramp, then 60 s of steady load across 10,000 client keys and both
algorithms:

| Metric | Value |
|---|---|
| Sustained throughput | **6,129 req/s** (367,718 requests in 60 s) |
| Split across instances | app1 184,050 / app2 183,668 requests |
| Latency (k6, full round trip) p50 / p95 / p99 | 15.4 / 21.6 / **27.5 ms** |
| Latency p99 by algorithm | token bucket 27.3 ms, sliding window 27.6 ms |
| Errors | **0** (0% failed, 0% non-200, 0 fail-mode fallbacks) |
| Server-side decisions/s (Prometheus) | 6,174 |

**Reading the latency.** At this load the laptop's CPU is saturated by k6,
both instances and Redis together, so most of the 15–27 ms is time spent
waiting for CPU, not the decision itself. Prometheus' server-side histogram
agrees: most decisions fell in its 10–25 ms bucket, which only says the
wait happens inside the app too. The meaningful results are the
throughput, the zero errors, and the two algorithms performing identically.
Running k6 on a separate machine, or at lower load, would show the
decision's own latency.

---

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | HTTP port |
| `REDIS_ADDR` | `localhost:6379` | Redis `host:port` |
| `CONFIG_FILE` | *(unset)* | Per-client limits JSON. Unset = built-in default for everyone; missing or invalid = exit at startup |
| `FAIL_MODE` | `open` | `open` or `closed`: what `/check` answers when Redis is unavailable |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `INSTANCE_NAME` | hostname | Name on every log line |

Docker Compose only:

| Variable | Default | Purpose |
|---|---|---|
| `CLIENTS_FILE` | `./clients.example.json` | Host file mounted as the containers' `CONFIG_FILE` |
| `FAIL_MODE`, `LOG_LEVEL` | `open`, `info` | Passed through to both instances, e.g. `FAIL_MODE=closed docker compose up -d` |

---

## Development

Requires Go 1.25+ and Docker (for Redis).

```bash
docker compose up -d redis
go run ./cmd/server                                   # built-in default limits
CONFIG_FILE=clients.example.json go run ./cmd/server  # per-client limits
```

Tests (Redis-backed tests skip themselves if Redis isn't running):

```bash
go test ./...
go test -race ./...
```

Verification tools:

```bash
go run ./cmd/racecheck -algo token_bucket -trials 5       # concurrency check at the package level
go run ./cmd/httpracecheck -algo sliding_window -trials 5 # same, over real HTTP
go run ./cmd/demo                                         # token bucket walkthrough, no Redis
```

Common tasks are also in the `Makefile` (`make help` lists them):
`make up`, `make smoke`, `make test`, `make test-race`, `make loadtest`.

---

## Project layout

```
.
├── cmd/
│   ├── server/          # the HTTP service (entrypoint, healthcheck subcommand)
│   ├── racecheck/       # concurrency check against the limiter packages
│   ├── httpracecheck/   # same check over real HTTP
│   └── demo/            # in-process token bucket walkthrough
├── tokenbucket/         # token bucket: in-memory + Redis, lua/allow.lua
├── slidingwindow/       # sliding window counter: in-memory + Redis, lua/allow.lua
├── config/              # per-client limits: JSON file -> resolvers
├── internal/
│   ├── server/          # routes, /check handler, fail mode, logging
│   └── metrics/         # Prometheus collectors
├── deploy/
│   ├── prometheus/      # scrape config
│   └── grafana/         # provisioned data source + dashboard
├── loadtest/            # k6 tests, runner script, results
├── scripts/smoke.sh     # cross-instance smoke test
├── docs/design-doc.md   # design document
├── Dockerfile           # multi-stage build -> distroless, non-root
├── docker-compose.yml   # Redis + 2 instances + Prometheus + Grafana (+ k6)
└── clients.example.json # sample per-client limits
```

Each algorithm package contains an in-memory implementation (the reference
for the math, and what the fast HTTP tests use) and a Redis implementation
(what the service runs). Both satisfy the same `Limiter` interface, so the
HTTP layer doesn't know which it's talking to.

---

## Design decisions

The full reasoning is in the [design doc](docs/design-doc.md). In short:

| Decision | Why |
|---|---|
| Redis for shared state | Per-instance memory would give each client its limit once per instance |
| Lua scripts, not `WATCH`/`MULTI` | Atomic with no retries; optimistic locking degrades under exactly the contention a limiter sees |
| Fail-open by default, configurable | A limiter shouldn't turn a Redis blip into an outage of every API behind it |
| 503 (not 429) when failing closed | Callers can tell "over your limit" from "limiter unavailable" |
| Limits from a file, passed to Lua per call | No network hop on the hot path to look up limits; changes need no data migration |
| `TryAllow()` as an optional interface | Redis limiters can report errors without changing the in-memory types or their tests |
| Strict at startup, tolerant at runtime | Bad config fails loudly; runtime Redis trouble degrades gracefully instead of crashing every instance |
| No logs for allowed requests | They're the hot path and already counted by metrics |
| stdlib `net/http`, no router | Go's method-aware patterns cover three routes; a router adds a dependency for nothing |
| Distroless image + self-healthcheck | No shell or package manager in production; the binary checks its own `/healthz` |
| Two instances in Compose, k6 inside the network | Cross-instance correctness is demonstrated rather than assumed, and measured without port-forwarding overhead |

---

## Limitations and future work

- **`client_key` is trusted.** Any caller can claim any client's key. In
  production the limiter sits behind an API gateway or authenticates
  callers (API keys or mTLS).
- **Three Redis round trips per decision.** The allow decision is one
  atomic script, but `remaining`/`reset_at` are read separately afterwards
  (so they can be slightly stale under concurrency). The scripts already
  return the post-decision state, so using it would make each check a
  single round trip, roughly tripling Redis headroom.
- **Limits change only on restart.** Upgrade path: limits in Redis with a
  short-TTL local cache; the managers only depend on a resolver function,
  so this slots in without touching the algorithms.
- **Single Redis.** The scripts are Cluster-ready (one hash-tagged key
  each); production would run Redis Cluster or Sentinel for availability.
- **Not deployed.** It runs as a one-command local stack; the image is
  ready for any container platform.
- **Possible additions:** named tiers (profiles shared by many clients),
  weighted requests (`AllowN` exists in the in-memory bucket), a `/readyz`
  endpoint that checks Redis.
