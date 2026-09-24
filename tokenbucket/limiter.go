package tokenbucket

import "time"

// Limiter is the shape both *Bucket (in-memory) and *RedisBucket (Day 8+)
// satisfy. Introduced now, alongside the Redis backend, so server.go can
// depend on this instead of the concrete in-memory *Bucket type -- that's
// what lets main.go swap in Redis without server.go or server_test.go
// changing at all.
type Limiter interface {
	Allow() bool
	Remaining() float64
	ResetAt() time.Time
}

// BucketManager is the shape both *Manager (in-memory) and *RedisManager
// satisfy: look up (or lazily create) the limiter for a client key.
type BucketManager interface {
	Get(clientKey string) Limiter
}

// LimitsResolver returns the capacity and refill rate (tokens/sec) to use for
// a client key. Managers call it whenever they build a handle for a key, so
// different clients can have different limits. It must be safe for
// concurrent use and cheap -- it runs on every /check.
type LimitsResolver func(clientKey string) (capacity, refillPerSec float64)

// constantLimits is the resolver behind NewManager/NewRedisManager: every
// client key gets the same limits.
func constantLimits(capacity, refillPerSec float64) LimitsResolver {
	return func(string) (float64, float64) { return capacity, refillPerSec }
}

var (
	_ Limiter       = (*Bucket)(nil)
	_ BucketManager = (*Manager)(nil)
)
