# RateLimiter-as-a-Service

A distributed rate limiter exposed as an HTTP API. Token bucket and sliding
window counter algorithms, atomic under concurrent multi-instance access via
Redis + Lua.

**Status:** basic HTTP server + health check + local Redis. Token bucket and
sliding window counter algorithms are both implemented and unit tested
(single-node, in-memory). Neither is wired to the `/check` HTTP endpoint yet, and neither talks to Redis yet — that's still in-memory state per process.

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
│   ├── token_bucket.go        # single-key token bucket
│   ├── manager.go             # per-client-key bucket lookup
│   └── token_bucket_test.go
├── slidingwindow/
│   ├── counter.go             # single-key sliding window counter
│   ├── manager.go             # per-client-key counter lookup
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

1. **Start Redis** (not used by the app yet, but good to have running and
   verified):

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
   ratelimiter server listening on :8080
   ```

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

4. **Run tests:**

   ```bash
   go test ./...
   ```

   To run just one algorithm's tests (useful while iterating), or with the
   race detector on:

   ```bash
   go test ./tokenbucket/...
   go test ./slidingwindow/... -race
   ```

5. **Try the algorithms without the HTTP layer:**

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
- **Both algorithms are single-node/in-memory for now, on purpose.** The
  project plan deliberately defers Redis and distributed correctness for later updates, the goal now is getting the algorithm logic itself right
  (refill timing, window rollover, exact-limit edge cases) before layering
  atomicity-across-instances on top.

See `design-doc.md` for the fuller system design writeup (problem,
requirements, API contract, algorithm trade-offs).