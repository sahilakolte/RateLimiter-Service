package tokenbucket

import "github.com/redis/go-redis/v9"

// RedisManager is the Redis-backed counterpart to Manager. Same job --
// hand back the right limiter for a client key -- but it doesn't need to
// track buckets in a local map the way Manager does, because Redis *is*
// the shared map now. There's nothing to lazily create in Go; newRedisBucket
// just builds a handle (client + key), and the Redis-side state is created
// lazily on first Allow()/Remaining()/ResetAt() call instead (see
// RedisBucket.load).
type RedisManager struct {
	client     *redis.Client
	capacity   float64
	refillRate float64
}

// NewRedisManager builds a manager backed by an already-connected Redis
// client. capacity/refillRate apply to every client key, same as Manager --
// per-client limits are Day 13.
func NewRedisManager(client *redis.Client, capacity, refillRatePerSecond float64) *RedisManager {
	return &RedisManager{
		client:     client,
		capacity:   capacity,
		refillRate: refillRatePerSecond,
	}
}

// Get returns a handle to clientKey's bucket in Redis.
func (m *RedisManager) Get(clientKey string) Limiter {
	return newRedisBucket(m.client, clientKey, m.capacity, m.refillRate)
}

var _ BucketManager = (*RedisManager)(nil)
