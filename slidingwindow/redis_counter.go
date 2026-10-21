package slidingwindow

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisTimeout bounds every round trip to Redis, same reasoning as
// tokenbucket.redisTimeout.
const redisTimeout = 250 * time.Millisecond

// RedisCounter is the Redis-backed counterpart to Counter. Same
// current-window/previous-window weighting, same math -- currStart,
// currCount, prevCount just live in a Redis hash instead of struct fields.
//
// Day 8 shipped this as the *naive* version: Allow() did a plain HGETALL,
// advanced/weighed the counts in Go, then HSET the result back -- three
// round trips' worth of "read, modify, write" with nothing stopping two
// concurrent requests for the same key from interleaving in between.
// TestRedisCounter_ConcurrentAllow_RaceCondition reproduced that race.
//
// Day 11: Allow() now runs allow.lua (see lua.go) instead -- the entire
// read-advance-weigh-decide-write sequence happens as one atomic step
// inside Redis via EVALSHA, so no other client can interleave between the
// read and the write. The race test passes unmodified against this
// version. load/save/advance/weightedCount below are kept for Remaining()
// and ResetAt(), which only read state and don't need the same atomicity
// guarantee Allow() does.
type RedisCounter struct {
	client *redis.Client
	key    string // Redis key for this client's counter, e.g. "sw:{alice}"
	limit  int
	window time.Duration
}

func newRedisCounter(client *redis.Client, clientKey string, limit int, window time.Duration) *RedisCounter {
	return &RedisCounter{
		client: client,
		key:    "sw:{" + clientKey + "}",
		limit:  limit,
		window: window,
	}
}

// counterState mirrors the three fields Counter keeps in memory.
type counterState struct {
	currStart time.Time
	currCount int
	prevCount int
}

func (c *RedisCounter) load(ctx context.Context) (counterState, error) {
	res, err := c.client.HGetAll(ctx, c.key).Result()
	if err != nil {
		return counterState{}, err
	}
	if len(res) == 0 {
		return counterState{currStart: time.Now()}, nil
	}

	currStartUnixNano, err := parseUnixNano(res["curr_start"])
	if err != nil {
		return counterState{}, err
	}
	currCount, err := strconv.Atoi(res["curr_count"])
	if err != nil {
		return counterState{}, err
	}
	prevCount, err := strconv.Atoi(res["prev_count"])
	if err != nil {
		return counterState{}, err
	}
	return counterState{
		currStart: time.Unix(0, currStartUnixNano),
		currCount: currCount,
		prevCount: prevCount,
	}, nil
}

// advance mirrors Counter.advanceLocked exactly.
func (c *RedisCounter) advance(s counterState, now time.Time) counterState {
	elapsed := now.Sub(s.currStart)

	switch {
	case elapsed >= 2*c.window:
		s.prevCount = 0
		s.currCount = 0
		s.currStart = now
	case elapsed >= c.window:
		s.prevCount = s.currCount
		s.currCount = 0
		s.currStart = s.currStart.Add(c.window)
	}
	return s
}

// weightedCount mirrors Counter.weightedCountLocked exactly.
func (c *RedisCounter) weightedCount(s counterState, now time.Time) float64 {
	elapsed := now.Sub(s.currStart).Seconds()
	frac := 1 - elapsed/c.window.Seconds()
	if frac < 0 {
		frac = 0
	}
	return float64(s.prevCount)*frac + float64(s.currCount)
}

// Allow reports whether a single request is allowed right now, and
// records it if so. Runs allow.lua: HMGET, advance, weigh, decide, HSET
// and EXPIRE, all inside a single EVALSHA round trip. See the type
// comment -- this replaces the Day 8 HGETALL-then-HSET version that had a
// window for two concurrent callers to interleave.
func (c *RedisCounter) Allow() bool {
	allowed, err := c.TryAllow()
	return err == nil && allowed // fail closed; see tokenbucket.RedisBucket.Allow
}

// TryAllow is Allow with the error surfaced instead of swallowed, so the
// HTTP server can apply its configured fail mode. Same contract
// as tokenbucket.RedisBucket.TryAllow.
func (c *RedisCounter) TryAllow() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	res, err := allowScript.Run(ctx, c.client, []string{c.key},
		c.limit,
		c.window.Nanoseconds(),
		time.Now().UnixNano(),
		int64((2*c.window + time.Minute).Seconds()),
	).Result()
	if err != nil {
		return false, fmt.Errorf("sliding window allow.lua on %s: %w", c.key, err)
	}

	// allow.lua returns {allowed, curr_count_after, prev_count_after,
	// curr_start_after}; only the first element matters here.
	fields, ok := res.([]interface{})
	if !ok || len(fields) < 1 {
		return false, fmt.Errorf("sliding window allow.lua on %s: unexpected reply %v", c.key, res)
	}
	allowed, ok := fields[0].(int64)
	if !ok {
		return false, fmt.Errorf("sliding window allow.lua on %s: unexpected allowed field %v", c.key, fields[0])
	}
	return allowed == 1, nil
}

// Remaining mirrors Counter.Remaining. Same staleness caveat as
// tokenbucket.RedisBucket.Remaining.
func (c *RedisCounter) Remaining() int {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	s, err := c.load(ctx)
	if err != nil {
		return 0
	}
	now := time.Now()
	s = c.advance(s, now)

	remaining := float64(c.limit) - c.weightedCount(s, now)
	if remaining < 0 {
		remaining = 0
	}
	return int(remaining)
}

// ResetAt mirrors Counter.ResetAt.
func (c *RedisCounter) ResetAt() time.Time {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	s, err := c.load(ctx)
	if err != nil {
		return time.Now()
	}
	now := time.Now()
	s = c.advance(s, now)

	if c.weightedCount(s, now)+1 <= float64(c.limit)+epsilon {
		return now
	}

	headroom := float64(c.limit-1) - float64(s.currCount)
	if s.prevCount == 0 || headroom < 0 {
		return s.currStart.Add(c.window)
	}

	neededFrac := headroom / float64(s.prevCount)
	elapsed := c.window.Seconds() * (1 - neededFrac)
	return s.currStart.Add(time.Duration(elapsed * float64(time.Second)))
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
