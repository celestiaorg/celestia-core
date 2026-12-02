package propagation

import (
	"testing"
	"time"
)

// setCatchupTimeout sets the catch-up request timeout until the test ends.
func setCatchupTimeout(t testing.TB, d time.Duration) {
	t.Helper()
	old := catchupTimeout
	catchupTimeout = d
	t.Cleanup(func() { catchupTimeout = old })
}

// setRetryClaimants sets the most peers holding requests at one catch-up entry until the
// test ends.
func setRetryClaimants(t testing.TB, n int) {
	t.Helper()
	old := retryClaimants
	retryClaimants = n
	t.Cleanup(func() { retryClaimants = old })
}

// setRetryWindow sets the bounds of the catch-up parts asked of one peer per entry until
// the test ends.
func setRetryWindow(t testing.TB, lo, hi int) {
	t.Helper()
	oldMin, oldMax := retryWindowMin, retryWindowMax
	retryWindowMin, retryWindowMax = lo, hi
	t.Cleanup(func() { retryWindowMin, retryWindowMax = oldMin, oldMax })
}
