package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ratelimiter/internal/metrics"
	"ratelimiter/slidingwindow"
	"ratelimiter/tokenbucket"
)

// brokenBackend stands in for a Redis-backed limiter whose Redis is down:
// TryAllow always errors. Its Remaining/ResetAt must never be called on
// the fallback path, so they fail the test if they are.
type brokenBackend struct{ t *testing.T }

var errRedisDown = errors.New("dial tcp redis:6379: connect: connection refused")

func (b brokenBackend) TryAllow() (bool, error) { return false, errRedisDown }
func (b brokenBackend) Allow() bool             { return false }
func (b brokenBackend) ResetAt() time.Time {
	b.t.Error("ResetAt called on the fallback path")
	return time.Now()
}

type brokenBucket struct{ brokenBackend }

func (b brokenBucket) Remaining() float64 {
	b.t.Error("Remaining called on the fallback path")
	return 0
}

type brokenCounter struct{ brokenBackend }

func (c brokenCounter) Remaining() int {
	c.t.Error("Remaining called on the fallback path")
	return 0
}

type brokenBucketManager struct{ t *testing.T }

func (m brokenBucketManager) Get(string) tokenbucket.Limiter {
	return brokenBucket{brokenBackend{m.t}}
}

type brokenCounterManager struct{ t *testing.T }

func (m brokenCounterManager) Get(string) slidingwindow.Limiter {
	return brokenCounter{brokenBackend{m.t}}
}

func newBrokenServer(t *testing.T, mode FailMode, logBuf *bytes.Buffer) *http.Server {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(logBuf, nil))
	return New(brokenBucketManager{t}, brokenCounterManager{t}, WithFailMode(mode), WithLogger(logger))
}

func TestFailOpen_AllowsWhenBackendDown(t *testing.T) {
	for _, algo := range []string{"token_bucket", "sliding_window"} {
		t.Run(algo, func(t *testing.T) {
			var logs bytes.Buffer
			srv := newBrokenServer(t, FailOpen, &logs)

			rec := doCheck(t, srv, `{"client_key":"alice","algorithm":"`+algo+`"}`)

			if rec.Code != http.StatusOK {
				t.Fatalf("fail-open: expected 200, got %d", rec.Code)
			}
			if got := rec.Header().Get("X-RateLimit-Fallback"); got != "open" {
				t.Fatalf("expected X-RateLimit-Fallback: open, got %q", got)
			}
			var body checkResponse
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !body.Allowed {
				t.Fatalf("fail-open: expected allowed=true")
			}
			if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), `"fail_mode":"open"`) {
				t.Fatalf("expected a WARN log line with fail_mode=open, got: %s", logs.String())
			}
		})
	}
}

func TestFailClosed_Returns503WhenBackendDown(t *testing.T) {
	for _, algo := range []string{"token_bucket", "sliding_window"} {
		t.Run(algo, func(t *testing.T) {
			var logs bytes.Buffer
			srv := newBrokenServer(t, FailClosed, &logs)

			rec := doCheck(t, srv, `{"client_key":"alice","algorithm":"`+algo+`"}`)

			// 503, not 429: the client isn't over its limit, the limiter is down.
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("fail-closed: expected 503, got %d", rec.Code)
			}
			if got := rec.Header().Get("X-RateLimit-Fallback"); got != "closed" {
				t.Fatalf("expected X-RateLimit-Fallback: closed, got %q", got)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatalf("expected a Retry-After header on 503")
			}
			var body checkResponse
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.Allowed {
				t.Fatalf("fail-closed: expected allowed=false")
			}
		})
	}
}

func TestBackendError_IsCountedInMetrics(t *testing.T) {
	var logs bytes.Buffer
	srv := newBrokenServer(t, FailClosed, &logs)
	doCheck(t, srv, `{"client_key":"alice","algorithm":"sliding_window"}`)

	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	want := `ratelimiter_backend_errors_total{algorithm="sliding_window",fail_mode="closed"}`
	if !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("missing %q in /metrics", want)
	}
}

func TestRejection_IsLogged(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	srv := New(tokenbucket.NewManager(1, 0.001), slidingwindow.NewManager(1, time.Minute), WithLogger(logger))

	body := `{"client_key":"bob","algorithm":"token_bucket"}`
	doCheck(t, srv, body) // allowed: not logged
	if logs.Len() != 0 {
		t.Fatalf("allowed requests should not be logged, got: %s", logs.String())
	}
	if rec := doCheck(t, srv, body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}

	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log output is not one JSON object: %v\n%s", err, logs.String())
	}
	if line["msg"] != "request rejected" || line["client_key"] != "bob" || line["algorithm"] != "token_bucket" {
		t.Fatalf("unexpected rejection log line: %v", line)
	}
}

func TestParseFailMode(t *testing.T) {
	cases := map[string]FailMode{"": FailOpen, "open": FailOpen, "CLOSED": FailClosed, " closed ": FailClosed}
	for in, want := range cases {
		got, err := ParseFailMode(in)
		if err != nil || got != want {
			t.Errorf("ParseFailMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseFailMode("close"); err == nil {
		t.Errorf("ParseFailMode(%q): expected an error", "close")
	}
}
