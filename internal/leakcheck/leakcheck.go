// Package leakcheck helps tests check that they do not leak goroutines.
package leakcheck

import (
	"time"

	"go.uber.org/goleak"
)

// pollInterval is how long CheckFn waits between two goroutine scans.
const pollInterval = 50 * time.Millisecond

// TB is the subset of testing.TB that CheckFn uses.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
}

// CheckFn records the goroutines that run now. It returns a function that
// fails t if goroutines which started after the call to CheckFn still run
// when timeout expires. Use it as:
//
//	defer leakcheck.CheckFn(t, 10*time.Second)()
func CheckFn(t TB, timeout time.Duration) func() {
	t.Helper()
	ignore := goleak.IgnoreCurrent()
	return func() {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for {
			err := goleak.Find(ignore)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("leaked goroutines after %s: %v", timeout, err)
				return
			}
			time.Sleep(pollInterval)
		}
	}
}
