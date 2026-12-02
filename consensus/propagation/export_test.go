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

// setRetryWindow sets the most catch-up parts asked of one peer per entry until the test ends.
func setRetryWindow(t testing.TB, n int) {
	t.Helper()
	old := retryWindow
	retryWindow = n
	t.Cleanup(func() { retryWindow = old })
}

// setRetryClaimants sets the most peers holding requests at one catch-up entry until the
// test ends.
func setRetryClaimants(t testing.TB, n int) {
	t.Helper()
	old := retryClaimants
	retryClaimants = n
	t.Cleanup(func() { retryClaimants = old })
}
