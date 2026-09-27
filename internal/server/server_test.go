package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// newTestServer builds a server with small, fast-to-exhaust limits so tests
// don't need to sleep or send dozens of requests to hit the boundary.
func newTestServer() *http.Server {
	tb := tokenbucket.NewManager(2, 1)                // capacity 2, refill 1/sec
	sw := slidingwindow.NewManager(2, 10*time.Second) // 2 requests per 10s
	return New(tb, sw)
}

func doCheck(t *testing.T, srv *http.Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/check", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	srv := newTestServer()

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var body healthResponse
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode response body: %v", err)
	}

	if body.Status != "ok" {
		t.Fatalf("expected status %q, got %q", "ok", body.Status)
	}
}

func TestCheck_TokenBucket_AllowsThenRejects(t *testing.T) {
	srv := newTestServer()
	reqBody := `{"client_key":"client-a","algorithm":"token_bucket"}`

	for i := 1; i <= 2; i++ {
		rec := doCheck(t, srv, reqBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d (body: %s)", i, rec.Code, rec.Body.String())
		}
		var resp checkResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("request %d: failed to decode response: %v", i, err)
		}
		if !resp.Allowed {
			t.Fatalf("request %d: expected allowed=true within capacity, got false", i)
		}
	}

	rec := doCheck(t, srv, reqBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request 3: expected 429, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	var resp checkResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.Allowed {
		t.Fatal("request 3: expected allowed=false once bucket is empty, got true")
	}
	if resp.Remaining != 0 {
		t.Fatalf("request 3: expected remaining=0, got %d", resp.Remaining)
	}
}

func TestCheck_SlidingWindow_AllowsThenRejects(t *testing.T) {
	srv := newTestServer()
	reqBody := `{"client_key":"client-b","algorithm":"sliding_window"}`

	for i := 1; i <= 2; i++ {
		rec := doCheck(t, srv, reqBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d (body: %s)", i, rec.Code, rec.Body.String())
		}
	}

	rec := doCheck(t, srv, reqBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request 3: expected 429, got %d (body: %s)", rec.Code, rec.Body.String())
	}
}

func TestCheck_DifferentClientKeys_AreIsolated(t *testing.T) {
	srv := newTestServer()

	// Exhaust client-a's token bucket.
	for i := 1; i <= 2; i++ {
		doCheck(t, srv, `{"client_key":"client-a","algorithm":"token_bucket"}`)
	}
	if rec := doCheck(t, srv, `{"client_key":"client-a","algorithm":"token_bucket"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("client-a: expected 429 after exhausting its bucket, got %d", rec.Code)
	}

	// client-c has never been seen -- should still get a fresh bucket.
	if rec := doCheck(t, srv, `{"client_key":"client-c","algorithm":"token_bucket"}`); rec.Code != http.StatusOK {
		t.Fatalf("client-c: expected 200 for a fresh client key, got %d", rec.Code)
	}
}

func TestCheck_MissingClientKey_Returns400(t *testing.T) {
	srv := newTestServer()
	rec := doCheck(t, srv, `{"algorithm":"token_bucket"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing client_key, got %d", rec.Code)
	}
}

func TestCheck_UnknownAlgorithm_Returns400(t *testing.T) {
	srv := newTestServer()
	rec := doCheck(t, srv, `{"client_key":"client-a","algorithm":"leaky_bucket"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown algorithm, got %d", rec.Code)
	}
}

func TestCheck_InvalidJSON_Returns400(t *testing.T) {
	srv := newTestServer()
	rec := doCheck(t, srv, `not json`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON body, got %d", rec.Code)
	}
}

// /check honors per-client limits -- same algorithm, same endpoint,
// different client keys, different limits.
func TestCheck_PerClientLimits(t *testing.T) {
	limitFor := func(key string) int {
		if key == "premium" {
			return 4
		}
		return 1
	}

	for _, algo := range []string{"token_bucket", "sliding_window"} {
		t.Run(algo, func(t *testing.T) {
			// Fresh server per algorithm so no state is shared between subtests.
			srv := New(
				tokenbucket.NewManagerWithLimits(func(key string) (float64, float64) { return float64(limitFor(key)), 0 }),
				slidingwindow.NewManagerWithLimits(func(key string) (int, time.Duration) { return limitFor(key), time.Hour }),
			)

			for _, client := range []string{"premium", "free"} {
				allowed := 0
				for i := 0; i < 10; i++ {
					rec := doCheck(t, srv, `{"client_key":"`+client+`","algorithm":"`+algo+`"}`)
					if rec.Code == http.StatusOK {
						allowed++
					}
				}
				if want := limitFor(client); allowed != want {
					t.Fatalf("%s: %d allowed, want %d", client, allowed, want)
				}
			}
		})
	}
}

// /metrics exposes Prometheus-format counters/histograms that
// reflect real traffic through /check. Package-level collectors
// (internal/metrics) are shared across every test in this binary, so this
// only asserts presence of the label combinations this test itself
// produces -- not exact counts, which other tests in the package also
// contribute to.
func TestMetrics_ExposedAndUpdated(t *testing.T) {
	srv := newTestServer()

	// capacity 2: first two allowed, third rejected -- exercises both
	// allowed="true" and allowed="false" for token_bucket.
	doCheck(t, srv, `{"client_key":"metrics-client","algorithm":"token_bucket"}`)
	doCheck(t, srv, `{"client_key":"metrics-client","algorithm":"token_bucket"}`)
	doCheck(t, srv, `{"client_key":"metrics-client","algorithm":"token_bucket"}`)
	// unknown algorithm -- exercises checkErrorsTotal.
	doCheck(t, srv, `{"client_key":"metrics-client","algorithm":"bogus"}`)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: expected 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`ratelimiter_check_requests_total{algorithm="token_bucket",allowed="true"}`,
		`ratelimiter_check_requests_total{algorithm="token_bucket",allowed="false"}`,
		`ratelimiter_check_errors_total{reason="unknown_algorithm"}`,
		"ratelimiter_check_duration_seconds",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q\n--- body (truncated) ---\n%.2000s", want, body)
		}
	}
}
