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
