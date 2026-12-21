package kv

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntInSlice(t *testing.T) {
	assert.True(t, intInSlice(1, []int{1, 2, 3}))
	assert.False(t, intInSlice(4, []int{1, 2, 3}))
	assert.True(t, intInSlice(0, []int{0}))
	assert.False(t, intInSlice(0, []int{}))
}

// TestParseEventSeqFromEventKey pins the orderedcode key format that
// ParseEventSeqFromEventKey reads: (compositeKey, eventValue, height,
// function type, eventSeq).
func TestParseEventSeqFromEventKey(t *testing.T) {
	const prefix = "7472616e736665722e73656e646572" + "0001" + // "transfer.sender"
		"616c696365" + "0001" + // "alice"
		"8a" + // height 10
		"656e645f626c6f636b5f6576656e74" + "0001" // "end_block_event"

	tests := []struct {
		name    string
		key     string
		wantSeq int64
		wantErr bool
	}{
		{name: "eventSeq 3", key: prefix + "83", wantSeq: 3},
		{name: "eventSeq 300", key: prefix + "c12c", wantSeq: 300},
		{name: "missing eventSeq", key: prefix, wantErr: true},
		{name: "trailing data", key: prefix + "83" + "84", wantErr: true},
		{name: "empty key", key: "", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key, err := hex.DecodeString(tc.key)
			require.NoError(t, err)
			seq, err := ParseEventSeqFromEventKey(key)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantSeq, seq)
		})
	}
}
