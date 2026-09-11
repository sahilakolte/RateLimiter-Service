// Package tokenbucket implements the token bucket rate-limiting algorithm.
//
// single-node, in-memory only. No Redis, no distributed correctness yet
// The goal for now is just to get the refill/consume logic right, since everything else builds on
// this.
package tokenbucket

import (
	"sync"
	"time"
)

// Bucket is a single token bucket for one client key.
//
// Model: the bucket holds up to `capacity` tokens. It refills continuously
// at `refillRate` tokens/sec. Each allowed request consumes one token.
// If there aren't enough tokens, the request is rejected — no blocking,
// no queuing, just allow/deny
type Bucket struct {
	mu sync.Mutex

	capacity   float64 // max tokens the bucket can hold (= max burst size)
	tokens     float64 // tokens currently available
	refillRate float64 // tokens added per second
	lastRefill time.Time
}

// NewBucket creates a bucket that starts full (capacity tokens available),
// refilling at refillRate tokens/sec, up to capacity.
//
// Example: NewBucket(5, 0.5) => burst of 5 allowed immediately, then
// steady-state of 1 request every 2 seconds
func NewBucket(capacity, refillRatePerSecond float64) *Bucket {
	return &Bucket{
		capacity:   capacity,
		tokens:     capacity,
		refillRate: refillRatePerSecond,
		lastRefill: time.Now(),
	}
}

// Allow attempts to consume 1 token. Returns true if the request is
// allowed, false if the bucket is empty.
func (b *Bucket) Allow() bool {
	return b.AllowN(1)
}

// AllowN attempts to consume n tokens atomically (all-or-nothing). Useful
// later for "this request costs 3 units" style limiting; Day 3 only needs
// n=1, but this costs nothing extra to support now.
func (b *Bucket) AllowN(n float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.refillLocked()

	if b.tokens >= n {
		b.tokens -= n
		return true
	}
	return false
}

// Remaining returns the current token count, after applying any refill
// owed since the last check. This is what the /check endpoint will
// report as "remaining" (Day 6).
func (b *Bucket) Remaining() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	return b.tokens
}

// ResetAt returns the time at which the bucket will next have at least
// 1 full token available, for the API's "reset_at" field. If a token is
// already available, it returns the current time.
func (b *Bucket) ResetAt() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()

	if b.tokens >= 1 {
		return time.Now()
	}
	deficit := 1 - b.tokens
	secondsUntilToken := deficit / b.refillRate
	return time.Now().Add(time.Duration(secondsUntilToken * float64(time.Second)))
}

// refillLocked adds tokens owed since lastRefill, capped at capacity.
// Caller must hold the mutex.
func (b *Bucket) refillLocked() {
	now := time.Now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed <= 0 {
		return
	}

	b.tokens += elapsed * b.refillRate
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
	b.lastRefill = now
}