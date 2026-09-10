# RateLimiter-as-a-Service

A distributed rate limiter exposed as an HTTP API. Token bucket and sliding
window counter algorithms, atomic under concurrent multi-instance access via
Redis + Lua.

**Status:** basic HTTP server + health check + local Redis.
No rate-limiting logic yet.

## Project layout

```
ratelimiter/
├── cmd/
│   └── server/
│       └── main.go          # entrypoint
├── internal/
│   └── server/
│       ├── server.go        # routes + handlers
│       └── server_test.go
├── docker-compose.yml        # local Redis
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

See `design-doc.md` for the fuller system design writeup (problem,
requirements, API contract, algorithm trade-offs).
