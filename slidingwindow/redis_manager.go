package slidingwindow

import (
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisManager is the Redis-backed counterpart to Manager. See
// tokenbucket.RedisManager for the reasoning -- Redis is the shared map
// now, so there's no local bookkeeping to do here beyond holding the
// client and the shared limit/window.
type RedisManager struct {
	client *redis.Client
	limit  int
	window time.Duration
}

func NewRedisManager(client *redis.Client, limit int, window time.Duration) *RedisManager {
	return &RedisManager{client: client, limit: limit, window: window}
}

// Get returns a handle to clientKey's counter in Redis.
func (m *RedisManager) Get(clientKey string) Limiter {
	return newRedisCounter(m.client, clientKey, m.limit, m.window)
}

var _ CounterManager = (*RedisManager)(nil)
