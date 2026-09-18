// Command server starts the RateLimiter-as-a-Service HTTP API.
//
// Wires up both limiter algorithms behind /check, plus /healthz for
// container/deploy health checks.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"ratelimiter/internal/server"
	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// Default limit: 5 requests per 10-second window, per client key
const (
	defaultCapacity   = 5   // token bucket: max tokens (= max burst size)
	defaultRefillRate = 0.5 // token bucket: tokens/sec (= 5 per 10s)
	defaultLimit      = 5   // sliding window: max requests per window
	defaultWindow     = 10 * time.Second
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	// Day 8: state moves from the in-memory managers to Redis, so every
	// app instance shares one view of each client's usage instead of
	// enforcing the limit per-process. Still the *naive* GET/SET version
	// under the hood (see tokenbucket.RedisBucket / slidingwindow.RedisCounter)
	// -- the atomic Lua-script version is Week 2's Day 10-11.
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("could not reach redis at %s: %v (is `docker compose up -d` running?)", redisAddr, err)
	}
	log.Printf("connected to redis at %s", redisAddr)

	tb := tokenbucket.NewRedisManager(rdb, defaultCapacity, defaultRefillRate)
	sw := slidingwindow.NewRedisManager(rdb, defaultLimit, defaultWindow)

	srv := server.New(tb, sw)
	srv.Addr = ":" + port

	log.Printf("ratelimiter server listening on :%s", port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server exited with error: %v", err)
	}
}
