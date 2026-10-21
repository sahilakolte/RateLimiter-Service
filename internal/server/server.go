// Package server wires up the HTTP routes for the rate limiter API.
//
// Kept deliberately small: stdlib net/http only, no framework. The
// project plan mentions chi as an option, but pulling in a router dependency
// isn't worth it yet for a handful of routes. If the route count grows later
// (per-algorithm sub-routes, auth middleware, etc.) swapping in chi is a
// contained change -- it won't touch the handlers themselves.
package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"time"

	"ratelimiter/internal/metrics"
	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// algorithm identifies which limiter backs a /check request. Using a typed
// string (rather than comparing raw strings all over the handler) keeps the
// set of valid values in one place and makes the switch in handleCheck
// exhaustive-by-inspection.
type algorithm string

const (
	algoTokenBucket   algorithm = "token_bucket"
	algoSlidingWindow algorithm = "sliding_window"
)

// Server holds the dependencies the HTTP handlers need. Both limiter
// algorithms are wired in side by side -- per the design doc, the
// `algorithm` field on the request picks which one a given check uses, so
// both managers need to be live at once, not just one or the other.
//
// Typed as the BucketManager/CounterManager interfaces, not the concrete
// in-memory *tokenbucket.Manager / *slidingwindow.Manager -- as of Day 8,
// main.go wires in the Redis-backed managers instead, and this handler
// doesn't need to know or care. server_test.go still passes the in-memory
// ones directly; both satisfy the interface, so nothing there changes.
type Server struct {
	tokenBuckets   tokenbucket.BucketManager
	slidingWindows slidingwindow.CounterManager
	failMode       FailMode     // what to answer when Redis can't decide
	logger         *slog.Logger // structured request-level logs
}

// New builds an *http.Server with all routes registered, ready to
// ListenAndServe. tb and sw must be non-nil; the /check handler dispatches
// to whichever one the request's "algorithm" field names.
//
// opts are optional: WithFailMode and WithLogger. Variadic so
// existing callers -- server_test.go, cmd/httpracecheck -- didn't change.
func New(tb tokenbucket.BucketManager, sw slidingwindow.CounterManager, opts ...Option) *http.Server {
	s := &Server{
		tokenBuckets:   tb,
		slidingWindows: sw,
		failMode:       FailOpen,
		logger:         slog.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("POST /check", s.handleCheck)
	mux.Handle("GET /metrics", metrics.Handler())

	return &http.Server{
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
}

type healthResponse struct {
	Status string `json:"status"`
}

// handleHealthz reports liveness. This is what Docker/Fly.io/k8s style
// health checks will hit later -- keep it fast and dependency-free (it must
// NOT check Redis; that's a separate readiness concern).
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(healthResponse{Status: "ok"})
}

// checkRequest mirrors the request shape in docs/design-doc.md section 3.
type checkRequest struct {
	ClientKey string    `json:"client_key"`
	Algorithm algorithm `json:"algorithm"`
}

// checkResponse mirrors the 200/429 response shape in docs/design-doc.md
// section 3. Same struct serves both status codes -- only the values (and
// the HTTP status itself) differ, the shape doesn't.
type checkResponse struct {
	Allowed   bool      `json:"allowed"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"reset_at"`
}

// errorResponse is used for the 400s below (bad JSON, missing client_key,
// unknown algorithm). Deliberately a different shape than checkResponse --
// an error isn't a rate-limit decision, so it shouldn't look like one.
type errorResponse struct {
	Error string `json:"error"`
}

var errUnknownAlgorithm = errors.New("unknown algorithm")

// handleCheck is the core of the service: given a client key and an
// algorithm choice, decide allow/deny and report back the standard
// allowed/remaining/reset_at metadata. Every path through this handler
// records exactly one of: checkErrorsTotal (the three 400s, each with a
// distinct reason) or checkRequestsTotal/checkDurationSeconds (a
// decision). Those two families partition all /check traffic. A decision
// that came from the fail mode is additionally counted in
// backendErrorsTotal -- an overlay, not a third partition.
//
// Logging: one structured line per rejection, per bad request and
// per backend error. Allowed requests are deliberately not logged -- they
// are the hot path, and the metrics already count them.
func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	var req checkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.badRequest(w, "invalid_json", "invalid JSON body", req)
		return
	}

	if req.ClientKey == "" {
		s.badRequest(w, "missing_client_key", "client_key is required", req)
		return
	}

	start := time.Now()
	d, err := s.evaluate(req.Algorithm, req.ClientKey)
	if errors.Is(err, errUnknownAlgorithm) {
		s.badRequest(w, "unknown_algorithm", `algorithm must be "token_bucket" or "sliding_window"`, req)
		return
	}
	elapsed := time.Since(start)

	status := http.StatusOK
	if err != nil {
		// Redis couldn't decide; the fail mode does instead. Report it on
		// the response so a caller can tell a real decision from a fallback.
		metrics.ObserveBackendError(string(req.Algorithm), string(s.failMode))
		w.Header().Set("X-RateLimit-Fallback", string(s.failMode))
		s.logger.Warn("limiter backend error; fail mode decided",
			"client_key", req.ClientKey,
			"algorithm", req.Algorithm,
			"fail_mode", s.failMode,
			"allowed", d.allowed,
			"duration_ms", ms(elapsed),
			"error", err.Error(),
		)
		if !d.allowed {
			status = http.StatusServiceUnavailable
			w.Header().Set("Retry-After", "1")
		}
	} else if !d.allowed {
		status = http.StatusTooManyRequests
		s.logger.Info("request rejected",
			"client_key", req.ClientKey,
			"algorithm", req.Algorithm,
			"remaining", d.remaining,
			"reset_at", d.resetAt.UTC().Format(time.RFC3339),
			"duration_ms", ms(elapsed),
		)
	}
	metrics.ObserveCheck(string(req.Algorithm), d.allowed, elapsed)

	writeJSON(w, status, checkResponse{
		Allowed:   d.allowed,
		Remaining: d.remaining,
		ResetAt:   d.resetAt,
	})
}

// badRequest handles the three 400 paths: metric, log line, response.
// reason is one of a small fixed set (it's a metric label value).
func (s *Server) badRequest(w http.ResponseWriter, reason, msg string, req checkRequest) {
	metrics.ObserveError(reason)
	s.logger.Info("bad request",
		"reason", reason,
		"client_key", req.ClientKey,
		"algorithm", req.Algorithm,
	)
	writeError(w, http.StatusBadRequest, msg)
}

// decision is what evaluate produces for one /check.
type decision struct {
	allowed   bool
	remaining int
	resetAt   time.Time
}

// tryAllower is implemented by the Redis-backed limiters
// (tokenbucket.RedisBucket, slidingwindow.RedisCounter): Allow with the
// backend error surfaced. The in-memory limiters can't fail, so they don't
// implement it and evaluate falls back to plain Allow() for them.
//
// An optional interface rather than a change to Limiter, so the in-memory
// types, the race tests and cmd/racecheck all stay exactly as they were.
type tryAllower interface {
	TryAllow() (bool, error)
}

// evaluate dispatches to the manager named by algo, runs a single allow
// check, then reads back Remaining/ResetAt for the response.
//
// Returns errUnknownAlgorithm for a bad algo. Any other non-nil error
// means the backend couldn't decide; the returned decision is then the
// fail mode's answer (remaining 0, reset_at now), and Remaining/ResetAt
// are skipped -- with Redis down each of them would just wait out its own
// timeout and return a meaningless value.
//
// Note: the allow call and the Remaining/ResetAt reads are separate Redis
// round trips, not one atomic operation, so "remaining" can be slightly
// stale under concurrency. The allow/deny decision itself -- the part that
// enforces the limit -- is atomic (Lua).
func (s *Server) evaluate(algo algorithm, clientKey string) (decision, error) {
	var lim interface {
		Allow() bool
		ResetAt() time.Time
	}
	var remaining func() int

	switch algo {
	case algoTokenBucket:
		b := s.tokenBuckets.Get(clientKey)
		lim = b
		remaining = func() int { return int(math.Floor(b.Remaining())) }
	case algoSlidingWindow:
		c := s.slidingWindows.Get(clientKey)
		lim = c
		remaining = c.Remaining
	default:
		return decision{}, errUnknownAlgorithm
	}

	allowed, err := tryAllow(lim)
	if err != nil {
		return decision{allowed: s.failMode == FailOpen, resetAt: time.Now()}, err
	}
	return decision{allowed: allowed, remaining: remaining(), resetAt: lim.ResetAt()}, nil
}

func tryAllow(lim interface{ Allow() bool }) (bool, error) {
	if t, ok := lim.(tryAllower); ok {
		return t.TryAllow()
	}
	return lim.Allow(), nil
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}
