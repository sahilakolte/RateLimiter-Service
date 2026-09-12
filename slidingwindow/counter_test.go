package slidingwindow

import (
	"sync"
	"testing"
	"time"
)

// --- Burst handling within a single window ---

func TestNewCounter_StartsEmpty(t *testing.T) {
	c := NewCounter(5, 10*time.Second)
	if got := c.Remaining(); got != 5 {
		t.Fatalf("new counter: got %v remaining, want 5 (should start empty)", got)
	}
}

func TestAllow_UpToLimitThenRejects(t *testing.T) {
	c := NewCounter(5, 10*time.Second)

	for i := 1; i <= 5; i++ {
		if !c.Allow() {
			t.Fatalf("request %d: expected allowed=true within limit, got false", i)
		}
	}

	if c.Allow() {
		t.Fatal("request 6: expected allowed=false once limit is reached, got true")
	}
}

func TestAllow_DoesNotConsumeOnRejection(t *testing.T) {
	// A rejected request must not increment currCount -- otherwise
	// remaining could go negative and mess up the weighted estimate.
	c := NewCounter(1, 10*time.Second)

	if !c.Allow() {
		t.Fatal("first request should be allowed")
	}
	if c.Allow() {
		t.Fatal("second request should be rejected, limit is 1")
	}
	if got := c.Remaining(); got != 0 {
		t.Fatalf("remaining after rejected request: got %v, want 0 (not negative)", got)
	}
}

// --- Exact-limit edge cases ---

func TestAllow_ExactlyAtLimit(t *testing.T) {
	// Limit of exactly 1: single request should succeed, immediate second
	// should fail. Boundary case that's easy to get off-by-one wrong
	// (e.g. using > instead of >=).
	c := NewCounter(1, 10*time.Second)

	if !c.Allow() {
		t.Fatal("expected the single available slot to be allowed")
	}
	if c.Allow() {
		t.Fatal("expected request to be rejected immediately after the only slot was used")
	}
}

func TestRemaining_ExactlyZeroAtLimit(t *testing.T) {
	c := NewCounter(5, 10*time.Second)
	for i := 0; i < 5; i++ {
		c.Allow()
	}
	if got := c.Remaining(); got != 0 {
		t.Fatalf("remaining exactly at limit: got %v, want 0", got)
	}
}

// --- Sliding behavior (the whole point of this algorithm) ---

func TestSlidingWindow_PreviousWindowDecaysLinearly(t *testing.T) {
	// Fill the limit in the "previous" window, then check that as we move
	// through the current window, the weighted estimate (and therefore
	// how much new traffic is allowed) decreases proportionally to how
	// much of the previous window has slid out of view -- not a hard cliff
	// at the window boundary like a naive fixed-window counter would have.
	c := NewCounter(10, 10*time.Second)
	c.prevCount = 10
	c.currCount = 0
	c.currStart = time.Now() // just crossed into the new window

	// Right at the start of the new window, the full previous count
	// still counts (frac ~= 1): almost nothing new should be allowed.
	if got := c.Remaining(); got < 0 || got > 1 {
		t.Fatalf("remaining right after window rollover: got %v, want ~0", got)
	}

	// Halfway through the window, only half of the previous window's
	// count should still weigh in, freeing up roughly half the limit.
	c.currStart = time.Now().Add(-5 * time.Second)
	if got := c.Remaining(); got < 4 || got > 6 {
		t.Fatalf("remaining halfway through window: got %v, want ~5", got)
	}

	// Just before the *next* rollover, almost none of the previous
	// window's count should still weigh in.
	c.currStart = time.Now().Add(-9999 * time.Millisecond)
	if got := c.Remaining(); got < 9 {
		t.Fatalf("remaining just before rollover: got %v, want ~10", got)
	}
}

func TestSlidingWindow_NoDoubleBurstAcrossBoundary(t *testing.T) {
	// The classic fixed-window bug: fill the limit right at the end of
	// one window, then fill it again right at the start of the next, and
	// a naive counter lets through ~2x the limit in a short span. The
	// sliding estimate should prevent that.
	c := NewCounter(10, 10*time.Second)

	// Simulate 10 requests landing at the very end of the "previous" window.
	c.prevCount = 10
	c.currCount = 0
	// 1ms into the new window -- almost all of prevCount still applies.
	c.currStart = time.Now().Add(-1 * time.Millisecond)

	allowed := 0
	for i := 0; i < 10; i++ {
		if c.Allow() {
			allowed++
		}
	}

	if allowed > 1 {
		t.Fatalf("requests allowed just after a full previous window: got %d, want <=1 (sliding estimate should block a second burst)", allowed)
	}
}

func TestSlidingWindow_EmptyPreviousWindowAllowsFullLimitImmediately(t *testing.T) {
	// If the previous window had no traffic, a fresh current window
	// should allow the full limit right away -- there's nothing to decay.
	c := NewCounter(5, 10*time.Second)
	c.prevCount = 0
	c.currStart = time.Now()

	for i := 1; i <= 5; i++ {
		if !c.Allow() {
			t.Fatalf("request %d: expected allowed with empty previous window, got false", i)
		}
	}
}

// --- Window rollover mechanics ---

func TestAdvance_OneWindowElapsed_ShiftsCurrentToPrevious(t *testing.T) {
	c := NewCounter(5, 10*time.Second)
	c.currCount = 3
	c.currStart = time.Now().Add(-11 * time.Second) // just over one window ago

	c.Remaining() // triggers advanceLocked internally

	if c.prevCount != 3 {
		t.Fatalf("after one window elapsed: prevCount = %d, want 3 (old currCount)", c.prevCount)
	}
	if c.currCount != 0 {
		t.Fatalf("after one window elapsed: currCount = %d, want 0 (fresh window)", c.currCount)
	}
}

func TestAdvance_TwoWindowsElapsed_ClearsEverything(t *testing.T) {
	c := NewCounter(5, 10*time.Second)
	c.currCount = 3
	c.prevCount = 4
	c.currStart = time.Now().Add(-25 * time.Second) // more than two windows ago

	c.Remaining()

	if c.prevCount != 0 || c.currCount != 0 {
		t.Fatalf("after two+ windows idle: got prevCount=%d currCount=%d, want 0/0", c.prevCount, c.currCount)
	}
}

// --- ResetAt ---

func TestResetAt_ReturnsNowWhenSlotAvailable(t *testing.T) {
	c := NewCounter(5, 10*time.Second)
	before := time.Now()
	resetAt := c.ResetAt()

	if resetAt.Before(before) || resetAt.After(time.Now()) {
		t.Fatalf("ResetAt with a slot available should be ~now, got %v", resetAt)
	}
}

func TestResetAt_WhenCurrCountAloneAtLimit_WaitsForWindowRollover(t *testing.T) {
	// If currCount already meets the limit on its own, nothing decays
	// until the window itself rolls over, regardless of prevCount.
	c := NewCounter(5, 10*time.Second)
	c.currCount = 5
	c.currStart = time.Now()

	resetAt := c.ResetAt()
	wantAt := c.currStart.Add(c.window)

	if diff := resetAt.Sub(wantAt); diff < -50*time.Millisecond || diff > 50*time.Millisecond {
		t.Fatalf("ResetAt: got %v, want ~%v (window rollover)", resetAt, wantAt)
	}
}

func TestResetAt_WithDecayingPrevCount_IsBeforeWindowRollover(t *testing.T) {
	// If it's prevCount's decaying contribution that's over the limit
	// (not currCount alone), the reset time should land partway through
	// the current window, not at the very end of it.
	c := NewCounter(5, 10*time.Second)
	c.prevCount = 5
	c.currCount = 0
	c.currStart = time.Now()

	resetAt := c.ResetAt()
	windowEnd := c.currStart.Add(c.window)

	if !resetAt.Before(windowEnd) {
		t.Fatalf("ResetAt should land before the window fully rolls over: got %v, window ends %v", resetAt, windowEnd)
	}
	if resetAt.Before(c.currStart) {
		t.Fatalf("ResetAt should not be before the current window even started: got %v", resetAt)
	}
}

// --- Concurrency safety ---
// Same caveat as tokenbucket's version: this doesn't prove distributed
// correctness, just that one process can't over-allow a single counter.
// Run with `go test -race` to catch data races.

func TestAllow_ConcurrentRequestsNeverExceedLimit(t *testing.T) {
	c := NewCounter(100, 10*time.Second)

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0

	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.Allow() {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if allowedCount != 100 {
		t.Fatalf("with limit 100 and 1000 concurrent requests: got %d allowed, want exactly 100", allowedCount)
	}
}

// --- Manager: per-client isolation ---

func TestManager_IsolatesCountersPerClientKey(t *testing.T) {
	m := NewManager(2, 10*time.Second)

	if !m.Allow("client-a") || !m.Allow("client-a") {
		t.Fatal("client-a should get its full limit of 2")
	}
	if m.Allow("client-a") {
		t.Fatal("client-a should be rejected on its 3rd request")
	}

	// client-b must be unaffected by client-a's usage.
	if !m.Allow("client-b") {
		t.Fatal("client-b should have its own independent counter")
	}
}

func TestManager_ReusesCounterAcrossCalls(t *testing.T) {
	m := NewManager(3, 10*time.Second)

	first := m.Get("client-a")
	m.Allow("client-a")
	second := m.Get("client-a")

	if first != second {
		t.Fatal("expected the same counter instance to be reused for the same client key")
	}
	if got := second.Remaining(); got != 2 {
		t.Fatalf("shared counter should reflect prior consumption: got %v remaining, want 2", got)
	}
}
