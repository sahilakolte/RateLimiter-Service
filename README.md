# RateLimiter-as-a-Service

A distributed rate limiter exposed as an HTTP API. Token bucket and sliding
window counter algorithms, atomic under concurrent multi-instance access via
Redis + Lua.

**Status:** `/check` is live, backed by both algorithms, now Redis-backed
so state is shared across app instances instead of living in one process's
memory. Send a `client_key` and an `algorithm` (`"token_bucket"` or
`"sliding_window"`) and get back `allowed` / `remaining` / `reset_at`, with
a 429 on rejection.

**Metrics.** `GET /metrics` exposes Prometheus-format counters and
a latency histogram for every `/check` request -- see "Metrics" below.

**Per-client limits.** Different client keys can now have different
limits, set in a small JSON file (`CONFIG_FILE`) -- see "Per-client limits"
below. With no file, every client gets the built-in default (5 per 10s).

**Both algorithms are now distributed-safe.** `tokenbucket.RedisBucket.Allow`
and `slidingwindow.RedisCounter.Allow` each run an atomic Lua script
(`tokenbucket/lua/allow.lua`, `slidingwindow/lua/allow.lua`) instead of the
old HGETALL-then-HSET round trip, so concurrent requests for the same
client key can no longer interleave and over-allow. See "Distributed
correctness" below.

## Project layout

```
ratelimiter/
├── cmd/
│   ├── server/
│   │   └── main.go            # HTTP server entrypoint
│   ├── demo/
│   │   └── main.go            # standalone CLI demo of the algorithms
│   ├── racecheck/
│   │   └── main.go            # hammer Allow() directly (package-level, no HTTP)
│   └── httpracecheck/
│       └── main.go            # hammer POST /check over real HTTP
├── config/
│   ├── config.go              # per-client limits: JSON file -> resolver funcs
│   └── config_test.go
├── clients.example.json       # sample per-client config
├── internal/
│   ├── metrics/
│   │   ├── metrics.go          # Prometheus collectors + GET /metrics handler
│   │   └── metrics_test.go
│   └── server/
│       ├── server.go          # routes + handlers
│       └── server_test.go
├── tokenbucket/
│   ├── token_bucket.go        # single-key token bucket (in-memory)
│   ├── manager.go             # per-client-key bucket lookup (in-memory)
│   ├── limiter.go             # Limiter/BucketManager interfaces
│   ├── redis_bucket.go        # Redis-backed bucket (atomic Allow via Lua)
│   ├── redis_manager.go       # Redis-backed manager
│   ├── lua.go                 # embeds + wraps lua/allow.lua
│   ├── lua/allow.lua          # atomic check-and-decrement script
│   ├── redis_bucket_race_test.go  # race repro -- proves the fix
│   └── token_bucket_test.go
├── slidingwindow/
│   ├── counter.go             # single-key sliding window counter (in-memory)
│   ├── manager.go             # per-client-key counter lookup (in-memory)
│   ├── limiter.go             # Limiter/CounterManager interfaces
│   ├── redis_counter.go       # Redis-backed counter (atomic Allow via Lua)
│   ├── redis_manager.go       # Redis-backed manager
│   ├── lua.go                 # embeds + wraps lua/allow.lua
│   ├── lua/allow.lua          # atomic check-and-increment script
│   ├── redis_counter_race_test.go  # race repro -- proves the fix
│   └── counter_test.go
├── docker-compose.yml          # local Redis
├── go.mod
└── README.md
```

`internal/` is Go's convention for "not importable by other modules" — this
service isn't meant to be used as a library, so everything except `main`
lives there.

## Prerequisites

- Go 1.22+ (`go version` to check)
- Docker + Docker Compose (for Redis)

## Getting started

1. **Start Redis** (required now — the server won't start without it):

   ```bash
   docker compose up -d
   docker compose ps          # should show ratelimiter-redis as healthy
   ```

2. **Run the server:**

   ```bash
   go run ./cmd/server
   ```

   You should see:
   ```
   connected to redis at localhost:6379
   ratelimiter server listening on :8080
   ```

   If Redis isn't reachable, the server logs the error and exits rather
   than silently falling back to in-memory state — a distributed rate
   limiter that quietly stops being distributed is worse than one that
   fails loudly. (Fail-open vs fail-closed for an already-running server
   that *loses* its Redis connection mid-flight is a separate decision.)

3. **Hit the health check:**

   ```bash
   curl -i http://localhost:8080/healthz
   ```

   Expected:
   ```
   HTTP/1.1 200 OK
   Content-Type: application/json

   {"status":"ok"}
   ```

4. **Hit `/metrics`:**

   ```bash
   curl -s http://localhost:8080/metrics | grep ratelimiter_
   ```

   Empty until at least one `/check` request has happened -- see "Metrics"
   below for what's exposed.

5. **Hit `/check`:**

   ```bash
   curl -s -X POST http://localhost:8080/check \
     -d '{"client_key":"alice","algorithm":"token_bucket"}'
   ```

   Expected (first 5 requests for a fresh key, default limit is 5 per 10s —
   see `docs/design-doc.md` section 5):
   ```json
   {"allowed":true,"remaining":4,"reset_at":"2026-09-13T18:00:07Z"}
   ```

   The 6th request within the window gets a `429` with `"allowed":false`.
   Swap `"algorithm"` to `"sliding_window"` to hit the other limiter — same
   client key, independent counters per algorithm.

   `algorithm` must be `"token_bucket"` or `"sliding_window"`; missing
   `client_key`, an unrecognized `algorithm`, or invalid JSON all return
   `400` with `{"error": "..."}`.

6. **Run tests:**

   ```bash
   go test ./...
   ```

   To run just one algorithm's tests (useful while iterating), or with the
   race detector on:

   ```bash
   go test ./tokenbucket/...
   go test ./slidingwindow/... -race
   ```

7. **Try the algorithms without the HTTP layer:**

   ```bash
   go run ./cmd/demo
   ```

   Prints a burst/refill/multi-client walkthrough straight against the
   `tokenbucket` package — handy for building intuition before the
   `/check` endpoint exists.

## Metrics

`GET /metrics` serves Prometheus text-exposition format via
`github.com/prometheus/client_golang`. Three metrics, all under the
`ratelimiter_` namespace:

| Metric | Type | Labels | What it answers |
|---|---|---|---|
| `ratelimiter_check_requests_total` | counter | `algorithm`, `allowed` | How many `/check` requests reached a decision, and how many were allowed vs rejected, per algorithm |
| `ratelimiter_check_errors_total` | counter | `reason` (`invalid_json`, `missing_client_key`, `unknown_algorithm`) | How many `/check` requests never reached a decision -- almost always a broken caller integration, not a client hitting its limit |
| `ratelimiter_check_duration_seconds` | histogram | `algorithm` | How long a decision takes to compute (the design doc's sub-10ms target) |

```bash
curl -s http://localhost:8080/check -X POST -d '{"client_key":"alice","algorithm":"token_bucket"}' >/dev/null
curl -s http://localhost:8080/metrics | grep ratelimiter_check_requests_total
# ratelimiter_check_requests_total{algorithm="token_bucket",allowed="true"} 1
```

`allowed`/`rejected` totals for one algorithm: `sum(rate(ratelimiter_check_requests_total{algorithm="token_bucket"}[5m])) by (allowed)`.
p99 decision latency: `histogram_quantile(0.99, rate(ratelimiter_check_duration_seconds_bucket[5m]))`.

Metrics are process-global, not per-instance-tagged here -- when this runs
as multiple instances behind a load balancer (the whole point of the Redis
work), a real Prometheus scrape config adds the `instance` label itself; no
extra code needed on this side for that.

## Distributed correctness

**The race.** Both `RedisBucket.Allow` and `RedisCounter.Allow`
originally did `HGETALL` -> refill/window math in Go -> `HSET`, three
separate Redis round trips. Nothing stopped two concurrent requests for
the *same* client key from both reading the same starting state, both
deciding "there's room left", and both consuming it -- an over-allow.
`redis_bucket_race_test.go` and `redis_counter_race_test.go` reproduce
this deterministically: 300 goroutines hit one fresh key (capacity 100,
no refill / a window far longer than the trial takes) released at once
via a closed channel to maximize interleaving. Against the naive versions
this reliably let through more than 100.

**The fix.** `Allow` now runs
`tokenbucket/lua/allow.lua` / `slidingwindow/lua/allow.lua` via `EVALSHA`
(go-redis's `redis.Script` handles the SHA-caching / fall-back-to-`EVAL`
dance). Each script does the exact same math the naive version did, but as
Lua running *inside* Redis -- Redis is single-threaded per script
execution, so the whole read-refill/advance-decide-write sequence is one
atomic step. No other client can observe or mutate the key mid-script.
Same race tests, same assertions, both now pass unmodified -- that's the
proof, and `go run ./cmd/racecheck -algo <token_bucket|sliding_window>
-trials 5` confirms it experimentally outside the test suite too.

**Confirmed one layer up too.** Everything above exercises
`Allow()` directly -- `racecheck` never touches HTTP. `cmd/httpracecheck`
repeats the same experiment (300 concurrent goroutines, one shared client
key, released at once) but as real `POST /check` requests over real HTTP
against the actual `internal/server.Server` handler, counting `200`s
instead of `Allow() == true`. Both algorithms land exactly on capacity
there too --
`go run ./cmd/httpracecheck -algo <token_bucket|sliding_window> -trials 5`
-- so the fix holds through the JSON/handler layer, not just at the
package level.

**Why the fix lives in Lua and not, say, a `WATCH`/`MULTI`/`EXEC`
transaction:** optimistic locking (`WATCH`) would need a retry loop on
every contended key, which gets worse the more concurrent traffic there
is for that key -- exactly backwards for a rate limiter, whose whole job
is to sit in the hot path of contended keys. A Lua script has no retries:
it either runs atomically to completion or doesn't run at all.

**What's still open:** `Remaining()` and `ResetAt()`, on both limiters,
still do the old non-atomic `HGETALL` + Go-side refill/advance (no write).
They can return momentarily stale numbers if another request updates the
key between the read and when the response is built, but they don't
affect the allow/deny decision itself -- only the reported
`remaining`/`reset_at` metadata -- so this is a smaller, tolerated gap
that stayed intentionally out of scope for both Lua-script days.

## Configuration

| Env var | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | Port the HTTP server listens on |
| `REDIS_ADDR` | `localhost:6379` | `host:port` of the Redis instance backing both limiters |
| `CONFIG_FILE` | *(unset)* | Path to a per-client limits JSON file (see below). Unset = every client uses the built-in default. A file that is missing or invalid makes the server exit at startup. |

## Per-client limits

Copy `clients.example.json`, edit it, and point `CONFIG_FILE` at it:

```bash
CONFIG_FILE=clients.example.json go run ./cmd/server
```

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

Resolution is per algorithm: **client override > file `default` > built-in
default**. A client that overrides only `token_bucket` still gets the
default `sliding_window`. `window` needs a unit (`"10s"`, `"1m"`); a bare
number is rejected. Unknown fields, zero/negative values, and empty client
keys are all startup errors -- a typo should fail loudly, not quietly put a
client on the default limit.

Try it (with the example file, `free-tier-app` gets 2 requests, then 429;
`premium-app` gets 100):

```bash
for i in 1 2 3; do curl -s -o /dev/null -w "%{http_code}\n" -X POST localhost:8080/check \
  -d '{"client_key":"free-tier-app","algorithm":"token_bucket"}'; done
# 200, 200, 429
```

## Design decisions so far

- **stdlib `net/http`, no router framework yet.** Two routes doesn't justify
  a dependency like `chi`. If routing needs grow (middleware chains,
  per-algorithm sub-routes), swapping in `chi` later is a contained change —
  it won't touch the handler bodies. Worth mentioning in interviews as a
  "build for today's complexity, not imagined complexity" call.
- **`/healthz` doesn't check Redis.** Liveness (is the process up?) and
  readiness (can it serve real traffic, i.e. is Redis reachable?) are
  different concerns. A `/readyz` that pings Redis can come later once the
  app actually depends on Redis for something.
- **`internal/` package layout.** Standard Go convention to prevent other
  modules from importing implementation details.
- **Token bucket vs sliding window counter, both built.** Rather than pick
  one, both live as separate, independent packages (`tokenbucket/`,
  `slidingwindow/`) with the same shape (`Allow` / `Remaining` / `ResetAt`,
  plus a `Manager` for per-client-key isolation). This makes the trade-off a
  demonstrated fact, not just a claim: token bucket allows bursts up to its
  capacity; the sliding window counter estimates request count over a
  trailing interval and has no burst allowance beyond the limit, at the cost
  of being an *approximation* rather than an exact count.
- **Sliding window counter, not sliding window log.** The counter tracks two
  integers per client (current + previous fixed-window counts) and weights
  the previous window's contribution by how much it overlaps the trailing
  window — O(1) memory per client. A sliding window *log* (storing every
  request timestamp) would be exact but O(n) memory per client; not worth it
  for this project's scale, and worth being able to explain the trade-off in
  an interview.
- **`/check` dispatches by an `algorithm` field, not separate routes per
  algorithm.** One endpoint, one request/response shape; the algorithm name
  just picks which manager handles it. Keeps the API contract in
  `docs/design-doc.md` accurate and avoids `/check/token-bucket` vs
  `/check/sliding-window` route duplication for what's really one decision
  (allow/deny) with two possible strategies behind it.
- **`Allow()` and the `Remaining`/`ResetAt` reads it's used for are three
  separate locked calls, not one atomic read-after-write.** Harmless today
  since the allow/deny decision itself is still correct per-instance; a
  concurrent request for the same key could see slightly stale `remaining`
  in the response. This gets folded into a single atomic Lua script later on
  alongside the actual distributed-correctness work, so it's not
  worth a bespoke fix now.
- **Both algorithms were single-node/in-memory till now, on purpose.**
  The project plan deliberately deferred Redis and distributed correctness;
  the goal was getting the algorithm logic itself right (refill timing,
  window rollover, exact-limit edge cases) before layering
  atomicity-across-instances on top. The in-memory `Bucket`/`Counter` types
  and their tests stay in the repo -- they're still what the Lua scripts need to replicate the math of, and they're a much faster
  feedback loop for testing that math than round-tripping through Redis.
- **Current code: swapped Manager/Counter for Redis behind an interface, not a
  rewrite.** `tokenbucket.Limiter` / `BucketManager` (and the
  `slidingwindow` equivalents) are the minimal interfaces both the
  in-memory and Redis types satisfy. `internal/server` was changed to
  depend on the interfaces instead of the concrete in-memory types --  a
  two-line diff -- and `main.go` now constructs `RedisManager`s instead of
  `Manager`s. `server_test.go` didn't need to change at all: it still
  builds the in-memory managers directly, which is exactly what makes them
  useful as fast, Redis-free tests of the HTTP layer.
- **`RedisCounter.Allow` (sliding window) is now atomic via a Lua script
  too, same pattern as `RedisBucket`.** See "Distributed correctness"
  above. One extra wrinkle worth knowing for interviews: the script passes
  timestamps as unix nanoseconds, and Lua 5.1's only number type is an
  IEEE-754 double, which can't represent integers above 2^53 exactly --
  unix-nanosecond values (~1.7e18) are well past that, so `now`/
  `curr_start` round-trip through the script with on the order of ~100ns
  of error. Irrelevant next to windows measured in seconds; called out in
  `slidingwindow/lua/allow.lua`'s comments rather than silently ignored.
- **`RedisBucket.Allow` (token bucket) is atomic via a Lua script, not
  `WATCH`/`MULTI`/`EXEC`.** See "Distributed correctness" above for the
  full writeup: a Lua script (`EVALSHA`) runs the whole
  read-refill-decide-write sequence as one step inside Redis, with no
  retry loop and no window for another client to interleave. `WATCH`-based
  optimistic locking was the other realistic option; rejected because its
  retry-on-conflict behavior degrades exactly under the condition a rate
  limiter is built to expect -- high contention on one key.
- **`go:embed` for both Lua scripts, not string literals in Go.** Keeping
  `allow.lua` as its own file in each package (`tokenbucket/lua/`,
  `slidingwindow/lua/`) means it can be read, diffed, and reasoned about
  as Lua -- syntax highlighting, no Go string-escaping noise -- while
  `//go:embed` still compiles it into the binary, so there's no runtime
  file-path dependency to break once this gets containerized.
- **The naive `save()` helpers were deleted, not left dead, once `Allow`
  stopped calling them.** Both `RedisBucket` and `RedisCounter` still keep
  `load()` (and `refill()`/`advance()`/`weightedCount()`) around for
  `Remaining()`/`ResetAt()`, which still do a read-only, non-atomic
  round trip -- see "What's still open" above.
- **Metrics are package-level vars in `internal/metrics`, registered once
  via `promauto` at package init, not fields threaded through
  `server.New`.** There's exactly one `/metrics` per process, so there's
  nothing to parameterize per server -- and `server_test.go` builds many
  `*http.Server`s in one test binary; registering inside `New()` would
  panic the second time with "duplicate metrics collector registration"
  against the shared default registry. A package-level var's initializer
  runs exactly once no matter how many servers get built afterward.
- **`checksTotal`/`checkErrorsTotal` are two counters, not one with an
  `outcome` label spanning "allowed", "rejected", and "error".** The two
  answer different on-call questions -- a rejection-rate spike means
  clients are hitting real limits (maybe raise them); an error-rate spike
  means a caller is sending malformed requests (a client bug, not a
  limiter problem) -- so they're worth graphing and alerting on
  separately, which a single conflated counter would make harder.
- **Fail closed on a Redis error, for now.** If a `RedisBucket`/
  `RedisCounter` call can't reach Redis, `Allow()` returns `false` rather
  than `true`. This is a placeholder, not the real decision -- later test is
  explicitly "pick fail-open vs fail-closed and document why," which needs
  its own write-up (what fails alongside Redis, what "closed" costs
  legitimate traffic, etc.). Fail-closed is the safer default to launch
  with in the meantime.
- **`httpracecheck` spins up the real server in-process by default,
  rather than requiring `go run ./cmd/server` running in a second
  terminal.** It builds the same `internal/server.Server` main.go builds
  and serves it via `httptest.NewServer` -- real HTTP over loopback, not
  an in-memory fake transport -- so `go run ./cmd/httpracecheck` alone is
  enough to reproduce the experiment. The `-url` flag is there for
  pointing it at an already-running instance instead (local `cmd/server`,
  or the live deployment once it happens), without needing two code
  paths for "build the request" and "count the response."

- **Per-client limits live in a JSON file, not Redis.** The plan allowed
  either. The lookup happens on every `/check`, so it needs to be free: a
  file is parsed once into a map (a map read per request), where a
  Redis-stored config would add a round trip to the hot path or need a
  local cache with its own invalidation story. The cost is that changing a
  limit means editing the file and restarting/redeploying, and every
  instance must run the same file or the same key would be enforced with
  different limits on different instances. If runtime changes ever
  matter, Redis-backed config plus a short TTL cache is the upgrade; the
  managers only depend on a `func(clientKey) limits`, so it slots in
  without touching them.
- **Managers take a resolver `func`, not the `config` package.**
  `tokenbucket.LimitsResolver` / `slidingwindow.LimitsResolver` are plain
  function types, and `config.Config`'s methods happen to match them. So
  neither algorithm package imports `config` (no cycle, each still usable
  alone), and `NewManager` / `NewRedisManager` kept their signatures --
  they now just wrap a constant resolver, so no existing test or `cmd/`
  tool changed.
- **Limits are passed into the Lua scripts on every call, not stored with
  the bucket.** So editing a limit takes effect on the next request, with
  no migration of existing Redis state. Lowering a token bucket's capacity
  clamps its stored tokens on the next refill. Changing a sliding window's
  *window* mid-flight briefly mis-weights that client's count for up to
  about two windows (limit changes have no such effect).
- **`client_key` is still caller-asserted.** Per-client limits are only as
  trustworthy as the identity behind them: today any caller can send any
  `client_key` and claim premium limits. Day 19's API-key auth is what
  closes that gap.

See `design-doc.md` for the fuller system design writeup (problem,
requirements, API contract, algorithm trade-offs).