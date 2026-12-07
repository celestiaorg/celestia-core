package propagation

import (
	"bytes"
	"fmt"
	"math"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/store"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/crypto/merkle"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	privvalproto "github.com/cometbft/cometbft/proto/tendermint/privval"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSACompactBlockBudgets(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)
	pv := types.NewMockPVWithParams(key, false, false)

	const chain = "pq-compact"

	for _, version := range []uint64{11, 12} {
		for _, blockBytes := range []int{8 * 1024 * 1024, 21 * 1024 * 1024, types.MaxBlockSizeBytes} {
			t.Run(fmt.Sprintf("v%d/%d", version, blockBytes), func(t *testing.T) {
				total := (blockBytes-1)/int(types.BlockPartSizeBytes) + 1
				parts := make([][]byte, total*proptypes.ParityRatio)

				for i := range parts {
					parts[i] = bytes.Repeat([]byte{byte(i)}, 32)
				}

				originalRoot, _ := merkle.ParallelProofsFromLeafHashes(parts[:total])
				parityRoot, _ := merkle.ParallelProofsFromLeafHashes(parts[total:])

				proposal := types.Proposal{
					Type:      cmtproto.ProposalType,
					Height:    math.MaxInt64,
					Round:     math.MaxInt32,
					POLRound:  -1,
					Timestamp: time.Unix(-62135596800, 999999999).UTC(),
					BlockID: types.BlockID{
						Hash:          bytes.Repeat([]byte{1}, 32),
						PartSetHeader: types.PartSetHeader{Total: uint32(total), Hash: originalRoot},
					},
				}
				pp := proposal.ToProto()
				require.NoError(t, pv.SignProposal(chain, pp))
				proposal.Signature = pp.Signature

				cb := &proptypes.CompactBlock{
					Proposal:    proposal,
					LastLen:     types.BlockPartSizeBytes,
					BpHash:      parityRoot,
					PartsHashes: parts,
				}
				// Highest legal non-overlapping offsets give the largest varints for this mode.
				for i := 0; i < types.MaxBlockTxs; i++ {
					start := uint32(blockBytes - 2*types.MaxBlockTxs + 2*i)
					cb.Blobs = append(cb.Blobs, proptypes.TxMetaData{
						Hash:  bytes.Repeat([]byte{3}, 32),
						Start: start,
						End:   start + 1,
					})
				}

				payload, err := newCompactBlockSignPayload(cb, version)
				require.NoError(t, err)
				cb.Signature, err = pv.SignRawBytes(chain, payload.uniqueID, payload.signBytes)
				require.NoError(t, err)

				require.NoError(t, cb.ValidateBasic())
				_, err = cb.Proofs()
				require.NoError(t, err)

				reactor := &Reactor{
					chainID:         chain,
					currentProposer: key.PubKey(),
					ProposalCache:   NewProposalCache(store.NewBlockStore(dbm.NewMemDB())),
					blockMaxBytes:   int64(blockBytes),
					appVersion:      version,
				}
				reactor.height, reactor.round = proposal.Height, proposal.Round
				require.NoError(t, reactor.validateCompactBlock(cb))

				wire, err := proto.Marshal(cb.ToProto().Wrap())
				require.NoError(t, err)
				require.LessOrEqual(t, len(wire), maxMsgSize)

				var decoded propproto.Message
				require.NoError(t, decoded.Unmarshal(wire))

				native, err := proptypes.MsgFromProto(&decoded)
				require.NoError(t, err)
				require.NoError(t, reactor.validateCompactBlock(native.(*proptypes.CompactBlock)))

				raw := &privvalproto.SignRawBytesRequest{
					ChainId:  chain,
					UniqueId: payload.uniqueID,
					RawBytes: payload.signBytes,
				}
				t.Logf(
					"proposal=%d compact=%d envelope=%d sign payload=%d raw request=%d",
					pp.Size(), cb.ToProto().Size(), len(wire), len(payload.signBytes), raw.Size(),
				)

				reactor.chainID = "wrong-chain"
				require.Error(t, reactor.validateCompactBlock(cb))
				reactor.chainID = chain

				cb.Signature, err = pv.SignRawBytes("wrong-chain", payload.uniqueID, payload.signBytes)
				require.NoError(t, err)
				require.ErrorContains(t, reactor.validateCompactBlock(cb), "invalid signature over the compact block")

				wrongUID := CompactBlockUID
				if version < 12 {
					wrongUID = CompactBlockDigestUID
				}

				cb.Signature, err = pv.SignRawBytes(chain, wrongUID, payload.signBytes)
				require.NoError(t, err)
				require.Error(t, reactor.validateCompactBlock(cb))

				cb.Signature, err = pv.SignRawBytes(chain, payload.uniqueID, payload.signBytes)
				require.NoError(t, err)

				cb.Blobs[0].Hash[0] ^= 1
				require.Error(t, reactor.validateCompactBlock(cb))
				cb.Blobs[0].Hash[0] ^= 1

				cb.Signature[0] ^= 1
				require.Error(t, reactor.validateCompactBlock(cb))
				cb.Signature[0] ^= 1

				cb.Proposal.Signature[0] ^= 1
				require.Error(t, reactor.validateCompactBlock(cb))
				cb.Proposal.Signature[0] ^= 1

				cb.Signature = append(cb.Signature, 0)
				require.Error(t, cb.ValidateBasic())
				cb.Signature = cb.Signature[:len(cb.Signature)-1]

				if version == 11 && blockBytes == types.MaxBlockSizeBytes {
					// Before app v11 the count ceiling alone never guaranteed that compact
					// metadata would fit. Keep this pre-existing transport limit visible.
					legacy := cb.ToProto()

					// Every metadata entry at these offsets costs 46 bytes.
					maxEntries := types.MaxBlockTxs + (maxMsgSize-len(wire))/46
					require.Less(t, maxEntries, types.MaxBlockTxsForAppVersion(10))

					legacy.Blobs = make([]*propproto.TxMetaData, maxEntries+1)
					for i := range legacy.Blobs {
						start := uint32(blockBytes - 2*len(legacy.Blobs) + 2*i)
						legacy.Blobs[i] = &propproto.TxMetaData{
							Hash:  bytes.Repeat([]byte{3}, 32),
							Start: start,
							End:   start + 1,
						}
					}

					oversized, err := proto.Marshal(legacy.Wrap())
					require.NoError(t, err)
					require.Greater(t, len(oversized), maxMsgSize)

					legacy.Blobs = legacy.Blobs[:maxEntries]
					largest, err := proto.Marshal(legacy.Wrap())
					require.NoError(t, err)
					require.LessOrEqual(t, len(largest), maxMsgSize)

					t.Logf(
						"pre-v11 max full-size metadata entries=%d envelope=%d next entry=%d type-count ceiling=%d",
						maxEntries, len(largest), len(oversized), types.MaxBlockTxsForAppVersion(10),
					)
				}

				cb.PartsHashes = cb.PartsHashes[:len(cb.PartsHashes)-1]
				require.Error(t, cb.ValidateBasic())
			})
		}
	}
}
