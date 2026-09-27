# Design Doc: RateLimiter-as-a-Service

---

## 1. Problem

Backend services need a way to limit how many requests a given client (identified by API key) can make in a given time window, to protect downstream resources and enforce fair usage. This project builds that limiter as a standalone HTTP service so any application can call it before processing a request.

## 2. Requirements

**Functional**
- Accept a check request for a given client key and return whether the request is allowed.
- Support at least two limiting algorithms: **token bucket** and **sliding window counter**.
- Support different limits per API key (not just one global limit).
- Return standard rate-limit metadata: whether allowed, requests remaining, and when the limit resets.

**Non-functional**
- Must be correct under concurrency — multiple simultaneous requests for the same key must not over-allow.
- Must work correctly across multiple instances of the service (not just one process in memory).
- Should be fast: sub-10ms overhead per check is the target (revisit once load-tested).

**Out of scope for now**
- Distributed state, Redis, Lua scripts
- Metrics, dashboards
- Load testing, deployment

This is deliberately single-node, in-memory. The goal is to get the algorithm logic right before adding distributed-systems complexity on top.

## 3. API Contract

### `POST /check`

**Request**
```json
{
  "client_key": "api-key-123",
  "algorithm": "token_bucket"
}
```

**Response — 200 OK (allowed)**
```json
{
  "allowed": true,
  "remaining": 4,
  "reset_at": "2026-09-05T10:15:30Z"
}
```

**Response — 429 Too Many Requests (rejected)**
```json
{
  "allowed": false,
  "remaining": 0,
  "reset_at": "2026-09-05T10:15:30Z"
}
```

### `GET /healthz`
Returns `200 OK` with `{"status": "ok"}` — used for container/deploy health checks later.

## 4. Algorithm choices

| Algorithm | Behavior | Trade-off |
|---|---|---|
| Token bucket | Bucket refills at a fixed rate; each request consumes a token | Allows bursts up to bucket size; simple to reason about |
| Sliding window counter | Counts requests in a rolling time window | Smoother enforcement, no burst spikes, slightly more bookkeeping |

Both will be implemented so the trade-off is a talking point, not just a claim, in interviews.

## 5. Default limit (placeholder)

For current development: 5 requests per 10-second window per client key, configurable later. Real numbers will come from per-client config and load test results.

## 7. Open questions / decisions to revisit

- Fail-open or fail-closed if the limiter's own dependency (later: Redis) is down?
- Exact limit values per tier
- Per-client config is a static file today (edit + restart). Move to Redis-backed config with a short-TTL local cache if limits need to change at runtime without a redeploy.
