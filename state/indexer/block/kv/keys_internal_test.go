package kv

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

// The tests in this file pin the on-disk key format of the block indexer.
// The keys are built with github.com/google/orderedcode, which is archived.
// If a bump or a replacement of that library changes the bytes, the sort
// order, or the parse results, these tests fail. Existing nodes store keys
// in this format, so the format must not change.

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func TestHeightKeyGolden(t *testing.T) {
	// "block.height" 0x00 0x01, then the height.
	const prefix = "626c6f636b2e686569676874" + "0001"
	tests := []struct {
		height int64
		want   string
	}{
		{0, prefix + "80"},
		{1, prefix + "81"},
		{63, prefix + "bf"},
		{64, prefix + "c040"},
		{255, prefix + "c0ff"},
		{256, prefix + "c100"},
		{8191, prefix + "dfff"},
		{8192, prefix + "e02000"},
		{1 << 20, prefix + "f0100000"},
		{math.MaxInt64, prefix + "ffc07fffffffffffffff"},
		{-1, prefix + "7f"},
		{-64, prefix + "40"},
		{-65, prefix + "3fbf"},
		{math.MinInt64, prefix + "003f8000000000000000"},
	}
	for _, tc := range tests {
		got, err := heightKey(tc.height)
		require.NoError(t, err)
		require.Equal(t, tc.want, hex.EncodeToString(got), "height %d", tc.height)
	}
}

func TestKeyPrefixGolden(t *testing.T) {
	tests := []struct {
		compositeKey string
		want         string
	}{
		{"", "0001"},
		{"a", "610001"},
		// 0x00 is escaped as 0x00 0xff.
		{"a\x00b", "6100ff620001"},
		// 0xff is escaped as 0xff 0x00.
		{"a\xffb", "61ff00620001"},
		{"transfer.sender", "7472616e736665722e73656e646572" + "0001"},
	}
	for _, tc := range tests {
		got, err := keyPrefix(tc.compositeKey)
		require.NoError(t, err)
		require.Equal(t, tc.want, hex.EncodeToString(got), "compositeKey %q", tc.compositeKey)
	}
}

func TestEventKeyGolden(t *testing.T) {
	got, err := eventKey("transfer.sender", "alice", 10, 3)
	require.NoError(t, err)
	require.Equal(t,
		"7472616e736665722e73656e646572"+"0001"+ // "transfer.sender"
			"616c696365"+"0001"+ // "alice"
			"8a"+ // height 10
			"83", // eventSeq 3
		hex.EncodeToString(got))
}

func TestParseEventKey(t *testing.T) {
	key, err := eventKey("transfer.sender", "al\x00ice\xff", 1<<40, 7)
	require.NoError(t, err)

	value, err := parseValueFromEventKey(key)
	require.NoError(t, err)
	require.Equal(t, "al\x00ice\xff", value)

	height, err := parseHeightFromEventKey(key)
	require.NoError(t, err)
	require.Equal(t, int64(1<<40), height)

	seq, err := parseEventSeqFromEventKey(key)
	require.NoError(t, err)
	require.Equal(t, int64(7), seq)
}

func TestParseValueFromPrimaryKey(t *testing.T) {
	key, err := heightKey(42)
	require.NoError(t, err)
	value, err := parseValueFromPrimaryKey(key)
	require.NoError(t, err)
	require.Equal(t, "42", value)

	// Trailing data after the height is an error.
	key, err = eventKey("block.height", "42", 42, 1)
	require.NoError(t, err)
	_, err = parseValueFromPrimaryKey(key)
	require.Error(t, err)
}

// TestParseEventSeqLegacyKeys pins how keys written by older versions are
// read. See the scenarios in parseEventSeqFromEventKey.
func TestParseEventSeqLegacyKeys(t *testing.T) {
	const keyPrefixHex = "7472616e736665722e73656e646572" + "0001" + // "transfer.sender"
		"616c696365" + "0001" + // "alice"
		"8a" // height 10

	tests := []struct {
		name    string
		key     string
		wantSeq int64
		wantErr bool
	}{
		{
			name:    "v0.38 and later: eventSeq only",
			key:     keyPrefixHex + "83",
			wantSeq: 3,
		},
		{
			name:    "v0.34.27 to v0.37: function type and eventSeq",
			key:     keyPrefixHex + "656e645f626c6f636b5f6576656e74" + "0001" + "83", // "end_block_event", 3
			wantSeq: 3,
		},
		{
			name:    "before v0.34.27: function type only",
			key:     keyPrefixHex + "626567696e5f626c6f636b5f6576656e74" + "0001", // "begin_block_event"
			wantSeq: 0,
		},
		{
			name:    "no eventSeq and no function type",
			key:     keyPrefixHex,
			wantErr: true,
		},
		{
			name:    "trailing data after eventSeq",
			key:     keyPrefixHex + "83" + "84",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key := mustHex(t, tc.key)
			height, err := parseHeightFromEventKey(key)
			require.NoError(t, err)
			require.Equal(t, int64(10), height)

			seq, err := parseEventSeqFromEventKey(key)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantSeq, seq)
		})
	}
}

func TestParseMalformedKeys(t *testing.T) {
	// Garbage must fail in every parser.
	garbage := [][]byte{
		nil,
		{},
		{0x00},
		{0xff},
		[]byte("no terminator"),
	}
	for _, in := range garbage {
		_, err := parseValueFromPrimaryKey(in)
		require.Error(t, err, "parseValueFromPrimaryKey(%x)", in)
		_, err = parseValueFromEventKey(in)
		require.Error(t, err, "parseValueFromEventKey(%x)", in)
		_, err = parseHeightFromEventKey(in)
		require.Error(t, err, "parseHeightFromEventKey(%x)", in)
		_, err = parseEventSeqFromEventKey(in)
		require.Error(t, err, "parseEventSeqFromEventKey(%x)", in)
	}

	// Every strict prefix of a height key must fail as a primary key.
	hk, err := heightKey(1 << 20)
	require.NoError(t, err)
	for i := 0; i < len(hk); i++ {
		_, err := parseValueFromPrimaryKey(hk[:i])
		require.Error(t, err, "parseValueFromPrimaryKey(%x)", hk[:i])
	}

	// Event key: "transfer.sender", "alice", height 10 (1 byte), eventSeq 3
	// (1 byte). A prefix that ends before the height is complete must fail
	// in the value and height parsers. Every strict prefix must fail in the
	// eventSeq parser.
	ek, err := eventKey("transfer.sender", "alice", 10, 3)
	require.NoError(t, err)
	withoutSeq := len(ek) - 1
	for i := 0; i < len(ek); i++ {
		in := ek[:i]
		if i < withoutSeq {
			_, err := parseValueFromEventKey(in)
			require.Error(t, err, "parseValueFromEventKey(%x)", in)
			_, err = parseHeightFromEventKey(in)
			require.Error(t, err, "parseHeightFromEventKey(%x)", in)
		}
		_, err := parseEventSeqFromEventKey(in)
		require.Error(t, err, "parseEventSeqFromEventKey(%x)", in)
	}
}

// TestEventKeyOrder checks that the byte order of event keys is the order of
// (value, height, eventSeq). Range queries over the store depend on this.
func TestEventKeyOrder(t *testing.T) {
	type tuple struct {
		value       string
		height, seq int64
	}
	values := []string{"", "a", "a\x00", "a\x00b", "a\xff", "ab", "b", "\x00", "\xff", "\xff\xff"}
	heights := []int64{0, 1, 63, 64, 255, 256, 8191, 8192, 1 << 32, math.MaxInt64, -1, -65, math.MinInt64}

	r := rand.New(rand.NewPCG(1, 2))
	randTuple := func() tuple {
		return tuple{
			value:  values[r.IntN(len(values))],
			height: heights[r.IntN(len(heights))] + int64(r.IntN(3)) - 1,
			seq:    int64(r.IntN(300)),
		}
	}
	compareTuples := func(a, b tuple) int {
		if c := cmp.Compare(a.value, b.value); c != 0 {
			return c
		}
		if c := cmp.Compare(a.height, b.height); c != 0 {
			return c
		}
		return cmp.Compare(a.seq, b.seq)
	}

	for i := 0; i < 5000; i++ {
		a, b := randTuple(), randTuple()
		ka, err := eventKey("transfer.sender", a.value, a.height, a.seq)
		require.NoError(t, err)
		kb, err := eventKey("transfer.sender", b.value, b.height, b.seq)
		require.NoError(t, err)
		require.Equal(t, compareTuples(a, b), bytes.Compare(ka, kb), "a=%+v b=%+v", a, b)
	}
}

// TestQueryPrefixesMatchEventKeys checks that the prefixes that Search scans
// (the encoded tag, and the encoded tag and value) are byte prefixes of the
// event keys they must find, and not of keys with a longer value.
func TestQueryPrefixesMatchEventKeys(t *testing.T) {
	const tag = "transfer.sender"
	key, err := eventKey(tag, "alice", 10, 3)
	require.NoError(t, err)

	tagPrefix, err := keyPrefix(tag)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(key, tagPrefix))

	// Search builds this prefix with orderedcode.Append(nil, tag, value).
	valuePrefix := mustHex(t, "7472616e736665722e73656e646572"+"0001"+"616c696365"+"0001")
	require.True(t, bytes.HasPrefix(key, valuePrefix))

	// A different value that starts with the same bytes must not match.
	other, err := eventKey(tag, "alicebob", 10, 3)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(other, tagPrefix))
	require.False(t, bytes.HasPrefix(other, valuePrefix))
}
