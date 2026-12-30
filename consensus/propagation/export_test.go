package propagation

import (
	"sync/atomic"
	"testing"
	"time"
)

// setTunable sets v to n until the test ends.
func setTunable(t testing.TB, v *atomic.Int64, n int64) {
	t.Helper()
	old := v.Swap(n)
	t.Cleanup(func() { v.Store(old) })
}

// setCatchupTimeout sets the catch-up request timeout until the test ends.
func setCatchupTimeout(t testing.TB, d time.Duration) {
	t.Helper()
	setTunable(t, &tunables.catchupTimeout, int64(d))
}
