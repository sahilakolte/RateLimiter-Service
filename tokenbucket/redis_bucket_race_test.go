package tokenbucket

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
// This is the Redis-backed twin of TestAllow_ConcurrentRequestsNeverExceedCapacity
// in token_bucket_test.go. Same shape, same assertion, same intent -- the
// only difference is *Bucket is safe under concurrency (one process, one
// mutex) and *RedisBucket, as shipped Day 8, is not (many processes, no
// locking between the HGETALL and the HSET).
//
// This test is EXPECTED TO FAIL right now. That's the point of Day 9: turn
// "I think there's a race" into a reproducible, automated, red test. Day 10
// replaces RedisBucket.Allow's read-modify-write with an atomic Lua script,
// and this exact test is what proves the fix -- same assertion, flips to
// green with no changes needed here.
//
// Requires a real Redis reachable at REDIS_ADDR (default localhost:6379);
// skips itself if it can't connect, so `go test ./...` still works offline.
func TestRedisBucket_ConcurrentAllow_RaceCondition(t *testing.T) {
	rdb := requireRedis(t)

	const (
		capacity = 100
		workers  = 300 // > capacity, so any over-allow is visible
	)
	clientKey := "race-test-token-bucket"
	key := "tb:{" + clientKey + "}"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Del(ctx, key).Err(); err != nil {
		t.Fatalf("flushing %s before test: %v", key, err)
	}

	mgr := NewRedisManager(rdb, capacity, 0) // 0 refill: total allowed must be exactly capacity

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

	if allowedCount != capacity {
		t.Errorf("with capacity %d and %d concurrent requests for the SAME client key: got %d allowed, want exactly %d\n"+
			"this over/under-allow is the Day 8 read-modify-write race (HGETALL -> math -> HSET, no atomicity) --\n"+
			"fix it with an atomic Lua script (Day 10) and re-run: this test should then pass unmodified.",
			capacity, workers, allowedCount, capacity)
	}
}

// requireRedis returns a client for REDIS_ADDR (default localhost:6379),
// skipping the test if Redis isn't reachable. Kept local to this file
// rather than promoted to a shared test helper -- Day 20 is where real
// testcontainers-based Redis setup for integration tests belongs; this is
// a lighter-weight stand-in for now.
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
