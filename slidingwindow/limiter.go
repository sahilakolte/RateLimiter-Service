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

var (
	_ Limiter        = (*Counter)(nil)
	_ CounterManager = (*Manager)(nil)
)
