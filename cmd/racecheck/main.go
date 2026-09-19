// Command racecheck is a tool, not a permanent part of the service.
//
// Goal: reproduce, on demand, the race condition that tokenbucket.RedisBucket
// and slidingwindow.RedisCounter both have as of now -- Allow() does
// HGETALL, does the math in Go, then HSET, with nothing stopping two
// concurrent callers for the *same client key* from reading the same
// starting state and both thinking they got the last token/slot.
//
// It does that by pointing many goroutines (each acting like a separate
// client/instance, the way the project plan describes it) at one shared
// key, releasing them all at once, and counting how many got allowed.
// With a capacity of N and more than N concurrent requests hitting an
// empty-to-start bucket, an atomic limiter must allow exactly N. If this
// naive one over-allows, that's the race, reproduced and counted.
//
// Usage (Redis must be running -- `docker compose up -d redis`, or
// `redis-server` locally):
//
//	go run ./cmd/racecheck                              # token bucket, defaults
//	go run ./cmd/racecheck -algo sliding_window -workers 500
//	go run ./cmd/racecheck -capacity 50 -workers 1000 -trials 5
//
// Later fix this with atomic Lua scripts. Re-running this same tool
// against the Lua-backed limiters afterward -- with allowed == capacity on
// every trial -- is the proof the fix worked.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

func main() {
	algo := flag.String("algo", "token_bucket", "which limiter to hammer: token_bucket or sliding_window")
	capacity := flag.Int("capacity", 100, "bucket capacity / sliding-window limit")
	workers := flag.Int("workers", 300, "number of concurrent goroutines hitting the same client key")
	trials := flag.Int("trials", 1, "how many times to repeat the experiment (fresh key each time)")
	key := flag.String("key", "racecheck-client", "client key every goroutine shares -- this is the point")
	flag.Parse()

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("could not reach redis at %s: %v (is redis running?)", redisAddr, err)
	}

	fmt.Printf("racecheck: algo=%s capacity=%d workers=%d trials=%d redis=%s\n\n", *algo, *capacity, *workers, *trials, redisAddr)

	overAllowedTrials := 0
	for t := 1; t <= *trials; t++ {
		trialKey := fmt.Sprintf("%s-%d", *key, t)
		allowed, elapsed, err := runTrial(rdb, *algo, trialKey, *capacity, *workers)
		if err != nil {
			log.Fatalf("trial %d: %v", t, err)
		}

		verdict := "OK (no over-allow this trial)"
		if allowed > *capacity {
			verdict = "RACE CONDITION REPRODUCED"
			overAllowedTrials++
		} else if allowed < *capacity {
			// Can happen too: e.g. two goroutines both read "1 token left",
			// both decrement, one HSET clobbers the other's write -- the
			// same race can just as easily lose a grant as double-grant one.
			verdict = "RACE CONDITION REPRODUCED (lost grant(s), not over-allow)"
			overAllowedTrials++
		}

		fmt.Printf("trial %d: capacity=%d, %d/%d concurrent requests allowed, in %v -- %s\n",
			t, *capacity, allowed, *workers, elapsed, verdict)
	}

	fmt.Println()
	if overAllowedTrials > 0 {
		fmt.Printf("%d/%d trial(s) diverged from capacity=%d -- the naive Redis backend is not safe under concurrency.\n", overAllowedTrials, *trials, *capacity)
		fmt.Println("This is expected. See tokenbucket/redis_bucket.go and slidingwindow/redis_counter.go for why (HGETALL -> math -> HSET, no atomicity).")
	} else {
		fmt.Printf("every trial landed exactly on capacity=%d -- either you got lucky, or this is already the atomic (post-Lua) version.\n", *capacity)
	}
}

// runTrial fires `workers` goroutines at a single fresh client key,
// releasing them all at once (a closed channel, not a sleep, so the release
// is a single broadcast rather than N individually-scheduled wakeups) to
// maximize how many requests land inside the same read-modify-write window.
// Returns how many of them got allowed=true.
func runTrial(rdb *redis.Client, algo, clientKey string, capacity, workers int) (allowed int, elapsed time.Duration, err error) {
	// Clean slate: a leftover key from a previous run would make the
	// result meaningless.
	delCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	prefix := map[string]string{"token_bucket": "tb:{", "sliding_window": "sw:{"}[algo]
	if prefix == "" {
		return 0, 0, fmt.Errorf("unknown -algo %q (want token_bucket or sliding_window)", algo)
	}
	if err := rdb.Del(delCtx, prefix+clientKey+"}").Err(); err != nil {
		return 0, 0, fmt.Errorf("flushing key before trial: %w", err)
	}

	get := limiterGetter(rdb, algo, capacity)

	var allowedCount int64
	var wg sync.WaitGroup
	ready := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready // every goroutine blocks here until the line below fires them all
			if get(clientKey).Allow() {
				atomic.AddInt64(&allowedCount, 1)
			}
		}()
	}

	start := time.Now()
	close(ready) // release all `workers` goroutines at once
	wg.Wait()
	elapsed = time.Since(start)

	return int(allowedCount), elapsed, nil
}

// limiterGetter returns a func(clientKey) Limiter for the chosen algorithm,
// so runTrial doesn't need an if/else at the call site. refillRate/window
// are picked so a full trial can never legitimately gain extra capacity
// mid-run: 0 refill for token bucket, a window far longer than any trial
// takes for sliding window (no rollover to muddy the count).
func limiterGetter(rdb *redis.Client, algo string, capacity int) func(string) interface{ Allow() bool } {
	switch algo {
	case "token_bucket":
		mgr := tokenbucket.NewRedisManager(rdb, float64(capacity), 0)
		return func(clientKey string) interface{ Allow() bool } { return mgr.Get(clientKey) }
	case "sliding_window":
		mgr := slidingwindow.NewRedisManager(rdb, capacity, time.Hour)
		return func(clientKey string) interface{ Allow() bool } { return mgr.Get(clientKey) }
	default:
		// Caught earlier in runTrial via the prefix map; unreachable in
		// practice, but keep the function total.
		return func(string) interface{ Allow() bool } { return nil }
	}
}
