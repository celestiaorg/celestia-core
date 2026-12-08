package privval

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/mldsa65"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func TestFilePVMLDSARoundTrip(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	dir := t.TempDir()
	keyPath, statePath := filepath.Join(dir, "key.json"), filepath.Join(dir, "state.json")
	pv := NewFilePV(key, keyPath, statePath)
	pv.Save()

	raw, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	require.Contains(t, string(raw), mldsa65.PubKeyName)
	require.Contains(t, string(raw), mldsa65.PrivKeyName)

	pv = LoadFilePV(keyPath, statePath)
	require.Equal(t, key.Bytes(), pv.Key.PrivKey.Bytes())
	require.Equal(t, key.PubKey().Bytes(), pv.Key.PubKey.Bytes())
	require.Equal(t, key.PubKey().Address(), pv.GetAddress())

	vote := &cmtproto.Vote{
		Type:             cmtproto.PrecommitType,
		Height:           1,
		Timestamp:        time.Unix(100, 0).UTC(),
		ValidatorAddress: pv.GetAddress(),
	}
	require.NoError(t, pv.SignVote("pq-file", vote))

	sig := append([]byte(nil), vote.Signature...)
	require.True(t, key.PubKey().VerifySignature(types.VoteSignBytes("pq-file", vote), sig))

	pv = LoadFilePV(keyPath, statePath)
	require.EqualValues(t, 1, pv.LastSignState.Height)
	require.Equal(t, sig, pv.LastSignState.Signature)

	require.NoError(t, pv.SignVote("pq-file", vote))
	require.Equal(t, sig, vote.Signature)
}
