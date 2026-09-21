// Command httpracecheck is a tool, not a permanent part of the service.
//
// racecheck (Day 9) proved the race, and later its fix, at the
// tokenbucket/slidingwindow package level -- it calls Allow() directly,
// in-process, never touching HTTP, JSON, or the handler in
// internal/server. That was the right layer to isolate the algorithm+Redis
// bug on Days 9-11, but it means nothing has ever hit the actual running
// service -- the POST /check handler, JSON marshal/unmarshal, the 429
// path -- with concurrent traffic. Day 12 is that check: same experiment,
// one layer up, over real HTTP.
//
// By default this spins up the real internal/server.Server (wired to
// Redis, exactly like cmd/server/main.go does) on an in-process
// httptest.Server, so a single `go run` is enough -- no second terminal
// running `go run ./cmd/server` required. Pass -url to point it at an
// already-running instance instead (useful again later, post-deployment
// on Day 26).
//
// Usage (Redis must be running -- `docker compose up -d redis`, or
// `redis-server` locally):
//
//	go run ./cmd/httpracecheck                              # token bucket, defaults
//	go run ./cmd/httpracecheck -algo sliding_window -workers 500
//	go run ./cmd/httpracecheck -capacity 50 -workers 1000 -trials 5
//	go run ./cmd/httpracecheck -url http://localhost:8080   # hit an already-running server instead
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"ratelimiter/internal/server"
	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// checkRequest/checkResponse mirror internal/server's wire format. Kept as
// a local copy rather than importing unexported types -- this is a client
// of the HTTP API, the same as any other caller would be.
type checkRequest struct {
	ClientKey string `json:"client_key"`
	Algorithm string `json:"algorithm"`
}

type checkResponse struct {
	Allowed   bool      `json:"allowed"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"reset_at"`
}

func main() {
	algo := flag.String("algo", "token_bucket", "which limiter to hammer: token_bucket or sliding_window")
	capacity := flag.Int("capacity", 100, "bucket capacity / sliding-window limit")
	workers := flag.Int("workers", 300, "number of concurrent goroutines hitting the same client key")
	trials := flag.Int("trials", 1, "how many times to repeat the experiment (fresh key each time)")
	key := flag.String("key", "httpracecheck-client", "client key every goroutine shares -- this is the point")
	url := flag.String("url", "", "base URL of an already-running server to hit instead, e.g. http://localhost:8080 (default: spin up an in-process instance)")
	flag.Parse()

	if *algo != "token_bucket" && *algo != "sliding_window" {
		log.Fatalf("unknown -algo %q (want token_bucket or sliding_window)", *algo)
	}

	baseURL := *url
	if baseURL == "" {
		ts, cleanup := startInProcessServer(*algo, *capacity)
		defer cleanup()
		baseURL = ts
	}

	fmt.Printf("httpracecheck: algo=%s capacity=%d workers=%d trials=%d target=%s\n\n", *algo, *capacity, *workers, *trials, baseURL)

	// Timestamp suffix makes every trial key unique across runs without
	// needing a Redis client to DEL a possible leftover first (racecheck
	// needs that DEL since it talks to Redis directly; here, whether
	// baseURL is our own in-process server or a remote one we don't have
	// a Redis handle for, so "never collide" is simpler than "clean up
	// after yourself").
	runID := time.Now().UnixNano()

	overAllowedTrials := 0
	for t := 1; t <= *trials; t++ {
		trialKey := fmt.Sprintf("%s-%d-%d", *key, runID, t)
		allowed, elapsed, err := runTrial(baseURL, *algo, trialKey, *workers)
		if err != nil {
			log.Fatalf("trial %d: %v", t, err)
		}

		verdict := "OK (no over-allow this trial)"
		if allowed > *capacity {
			verdict = "RACE CONDITION REPRODUCED"
			overAllowedTrials++
		} else if allowed < *capacity {
			// Same caveat as racecheck: the race can lose a grant just as
			// easily as double-grant one.
			verdict = "RACE CONDITION REPRODUCED (lost grant(s), not over-allow)"
			overAllowedTrials++
		}

		fmt.Printf("trial %d: capacity=%d, %d/%d concurrent HTTP requests allowed, in %v -- %s\n",
			t, *capacity, allowed, *workers, elapsed, verdict)
	}

	fmt.Println()
	if overAllowedTrials > 0 {
		fmt.Printf("%d/%d trial(s) diverged from capacity=%d over real HTTP.\n", overAllowedTrials, *trials, *capacity)
	} else {
		fmt.Printf("every trial landed exactly on capacity=%d over real HTTP -- the fix holds through the handler and JSON, not just at the package level.\n", *capacity)
	}
}

// startInProcessServer wires the real internal/server.Server to Redis --
// same managers, same construction cmd/server/main.go uses -- and serves it
// over an httptest.Server (real HTTP over loopback, not an in-memory fake
// transport). refillRate/window are picked the same way racecheck's are:
// 0 refill for token bucket, a window far longer than any trial takes for
// sliding window, so neither can legitimately gain capacity mid-trial.
// Returns the base URL and a cleanup func the caller must defer.
func startInProcessServer(algo string, capacity int) (baseURL string, cleanup func()) {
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

	var tb tokenbucket.BucketManager
	var sw slidingwindow.CounterManager
	switch algo {
	case "token_bucket":
		tb = tokenbucket.NewRedisManager(rdb, float64(capacity), 0)
		sw = slidingwindow.NewRedisManager(rdb, 1, time.Hour) // unused this run, just needs to be non-nil
	case "sliding_window":
		tb = tokenbucket.NewRedisManager(rdb, 1, 0) // unused this run, just needs to be non-nil
		sw = slidingwindow.NewRedisManager(rdb, capacity, time.Hour)
	}

	srv := server.New(tb, sw)
	ts := httptest.NewServer(srv.Handler)

	return ts.URL, func() {
		ts.Close()
		_ = rdb.Close()
	}
}

// runTrial fires `workers` goroutines, each a real HTTP POST /check against
// baseURL for the same client key, released all at once (a closed channel,
// not a sleep, for a single broadcast rather than N individually-scheduled
// wakeups) to maximize how many requests land inside the same window at
// the server. Returns how many came back 200 (allowed).
func runTrial(baseURL, algo, clientKey string, workers int) (allowed int, elapsed time.Duration, err error) {
	client := &http.Client{Timeout: 5 * time.Second}
	body, err := json.Marshal(checkRequest{ClientKey: clientKey, Algorithm: algo})
	if err != nil {
		return 0, 0, fmt.Errorf("marshaling request: %w", err)
	}

	var allowedCount int64
	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	ready := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready // every goroutine blocks here until the line below fires them all

			resp, err := client.Post(baseURL+"/check", "application/json", bytes.NewReader(body))
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("POST /check: %w", err)
				}
				errMu.Unlock()
				return
			}
			defer resp.Body.Close()

			var cr checkResponse
			_ = json.NewDecoder(resp.Body).Decode(&cr)
			if resp.StatusCode == http.StatusOK && cr.Allowed {
				atomic.AddInt64(&allowedCount, 1)
			}
		}()
	}

	start := time.Now()
	close(ready) // release all `workers` goroutines at once
	wg.Wait()
	elapsed = time.Since(start)

	if firstErr != nil {
		return 0, 0, firstErr
	}
	return int(allowedCount), elapsed, nil
}
