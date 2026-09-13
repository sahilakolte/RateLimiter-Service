// Command server starts the RateLimiter-as-a-Service HTTP API.
//
// Wires up both limiter algorithms behind /check, plus /healthz for
// container/deploy health checks.
package main

import (
	"log"
	"os"
	"time"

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

	tb := tokenbucket.NewManager(defaultCapacity, defaultRefillRate)
	sw := slidingwindow.NewManager(defaultLimit, defaultWindow)

	srv := server.New(tb, sw)
	srv.Addr = ":" + port

	log.Printf("ratelimiter server listening on :%s", port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server exited with error: %v", err)
	}
}
