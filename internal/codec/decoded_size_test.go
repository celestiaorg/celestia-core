package codec

import (
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	cmtcrypto "github.com/cometbft/cometbft/proto/tendermint/crypto"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
)

// retained decodes b into n clones of root, keeps them all alive, and
// returns one of them and the average heap each one keeps.
func retained(t *testing.T, root proto.Message, b []byte, n int) (proto.Message, int64) {
	t.Helper()
	msgs := make([]proto.Message, n)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := range msgs {
		msgs[i] = proto.Clone(root)
		require.NoError(t, proto.Unmarshal(b, msgs[i]))
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(msgs)
	return msgs[0], (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / int64(n)
}

func TestDecodedSizeTracksRetainedHeap(t *testing.T) {
	part := &cmtproto.Part{
		Index: 3,
		Bytes: make([]byte, 64*1024),
		Proof: cmtcrypto.Proof{Total: 1024, Index: 3, LeafHash: make([]byte, 32), Aunts: make([][]byte, 10)},
	}
	for i := range part.Proof.Aunts {
		part.Proof.Aunts[i] = make([]byte, 32)
	}
	partBytes, err := part.Marshal()
	require.NoError(t, err)

	commitBytes, err := signedCommit(300).Marshal()
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		root proto.Message
		wire []byte
		n    int
	}{
		{"block part", &cmtproto.Part{}, partBytes, 200},
		{"commit", &cmtproto.Commit{}, commitBytes, 20},
		{"empty", &cmtproto.Part{}, nil, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, heap := retained(t, tc.root, tc.wire, tc.n)
			est := DecodedSize(msg, math.MaxInt64)
			if heap > 4096 {
				require.GreaterOrEqual(t, float64(est), 0.8*float64(heap), "underestimate")
				require.LessOrEqual(t, float64(est), 2*float64(heap), "overestimate")
			}
		})
	}
}

func TestDecodedSizeStopsAtLimit(t *testing.T) {
	require.Equal(t, int64(1000), DecodedSize(signedCommit(1000), 1000))
}

func signedCommit(n int) *cmtproto.Commit {
	commit := &cmtproto.Commit{Height: 10, Signatures: make([]cmtproto.CommitSig, n)}
	for i := range commit.Signatures {
		commit.Signatures[i] = cmtproto.CommitSig{
			BlockIdFlag:      cmtproto.BlockIDFlagCommit,
			ValidatorAddress: make([]byte, 20),
			Timestamp:        time.Unix(1_700_000_000, 0),
			Signature:        make([]byte, 64),
		}
	}
	return commit
}
