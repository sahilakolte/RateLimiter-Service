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
	client *redis.Client
	limits LimitsResolver
}

// NewRedisManager builds a manager backed by an already-connected Redis
// client. capacity/refillRate apply to every client key.
func NewRedisManager(client *redis.Client, capacity, refillRatePerSecond float64) *RedisManager {
	return NewRedisManagerWithLimits(client, constantLimits(capacity, refillRatePerSecond))
}

// NewRedisManagerWithLimits resolves capacity/refill per client key.
//
// Limits are resolved on every Get, not stored in Redis alongside the
// bucket, and passed into allow.lua as arguments on every call -- so a
// changed limit takes effect on the very next request, with no migration
// of existing bucket state. Two consequences worth knowing: lowering a
// client's capacity clamps its stored tokens down on the next refill (the
// script caps at capacity), and instances running different config would
// enforce different limits for the same key, so all instances should be
// deployed with the same config file.
func NewRedisManagerWithLimits(client *redis.Client, limits LimitsResolver) *RedisManager {
	return &RedisManager{client: client, limits: limits}
}

// Get returns a handle to clientKey's bucket in Redis.
func (m *RedisManager) Get(clientKey string) Limiter {
	capacity, refillRate := m.limits(clientKey)
	return newRedisBucket(m.client, clientKey, capacity, refillRate)
}

var _ BucketManager = (*RedisManager)(nil)
