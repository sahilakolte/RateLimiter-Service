package slidingwindow

import (
	"sync"
	"time"
)

// Manager holds one Counter per client key. It's the thing the /check
// handler will eventually call into for the "sliding_window" algorithm.
// All counters currently share the same limit/window.
type Manager struct {
	mu       sync.Mutex
	counters map[string]*Counter
	limit    int
	window   time.Duration
}

func NewManager(limit int, window time.Duration) *Manager {
	return &Manager{
		counters: make(map[string]*Counter),
		limit:    limit,
		window:   window,
	}
}

// Allow checks and records a request for the given client key, creating a
// fresh counter the first time a key is seen.
func (m *Manager) Allow(clientKey string) bool {
	return m.counterFor(clientKey).Allow()
}

// Get returns the counter for a client key (for Remaining/ResetAt lookups),
// creating one if it doesn't exist yet.
//
// Returns the Limiter interface, not *Counter -- see tokenbucket.Manager.Get
// for why.
func (m *Manager) Get(clientKey string) Limiter {
	return m.counterFor(clientKey)
}

func (m *Manager) counterFor(clientKey string) *Counter {
	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.counters[clientKey]
	if !ok {
		c = NewCounter(m.limit, m.window)
		m.counters[clientKey] = c
	}
	return c
}
