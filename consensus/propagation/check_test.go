package propagation

import (
	"bytes"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

func compactBlockBytes(t testing.TB, cb *propproto.CompactBlock) []byte {
	b, err := proto.Marshal(&propproto.Message{Sum: &propproto.Message_CompactBlock{CompactBlock: cb}})
	require.NoError(t, err)
	return b
}

func honestCompactBlock(t testing.TB) *propproto.CompactBlock {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	cb, _, _, _ := testCompactBlock(t, sm, pv, 1, 0)
	return cb.ToProto()
}

func TestCheckDataBytesAcceptsHonestMessages(t *testing.T) {
	cb := honestCompactBlock(t)
	require.NoError(t, checkDataBytes(compactBlockBytes(t, cb)))

	// As many valid blobs as fit the channel's largest message.
	full := proto.Clone(cb).(*propproto.CompactBlock)
	full.Blobs = nil
	for i := uint32(0); proto.Size(full) < maxMsgSize-64; i++ {
		full.Blobs = append(full.Blobs, &propproto.TxMetaData{Hash: cmtrand.Bytes(32), Start: i * 10, End: i*10 + 10})
	}
	require.NoError(t, checkDataBytes(compactBlockBytes(t, full)))

	parts := bits.NewBitArray(8)
	parts.SetIndex(3, true)
	for _, m := range []proto.Message{
		&propproto.Message{Sum: &propproto.Message_HaveParts{HaveParts: &propproto.HaveParts{Height: 1, Parts: []*propproto.PartMetaData{{Index: 1, Hash: cmtrand.Bytes(32)}}}}},
		&propproto.Message{Sum: &propproto.Message_WantParts{WantParts: &propproto.WantParts{Height: 1, Parts: *parts.ToProto()}}},
		&propproto.Message{Sum: &propproto.Message_RecoveryPart{RecoveryPart: &propproto.RecoveryPart{Height: 1, Data: cmtrand.Bytes(1000)}}},
	} {
		b, err := proto.Marshal(m)
		require.NoError(t, err)
		require.NoError(t, checkDataBytes(b))
	}
}

func TestCheckDataBytesRejectsWhatValidateBasicRejects(t *testing.T) {
	base := honestCompactBlock(t)
	tooManyHashes := proptypes.ParityRatio*int(types.MaxBlockPartsCount) + 1
	for name, mutate := range map[string]func(*propproto.CompactBlock){
		"empty blobs": func(cb *propproto.CompactBlock) {
			cb.Blobs = make([]*propproto.TxMetaData, 1000)
			for i := range cb.Blobs {
				cb.Blobs[i] = &propproto.TxMetaData{}
			}
		},
		"short blob hash": func(cb *propproto.CompactBlock) {
			cb.Blobs = []*propproto.TxMetaData{{Hash: cmtrand.Bytes(20), Start: 0, End: 10}}
		},
		"part hash of the wrong size": func(cb *propproto.CompactBlock) {
			cb.PartsHashes[0] = cmtrand.Bytes(5)
		},
		"too many part hashes": func(cb *propproto.CompactBlock) {
			cb.PartsHashes = make([][]byte, tooManyHashes)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cb := proto.Clone(base).(*propproto.CompactBlock)
			mutate(cb)
			b := compactBlockBytes(t, cb)
			require.Error(t, checkDataBytes(b))
			require.Error(t, decodeAndValidate(b), "the check must only reject what ValidateBasic rejects")
		})
	}
}

// Every channel decodes a Message, so every channel must check it first.
func TestEveryChannelChecksBeforeDecoding(t *testing.T) {
	cb := honestCompactBlock(t)
	cb.Blobs = make([]*propproto.TxMetaData, 1000)
	for i := range cb.Blobs {
		cb.Blobs[i] = &propproto.TxMetaData{}
	}
	b := compactBlockBytes(t, cb)
	for _, ch := range (&Reactor{}).GetChannels() {
		require.NotNil(t, ch.RecvMessagePrecheck, "channel %#x", ch.ID)
		require.Error(t, ch.RecvMessagePrecheck(b), "channel %#x", ch.ID)
	}
}

func decodeAndValidate(b []byte) error {
	var m propproto.Message
	if err := proto.Unmarshal(b, &m); err != nil {
		return err
	}
	msg, err := proptypes.MsgFromProto(&m)
	if err != nil {
		return err
	}
	return msg.ValidateBasic()
}

// For any canonically encoded message, the check may only reject what
// decoding or ValidateBasic would reject. A message that repeats a singular
// field is not canonical; the check may be stricter there, and no honest
// encoder produces one.
func FuzzCheckDataBytesOnlyRejectsInvalid(f *testing.F) {
	// A valid compact block whose only blob is the smallest one ValidateBasic
	// accepts, so a check that is too strict fails on the seed itself.
	valid := honestCompactBlock(f)
	valid.Blobs = []*propproto.TxMetaData{{Hash: cmtrand.Bytes(32), End: 1}}
	f.Add(compactBlockBytes(f, valid))
	f.Add(compactBlockBytes(f, &propproto.CompactBlock{Blobs: []*propproto.TxMetaData{{}, {}}, PartsHashes: [][]byte{{}, {1}}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		if checkDataBytes(b) == nil {
			return
		}
		var m propproto.Message
		if err := proto.Unmarshal(b, &m); err != nil {
			return
		}
		if canonical, err := proto.Marshal(&m); err != nil || !bytes.Equal(canonical, b) {
			return
		}
		require.Error(t, decodeAndValidate(b))
	})
}
