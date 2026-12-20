package leakcheck_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/internal/leakcheck"
)

type recordingTB struct {
	errors []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestCheckPassesWithoutLeak(t *testing.T) {
	tb := &recordingTB{}
	check := leakcheck.CheckFn(tb, time.Second)
	done := make(chan struct{})
	go func() { close(done) }()
	<-done
	check()
	require.Empty(t, tb.errors)
}

func TestCheckWaitsForGoroutinesToExit(t *testing.T) {
	tb := &recordingTB{}
	check := leakcheck.CheckFn(tb, 5*time.Second)
	go func() { time.Sleep(300 * time.Millisecond) }()
	check()
	require.Empty(t, tb.errors)
}

func TestCheckReportsLeak(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)

	tb := &recordingTB{}
	check := leakcheck.CheckFn(tb, 200*time.Millisecond)
	go func() { <-stop }()
	check()
	require.Len(t, tb.errors, 1)
	require.Contains(t, tb.errors[0], "leaked goroutines")
}

func TestCheckIgnoresGoroutinesStartedBefore(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	go func() { <-stop }()

	tb := &recordingTB{}
	check := leakcheck.CheckFn(tb, 200*time.Millisecond)
	check()
	require.Empty(t, tb.errors)
}
