package tokenbucket

import "testing"

// two client keys through one manager get independent limits.
func TestManagerWithLimits_PerClientCapacity(t *testing.T) {
	m := NewManagerWithLimits(func(key string) (float64, float64) {
		if key == "vip" {
			return 4, 0
		}
		return 1, 0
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
