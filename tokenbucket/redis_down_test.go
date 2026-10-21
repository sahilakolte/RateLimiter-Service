package tokenbucket

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestRedisBucket_RedisDown checks the Day 17 contract with a Redis that
// isn't there: TryAllow returns an error (so the server can apply its fail
// mode), Allow fails closed, and neither hangs past redisTimeout. Needs no
// running Redis -- it points at a port nothing listens on.
func TestRedisBucket_RedisDown(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer client.Close()
	b := newRedisBucket(client, "redis-down-test", 5, 1)

	start := time.Now()
	allowed, err := b.TryAllow()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("TryAllow with Redis down: expected an error, got allowed=%v", allowed)
	}
	if elapsed > redisTimeout+200*time.Millisecond {
		t.Fatalf("TryAllow took %s; should give up around redisTimeout (%s)", elapsed, redisTimeout)
	}
	if b.Allow() {
		t.Fatalf("Allow with Redis down: expected false (fail closed)")
	}
}
