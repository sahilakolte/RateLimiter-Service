// Package metrics is the Prometheus instrumentation for the rate limiter
// It defines four metrics -- requests by outcome, requests that
// never reached a decision, decision latency, and decisions made
// by the fail mode because Redis was unavailable -- and a handler that
// serves them at GET /metrics.
//
// The collectors are package-level vars, registered once via promauto at
// package init, not fields on a struct threaded through server.New. Two
// reasons: there's exactly one /metrics per process, so there's nothing to
// parameterize; and internal/server's tests build many *http.Server values
// per test run (see newTestServer in server_test.go) -- if registration
// happened inside New(), every extra server in the same test binary would
// panic with "duplicate metrics collector registration attempted" against
// the shared default registry. Package-level vars are registered exactly
// once no matter how many servers get built.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "ratelimiter"

var (
	// checksTotal counts every /check request that reached a limiter
	// decision, labeled by which algorithm ran and whether it allowed the
	// request. "Requests total, allowed, rejected" from now plan is
	// this one metric: allowed vs rejected is the `allowed` label, and the
	// total is the sum across both label values.
	checksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "check_requests_total",
		Help:      "Total /check requests that reached a limiter decision, by algorithm and outcome.",
	}, []string{"algorithm", "allowed"})

	// errorsTotal counts /check requests that never reached a limiter
	// decision at all -- the 400s: invalid JSON, missing client_key, or an
	// unrecognized algorithm. Not asked for by the plan explicitly, but
	// worth separating from checksTotal: a spike here means a caller's
	// integration is broken (wrong request shape), not that clients are
	// hitting their limit, and the two should page different people.
	errorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "check_errors_total",
		Help:      "Total /check requests rejected before reaching a limiter decision (400s), by reason.",
	}, []string{"reason"})

	// checkDuration is the latency of evaluate() -- the Allow() call plus
	// the Remaining()/ResetAt() reads used to build the response -- per
	// algorithm. That's the same three-call sequence server.go's own
	// comments already flag as not-fully-atomic; timing it end to end is
	// also what will validate the design doc's "sub-10ms overhead" target
	// once load testing (Week 4) gives real traffic to measure under.
	//
	// Buckets: started with prometheus.DefBuckets (5ms..10s). Once
	// the Grafana dashboard existed it was obvious that a local
	// Redis round trip is well under 5ms, so every observation landed in
	// the first bucket and p50/p99 were both reported as "<= 5ms" -- useless
	// for the load-test numbers. These buckets add sub-millisecond
	// resolution and stop at 1s (anything slower than that is an outage,
	// not a latency measurement).
	checkDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Name:      "check_duration_seconds",
		Help:      "Time to evaluate a /check request's limiter decision, by algorithm.",
		Buckets:   latencyBuckets,
	}, []string{"algorithm"})
)

var (
	// backendErrorsTotal counts /check requests where Redis could not make
	// the decision (unreachable, timed out, script error), so the server
	// fell back to its fail mode instead. Labeled by algorithm and
	// by which fail mode was applied, so a dashboard can show both "Redis
	// is erroring" and "...and we're currently letting everything through"
	// (fail_mode="open") vs "...and rejecting everything" (fail_mode="closed").
	//
	// These requests are ALSO counted in check_requests_total with the
	// fallback outcome -- they did get an answer -- so this counter is the
	// "how many of those answers were guesses" overlay, not a partition.
	backendErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "backend_errors_total",
		Help:      "Total /check requests where the limiter backend (Redis) failed and the fail mode decided instead, by algorithm and fail mode.",
	}, []string{"algorithm", "fail_mode"})
)

// latencyBuckets are the histogram upper bounds, in seconds:
// 0.25ms .. 1s, dense below 10ms where the design doc's target lives.
var latencyBuckets = []float64{
	0.00025, 0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
}

// ObserveCheck records one completed limiter decision: which algorithm ran,
// whether it allowed the request, and how long evaluate() took.
func ObserveCheck(algorithm string, allowed bool, duration time.Duration) {
	checksTotal.WithLabelValues(algorithm, boolLabel(allowed)).Inc()
	checkDuration.WithLabelValues(algorithm).Observe(duration.Seconds())
}

// ObserveError records a /check request that was rejected before a
// limiter decision was made. reason should be a small fixed set of values
// (see internal/server's callers) -- it becomes a label value, and an
// unbounded reason string would let a hostile caller blow up cardinality.
func ObserveError(reason string) {
	errorsTotal.WithLabelValues(reason).Inc()
}

// ObserveBackendError records a /check request whose decision came from
// the fail mode because Redis couldn't answer. failMode is "open" or
// "closed".
func ObserveBackendError(algorithm, failMode string) {
	backendErrorsTotal.WithLabelValues(algorithm, failMode).Inc()
}

func boolLabel(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Handler serves the process's metrics in Prometheus text exposition
// format. Mounted at GET /metrics by internal/server -- deliberately a
// separate endpoint from /healthz, same reasoning as /healthz not checking
// Redis: liveness, readiness, and metrics are three different concerns and
// a scrape shouldn't compete with (or be gated behind) either of the
// others.
func Handler() http.Handler {
	return promhttp.Handler()
}
