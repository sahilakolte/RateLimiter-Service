package slidingwindow

import "time"

// Limiter is the shape both *Counter (in-memory) and *RedisCounter (Day 8+)
// satisfy. See tokenbucket.Limiter for why this exists: it's what lets
// server.go depend on an interface instead of the concrete in-memory type,
// so swapping in the Redis backend doesn't touch server.go at all.
type Limiter interface {
	Allow() bool
	Remaining() int
	ResetAt() time.Time
}

// CounterManager is the shape both *Manager (in-memory) and *RedisManager
// satisfy: look up (or lazily create) the limiter for a client key.
type CounterManager interface {
	Get(clientKey string) Limiter
}

// LimitsResolver returns the request limit and window to use for a client
// key. Managers call it whenever they build a handle for a key, so
// different clients can have different limits. It must be safe for
// concurrent use and cheap -- it runs on every /check.
type LimitsResolver func(clientKey string) (limit int, window time.Duration)

// constantLimits is the resolver behind NewManager/NewRedisManager: every
// client key gets the same limits.
func constantLimits(limit int, window time.Duration) LimitsResolver {
	return func(string) (int, time.Duration) { return limit, window }
}

var (
	_ Limiter        = (*Counter)(nil)
	_ CounterManager = (*Manager)(nil)
)
