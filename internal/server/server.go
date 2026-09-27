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
}

// New builds an *http.Server with all routes registered, ready to
// ListenAndServe. tb and sw must be non-nil; the /check handler dispatches
// to whichever one the request's "algorithm" field names.
func New(tb tokenbucket.BucketManager, sw slidingwindow.CounterManager) *http.Server {
	s := &Server{tokenBuckets: tb, slidingWindows: sw}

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
// records exactly one metric (internal/metrics): the three 400s
// each bump checkErrorsTotal with a distinct reason, and a completed
// decision bumps checkRequestsTotal/checkDurationSeconds -- so the two
// families of counters partition all /check traffic between them with no
// overlap and no gap.
func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	var req checkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		metrics.ObserveError("invalid_json")
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if req.ClientKey == "" {
		metrics.ObserveError("missing_client_key")
		writeError(w, http.StatusBadRequest, "client_key is required")
		return
	}

	start := time.Now()
	allowed, remaining, resetAt, err := s.evaluate(req.Algorithm, req.ClientKey)
	if err != nil {
		metrics.ObserveError("unknown_algorithm")
		writeError(w, http.StatusBadRequest, `algorithm must be "token_bucket" or "sliding_window"`)
		return
	}
	metrics.ObserveCheck(string(req.Algorithm), allowed, time.Since(start))

	status := http.StatusOK
	if !allowed {
		status = http.StatusTooManyRequests
	}

	writeJSON(w, status, checkResponse{
		Allowed:   allowed,
		Remaining: remaining,
		ResetAt:   resetAt,
	})
}

// evaluate dispatches to the manager named by algo and runs a single
// Allow() check, then reads back Remaining/ResetAt for the response.
//
// Note: Allow() and the Remaining/ResetAt reads below are three separate
// locked calls into the bucket/counter, not one atomic operation. Since
// everything is single-node/in-memory right now, a concurrent request for
// the same key could interleave between them and make "remaining" slightly
// stale by the time it's serialized. That's fine for now -- it doesn't
// affect the allow/deny decision itself, which is what actually enforces
// the limit -- and it goes away later on when the whole check-and-report
// becomes one atomic Lua script in Redis.
func (s *Server) evaluate(algo algorithm, clientKey string) (allowed bool, remaining int, resetAt time.Time, err error) {
	switch algo {
	case algoTokenBucket:
		b := s.tokenBuckets.Get(clientKey)
		allowed = b.Allow()
		remaining = int(math.Floor(b.Remaining()))
		resetAt = b.ResetAt()
	case algoSlidingWindow:
		c := s.slidingWindows.Get(clientKey)
		allowed = c.Allow()
		remaining = c.Remaining()
		resetAt = c.ResetAt()
	default:
		err = errUnknownAlgorithm
	}
	return allowed, remaining, resetAt, err
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}
