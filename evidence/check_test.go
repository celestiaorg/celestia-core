package evidence_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/evidence"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func evidenceListBytes(t testing.TB, evs ...cmtproto.Evidence) []byte {
	b, err := proto.Marshal(&cmtproto.EvidenceList{Evidence: evs})
	require.NoError(t, err)
	return b
}

func toProto(t testing.TB, ev types.Evidence) cmtproto.Evidence {
	pb, err := types.EvidenceToProto(ev)
	require.NoError(t, err)
	return *pb
}

// smallestDuplicateVote is duplicate vote evidence with only the fields
// ValidateBasic requires, at their smallest.
func smallestDuplicateVote() cmtproto.Evidence {
	vote := func(blockID cmtproto.BlockID) *cmtproto.Vote {
		return &cmtproto.Vote{
			Type:             cmtproto.PrevoteType,
			Height:           1,
			BlockID:          blockID,
			ValidatorAddress: make([]byte, 20),
			Signature:        []byte{1},
		}
	}
	complete := cmtproto.BlockID{
		Hash:          make([]byte, 32),
		PartSetHeader: cmtproto.PartSetHeader{Total: 1, Hash: make([]byte, 32)},
	}
	return cmtproto.Evidence{Sum: &cmtproto.Evidence_DuplicateVoteEvidence{
		DuplicateVoteEvidence: &cmtproto.DuplicateVoteEvidence{VoteA: vote(cmtproto.BlockID{}), VoteB: vote(complete)},
	}}
}

func decodeAndValidate(b []byte) error {
	var list cmtproto.EvidenceList
	if err := proto.Unmarshal(b, &list); err != nil {
		return err
	}
	_, err := evidence.EvidenceListFromProto(&list)
	return err
}

func TestCheckEvidenceBytesAcceptsHonestMessages(t *testing.T) {
	dve, err := types.NewMockDuplicateVoteEvidence(1, defaultEvidenceTime, evidenceChainID)
	require.NoError(t, err)
	lunatic, _, _ := makeLunaticEvidence(t, 100, 90, 10, 5, 5, defaultEvidenceTime, defaultEvidenceTime.Add(time.Hour))

	for name, b := range map[string][]byte{
		"duplicate vote":          evidenceListBytes(t, toProto(t, dve)),
		"light client attack":     evidenceListBytes(t, toProto(t, lunatic)),
		"smallest duplicate vote": evidenceListBytes(t, smallestDuplicateVote()),
		"several":                 evidenceListBytes(t, toProto(t, dve), toProto(t, lunatic), smallestDuplicateVote()),
		"empty list":              evidenceListBytes(t),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, decodeAndValidate(b), "the case must be valid evidence")
			require.NoError(t, evidence.CheckEvidenceBytes(b))
		})
	}
}

func TestCheckEvidenceBytesRejectsWhatValidateBasicRejects(t *testing.T) {
	dve, err := types.NewMockDuplicateVoteEvidence(1, defaultEvidenceTime, evidenceChainID)
	require.NoError(t, err)
	repeat := func(ev cmtproto.Evidence, n int) []cmtproto.Evidence {
		evs := make([]cmtproto.Evidence, n)
		for i := range evs {
			evs[i] = ev
		}
		return evs
	}
	emptyVotes := cmtproto.Evidence{Sum: &cmtproto.Evidence_DuplicateVoteEvidence{
		DuplicateVoteEvidence: &cmtproto.DuplicateVoteEvidence{VoteA: &cmtproto.Vote{}, VoteB: &cmtproto.Vote{}},
	}}
	sameBlockIDs := smallestDuplicateVote()
	sameBlockIDs.GetDuplicateVoteEvidence().VoteB.BlockID = cmtproto.BlockID{}
	lunatic, _, _ := makeLunaticEvidence(t, 100, 90, 10, 5, 5, defaultEvidenceTime, defaultEvidenceTime.Add(time.Hour))
	emptyByzantine := toProto(t, lunatic)
	lca := emptyByzantine.GetLightClientAttackEvidence()
	for i := 0; i < 1000; i++ {
		lca.ByzantineValidators = append(lca.ByzantineValidators, &cmtproto.Validator{})
	}
	emptyInSet := toProto(t, lunatic)
	vals := emptyInSet.GetLightClientAttackEvidence().ConflictingBlock.ValidatorSet
	for i := 0; i < 1000; i++ {
		vals.Validators = append(vals.Validators, &cmtproto.Validator{})
	}

	for name, evs := range map[string][]cmtproto.Evidence{
		"empty items":                   repeat(cmtproto.Evidence{}, 1000),
		"duplicate votes with no votes": repeat(emptyVotes, 1000),
		"a small item after valid ones": append(repeat(toProto(t, dve), 3), cmtproto.Evidence{}),
		"votes for the same block ID":   {sameBlockIDs},
		"empty byzantine validators":    {emptyByzantine},
		"empty validators in the set":   {emptyInSet},
	} {
		t.Run(name, func(t *testing.T) {
			b := evidenceListBytes(t, evs...)
			require.Error(t, evidence.CheckEvidenceBytes(b))
			require.Error(t, decodeAndValidate(b), "the check must only reject what ValidateBasic rejects")
		})
	}
}

// For any canonically encoded list, the check may only reject what decoding
// or ValidateBasic would reject.
func FuzzCheckEvidenceBytesOnlyRejectsInvalid(f *testing.F) {
	f.Add(evidenceListBytes(f, smallestDuplicateVote()))
	f.Add(evidenceListBytes(f, cmtproto.Evidence{}, cmtproto.Evidence{}))
	f.Fuzz(func(t *testing.T, b []byte) {
		if evidence.CheckEvidenceBytes(b) == nil {
			return
		}
		var list cmtproto.EvidenceList
		if err := proto.Unmarshal(b, &list); err != nil {
			return
		}
		if canonical, err := proto.Marshal(&list); err != nil || !bytes.Equal(canonical, b) {
			return
		}
		require.Error(t, decodeAndValidate(b))
	})
}
