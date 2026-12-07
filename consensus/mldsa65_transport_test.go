package consensus

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/p2p"
	cmtcons "github.com/cometbft/cometbft/proto/tendermint/consensus"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAVoteChannelAndWALBudgets(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)
	pv := types.NewMockPVWithParams(key, false, false)

	vote := &types.Vote{
		Type:   cmtproto.PrecommitType,
		Height: math.MaxInt64,
		Round:  math.MaxInt32,
		BlockID: types.BlockID{
			Hash: bytes.Repeat([]byte{1}, 32),
			PartSetHeader: types.PartSetHeader{
				Total: types.MaxBlockPartsCount,
				Hash:  bytes.Repeat([]byte{2}, 32),
			},
		},
		Timestamp:          time.Unix(-62135596800, 999999999).UTC(),
		ValidatorAddress:   key.PubKey().Address(),
		ValidatorIndex:     math.MaxInt32,
		Signature:          make([]byte, types.MaxSignatureSize),
		Extension:          make([]byte, types.MaxVoteExtensionSize),
		ExtensionSignature: make([]byte, types.MaxSignatureSize),
	}

	msg := msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: p2p.ID(strings.Repeat("a", 40))}

	walSize := func() int {
		pb, err := WALToProto(msg)
		require.NoError(t, err)

		timed := &cmtcons.TimedWALMessage{Time: vote.Timestamp, Msg: pb}
		bz, err := timed.Marshal()
		require.NoError(t, err)
		require.Equal(t, timed.Size(), len(bz))
		return len(bz)
	}

	wireSize := func() int {
		pb, err := MsgToProto(msg.Msg)
		require.NoError(t, err)

		bz, err := proto.Marshal(pb.(*cmtcons.Vote).Wrap())
		require.NoError(t, err)
		return len(bz)
	}

	networkOverhead := wireSize() - len(vote.Extension)
	walOverhead := walSize() - len(vote.Extension)
	networkLimit := maxMsgSize - networkOverhead
	supported := min(networkLimit, maxMsgSizeBytes-walOverhead)

	require.Equal(t, 6776, networkOverhead)
	require.Equal(t, 6849, walOverhead)
	require.Equal(t, 517463, supported)
	t.Logf(
		"network overhead=%d WAL overhead=%d network-only extension=%d supported extension=%d",
		networkOverhead, walOverhead, networkLimit, supported,
	)

	require.Greater(t, wireSize(), maxMsgSize, "1 MiB extensions cannot traverse consensus")
	require.Greater(t, walSize(), maxMsgSizeBytes, "1 MiB extensions cannot be replayed")

	vote.Extension = vote.Extension[:supported]
	pb := vote.ToProto()
	require.NoError(t, pv.SignVote("pq-wal", pb))

	vote.Signature = pb.Signature
	vote.ExtensionSignature = pb.ExtensionSignature

	require.NoError(t, vote.ValidateBasic())
	require.NoError(t, vote.VerifyExtension("pq-wal", key.PubKey()))
	require.LessOrEqual(t, wireSize(), maxMsgSize)
	require.Equal(t, maxMsgSizeBytes, walSize())

	var buffer bytes.Buffer
	require.NoError(t, NewWALEncoder(&buffer).Encode(&TimedWALMessage{Time: vote.Timestamp, Msg: msg}))
	t.Logf("supported consensus=%d WAL protobuf=%d WAL record=%d", wireSize(), walSize(), buffer.Len())

	decoded, err := NewWALDecoder(&buffer).Decode()
	require.NoError(t, err)

	replayed := decoded.Msg.(msgInfo).Msg.(*VoteMessage).Vote
	require.Equal(t, vote, replayed)
	require.True(t, key.PubKey().VerifySignature(types.VoteSignBytes("pq-wal", replayed.ToProto()), replayed.Signature))
	require.NoError(t, replayed.VerifyExtension("pq-wal", key.PubKey()))

	vote.Extension = append(vote.Extension, 0)
	require.ErrorContains(t, NewWALEncoder(&buffer).Encode(&TimedWALMessage{Time: vote.Timestamp, Msg: msg}), "msg is too big")

	// The decoder rejects an oversized declared length before reading/allocating it.
	header := make([]byte, 8)
	binary.BigEndian.PutUint32(header[4:], uint32(maxMsgSizeBytes+1))
	_, err = NewWALDecoder(bytes.NewReader(header)).Decode()
	require.Error(t, err)
	require.True(t, IsDataCorruptionError(err))

	vote.Extension = make([]byte, networkLimit)
	require.Equal(t, maxMsgSize, wireSize())
	vote.Extension = append(vote.Extension, 0)
	require.Equal(t, maxMsgSize+1, wireSize())
}

func TestMLDSAWALVoteReplay(t *testing.T) {
	for _, blockBytes := range []int64{8 * 1024 * 1024, 21 * 1024 * 1024} {
		t.Run(fmt.Sprint(blockBytes), func(t *testing.T) {
			params := types.DefaultConsensusParams()
			params.Block.MaxBytes = blockBytes
			params.ABCI.VoteExtensionsEnableHeight = 1

			state, pvs := randGenesisState(4, false, 10, params)

			key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
			require.NoError(t, err)

			vals := append([]*types.Validator(nil), state.Validators.Validators...)
			vals[0] = types.NewValidator(key.PubKey(), 10)
			state.Validators = types.NewValidatorSet(vals)
			state.NextValidators = state.Validators.Copy()

			cs := newState(state, pvs[0], kvstore.NewInMemoryApplication())
			cs.SetLogger(log.NewNopLogger())
			cs.SetPrivValidator(nil)
			t.Cleanup(func() { require.NoError(t, cs.eventBus.Stop()) })

			index, _ := state.Validators.GetByAddress(key.PubKey().Address())
			vote := &types.Vote{
				Type:             cmtproto.PrecommitType,
				Height:           1,
				Round:            0,
				ValidatorAddress: key.PubKey().Address(),
				ValidatorIndex:   index,
				Timestamp:        time.Unix(100, 0).UTC(),
				Extension:        make([]byte, 517463),
				BlockID: types.BlockID{
					Hash: bytes.Repeat([]byte{1}, 32),
					PartSetHeader: types.PartSetHeader{
						Total: uint32(blockBytes / int64(types.BlockPartSizeBytes)),
						Hash:  bytes.Repeat([]byte{2}, 32),
					},
				},
			}

			pb := vote.ToProto()
			pv := types.NewMockPVWithParams(key, false, false)
			require.NoError(t, pv.SignVote(state.ChainID, pb))

			vote.Signature = pb.Signature
			vote.ExtensionSignature = pb.ExtensionSignature

			var buffer bytes.Buffer
			record := &TimedWALMessage{
				Time: vote.Timestamp,
				Msg:  msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: p2p.ID(strings.Repeat("a", 40))},
			}
			require.NoError(t, NewWALEncoder(&buffer).Encode(record))

			replayed, err := NewWALDecoder(&buffer).Decode()
			require.NoError(t, err)

			require.NoError(t, cs.readReplayMessage(replayed, nil))
			require.Equal(t, vote, cs.rs.Votes.Precommits(0).GetByAddress(key.PubKey().Address()))

			require.NoError(t, cs.readReplayMessage(replayed, nil))
			require.Equal(t, vote, cs.rs.Votes.Precommits(0).GetByAddress(key.PubKey().Address()))
		})
	}
}
