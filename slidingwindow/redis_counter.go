package slidingwindow

import (
	"context"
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
// Day 8 scope: naive, non-atomic, same caveat as tokenbucket.RedisBucket --
// HGETALL, advance/weight the counts in Go, HSET back. The Lua version
// (Day 11) replaces this read-modify-write with a single atomic script.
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

	currStartUnixNano, err := strconv.ParseInt(res["curr_start"], 10, 64)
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

func (c *RedisCounter) save(ctx context.Context, s counterState) error {
	pipe := c.client.TxPipeline()
	pipe.HSet(ctx, c.key, map[string]any{
		"curr_start": s.currStart.UnixNano(),
		"curr_count": s.currCount,
		"prev_count": s.prevCount,
	})
	// Two full windows of idleness makes both counts irrelevant (see
	// advance below), so that's the natural point to let Redis reclaim it.
	pipe.Expire(ctx, c.key, 2*c.window+time.Minute)
	_, err := pipe.Exec(ctx)
	return err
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
// records it if so. Naive HGETALL / decide / HSET -- see the type comment.
func (c *RedisCounter) Allow() bool {
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()

	s, err := c.load(ctx)
	if err != nil {
		return false // fail closed; see tokenbucket.RedisBucket.Allow
	}

	now := time.Now()
	s = c.advance(s, now)

	if c.weightedCount(s, now)+1 > float64(c.limit)+epsilon {
		_ = c.save(ctx, s) // persist the window advance even on rejection
		return false
	}
	s.currCount++
	if err := c.save(ctx, s); err != nil {
		return false
	}
	return true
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
