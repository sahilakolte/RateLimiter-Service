package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// These share the same package-level collectors as every other test that
// imports this package in the same binary, so -- as in server_test.go's
// TestMetrics_ExposedAndUpdated -- assertions check for the presence of a
// label combination, never an exact count.
func TestObserveCheck_AppearsInHandlerOutput(t *testing.T) {
	ObserveCheck("token_bucket", true, 3*time.Millisecond)
	ObserveCheck("sliding_window", false, 7*time.Millisecond)

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))

	if rec.Code != 200 {
		t.Fatalf("Handler: expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`ratelimiter_check_requests_total{algorithm="token_bucket",allowed="true"}`,
		`ratelimiter_check_requests_total{algorithm="sliding_window",allowed="false"}`,
		`ratelimiter_check_duration_seconds_bucket{algorithm="token_bucket"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in metrics output", want)
		}
	}
}

func TestObserveError_AppearsInHandlerOutput(t *testing.T) {
	ObserveError("invalid_json")

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))

	if !strings.Contains(rec.Body.String(), `ratelimiter_check_errors_total{reason="invalid_json"}`) {
		t.Fatalf("missing invalid_json in metrics output:\n%s", rec.Body.String())
	}
}

func TestObserveBackendError_AppearsInHandlerOutput(t *testing.T) {
	ObserveBackendError("token_bucket", "open")

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))

	want := `ratelimiter_backend_errors_total{algorithm="token_bucket",fail_mode="open"}`
	if !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("missing %q in metrics output", want)
	}
}
