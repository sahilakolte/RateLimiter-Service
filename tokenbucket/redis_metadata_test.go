package tokenbucket

import (
	"context"
	"math"
	"testing"
	"time"
)

// TestRedisBucket_RemainingAndResetAt is the regression test for the
// parseUnixNano fix: after Lua has written the key, Remaining/ResetAt must
// reflect the real state, not the 0 / "now" they used to fall back to when
// load() failed to parse the Lua-written timestamp. Requires Redis.
func TestRedisBucket_RemainingAndResetAt(t *testing.T) {
	rdb := requireRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rdb.Del(ctx, "tb:{d17-metadata}")

	b := newRedisBucket(rdb, "d17-metadata", 3, 0.1) // 1 token per 10s

	if !b.Allow() {
		t.Fatalf("first Allow on a fresh bucket should succeed")
	}
	if got := math.Floor(b.Remaining()); got != 2 {
		t.Fatalf("Remaining after 1 of 3: got %v, want 2", got)
	}

	b.Allow()
	b.Allow()
	if b.Allow() {
		t.Fatalf("4th Allow should be rejected")
	}
	if wait := time.Until(b.ResetAt()); wait < 5*time.Second {
		t.Fatalf("ResetAt with an empty bucket refilling 0.1/s should be ~10s away, got %s", wait)
	}
}
