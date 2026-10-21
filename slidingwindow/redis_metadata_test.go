package slidingwindow

import (
	"context"
	"testing"
	"time"
)

// TestRedisCounter_RemainingAndResetAt: same regression test as
// tokenbucket.TestRedisBucket_RemainingAndResetAt. Requires Redis.
func TestRedisCounter_RemainingAndResetAt(t *testing.T) {
	rdb := requireRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rdb.Del(ctx, "sw:{d17-metadata}")

	c := newRedisCounter(rdb, "d17-metadata", 3, time.Minute)

	if !c.Allow() {
		t.Fatalf("first Allow on a fresh counter should succeed")
	}
	if got := c.Remaining(); got != 2 {
		t.Fatalf("Remaining after 1 of 3: got %d, want 2", got)
	}

	c.Allow()
	c.Allow()
	if c.Allow() {
		t.Fatalf("4th Allow should be rejected")
	}
	if !c.ResetAt().After(time.Now().Add(time.Second)) {
		t.Fatalf("ResetAt with a full 1m window should be in the future, got %s", c.ResetAt())
	}
}
