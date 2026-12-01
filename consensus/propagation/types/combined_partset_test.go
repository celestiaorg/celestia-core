package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/merkle"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	cmttypes "github.com/cometbft/cometbft/types"
)

func testCompactBlock(t *testing.T, data []byte) (*CompactBlock, *cmttypes.PartSet, *cmttypes.PartSet, []*merkle.Proof) {
	t.Helper()
	ops, err := cmttypes.NewPartSetFromData(data, cmttypes.BlockPartSizeBytes)
	require.NoError(t, err)
	eps, lastLen, err := cmttypes.Encode(ops, cmttypes.BlockPartSizeBytes)
	require.NoError(t, err)
	hashes := make([][]byte, 0, 2*ops.Total())
	for _, ps := range []*cmttypes.PartSet{ops, eps} {
		for i := 0; i < int(ps.Total()); i++ {
			hashes = append(hashes, ps.GetPart(i).Proof.LeafHash)
		}
	}
	cb := &CompactBlock{
		BpHash:      eps.Hash(),
		LastLen:     uint32(lastLen),
		PartsHashes: hashes,
		Proposal:    cmttypes.Proposal{BlockID: cmttypes.BlockID{PartSetHeader: ops.Header()}},
	}
	proofs, err := cb.Proofs()
	require.NoError(t, err)
	return cb, ops, eps, proofs
}

// addParts adds the given combined indexes from ops and eps to a new set.
func addParts(t *testing.T, cb *CompactBlock, ops, eps *cmttypes.PartSet, proofs []*merkle.Proof, indexes []int) *CombinedPartSet {
	t.Helper()
	cps := NewCombinedSetFromCompactBlock(cb)
	total := int(ops.Total())
	for _, i := range indexes {
		src := ops
		if i >= total {
			src = eps
		}
		added, err := cps.AddPart(&RecoveryPart{Index: uint32(i), Data: src.GetPart(i % total).Bytes}, *proofs[i])
		require.NoError(t, err)
		require.True(t, added)
	}
	return cps
}

// TestFallBackToOriginals checks that a set whose decode failed stops counting
// parity parts and completes from original parts alone.
func TestFallBackToOriginals(t *testing.T) {
	cb, ops, eps, proofs := testCompactBlock(t, cmtrand.Bytes(5*int(cmttypes.BlockPartSizeBytes)))
	total := int(ops.Total())
	lastOriginal := total - 1

	// the proposer signed a wrong last part length, so the last original
	// cannot be rebuilt from parity.
	cb.LastLen--
	cps := addParts(t, cb, ops, eps, proofs, append(seq(0, lastOriginal), total))
	require.True(t, cps.CanDecode())
	err := cps.Decode()
	require.Error(t, err)

	cps.FallBackToOriginals()

	require.False(t, cps.CanDecode())
	require.False(t, cps.IsComplete())
	require.Zero(t, cps.Parity().Total())
	require.Equal(t, lastOriginal, len(cps.BitArray().GetTrueIndices()), "only originals are counted")
	for index := total; index < 2*total; index++ {
		require.False(t, cps.HasPart(index), "parity %d", index)
	}
	require.Equal(t, []int{lastOriginal}, cps.MissingOriginal().GetTrueIndices())
	require.True(t, cps.TakesPart(uint32(lastOriginal)))
	require.False(t, cps.TakesPart(uint32(total)), "parity parts are not taken")

	// parity parts are no longer taken.
	parityIndex := total + 1
	added, err := cps.AddPart(&RecoveryPart{Index: uint32(parityIndex), Data: eps.GetPart(1).Bytes}, *proofs[parityIndex])
	require.NoError(t, err)
	require.False(t, added)

	// the missing original completes the set.
	added, err = cps.AddPart(&RecoveryPart{Index: uint32(lastOriginal), Data: ops.GetPart(lastOriginal).Bytes}, *proofs[lastOriginal])
	require.NoError(t, err)
	require.True(t, added)
	require.True(t, cps.IsComplete())
}

func seq(from, to int) []int {
	out := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}
