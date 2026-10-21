package tokenbucket

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisTimeout bounds every round trip to Redis. The /check handler has its
// own 5s read/write timeout (internal/server); this needs to be comfortably
// shorter than that so a slow Redis produces a clean error, not a hung
// request that eventually trips the server's own timeout.
const redisTimeout = 250 * time.Millisecond

// RedisBucket is the Redis-backed counterpart to Bucket. Same refill model,
// same math -- the only thing that changes is where the two fields that
// matter (tokens, lastRefill) live: a Redis hash instead of a struct field,
// so every app instance reads/writes the same state.
//
// Earlier code shipped this as the *naive* version: Allow() did a plain HGETALL,
// did the refill/consume math in Go, then HSET the result back -- three
// round trips' worth of "read, modify, write" with nothing stopping two
// concurrent requests for the same key from interleaving in between. Before, we
// reproduced that race with TestRedisBucket_ConcurrentAllow_RaceCondition.
//
// Current code: Allow() now runs allow.lua (see lua.go) instead -- the entire
// read-modify-write happens as one atomic step inside Redis via EVALSHA,
// so no other client can interleave between the read and the write. The
// Previous race test passes unmodified against this version. load/save/refill
// below are kept for Remaining() and ResetAt(), which only read state and
// don't need the same atomicity guarantee Allow() does.
type RedisBucket struct {
	client     *redis.Client
	key        string // Redis key for this client's bucket, e.g. "tb:{alice}"
	capacity   float64
	refillRate float64 // tokens added per second
}

// newRedisBucket returns a handle for clientKey's bucket. It does not talk
// to Redis yet -- Allow/Remaining/ResetAt do that, lazily, the same way the
// in-memory Manager lazily creates a fresh Bucket on first use. Here
// "fresh" just means: no hash exists yet at this key, so the first read
// treats the bucket as full.
func newRedisBucket(client *redis.Client, clientKey string, capacity, refillRatePerSecond float64) *RedisBucket {
	return &RedisBucket{
		client:     client,
		key:        "tb:{" + clientKey + "}",
		capacity:   capacity,
		refillRate: refillRatePerSecond,
	}
}

// bucketState is what's actually stored in Redis: the same two fields
// Bucket keeps in memory (tokens, lastRefill), nothing more.
type bucketState struct {
	tokens     float64
	lastRefill time.Time
}

// load reads the current state from Redis, or returns a full bucket if the
// key doesn't exist yet (first request ever seen for this client).
func (b *RedisBucket) load(ctx context.Context) (bucketState, error) {
	res, err := b.client.HGetAll(ctx, b.key).Result()
	if err != nil {
		return bucketState{}, err
	}
	if len(res) == 0 {
		return bucketState{tokens: b.capacity, lastRefill: time.Now()}, nil
	}

	tokens, err := strconv.ParseFloat(res["tokens"], 64)
	if err != nil {
		return bucketState{}, err
	}
	lastRefillUnixNano, err := parseUnixNano(res["last_refill"])
	if err != nil {
		return bucketState{}, err
	}
	return bucketState{tokens: tokens, lastRefill: time.Unix(0, lastRefillUnixNano)}, nil
}

// save writes state back to Redis. keyTTL keeps Redis from accumulating
// hashes forever for clients who never come back -- a bucket that's been
// idle for two full refill cycles is indistinguishable from a fresh one
// anyway, so there's nothing worth keeping past that.
func (b *RedisBucket) save(ctx context.Context, s bucketState) error {
	pipe := b.client.TxPipeline()
	pipe.HSet(ctx, b.key, map[string]any{
		"tokens":      s.tokens,
		"last_refill": s.lastRefill.UnixNano(),
	})
	pipe.Expire(ctx, b.key, b.idleTTL())
	_, err := pipe.Exec(ctx)
	return err
}

// idleTTL is how long a fully-refilled bucket sits untouched before Redis
// can reclaim it: the time to go from empty to full, plus a cushion.
func (b *RedisBucket) idleTTL() time.Duration {
	if b.refillRate <= 0 {
		return time.Hour // guard against div-by-zero; refillRate should always be >0
	}
	secondsToFill := b.capacity / b.refillRate
	return time.Duration(secondsToFill*float64(time.Second)) + time.Minute
}

// refill applies elapsed-time refill to s, capped at capacity. Mirrors
// Bucket.refillLocked exactly, just without the mutex -- there's no local
// state to protect here, only the Redis round trip around it, which is
// exactly the part that isn't safe yet (see the type comment).
func (b *RedisBucket) refill(s bucketState, now time.Time) bucketState {
	elapsed := now.Sub(s.lastRefill).Seconds()
	if elapsed <= 0 {
		return s
	}
	s.tokens += elapsed * b.refillRate
	if s.tokens > b.capacity {
		s.tokens = b.capacity
	}
	s.lastRefill = now
	return s
}

// Allow attempts to consume 1 token via allow.lua: HMGET, refill, decide,
// HSET and EXPIRE, all inside a single EVALSHA round trip. See the type
// comment -- this replaces the HGETALL-then-HSET version that had a
// window for two concurrent callers to interleave.
//
// Allow satisfies the Limiter interface and fails closed: any Redis error
// counts as "not allowed". The HTTP server doesn't use it -- it calls
// TryAllow so it can see the error and apply the configured fail mode.
// Allow stays for the race tests and cmd/racecheck, where
// "never over-allow" is exactly the property being measured.
func (b *RedisBucket) Allow() bool {
	allowed, err := b.TryAllow()
	return err == nil && allowed
}

// TryAllow is Allow with the error surfaced instead of swallowed. A
// non-nil error means Redis could not make a decision (unreachable,
// timed out after redisTimeout, script error, or an unexpected reply);
// allowed is meaningless in that case and the caller decides what to do.
func (b *RedisBucket) TryAllow() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	res, err := allowScript.Run(ctx, b.client, []string{b.key},
		b.capacity,
		b.refillRate,
		time.Now().UnixNano(),
		1, // requested tokens
		int64(b.idleTTL().Seconds()),
	).Result()
	if err != nil {
		return false, fmt.Errorf("token bucket allow.lua on %s: %w", b.key, err)
	}

	// allow.lua returns {allowed, tokens_after, last_refill_after}; only
	// the first element matters here.
	fields, ok := res.([]interface{})
	if !ok || len(fields) < 1 {
		return false, fmt.Errorf("token bucket allow.lua on %s: unexpected reply %v", b.key, res)
	}
	allowed, ok := fields[0].(int64)
	if !ok {
		return false, fmt.Errorf("token bucket allow.lua on %s: unexpected allowed field %v", b.key, fields[0])
	}
	return allowed == 1, nil
}

// Remaining reports the current token count after applying owed refill,
// without consuming a token. Same caveat as Bucket.Remaining: a concurrent
// Allow() elsewhere can make this stale by the time it's read -- more so
// here, since "elsewhere" can now be a different process entirely.
func (b *RedisBucket) Remaining() float64 {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	s, err := b.load(ctx)
	if err != nil {
		return 0
	}
	s = b.refill(s, time.Now())
	return s.tokens
}

// ResetAt returns the estimated time at which at least 1 token will next
// be available. Same formula as Bucket.ResetAt.
func (b *RedisBucket) ResetAt() time.Time {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	s, err := b.load(ctx)
	if err != nil {
		return time.Now()
	}
	s = b.refill(s, time.Now())
	if s.tokens >= 1 {
		return time.Now()
	}
	deficit := 1 - s.tokens
	secondsUntilToken := deficit / b.refillRate
	return time.Now().Add(time.Duration(secondsUntilToken * float64(time.Second)))
}

// parseUnixNano reads a unix-nanosecond timestamp written by allow.lua.
//
// bug fix: Lua 5.1 has only doubles, and tostring() of a value this
// large (~1.79e18) produces scientific notation like "1.7925921786011e+18",
// not an integer string. load() used to strconv.ParseInt it, which failed
// on every key ever touched by the Lua script -- so since Days 10-11,
// Remaining() silently returned 0 and ResetAt() returned "now" for every
// Redis-backed request. The allow/deny decision (inside Lua) was never
// affected; only the response metadata was wrong. Found on while
// reading the new structured logs ("remaining":0 on a client's first
// request). ParseInt first for keys written in integer form, ParseFloat as
// the fallback; the float form carries ~14 significant digits, i.e.
// ~0.1ms of precision, which is irrelevant for limits measured in seconds.
func parseUnixNano(s string) (int64, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int64(f), nil
}
