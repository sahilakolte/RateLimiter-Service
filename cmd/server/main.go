// Command server starts the RateLimiter-as-a-Service HTTP API.
//
// Wires up both limiter algorithms behind /check, plus /healthz for
// container/deploy health checks and /metrics for Prometheus.
//
// Environment: PORT, REDIS_ADDR, CONFIG_FILE, FAIL_MODE (open|closed),
// LOG_LEVEL (debug|info|warn|error), INSTANCE_NAME. See README
// "Configuration".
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
	"log/slog"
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

	// structured JSON logs on stdout, one object per line, so they
	// can be shipped to any log pipeline and filtered by field. Every line
	// carries the instance name, so logs from app1 and app2 can be told
	// apart once they're aggregated.
	logger, err := newLogger(envOr("LOG_LEVEL", "info"), instanceName())
	if err != nil {
		fmt.Fprintf(os.Stderr, "LOG_LEVEL: %v\n", err)
		os.Exit(1)
	}
	slog.SetDefault(logger)

	failMode, err := server.ParseFailMode(os.Getenv("FAIL_MODE"))
	if err != nil {
		fatal("FAIL_MODE", err)
	}

	redisAddr := envOr("REDIS_ADDR", "localhost:6379")

	// state lives in Redis, so every app instance shares one view of
	// each client's usage instead of enforcing the limit per-process.
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})

	// Startup is strict, runtime is not: if Redis is unreachable at boot the
	// process exits (a misconfigured REDIS_ADDR should fail loudly, and the
	// container restart policy retries). Once running, a Redis failure is
	// handled per request by FAIL_MODE instead of crashing.
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	err = rdb.Ping(pingCtx).Err()
	cancelPing()
	if err != nil {
		fatal("could not reach redis (is `docker compose up -d redis` running?)", err, "redis_addr", redisAddr)
	}
	slog.Info("connected to redis", "redis_addr", redisAddr)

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
			fatal("loading CONFIG_FILE", err, "path", path)
		}
		slog.Info("loaded client limits", "path", path, "overrides", cfg.NumClients())
	} else {
		slog.Info("CONFIG_FILE not set; every client uses the built-in default limits")
	}

	tb := tokenbucket.NewRedisManagerWithLimits(rdb, cfg.TokenBucket)
	sw := slidingwindow.NewRedisManagerWithLimits(rdb, cfg.SlidingWindow)

	srv := server.New(tb, sw, server.WithFailMode(failMode), server.WithLogger(logger))
	srv.Addr = ":" + port
	slog.Info("fail mode configured", "fail_mode", failMode)

	// graceful shutdown. In Docker, `docker compose stop` / a
	// redeploy sends SIGTERM; without this, in-flight /check requests would
	// be cut off mid-response. Shutdown stops accepting new connections and
	// waits for active ones to finish (up to shutdownTimeout).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		slog.Info("ratelimiter server listening", "port", port)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("server exited with error", err)
		}
	case <-ctx.Done():
		slog.Info("shutdown signal received; draining in-flight requests", "timeout", shutdownTimeout.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("graceful shutdown did not finish cleanly", "error", err.Error())
		}
	}

	if err := rdb.Close(); err != nil {
		slog.Warn("closing redis client", "error", err.Error())
	}
	slog.Info("server stopped")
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

// newLogger builds the process-wide JSON logger at the given level
// (debug|info|warn|error), tagged with this instance's name.
func newLogger(level, instance string) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("invalid level %q: use debug, info, warn or error", level)
	}
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})
	return slog.New(h).With("instance", instance), nil
}

// instanceName identifies this process in logs: INSTANCE_NAME if set
// (docker-compose sets app1/app2), else the hostname (the container ID
// under Docker), else "unknown".
func instanceName() string {
	if v := os.Getenv("INSTANCE_NAME"); v != "" {
		return v
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "unknown"
}

// fatal logs a startup/shutdown error as structured JSON and exits 1.
func fatal(msg string, err error, attrs ...any) {
	slog.Error(msg, append(attrs, "error", err.Error())...)
	os.Exit(1)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
