package tokenbucket

import "sync"

// Manager holds one Bucket per client key. It's the thing the /check
// handler will eventually call into. Each bucket's capacity/refill rate
// comes from the manager's LimitsResolver, looked up when the bucket is
// first created for a key.
type Manager struct {
	mu      sync.Mutex
	buckets map[string]*Bucket
	limits  LimitsResolver
}

// NewManager gives every client key the same limits.
func NewManager(capacity, refillRatePerSecond float64) *Manager {
	return NewManagerWithLimits(constantLimits(capacity, refillRatePerSecond))
}

// NewManagerWithLimits resolves limits per client key. Note the
// limits are fixed for a key's lifetime in this in-memory manager: a bucket
// is built once, on first use, and keeps the limits it was built with.
func NewManagerWithLimits(limits LimitsResolver) *Manager {
	return &Manager{
		buckets: make(map[string]*Bucket),
		limits:  limits,
	}
}

// Allow checks and consumes a token for the given client key, creating
// a fresh full bucket the first time a key is seen.
func (m *Manager) Allow(clientKey string) bool {
	return m.bucketFor(clientKey).Allow()
}

// Get returns the bucket for a client key (for Remaining/ResetAt lookups),
// creating one if it doesn't exist yet.
//
// Returns the Limiter interface, not *Bucket -- callers (server.go) should
// depend on the interface so RedisManager.Get can stand in for this without
// server.go knowing or caring which backend it's talking to.
func (m *Manager) Get(clientKey string) Limiter {
	return m.bucketFor(clientKey)
}

func (m *Manager) bucketFor(clientKey string) *Bucket {
	m.mu.Lock()
	defer m.mu.Unlock()

	b, ok := m.buckets[clientKey]
	if !ok {
		capacity, refillPerSec := m.limits(clientKey)
		b = NewBucket(capacity, refillPerSec)
		m.buckets[clientKey] = b
	}
	return b
}
