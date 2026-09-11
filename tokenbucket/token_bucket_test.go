package tokenbucket

import (
	"sync"
	"testing"
	"time"
)

// --- Burst handling ---

func TestNewBucket_StartsFull(t *testing.T) {
	b := NewBucket(5, 1)
	if got := b.Remaining(); got != 5 {
		t.Fatalf("new bucket: got %v remaining, want 5 (should start full)", got)
	}
}

func TestAllow_BurstUpToCapacityThenRejects(t *testing.T) {
	b := NewBucket(5, 1)

	for i := 1; i <= 5; i++ {
		if !b.Allow() {
			t.Fatalf("request %d: expected allowed=true within capacity, got false", i)
		}
	}

	if b.Allow() {
		t.Fatal("request 6: expected allowed=false once bucket is empty, got true")
	}
}

func TestAllow_DoesNotConsumeATokenOnRejection(t *testing.T) {
	// A rejected request must not decrement tokens further — otherwise
	// remaining could go negative and mess up refill math.
	b := NewBucket(1, 1)

	if !b.Allow() {
		t.Fatal("first request should be allowed")
	}
	if b.Allow() {
		t.Fatal("second request should be rejected, bucket is empty")
	}
	// Use a tolerance, not exact equality: a few microseconds pass between
	// Allow() and Remaining(), so a hair of refill happens in between.
	// That's real behavior, not a bug — don't want an over-precise assertion
	// to fail on timing noise.
	if got := b.Remaining(); got < 0 || got > 0.001 {
		t.Fatalf("remaining after rejected request: got %v, want ~0 (not negative)", got)
	}
}

// --- Exact-limit edge cases ---

func TestAllow_ExactlyAtCapacity(t *testing.T) {
	// Capacity of exactly 1: single request should succeed, immediate
	// second should fail. This is the boundary case that's easy to get
	// off-by-one wrong (e.g. using > instead of >=).
	b := NewBucket(1, 0.1)

	if !b.Allow() {
		t.Fatal("expected the single available token to be allowed")
	}
	if b.Allow() {
		t.Fatal("expected request to be rejected immediately after the only token was used")
	}
}

func TestAllowN_ExactlyEqualToRemaining(t *testing.T) {
	b := NewBucket(5, 0)

	// Consuming exactly all 5 remaining tokens in one call must succeed
	// (boundary: tokens >= n, not tokens > n).
	if !b.AllowN(5) {
		t.Fatal("AllowN(5) with exactly 5 available should be allowed")
	}
	if got := b.Remaining(); got != 0 {
		t.Fatalf("remaining after consuming exactly all tokens: got %v, want 0", got)
	}
}

func TestAllowN_RejectsWhenOneTokenShort(t *testing.T) {
	b := NewBucket(5, 0)

	if b.AllowN(6) {
		t.Fatal("AllowN(6) with only 5 available should be rejected")
	}
	if got := b.Remaining(); got != 5 {
		t.Fatalf("rejected AllowN must not consume partial tokens: got %v remaining, want 5", got)
	}
}

// --- Refill timing ---

func TestRefill_AddsTokensProportionalToElapsedTime(t *testing.T) {
	b := NewBucket(5, 1) // 1 token/sec
	b.tokens = 0
	b.lastRefill = time.Now().Add(-3 * time.Second) // simulate 3s elapsed

	got := b.Remaining()
	if got < 2.9 || got > 3.1 {
		t.Fatalf("after 3s at 1 token/sec: got %v tokens, want ~3", got)
	}
}

func TestRefill_CapsAtCapacityEvenAfterLongIdle(t *testing.T) {
	b := NewBucket(5, 1)
	b.tokens = 0
	b.lastRefill = time.Now().Add(-1 * time.Hour) // way more than enough to overfill

	if got := b.Remaining(); got != 5 {
		t.Fatalf("refill must cap at capacity: got %v tokens, want 5", got)
	}
}

func TestRefill_ZeroElapsedTimeIsANoOp(t *testing.T) {
	b := NewBucket(5, 1)
	b.tokens = 2
	before := b.tokens
	b.lastRefill = time.Now() // effectively no time has passed

	// Same tolerance reasoning as above: the clock keeps ticking between
	// setting lastRefill and calling Remaining(), so "zero" elapsed in
	// intent is a few microseconds in practice.
	got := b.Remaining()
	diff := got - before
	if diff < 0 || diff > 0.001 {
		t.Fatalf("near-zero elapsed time should not meaningfully change token count: got %v, want ~%v", got, before)
	}
}

func TestRefill_ThenConsumeReflectsRefilledAmount(t *testing.T) {
	b := NewBucket(5, 2) // 2 tokens/sec
	b.tokens = 0
	b.lastRefill = time.Now().Add(-1 * time.Second) // ~2 tokens owed

	if !b.Allow() {
		t.Fatal("expected a token to be available after refill")
	}
	got := b.Remaining()
	if got < 0.9 || got > 1.1 {
		t.Fatalf("after refilling ~2 and consuming 1: got %v remaining, want ~1", got)
	}
}

// --- ResetAt ---

func TestResetAt_ReturnsNowWhenTokenAvailable(t *testing.T) {
	b := NewBucket(5, 1)
	before := time.Now()
	resetAt := b.ResetAt()

	if resetAt.Before(before) || resetAt.After(time.Now()) {
		t.Fatalf("ResetAt with tokens available should be ~now, got %v", resetAt)
	}
}

func TestResetAt_WhenEmptyReflectsRefillRate(t *testing.T) {
	b := NewBucket(5, 1) // 1 token/sec
	b.tokens = 0
	b.lastRefill = time.Now()

	resetAt := b.ResetAt()
	wantDelay := 1 * time.Second // needs 1 full token, 1 token/sec
	gotDelay := resetAt.Sub(time.Now())

	if gotDelay < wantDelay-100*time.Millisecond || gotDelay > wantDelay+100*time.Millisecond {
		t.Fatalf("ResetAt delay: got %v, want ~%v", gotDelay, wantDelay)
	}
}

// --- Concurrency safety ---
// This doesn't prove distributed correctness but it
// does confirm a single bucket can't be over-allowed by concurrent callers
// within one process. Run with `go test -race` to catch data races.

func TestAllow_ConcurrentRequestsNeverExceedCapacity(t *testing.T) {
	b := NewBucket(100, 0) // no refill, so total allowed must be exactly 100

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0

	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Allow() {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if allowedCount != 100 {
		t.Fatalf("with capacity 100 and 1000 concurrent requests: got %d allowed, want exactly 100", allowedCount)
	}
}

// --- Manager: per-client isolation ---

func TestManager_IsolatesBucketsPerClientKey(t *testing.T) {
	m := NewManager(2, 0)

	if !m.Allow("client-a") || !m.Allow("client-a") {
		t.Fatal("client-a should get its full capacity of 2")
	}
	if m.Allow("client-a") {
		t.Fatal("client-a should be rejected on its 3rd request")
	}

	// client-b must be unaffected by client-a's usage.
	if !m.Allow("client-b") {
		t.Fatal("client-b should have its own independent bucket")
	}
}

func TestManager_ReusesBucketAcrossCalls(t *testing.T) {
	m := NewManager(3, 0)

	first := m.Get("client-a")
	m.Allow("client-a")
	second := m.Get("client-a")

	if first != second {
		t.Fatal("expected the same bucket instance to be reused for the same client key")
	}
	if got := second.Remaining(); got != 2 {
		t.Fatalf("shared bucket should reflect prior consumption: got %v remaining, want 2", got)
	}
}