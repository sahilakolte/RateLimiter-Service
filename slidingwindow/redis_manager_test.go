package slidingwindow

import (
	"context"
	"testing"
	"time"
)

// per-client limits through the Redis-backed manager. Requires a
// reachable Redis (skips itself otherwise, like the race tests).
func TestRedisManagerWithLimits_PerClientLimit(t *testing.T) {
	rdb := requireRedis(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rdb.Del(ctx, "sw:{d13-vip}", "sw:{d13-regular}")

	mgr := NewRedisManagerWithLimits(rdb, func(key string) (int, time.Duration) {
		if key == "d13-vip" {
			return 4, time.Hour
		}
		return 1, time.Hour
	})

	count := func(key string) int {
		n := 0
		for i := 0; i < 10; i++ {
			if mgr.Get(key).Allow() {
				n++
			}
		}
		return n
	}

	if got := count("d13-vip"); got != 4 {
		t.Fatalf("vip allowed %d, want 4", got)
	}
	if got := count("d13-regular"); got != 1 {
		t.Fatalf("regular allowed %d, want 1", got)
	}
}
