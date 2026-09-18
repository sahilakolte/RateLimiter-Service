# RateLimiter-as-a-Service

A distributed rate limiter exposed as an HTTP API. Token bucket and sliding
window counter algorithms, atomic under concurrent multi-instance access via
Redis + Lua.

**Status:** `/check` is live, backed by both algorithms, now Redis-backed
so state is shared across app instances instead of living in one process's
memory. Send a `client_key` and an `algorithm` (`"token_bucket"` or
`"sliding_window"`) and get back `allowed` / `remaining` / `reset_at`, with
a 429 on rejection.

**Not distributed-safe yet.** The Redis backend is the
naive GET/SET version: read state, do the refill/window math in Go, write
state back — three separate round trips, not one atomic operation. Two
concurrent requests for the same key can interleave between them and
over-allow. Later code will reproduces that race on purpose; then we fix it with
Lua scripts that make the whole check-and-update atomic inside Redis. Until
then, correctness only holds for non-concurrent traffic per key.

## Project layout

```
ratelimiter/
├── cmd/
│   ├── server/
│   │   └── main.go            # HTTP server entrypoint
│   └── demo/
│       └── main.go            # standalone CLI demo of the algorithms
├── internal/
│   └── server/
│       ├── server.go          # routes + handlers
│       └── server_test.go
├── tokenbucket/
│   ├── token_bucket.go        # single-key token bucket (in-memory)
│   ├── manager.go             # per-client-key bucket lookup (in-memory)
│   ├── limiter.go             # Limiter/BucketManager interfaces
│   ├── redis_bucket.go        # Redis-backed bucket (naive GET/SET)
│   ├── redis_manager.go       # Redis-backed manager
│   └── token_bucket_test.go
├── slidingwindow/
│   ├── counter.go             # single-key sliding window counter (in-memory)
│   ├── manager.go             # per-client-key counter lookup (in-memory)
│   ├── limiter.go             # Limiter/CounterManager interfaces
│   ├── redis_counter.go       # Redis-backed counter (naive GET/SET)
│   ├── redis_manager.go       # Redis-backed manager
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

4. **Hit `/check`:**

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

5. **Run tests:**

   ```bash
   go test ./...
   ```

   To run just one algorithm's tests (useful while iterating), or with the
   race detector on:

   ```bash
   go test ./tokenbucket/...
   go test ./slidingwindow/... -race
   ```

6. **Try the algorithms without the HTTP layer:**

   ```bash
   go run ./cmd/demo
   ```

   Prints a burst/refill/multi-client walkthrough straight against the
   `tokenbucket` package — handy for building intuition before the
   `/check` endpoint exists.

## Configuration

| Env var | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | Port the HTTP server listens on |
| `REDIS_ADDR` | `localhost:6379` | `host:port` of the Redis instance backing both limiters |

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
- **Current code's Redis backend is deliberately non-atomic.** `RedisBucket.Allow`
  and `RedisCounter.Allow` each do HGETALL, do the math in Go, then HSET --
  three round trips with no locking between them. Two concurrent requests
  for the same key can read the same starting state and both think they
  got the last token/slot. That's intentional: Next attempt is "reproduce this
  race on purpose", Later we replace the read-modify-write with a single
  atomic Lua script (`EVALSHA`) so the whole check-and-update happens
  inside Redis in one step. Shipping the atomic version now would skip the
  point of that exercise.
- **Fail closed on a Redis error, for now.** If a `RedisBucket`/
  `RedisCounter` call can't reach Redis, `Allow()` returns `false` rather
  than `true`. This is a placeholder, not the real decision -- later test is
  explicitly "pick fail-open vs fail-closed and document why," which needs
  its own write-up (what fails alongside Redis, what "closed" costs
  legitimate traffic, etc.). Fail-closed is the safer default to launch
  with in the meantime.

See `design-doc.md` for the fuller system design writeup (problem,
requirements, API contract, algorithm trade-offs).