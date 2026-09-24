package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var builtin = Defaults{
	TokenBucket:   TokenBucketLimits{Capacity: 5, RefillPerSec: 0.5},
	SlidingWindow: SlidingWindowLimits{Limit: 5, Window: Duration{10 * time.Second}},
}

func parse(t *testing.T, s string) *Config {
	t.Helper()
	cfg, err := Parse(strings.NewReader(s), builtin)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func TestFromDefaults_EveryClientGetsBuiltins(t *testing.T) {
	cfg := FromDefaults(builtin)
	c, r := cfg.TokenBucket("anyone")
	if c != 5 || r != 0.5 {
		t.Fatalf("token bucket = (%v, %v), want (5, 0.5)", c, r)
	}
	l, w := cfg.SlidingWindow("anyone")
	if l != 5 || w != 10*time.Second {
		t.Fatalf("sliding window = (%v, %v), want (5, 10s)", l, w)
	}
}

func TestParse_ClientOverride(t *testing.T) {
	cfg := parse(t, `{"clients":{"vip":{
		"token_bucket":{"capacity":100,"refill_per_sec":20},
		"sliding_window":{"limit":50,"window":"1m"}}}}`)

	c, r := cfg.TokenBucket("vip")
	if c != 100 || r != 20 {
		t.Fatalf("vip token bucket = (%v, %v), want (100, 20)", c, r)
	}
	l, w := cfg.SlidingWindow("vip")
	if l != 50 || w != time.Minute {
		t.Fatalf("vip sliding window = (%v, %v), want (50, 1m)", l, w)
	}
}

func TestParse_UnknownClientFallsBackToDefaults(t *testing.T) {
	cfg := parse(t, `{"clients":{"vip":{"token_bucket":{"capacity":100,"refill_per_sec":20}}}}`)
	c, r := cfg.TokenBucket("stranger")
	if c != 5 || r != 0.5 {
		t.Fatalf("stranger token bucket = (%v, %v), want built-in (5, 0.5)", c, r)
	}
}

func TestParse_PartialOverrideInheritsOtherAlgorithm(t *testing.T) {
	// vip overrides only the token bucket; its sliding window must still be
	// the default, not zero.
	cfg := parse(t, `{"clients":{"vip":{"token_bucket":{"capacity":100,"refill_per_sec":20}}}}`)
	l, w := cfg.SlidingWindow("vip")
	if l != 5 || w != 10*time.Second {
		t.Fatalf("vip sliding window = (%v, %v), want inherited default (5, 10s)", l, w)
	}
}

func TestParse_FileDefaultBeatsBuiltin(t *testing.T) {
	cfg := parse(t, `{"default":{"token_bucket":{"capacity":9,"refill_per_sec":3}}}`)
	c, r := cfg.TokenBucket("anyone")
	if c != 9 || r != 3 {
		t.Fatalf("token bucket = (%v, %v), want file default (9, 3)", c, r)
	}
	// ...while the algorithm the file didn't mention keeps the built-in.
	l, _ := cfg.SlidingWindow("anyone")
	if l != 5 {
		t.Fatalf("sliding limit = %v, want built-in 5", l)
	}
}

func TestParse_EmptyObjectIsValid(t *testing.T) {
	cfg := parse(t, `{}`)
	if cfg.NumClients() != 0 {
		t.Fatalf("NumClients = %d, want 0", cfg.NumClients())
	}
}

func TestParse_Rejects(t *testing.T) {
	cases := map[string]struct{ body, wantErr string }{
		"zero capacity":        {`{"clients":{"a":{"token_bucket":{"capacity":0,"refill_per_sec":1}}}}`, `clients["a"]: token_bucket.capacity`},
		"negative refill":      {`{"clients":{"a":{"token_bucket":{"capacity":1,"refill_per_sec":-1}}}}`, "refill_per_sec must be > 0"},
		"zero limit":           {`{"clients":{"a":{"sliding_window":{"limit":0,"window":"1s"}}}}`, "limit must be > 0"},
		"zero window":          {`{"clients":{"a":{"sliding_window":{"limit":1,"window":"0s"}}}}`, "window must be > 0"},
		"unitless window":      {`{"clients":{"a":{"sliding_window":{"limit":1,"window":10}}}}`, "must be a string with a unit"},
		"bad window string":    {`{"clients":{"a":{"sliding_window":{"limit":1,"window":"soon"}}}}`, "invalid duration"},
		"typo'd field":         {`{"clients":{"a":{"token_bucket":{"capacity":1,"refil_per_sec":1}}}}`, "unknown field"},
		"typo'd algorithm":     {`{"clients":{"a":{"tokenbucket":{"capacity":1,"refill_per_sec":1}}}}`, "unknown field"},
		"empty client key":     {`{"clients":{"":{"token_bucket":{"capacity":1,"refill_per_sec":1}}}}`, "empty client key"},
		"invalid file default": {`{"default":{"token_bucket":{"capacity":-3,"refill_per_sec":1}}}`, "default: token_bucket.capacity"},
		"not json":             {`capacity = 5`, "parsing config"},
		"trailing data":        {`{} {}`, "unexpected data"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.body), builtin)
			if err == nil {
				t.Fatalf("expected an error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoad_ReadsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clients.json")
	body := `{"clients":{"vip":{"token_bucket":{"capacity":7,"refill_per_sec":1}}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, builtin)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c, _ := cfg.TokenBucket("vip"); c != 7 {
		t.Fatalf("vip capacity = %v, want 7", c)
	}
}

func TestLoad_ErrorNamesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(path, []byte(`{"clients":{"a":{"token_bucket":{"capacity":0,"refill_per_sec":1}}}}`), 0o600)
	_, err := Load(path, builtin)
	if err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Fatalf("error = %v, want it to mention bad.json", err)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json"), builtin); err == nil {
		t.Fatal("expected error for missing file")
	}
}

// The shipped example file must stay valid, or the README's instructions rot.
func TestExampleFileIsValid(t *testing.T) {
	cfg, err := Load("../clients.example.json", builtin)
	if err != nil {
		t.Fatalf("clients.example.json: %v", err)
	}
	if c, _ := cfg.TokenBucket("premium-app"); c != 100 {
		t.Fatalf("premium-app capacity = %v, want 100", c)
	}
	if l, w := cfg.SlidingWindow("partner-batch-job"); l != 1000 || w != time.Minute {
		t.Fatalf("partner-batch-job sliding = (%v, %v), want (1000, 1m)", l, w)
	}
}
