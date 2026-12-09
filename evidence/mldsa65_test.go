package evidence

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/internal/test"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtversion "github.com/cometbft/cometbft/proto/tendermint/version"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
)

func TestMLDSAEvidenceWire(t *testing.T) {
	const chain = "pq-evidence"
	now := time.Unix(100, 999999999).UTC()

	vals := make([]*types.Validator, 100)
	pvs := make([]types.PrivValidator, 100)
	for i := range vals {
		key, err := mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{byte(i)}, 32))
		require.NoError(t, err)

		vals[i] = types.NewValidator(key.PubKey(), 10)
		pvs[i] = types.NewMockPVWithParams(key, false, false)
	}

	set := types.NewValidatorSet(vals)
	header := &types.Header{
		Version:            cmtversion.Consensus{Block: version.BlockProtocol},
		ChainID:            chain,
		Height:             10,
		Time:               now,
		ValidatorsHash:     set.Hash(),
		NextValidatorsHash: set.Hash(),
		ProposerAddress:    set.Validators[0].Address,
	}

	sign := func(h *types.Header) *types.SignedHeader {
		id := types.BlockID{
			Hash:          h.Hash(),
			PartSetHeader: types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{2}, 32)},
		}
		commit, err := test.MakeCommit(id, 10, 1, set, pvs, chain, now)
		require.NoError(t, err)

		return &types.SignedHeader{Header: h, Commit: commit}
	}

	trusted := sign(header)
	conflicting := *header
	conflicting.DataHash = bytes.Repeat([]byte{3}, 32)
	attack := &types.LightClientAttackEvidence{
		ConflictingBlock:    &types.LightBlock{SignedHeader: sign(&conflicting), ValidatorSet: set},
		CommonHeight:        10,
		ByzantineValidators: set.Validators,
		TotalVotingPower:    set.TotalVotingPower(),
		Timestamp:           now,
	}
	require.NoError(t, attack.ValidateBasic())
	require.NoError(t, VerifyLightClientAttack(attack, trusted, trusted, set, now.Add(time.Minute), time.Hour))

	voteA := trusted.Commit.GetVote(0)
	voteB := attack.ConflictingBlock.Commit.GetVote(0)
	duplicate, err := types.NewDuplicateVoteEvidence(voteA, voteB, now, set)
	require.NoError(t, err)
	require.NoError(t, VerifyDuplicateVote(duplicate, chain, set))

	pb, err := evidenceListToProto([]types.Evidence{duplicate, attack})
	require.NoError(t, err)

	raw, err := pb.Marshal()
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), maxMsgSize)

	var decoded cmtproto.EvidenceList
	require.NoError(t, decoded.Unmarshal(raw))

	restored, err := evidenceListFromProto(&decoded)
	require.NoError(t, err)

	dve := restored[0].(*types.DuplicateVoteEvidence)
	lca := restored[1].(*types.LightClientAttackEvidence)
	require.NoError(t, VerifyDuplicateVote(dve, chain, set))
	require.NoError(t, VerifyLightClientAttack(lca, trusted, trusted, set, now.Add(time.Minute), time.Hour))
	t.Logf(
		"duplicate vote=%d light attack=%d gossip list=%d cap=%d",
		pb.Evidence[0].Size(), pb.Evidence[1].Size(), len(raw), maxMsgSize,
	)

	dve.VoteA.Signature[0] ^= 1
	require.Error(t, VerifyDuplicateVote(dve, chain, set))

	lca.ConflictingBlock.Commit.Signatures[0].Signature[0] ^= 1
	require.Error(t, VerifyLightClientAttack(lca, trusted, trusted, set, now.Add(time.Minute), time.Hour))

	// One 100-validator attack fits; two do not. Existing byte caps remain the
	// aggregate bound even when every individual evidence item is valid.
	oversized, err := evidenceListToProto([]types.Evidence{attack, attack})
	require.NoError(t, err)
	require.Greater(t, oversized.Size(), maxMsgSize)
}
