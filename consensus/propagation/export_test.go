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

// setRetryClaimants sets the most peers holding requests at one catch-up entry until the
// test ends.
func setRetryClaimants(t testing.TB, n int) {
	t.Helper()
	setTunable(t, &tunables.retryClaimants, int64(n))
}

// setRetryWindow sets the bounds of the catch-up parts asked of one peer per entry until
// the test ends.
func setRetryWindow(t testing.TB, lo, hi int) {
	t.Helper()
	setTunable(t, &tunables.retryWindowMin, int64(lo))
	setTunable(t, &tunables.retryWindowMax, int64(hi))
}
