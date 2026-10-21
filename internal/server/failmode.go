package server

import (
	"fmt"
	"log/slog"
	"strings"
)

// FailMode is what /check answers when the limiter backend (Redis) can't
// make a decision -- unreachable, timed out, or a script error.
//
//   - FailOpen:   allow the request (200). The limiter stops limiting, but
//     the APIs behind it stay up.
//   - FailClosed: reject the request (503, not 429 -- the client isn't over
//     its limit, the limiter is down, and callers should be able to tell
//     the difference). Nothing gets through unchecked, but a Redis outage
//     becomes an outage of every API behind the limiter.
//
// The default is FailOpen. A rate limiter sits in front of every request
// to every protected API, so with FailClosed, Redis becomes a single point
// of failure for all of them -- one Redis blip and every caller sees errors.
// Fail-open trades a short window of unenforced limits for availability,
// which is the right trade for general API traffic and is also what
// Envoy's rate limit filter does by default. FailClosed is still available
// for deployments where the limit protects something expensive or
// abuse-prone (login attempts, SMS sends, paid third-party calls), where a
// few minutes of no limit costs more than a few minutes of 503s.
type FailMode string

const (
	FailOpen   FailMode = "open"
	FailClosed FailMode = "closed"
)

// ParseFailMode turns a FAIL_MODE env value into a FailMode. Empty means
// the default (FailOpen). Anything else unrecognized is an error, so a
// typo like "close" fails at startup instead of silently picking a mode.
func ParseFailMode(s string) (FailMode, error) {
	switch FailMode(strings.ToLower(strings.TrimSpace(s))) {
	case "":
		return FailOpen, nil
	case FailOpen:
		return FailOpen, nil
	case FailClosed:
		return FailClosed, nil
	default:
		return "", fmt.Errorf("invalid fail mode %q: must be %q or %q", s, FailOpen, FailClosed)
	}
}

// Option configures a Server built by New.
type Option func(*Server)

// WithFailMode sets what /check answers when Redis can't decide.
// Default: FailOpen.
func WithFailMode(m FailMode) Option {
	return func(s *Server) { s.failMode = m }
}

// WithLogger sets the structured logger for request-level events
// (rejections, bad requests, backend errors). Default: slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(s *Server) { s.logger = l }
}
