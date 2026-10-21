package slidingwindow

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestRedisCounter_RedisDown: same contract as
// tokenbucket.TestRedisBucket_RedisDown, for the sliding window counter.
func TestRedisCounter_RedisDown(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer client.Close()
	c := newRedisCounter(client, "redis-down-test", 5, 10*time.Second)

	start := time.Now()
	allowed, err := c.TryAllow()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("TryAllow with Redis down: expected an error, got allowed=%v", allowed)
	}
	if elapsed > redisTimeout+200*time.Millisecond {
		t.Fatalf("TryAllow took %s; should give up around redisTimeout (%s)", elapsed, redisTimeout)
	}
	if c.Allow() {
		t.Fatalf("Allow with Redis down: expected false (fail closed)")
	}
}
