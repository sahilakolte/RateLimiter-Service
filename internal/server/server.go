// Package server wires up the HTTP routes for the rate limiter API.
//
// Kept deliberately small: stdlib net/http only, no framework. The
// project plan mentions chi as an option, but pulling in a router dependency
// isn't worth it yet for two routes. If the route count grows later
// (per-algorithm sub-routes, auth middleware, etc.) swapping in chi is a
// contained change -- it won't touch the handlers themselves.
package server

import (
	"encoding/json"
	"net/http"
	"time"
)

// New builds an *http.Server with all routes registered, ready to ListenAndServe.
func New() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)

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
