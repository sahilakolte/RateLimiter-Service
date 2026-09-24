// Package config resolves per-client rate limits.
//
// Limits come from a small JSON file loaded once at startup, layered on top
// of built-in defaults:
//
//	client override  >  file "default"  >  built-in default (main.go)
//
// Each layer is resolved per algorithm, so a client can override only its
// token bucket and still inherit the default sliding window. See
// clients.example.json at the repo root for the file format.
//
// Why a file and not Redis: the lookup sits on the hot path of every
// /check. A file is parsed once into a map, so resolving a client's limits
// is a map read with no extra network round trip. The cost is that changing
// a limit means editing the file and restarting (or redeploying) instances.
// Moving the source of truth into Redis, with a short local cache, is the
// natural follow-up if runtime changes ever matter -- the Resolver methods
// below are the only seam callers depend on.
//
// The package deliberately imports neither tokenbucket nor slidingwindow;
// the managers accept plain func values, so there's no dependency cycle and
// each algorithm package stays usable without this one.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// TokenBucketLimits is one client's token bucket parameters.
type TokenBucketLimits struct {
	Capacity     float64 `json:"capacity"`       // max tokens = max burst size
	RefillPerSec float64 `json:"refill_per_sec"` // sustained rate
}

// SlidingWindowLimits is one client's sliding window counter parameters.
type SlidingWindowLimits struct {
	Limit  int      `json:"limit"`  // max requests per window
	Window Duration `json:"window"` // e.g. "10s", "1m"
}

// Duration is a time.Duration that unmarshals from a JSON string like "10s".
// Bare numbers are rejected on purpose: is 10 seconds, milliseconds, or
// nanoseconds? A required unit removes the ambiguity.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`must be a string with a unit, e.g. "10s" or "1m"`)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

// Limits is a set of per-algorithm limits. A nil field means "not
// specified at this layer -- inherit from the layer below".
type Limits struct {
	TokenBucket   *TokenBucketLimits   `json:"token_bucket,omitempty"`
	SlidingWindow *SlidingWindowLimits `json:"sliding_window,omitempty"`
}

// Defaults are the built-in limits used when neither the file's "default"
// block nor a client override says otherwise. Both are always fully
// specified, which is what guarantees a lookup can never come back empty.
type Defaults struct {
	TokenBucket   TokenBucketLimits
	SlidingWindow SlidingWindowLimits
}

// fileFormat is the on-disk JSON shape.
type fileFormat struct {
	Default Limits            `json:"default"`
	Clients map[string]Limits `json:"clients"`
}

// Config answers "what are this client's limits?" for both algorithms.
// It is immutable after construction, so it is safe for concurrent use
// without locking.
type Config struct {
	tb      TokenBucketLimits
	sw      SlidingWindowLimits
	clients map[string]Limits
}

// FromDefaults builds a Config with no per-client overrides: every client
// gets the built-in defaults. This is what runs when no config file is set.
func FromDefaults(d Defaults) *Config {
	return &Config{tb: d.TokenBucket, sw: d.SlidingWindow, clients: map[string]Limits{}}
}

// Load reads and validates the JSON config file at path.
func Load(path string, builtin Defaults) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg, err := Parse(f, builtin)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse reads and validates a config from r. Unknown fields are an error:
// a typo like "refill_per_sec" -> "refil_per_sec" would otherwise silently
// fall back to the default and hand that client the wrong limit.
func Parse(r io.Reader, builtin Defaults) (*Config, error) {
	var raw fileFormat
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	// Reject trailing garbage after the JSON object (e.g. a stray second object).
	if dec.More() {
		return nil, errors.New("parsing config: unexpected data after top-level object")
	}

	cfg := FromDefaults(builtin)
	if raw.Default.TokenBucket != nil {
		cfg.tb = *raw.Default.TokenBucket
	}
	if raw.Default.SlidingWindow != nil {
		cfg.sw = *raw.Default.SlidingWindow
	}
	if err := validateTB("default", cfg.tb); err != nil {
		return nil, err
	}
	if err := validateSW("default", cfg.sw); err != nil {
		return nil, err
	}

	for key, l := range raw.Clients {
		if key == "" {
			return nil, errors.New(`clients: empty client key ""`)
		}
		if l.TokenBucket != nil {
			if err := validateTB(fmt.Sprintf("clients[%q]", key), *l.TokenBucket); err != nil {
				return nil, err
			}
		}
		if l.SlidingWindow != nil {
			if err := validateSW(fmt.Sprintf("clients[%q]", key), *l.SlidingWindow); err != nil {
				return nil, err
			}
		}
		cfg.clients[key] = l
	}
	return cfg, nil
}

func validateTB(where string, l TokenBucketLimits) error {
	if l.Capacity <= 0 {
		return fmt.Errorf("%s: token_bucket.capacity must be > 0 (got %v)", where, l.Capacity)
	}
	if l.RefillPerSec <= 0 {
		return fmt.Errorf("%s: token_bucket.refill_per_sec must be > 0 (got %v)", where, l.RefillPerSec)
	}
	return nil
}

func validateSW(where string, l SlidingWindowLimits) error {
	if l.Limit <= 0 {
		return fmt.Errorf("%s: sliding_window.limit must be > 0 (got %d)", where, l.Limit)
	}
	if l.Window.Duration <= 0 {
		return fmt.Errorf("%s: sliding_window.window must be > 0 (got %v)", where, l.Window.Duration)
	}
	return nil
}

// TokenBucket returns clientKey's token bucket limits. Its signature
// matches tokenbucket.LimitsResolver, so pass cfg.TokenBucket directly.
func (c *Config) TokenBucket(clientKey string) (capacity, refillPerSec float64) {
	if l, ok := c.clients[clientKey]; ok && l.TokenBucket != nil {
		return l.TokenBucket.Capacity, l.TokenBucket.RefillPerSec
	}
	return c.tb.Capacity, c.tb.RefillPerSec
}

// SlidingWindow returns clientKey's sliding window limits. Its signature
// matches slidingwindow.LimitsResolver.
func (c *Config) SlidingWindow(clientKey string) (limit int, window time.Duration) {
	if l, ok := c.clients[clientKey]; ok && l.SlidingWindow != nil {
		return l.SlidingWindow.Limit, l.SlidingWindow.Window.Duration
	}
	return c.sw.Limit, c.sw.Window.Duration
}

// NumClients reports how many clients have explicit overrides (for the
// startup log line).
func (c *Config) NumClients() int { return len(c.clients) }
