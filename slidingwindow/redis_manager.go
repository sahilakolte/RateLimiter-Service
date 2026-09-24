package slidingwindow

import (
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisManager is the Redis-backed counterpart to Manager. See
// tokenbucket.RedisManager for the reasoning -- Redis is the shared map
// now, so there's no local bookkeeping to do here beyond holding the
// client and the limits resolver.
type RedisManager struct {
	client *redis.Client
	limits LimitsResolver
}

// NewRedisManager gives every client key the same limit/window.
func NewRedisManager(client *redis.Client, limit int, window time.Duration) *RedisManager {
	return NewRedisManagerWithLimits(client, constantLimits(limit, window))
}

// NewRedisManagerWithLimits resolves limit/window per client key.
// See tokenbucket.NewRedisManagerWithLimits: limits are resolved on every
// Get and passed into allow.lua on every call, so config changes apply on
// the next request. One sliding-window-specific caveat: changing a
// client's *window* mid-flight makes the stored curr_start/prev_count
// (measured against the old window) briefly inconsistent with the new one,
// which can slightly mis-weight that client's count for up to ~2 windows.
// Changing the limit alone has no such effect.
func NewRedisManagerWithLimits(client *redis.Client, limits LimitsResolver) *RedisManager {
	return &RedisManager{client: client, limits: limits}
}

// Get returns a handle to clientKey's counter in Redis.
func (m *RedisManager) Get(clientKey string) Limiter {
	limit, window := m.limits(clientKey)
	return newRedisCounter(m.client, clientKey, limit, window)
}

var _ CounterManager = (*RedisManager)(nil)
