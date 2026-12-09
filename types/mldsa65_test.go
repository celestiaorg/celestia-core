package types

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/crypto/merkle"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/crypto/tmhash"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtmath "github.com/cometbft/cometbft/libs/math"
	pc "github.com/cometbft/cometbft/proto/tendermint/crypto"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
)

func mldsaTestKey(t *testing.T, seed byte) mldsa65.PrivKey {
	t.Helper()
	key, err := mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{seed}, 32))
	require.NoError(t, err)
	return key
}

func TestMLDSAKeyRoundTrips(t *testing.T) {
	key := mldsaTestKey(t, 1)
	val := NewValidator(key.PubKey(), 10)
	vals := NewValidatorSet([]*Validator{val})
	require.NoError(t, vals.ValidateBasic())

	require.Error(t, NewValidator(mldsa65.PubKey{}, 10).ValidateBasic())

	params := DefaultConsensusParams()
	require.Equal(t, []string{ed25519.KeyType}, params.Validator.PubKeyTypes)
	require.False(t, IsValidPubkeyType(params.Validator, mldsa65.KeyType))
	require.Equal(t, mldsa65.PubKeyName, ABCIPubKeyTypesToNames[mldsa65.KeyType])

	params.Validator.PubKeyTypes = append(params.Validator.PubKeyTypes, mldsa65.KeyType)
	require.True(t, IsValidPubkeyType(params.Validator, mldsa65.KeyType))
	require.NoError(t, params.ValidateBasic())

	doc := &GenesisDoc{
		ChainID:         "pq-test",
		ConsensusParams: params,
		Validators:      []GenesisValidator{{PubKey: val.PubKey, Power: val.VotingPower}},
	}
	require.NoError(t, doc.ValidateAndComplete())

	raw, err := cmtjson.Marshal(doc)
	require.NoError(t, err)
	decodedDoc, err := GenesisDocFromJSON(raw)
	require.NoError(t, err)
	require.Equal(t, vals.Hash(), decodedDoc.ValidatorHash())
	require.Equal(t, key.PubKey().Bytes(), decodedDoc.Validators[0].PubKey.Bytes())

	update := TM2PB.ValidatorUpdate(val)
	raw, err = update.Marshal()
	require.NoError(t, err)
	require.NoError(t, update.Unmarshal(raw))

	decodedVals, err := PB2TM.ValidatorUpdates([]abci.ValidatorUpdate{update})
	require.NoError(t, err)
	require.Equal(t, key.PubKey().Bytes(), decodedVals[0].PubKey.Bytes())

	pb, err := vals.ToProto()
	require.NoError(t, err)
	raw, err = pb.Marshal()
	require.NoError(t, err)

	var wire cmtproto.ValidatorSet
	require.NoError(t, wire.Unmarshal(raw))
	restored, err := ValidatorSetFromProto(&wire)
	require.NoError(t, err)
	require.Equal(t, vals.Hash(), restored.Hash())
	require.Equal(t, key.PubKey().Bytes(), restored.Validators[0].PubKey.Bytes())

	// Build the Merkle leaf independently of Validator.Bytes and the codec.
	simple := cmtproto.SimpleValidator{
		PubKey:      &pc.PublicKey{Sum: &pc.PublicKey_Mldsa65{Mldsa65: key.PubKey().Bytes()}},
		VotingPower: 10,
	}
	leaf, err := simple.Marshal()
	require.NoError(t, err)
	require.Equal(t, merkle.HashFromByteSlices([][]byte{leaf}), vals.Hash())

	header := makeRandHeader()
	header.ValidatorsHash = vals.Hash()
	header.Height = 10

	commit := randCommit(time.Now())
	commit.Height = 10
	commit.BlockID.Hash = header.Hash()

	light := &LightBlock{
		SignedHeader: &SignedHeader{Header: &header, Commit: commit},
		ValidatorSet: vals,
	}
	lightPB, err := light.ToProto()
	require.NoError(t, err)
	raw, err = lightPB.Marshal()
	require.NoError(t, err)

	var decodedLight cmtproto.LightBlock
	require.NoError(t, decodedLight.Unmarshal(raw))
	restoredLight, err := LightBlockFromProto(&decodedLight)
	require.NoError(t, err)
	require.NoError(t, restoredLight.ValidateBasic(header.ChainID))
	require.Equal(t, vals.Hash(), restoredLight.ValidatorSet.Hash())
}

func TestMLDSASignableMessages(t *testing.T) {
	key := mldsaTestKey(t, 2)
	const chain = "pq-signing"
	blockID := BlockID{
		Hash:          tmhash.Sum([]byte("block")),
		PartSetHeader: PartSetHeader{Total: 1, Hash: tmhash.Sum([]byte("parts"))},
	}

	proposal := NewProposal(10, 0, -1, blockID)
	var err error
	proposal.Signature, err = key.Sign(ProposalSignBytes(chain, proposal.ToProto()))
	require.NoError(t, err)

	require.NoError(t, proposal.ValidateBasic())
	require.True(t, key.PubKey().VerifySignature(ProposalSignBytes(chain, proposal.ToProto()), proposal.Signature))
	require.False(t, key.PubKey().VerifySignature(ProposalSignBytes("wrong-chain", proposal.ToProto()), proposal.Signature))

	proposal.Signature = append(proposal.Signature, 0)
	require.Error(t, proposal.ValidateBasic())

	for _, typ := range []cmtproto.SignedMsgType{cmtproto.PrevoteType, cmtproto.PrecommitType} {
		for _, nilVote := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/nil=%t", typ, nilVote), func(t *testing.T) {
				vote := &Vote{
					Type:             typ,
					Height:           10,
					Round:            0,
					BlockID:          blockID,
					Timestamp:        time.Unix(100, 0).UTC(),
					ValidatorAddress: key.PubKey().Address(),
					ValidatorIndex:   0,
				}

				if nilVote {
					vote.BlockID = BlockID{}
				}

				if typ == cmtproto.PrecommitType && !nilVote {
					vote.Extension = []byte("extension")
					vote.ExtensionSignature, err = key.Sign(VoteExtensionSignBytes(chain, vote.ToProto()))
					require.NoError(t, err)
				}

				vote.Signature, err = key.Sign(VoteSignBytes(chain, vote.ToProto()))
				require.NoError(t, err)
				require.NoError(t, vote.ValidateBasic())
				require.NoError(t, vote.VerifyVoteAndExtension(chain, key.PubKey()))
				require.Error(t, vote.Verify("wrong-chain", key.PubKey()))

				// Proposal and vote domains cannot share signatures.
				require.False(t, key.PubKey().VerifySignature(ProposalSignBytes(chain, proposal.ToProto()), vote.Signature))

				if typ == cmtproto.PrecommitType {
					cs := vote.CommitSig()
					require.NoError(t, cs.ValidateBasic())

					ecs := vote.ExtendedCommitSig()
					require.NoError(t, ecs.ValidateBasic())

					pb := (&ExtendedCommit{
						Height:             10,
						Round:              0,
						BlockID:            blockID,
						ExtendedSignatures: []ExtendedCommitSig{ecs},
					}).ToProto()
					raw, err := pb.Marshal()
					require.NoError(t, err)

					var decoded cmtproto.ExtendedCommit
					require.NoError(t, decoded.Unmarshal(raw))
					restored, err := ExtendedCommitFromProto(&decoded)
					require.NoError(t, err)
					require.Equal(t, []ExtendedCommitSig{ecs}, restored.ExtendedSignatures)

					cs.Signature = append(bytes.Clone(cs.Signature), 0)
					require.Error(t, cs.ValidateBasic())
				}

				if len(vote.ExtensionSignature) > 0 {
					bad := vote.Copy()
					bad.ExtensionSignature = bytes.Clone(vote.ExtensionSignature)
					bad.ExtensionSignature[0] ^= 1
					require.Error(t, bad.VerifyVoteAndExtension(chain, key.PubKey()))

					bad.ExtensionSignature = append(bytes.Clone(vote.ExtensionSignature), 0)
					require.Error(t, bad.ValidateBasic())

					badCS := bad.ExtendedCommitSig()
					require.Error(t, badCS.ValidateBasic())
				}

				vote.Signature[0] ^= 1
				require.Error(t, vote.Verify(chain, key.PubKey()))

				vote.Signature = append(vote.Signature, 0)
				require.Error(t, vote.ValidateBasic())
			})
		}
	}

	require.NoError(t, NewCommitSigAbsent().ValidateBasic())
}

func TestMLDSACommitVerification(t *testing.T) {
	const chain = "pq-commits"
	blockID := BlockID{
		Hash:          tmhash.Sum([]byte("block")),
		PartSetHeader: PartSetHeader{Total: 1, Hash: tmhash.Sum([]byte("parts"))},
	}

	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			keys := make(map[string]crypto.PrivKey)
			validators := make([]*Validator, 3)
			for i, power := range []int64{4, 3, 2} {
				var key crypto.PrivKey = mldsaTestKey(t, byte(i))
				if mixed && i == 1 {
					key = ed25519.GenPrivKeyFromSecret([]byte("mixed"))
				}
				validators[i] = NewValidator(key.PubKey(), power)
				keys[string(key.PubKey().Address())] = key
			}

			vals := NewValidatorSet(validators)

			makeCommit := func(powers []int64, nilPower int64) *Commit {
				commit := &Commit{Height: 10, BlockID: blockID, Signatures: make([]CommitSig, 3)}
				for i, val := range vals.Validators {
					commit.Signatures[i] = NewCommitSigAbsent()
					for _, power := range powers {
						if val.VotingPower != power {
							continue
						}

						vote := &Vote{
							Type:             cmtproto.PrecommitType,
							Height:           10,
							BlockID:          blockID,
							Timestamp:        time.Unix(100, 0).UTC(),
							ValidatorAddress: val.Address,
							ValidatorIndex:   int32(i),
						}
						if power == nilPower {
							vote.BlockID = BlockID{}
						}

						var err error
						vote.Signature, err = keys[string(val.Address)].Sign(VoteSignBytes(chain, vote.ToProto()))
						require.NoError(t, err)
						commit.Signatures[i] = vote.CommitSig()
					}
				}

				require.NoError(t, commit.ValidateBasic())
				return commit
			}

			for _, tc := range []struct {
				name            string
				powers          []int64
				nilPower        int64
				fullOK, trustOK bool
			}{
				{"all", []int64{4, 3, 2}, 0, true, true},
				{"above-two-thirds", []int64{4, 3}, 0, true, true},
				{"exact-two-thirds", []int64{4, 2}, 0, false, true},
				{"exact-one-third", []int64{3}, 0, false, false},
				{"above-one-third", []int64{4}, 0, false, true},
				{"nil-does-not-count", []int64{4, 3, 2}, 3, false, true},
				{"nil-with-quorum", []int64{4, 3, 2}, 2, true, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					commit := makeCommit(tc.powers, tc.nilPower)
					require.False(t, shouldBatchVerify(vals, commit))

					for _, verify := range []func(string, *ValidatorSet, BlockID, int64, *Commit) error{
						VerifyCommit,
						VerifyCommitLight,
						VerifyCommitLightAllSignatures,
					} {
						err := verify(chain, vals, blockID, 10, commit)
						require.Equal(t, tc.fullOK, err == nil, "%v", err)
					}

					for _, verify := range []func(string, *ValidatorSet, *Commit, cmtmath.Fraction) error{
						VerifyCommitLightTrusting,
						VerifyCommitLightTrustingAllSignatures,
					} {
						err := verify(chain, vals, commit, cmtmath.Fraction{Numerator: 1, Denominator: 3})
						require.Equal(t, tc.trustOK, err == nil, "%v", err)
					}
				})
			}

			commit := makeCommit([]int64{4, 3, 2}, 0)
			commit.Signatures[0].Signature[0] ^= 1

			require.Error(t, VerifyCommit(chain, vals, blockID, 10, commit))
			require.Error(t, VerifyCommitLight(chain, vals, blockID, 10, commit))
			require.Error(t, VerifyCommitLightTrusting(chain, vals, commit, cmtmath.Fraction{Numerator: 1, Denominator: 3}))
		})
	}
}

// libs/json maps a null value to a zero-value key, bypassing UnmarshalJSON.
func TestGenesisRejectsNullKeys(t *testing.T) {
	for _, name := range []string{mldsa65.PubKeyName, ed25519.PubKeyName} {
		raw := `{"chain_id":"pq-test","validators":[{"pub_key":{"type":"` + name + `","value":null},"power":"10","name":""}]}`
		_, err := GenesisDocFromJSON([]byte(raw))
		require.ErrorContains(t, err, "public key has size 0", name)
	}

	_, err := GenesisDocFromJSON([]byte(`{"chain_id":"pq-test","validators":[{"pub_key":null,"power":"10","name":""}]}`))
	require.ErrorContains(t, err, "no public key")
}
