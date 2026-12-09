package blocksync

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	cmtcons "github.com/cometbft/cometbft/proto/tendermint/consensus"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/mldsa65"
	bcproto "github.com/cometbft/cometbft/proto/tendermint/blocksync"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSABlockSyncBudgets(t *testing.T) {
	const chain = "pq-blocksync"
	blockID := types.BlockID{
		Hash: bytes.Repeat([]byte{1}, 32),
		PartSetHeader: types.PartSetHeader{
			Total: types.MaxBlockPartsCount,
			Hash:  bytes.Repeat([]byte{2}, 32),
		},
	}

	// The WAL test derives this ceiling using worst-case scalars and a 40-byte peer ID.
	const supportedExtension = 517463

	ext := &types.ExtendedCommit{Height: 1, Round: 1, BlockID: blockID}

	validators := make([]*types.Validator, 100)
	keys := make(map[string]mldsa65.PrivKey, 100)
	for i := range validators {
		key, err := mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{byte(i)}, 32))
		require.NoError(t, err)

		validators[i] = types.NewValidator(key.PubKey(), 10)
		keys[string(key.PubKey().Address())] = key
	}

	vals := types.NewValidatorSet(validators)

	for i, val := range vals.Validators {
		key := keys[string(val.Address)]
		vote := &types.Vote{
			Type:             cmtproto.PrecommitType,
			Height:           1,
			Round:            1,
			BlockID:          blockID,
			Timestamp:        time.Unix(100, 999999999).UTC(),
			ValidatorAddress: val.Address,
			ValidatorIndex:   int32(i),
			Extension:        make([]byte, supportedExtension),
		}

		pb := vote.ToProto()
		pv := types.NewMockPVWithParams(key, false, false)
		require.NoError(t, pv.SignVote(chain, pb))

		vote.Signature = pb.Signature
		vote.ExtensionSignature = pb.ExtensionSignature
		ext.ExtendedSignatures = append(ext.ExtendedSignatures, vote.ExtendedCommitSig())
	}

	require.NoError(t, ext.ValidateBasic())
	commit := ext.ToCommit()
	require.NoError(t, vals.VerifyCommit(chain, blockID, 1, commit))

	for _, blockBytes := range []int64{8 * 1024 * 1024, 21 * 1024 * 1024, int64(types.MaxBlockSizeBytes)} {
		t.Run(fmt.Sprint(blockBytes), func(t *testing.T) {
			if blockBytes == types.ReducedMaxBlockSizeBytes {
				old := types.MaxBlockSizeBytes
				types.MaxBlockSizeBytes = types.ReducedMaxBlockSizeBytes
				defer func() { types.MaxBlockSizeBytes = old }()
			}

			budget := types.MaxDataBytes(blockBytes, 0, 100)
			// Tx field framing is included in MaxDataBytes; leave space for its varint.
			block := types.MakeBlock(2, types.MakeData([]types.Tx{make([]byte, budget-5)}), commit, nil)

			block.ChainID = chain
			block.LastBlockID = commit.BlockID
			block.Time = time.Unix(101, 0).UTC()
			block.ValidatorsHash = vals.Hash()
			block.NextValidatorsHash = vals.Hash()
			block.ProposerAddress = vals.Validators[0].Address

			pb, err := block.ToProto()
			require.NoError(t, err)
			require.LessOrEqual(t, int64(pb.Size()), blockBytes)

			message := blockResponseMsg(&bcproto.BlockResponse{Block: pb, ExtCommit: ext.ToProto()})
			if blockBytes == int64(types.DefaultMaxBlockSizeBytes) {
				// Reserve room for the separately encoded extended commit and both
				// response envelopes, not just Block's own byte ceiling.
				excess := message.Size() - MaxMsgSize
				require.Positive(t, excess)

				block.Data = types.MakeData([]types.Tx{block.Txs[0][:len(block.Txs[0])-excess]})
				block.DataHash = block.Data.Hash()

				pb, err = block.ToProto()
				require.NoError(t, err)
				message = blockResponseMsg(&bcproto.BlockResponse{Block: pb, ExtCommit: ext.ToProto()})
				require.Equal(t, MaxMsgSize, message.Size())

				pb.Data.Txs[0] = append(pb.Data.Txs[0], 0)
				require.Equal(t, MaxMsgSize+1, message.Size())
				pb.Data.Txs[0] = pb.Data.Txs[0][:len(pb.Data.Txs[0])-1]
			}

			parts, err := block.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)

			ext.Height = block.Height
			ext.BlockID = types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}

			for i, val := range vals.Validators {
				vote := ext.GetExtendedVote(int32(i)).ToProto()
				pv := types.NewMockPVWithParams(keys[string(val.Address)], false, false)
				require.NoError(t, pv.SignVote(chain, vote))
				ext.ExtendedSignatures[i].Signature = vote.Signature
				ext.ExtendedSignatures[i].ExtensionSignature = vote.ExtensionSignature
			}

			message.GetBlockResponse().ExtCommit = ext.ToProto()
			raw := mustMarshal(t, message)
			require.LessOrEqual(t, len(raw), MaxMsgSize)
			require.NoError(t, (&Reactor{}).GetChannels()[0].RecvMessagePrecheck(raw))

			var decoded bcproto.Message
			require.NoError(t, decoded.Unmarshal(raw))

			restored, err := types.BlockFromProto(decoded.GetBlockResponse().Block)
			require.NoError(t, err)
			require.Equal(t, block.Hash(), restored.Hash())

			if blockBytes == types.ReducedMaxBlockSizeBytes {
				reconstructed := types.NewPartSetFromHeader(parts.Header(), types.BlockPartSizeBytes)
				for i := uint32(0); i < parts.Total(); i++ {
					part := parts.GetPart(int(i))
					pbPart, err := part.ToProto()
					require.NoError(t, err)

					wire, err := proto.Marshal((&cmtcons.BlockPart{Height: 2, Round: 0, Part: *pbPart}).Wrap())
					require.NoError(t, err)
					require.Less(t, len(wire), 512*1024)

					added, err := reconstructed.AddPart(part)
					require.NoError(t, err)
					require.True(t, added)
				}

				require.True(t, reconstructed.IsComplete())
				require.Equal(t, parts.Hash(), reconstructed.Hash())
			}

			require.NoError(t, vals.VerifyCommit(chain, blockID, 1, restored.LastCommit))

			restoredExt, err := types.ExtendedCommitFromProto(decoded.GetBlockResponse().ExtCommit)
			require.NoError(t, err)
			require.NoError(t, restoredExt.ValidateBasic())
			require.Equal(t, restored.Hash(), restoredExt.BlockID.Hash)
			require.NoError(t, vals.VerifyCommit(chain, restoredExt.BlockID, restored.Height, restoredExt.ToCommit()))

			for i, sig := range restoredExt.ExtendedSignatures {
				vote := restoredExt.GetExtendedVote(int32(i))
				require.NoError(t, vote.VerifyExtension(chain, vals.Validators[i].PubKey))
				require.Len(t, sig.Signature, types.MaxSignatureSize)
			}

			t.Logf(
				"block budget=%d block=%d extended commit=%d response envelope=%d cap=%d",
				blockBytes, pb.Size(), ext.ToProto().Size(), len(raw), MaxMsgSize,
			)
		})
	}

	// The byte cap covers the entire response, not an independently full block
	// plus an arbitrarily large extended commit. Preserve all count guards too.
	require.Greater(t, types.MaxBlockSizeBytes+ext.ToProto().Size(), MaxMsgSize)
	require.ErrorIs(t, validateBlockSyncBytes(blockResponseBytes(t, types.MaxVotesCount+1, 0)), errTooManySigs)
	require.ErrorIs(t, validateBlockSyncBytes(blockResponseBytes(t, 0, types.MaxVotesCount+1)), errTooManyExtendedsigs)
}
