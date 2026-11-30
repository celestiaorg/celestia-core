package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The time allowed to reach a height must depend on the number of blocks the
// network has to produce, not on the absolute height. Otherwise a stalled node
// in a testnet with a large initial height is reported only after hours.
func TestWaitingTime(t *testing.T) {
	testCases := []struct {
		name          string
		nodes         int
		height        int64
		initialHeight int64
		want          time.Duration
	}{
		{"from genesis", 4, 31, 1, 144 * time.Second},
		{"large initial height", 4, 1055, 1000, 244 * time.Second},
		{"height below initial height", 4, 0, 1000, 20 * time.Second},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, waitingTime(tc.nodes, tc.height, tc.initialHeight))
		})
	}
	require.Equal(t, waitingTime(7, 50, 1), waitingTime(7, 1049, 1000))
}
