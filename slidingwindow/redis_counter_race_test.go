package slidingwindow

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// --- Day 9: reproduce the distributed race condition ---
//
// Redis-backed twin of TestAllow_ConcurrentRequestsNeverExceedLimit-style
// coverage in counter_test.go, same reasoning as
// tokenbucket/redis_bucket_race_test.go -- see that file's comment for the
// full story. Short version: this is EXPECTED TO FAIL until Day 11 replaces
// RedisCounter.Allow's read-modify-write with an atomic Lua script.
//
// window is set far longer than the test can possibly take, so a window
// rollover can't be the reason for a discrepancy -- any deviation from
// exactly `limit` allowed is the race, not the algorithm's own rules.
//
// Requires a real Redis reachable at REDIS_ADDR (default localhost:6379);
// skips itself if it can't connect, so `go test ./...` still works offline.
func TestRedisCounter_ConcurrentAllow_RaceCondition(t *testing.T) {
	rdb := requireRedis(t)

	const (
		limit   = 100
		workers = 300 // > limit, so any over-allow is visible
	)
	clientKey := "race-test-sliding-window"
	key := "sw:{" + clientKey + "}"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Del(ctx, key).Err(); err != nil {
		t.Fatalf("flushing %s before test: %v", key, err)
	}

	mgr := NewRedisManager(rdb, limit, time.Hour)

	var allowedCount int64
	var wg sync.WaitGroup
	ready := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			if mgr.Get(clientKey).Allow() {
				atomic.AddInt64(&allowedCount, 1)
			}
		}()
	}
	close(ready) // release all goroutines at once to maximize interleaving
	wg.Wait()

	if allowedCount != limit {
		t.Errorf("with limit %d and %d concurrent requests for the SAME client key: got %d allowed, want exactly %d\n"+
			"this over/under-allow is the Day 8 read-modify-write race (HGETALL -> math -> HSET, no atomicity) --\n"+
			"fix it with an atomic Lua script (Day 11) and re-run: this test should then pass unmodified.",
			limit, workers, allowedCount, limit)
	}
}

// requireRedis mirrors tokenbucket.requireRedis -- see that file's comment.
// Duplicated rather than shared across packages to avoid inventing a test
// helper package for two call sites; revisit if a third shows up.
func requireRedis(t *testing.T) *redis.Client {
	t.Helper()

	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping: no redis reachable at %s (%v) -- run `docker compose up -d redis` to include this test", addr, err)
	}
	return rdb
}
