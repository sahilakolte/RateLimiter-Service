// Package slidingwindow implements the sliding window counter rate-limiting
// algorithm.
//
// single-node, in-memory only, same as tokenbucket
// The goal today is just to get the counting/decay logic right.
package slidingwindow

import (
	"sync"
	"time"
)

// Counter is a sliding window counter for one client key.
//
// Model: time is divided into fixed windows of length `window`. We track
// how many requests landed in the current fixed window (currCount) and the
// previous one (prevCount). To estimate how many requests fall within the
// last `window` duration *ending now* (the actual sliding window), we take
// a weighted contribution from the previous window based on how much it
// overlaps with that sliding interval:
//
//	estimated = prevCount * overlapFraction + currCount
type Counter struct {
	mu sync.Mutex

	limit  int           // max requests allowed per window
	window time.Duration // window length

	currStart time.Time // start of the current fixed window
	currCount int       // requests counted in the current fixed window
	prevCount int       // requests counted in the previous fixed window
}

// NewCounter creates a sliding window counter allowing up to `limit`
// requests per `window` duration, starting empty.
//
// Example: NewCounter(5, 10*time.Second) => up to 5 requests in any
// trailing 10-second interval
func NewCounter(limit int, window time.Duration) *Counter {
	return &Counter{
		limit:     limit,
		window:    window,
		currStart: time.Now(),
	}
}

// Allow reports whether a single request is allowed right now, and
// records it if so.
func (c *Counter) Allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	c.advanceLocked(now)

	if c.weightedCountLocked(now)+1 > float64(c.limit)+epsilon {
		return false
	}
	c.currCount++
	return true
}

// Remaining returns a conservative (floored) estimate of how many more
// requests would currently be allowed. This is what the /check endpoint
// will report as "remaining" (Day 6).
func (c *Counter) Remaining() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	c.advanceLocked(now)

	remaining := float64(c.limit) - c.weightedCountLocked(now)
	if remaining < 0 {
		remaining = 0
	}
	// Floor, not round: we'd rather under-promise remaining capacity than
	// tell a client a slot is free when the weighted estimate hasn't
	// actually dropped enough to guarantee it.
	return int(remaining)
}

// ResetAt returns the estimated time at which the next request would be
// allowed, for the API's "reset_at" field. If a request is allowed right
// now, it returns the current time.
//
// This is an approximation: it assumes no further requests happen in the
// meantime (same convention tokenbucket.Bucket.ResetAt uses). Only the
// previous window's contribution decays continuously; currCount doesn't
// drop until the window itself rolls over.
func (c *Counter) ResetAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	c.advanceLocked(now)

	if c.weightedCountLocked(now)+1 <= float64(c.limit)+epsilon {
		return now
	}

	// Room available once prevCount's decaying contribution falls to
	// (limit - 1 - currCount). If currCount alone already meets/exceeds
	// the limit, or there's no previous-window count left to decay,
	// nothing frees up until the current window rolls over.
	headroom := float64(c.limit-1) - float64(c.currCount)
	if c.prevCount == 0 || headroom < 0 {
		return c.currStart.Add(c.window)
	}

	neededFrac := headroom / float64(c.prevCount)
	elapsed := c.window.Seconds() * (1 - neededFrac)
	return c.currStart.Add(time.Duration(elapsed * float64(time.Second)))
}

// epsilon absorbs floating-point rounding noise in the limit comparisons
// above (weightedCountLocked involves a division), so a request that
// should be exactly at the boundary isn't wrongly rejected.
const epsilon = 1e-9

// weightedCountLocked returns the estimated number of requests within the
// trailing `window` interval ending at now. Caller must hold the mutex and
// must have already called advanceLocked(now).
func (c *Counter) weightedCountLocked(now time.Time) float64 {
	elapsed := now.Sub(c.currStart).Seconds()
	frac := 1 - elapsed/c.window.Seconds()
	if frac < 0 {
		frac = 0
	}
	return float64(c.prevCount)*frac + float64(c.currCount)
}

// advanceLocked rolls currStart/currCount/prevCount forward if enough time
// has passed. Caller must hold the mutex.
func (c *Counter) advanceLocked(now time.Time) {
	elapsed := now.Sub(c.currStart)

	switch {
	case elapsed >= 2*c.window:
		// Idle for more than a full extra window: everything the
		// previous window knew about is irrelevant now.
		c.prevCount = 0
		c.currCount = 0
		c.currStart = now
	case elapsed >= c.window:
		// Exactly one window boundary crossed: what was "current"
		// becomes "previous", and we start counting fresh.
		c.prevCount = c.currCount
		c.currCount = 0
		c.currStart = c.currStart.Add(c.window)
	}
}
