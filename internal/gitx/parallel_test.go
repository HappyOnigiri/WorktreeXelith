package gitx

import (
	"sync/atomic"
	"testing"
)

func TestParallelChecksWaitsForEveryIndex(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 32} {
		calls := make([]atomic.Int32, n)
		ParallelChecks(n, func(i int) { calls[i].Add(1) })
		for i := range calls {
			if got := calls[i].Load(); got != 1 {
				t.Fatalf("index %d ran %d times", i, got)
			}
		}
	}
}
