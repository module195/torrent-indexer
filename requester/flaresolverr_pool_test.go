package requester

import (
	"math"
	"testing"
)

// A typo in FLARESOLVERR_POOL_SIZE used to panic the process at start.
func TestNewFlareSolverrCapsThePool(t *testing.T) {
	for size, want := range map[int]int{math.MaxInt: maxFlareSolverrPool, -1: 5, 0: 5, 7: 7} {
		if got := cap(NewFlareSolverr("", 1000, size).sessionPool); got != want {
			t.Errorf("pool size %d: got %d, want %d", size, got, want)
		}
	}
}
