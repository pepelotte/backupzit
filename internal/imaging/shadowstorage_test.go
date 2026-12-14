package imaging

import "testing"

func TestShadowPlan(t *testing.T) {
	const gb = uint64(1) << 30
	for name, tc := range map[string]struct {
		capacity, free, used, max uint64
		target                    uint64
		raise, warn               bool
	}{
		// The technician PC: 464 GB, limit 2 % (9.28 GB), plenty free.
		"too small":      {464 * gb, 300 * gb, 0, 928 * gb / 100, 464 * gb / 100 * 15, true, false},
		"already 10 %":   {100 * gb, 50 * gb, 0, 10 * gb, 0, false, false},
		"unbounded":      {100 * gb, 50 * gb, 0, shadowUnbounded, 0, false, false},
		"little free":    {100 * gb, 12 * gb, 0, 2 * gb, 7 * gb, true, true},
		"volume full":    {100 * gb, 3 * gb, 1 * gb, 2 * gb, 0, false, true},
		"no volume info": {0, 0, 0, 0, 0, false, false},
	} {
		target, raise, warning := shadowPlan(tc.capacity, tc.free, tc.used, tc.max)
		if raise != tc.raise || (raise && target != tc.target) || (warning != "") != tc.warn {
			t.Errorf("%s: target %d raise %v warning %q", name, target, raise, warning)
		}
	}
}
