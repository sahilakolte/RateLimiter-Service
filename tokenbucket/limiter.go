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

var (
	_ Limiter       = (*Bucket)(nil)
	_ BucketManager = (*Manager)(nil)
)
