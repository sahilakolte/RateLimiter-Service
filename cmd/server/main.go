// Command server starts the RateLimiter-as-a-Service HTTP API.
//
// Wires up both limiter algorithms behind /check, plus /healthz for
// container/deploy health checks and /metrics for Prometheus.
//
// Usage:
//
//	server               run the HTTP server (default)
//	server healthcheck   GET /healthz on the local server and exit 0/1
//
// The healthcheck subcommand exists for the Docker image: the
// runtime image is distroless, so there's no curl/wget to point a
// HEALTHCHECK at. The binary checks itself instead.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"ratelimiter/config"
	"ratelimiter/internal/server"
	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// Built-in default limit: 5 requests per 10-second window, per client key.
// Day 13: these are now just the fallback for clients with no override --
// see CONFIG_FILE below and clients.example.json.
const (
	defaultCapacity   = 5   // token bucket: max tokens (= max burst size)
	defaultRefillRate = 0.5 // token bucket: tokens/sec (= 5 per 10s)
	defaultLimit      = 5   // sliding window: max requests per window
	defaultWindow     = 10 * time.Second
)

// shutdownTimeout is how long in-flight requests get to finish after
// SIGTERM. Docker's default stop grace period is 10s, so stay under it.
const shutdownTimeout = 8 * time.Second

func main() {
	port := envOr("PORT", "8080")

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(port))
	}

	redisAddr := envOr("REDIS_ADDR", "localhost:6379")

	// state lives in Redis, so every app instance shares one view of
	// each client's usage instead of enforcing the limit per-process.
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})

	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	err := rdb.Ping(pingCtx).Err()
	cancelPing()
	if err != nil {
		log.Fatalf("could not reach redis at %s: %v (is `docker compose up -d redis` running?)", redisAddr, err)
	}
	log.Printf("connected to redis at %s", redisAddr)

	// Day 13: per-client limits. With CONFIG_FILE unset every client gets the
	// built-in defaults. With it set, a bad file is fatal at startup --
	// silently ignoring it would put every client on default limits without
	// anyone noticing.
	builtin := config.Defaults{
		TokenBucket:   config.TokenBucketLimits{Capacity: defaultCapacity, RefillPerSec: defaultRefillRate},
		SlidingWindow: config.SlidingWindowLimits{Limit: defaultLimit, Window: config.Duration{Duration: defaultWindow}},
	}
	cfg := config.FromDefaults(builtin)
	if path := os.Getenv("CONFIG_FILE"); path != "" {
		cfg, err = config.Load(path, builtin)
		if err != nil {
			log.Fatalf("loading CONFIG_FILE: %v", err)
		}
		log.Printf("loaded client limits from %s (%d per-client overrides)", path, cfg.NumClients())
	} else {
		log.Printf("CONFIG_FILE not set; every client uses the built-in default limits")
	}

	tb := tokenbucket.NewRedisManagerWithLimits(rdb, cfg.TokenBucket)
	sw := slidingwindow.NewRedisManagerWithLimits(rdb, cfg.SlidingWindow)

	srv := server.New(tb, sw)
	srv.Addr = ":" + port

	// graceful shutdown. In Docker, `docker compose stop` / a
	// redeploy sends SIGTERM; without this, in-flight /check requests would
	// be cut off mid-response. Shutdown stops accepting new connections and
	// waits for active ones to finish (up to shutdownTimeout).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("ratelimiter server listening on :%s", port)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server exited with error: %v", err)
		}
	case <-ctx.Done():
		log.Printf("shutdown signal received; draining in-flight requests (up to %s)", shutdownTimeout)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown did not finish cleanly: %v", err)
		}
	}

	if err := rdb.Close(); err != nil {
		log.Printf("closing redis client: %v", err)
	}
	log.Printf("server stopped")
}

// healthcheck hits the local /healthz endpoint and returns a process exit
// code: 0 if it answered 200, 1 otherwise. Used by the Docker HEALTHCHECK.
func healthcheck(port string) int {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%s/healthz", port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck failed: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
