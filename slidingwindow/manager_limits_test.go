package slidingwindow

import (
	"testing"
	"time"
)

// two client keys through one manager get independent limits.
func TestManagerWithLimits_PerClientLimit(t *testing.T) {
	m := NewManagerWithLimits(func(key string) (int, time.Duration) {
		if key == "vip" {
			return 4, time.Hour
		}
		return 1, time.Hour
	})

	count := func(key string) int {
		n := 0
		for i := 0; i < 10; i++ {
			if m.Get(key).Allow() {
				n++
			}
		}
		return n
	}

	if got := count("vip"); got != 4 {
		t.Fatalf("vip allowed %d, want 4", got)
	}
	if got := count("regular"); got != 1 {
		t.Fatalf("regular allowed %d, want 1", got)
	}
}
