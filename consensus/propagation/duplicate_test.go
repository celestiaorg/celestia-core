package propagation

import (
	"testing"

	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	"github.com/cometbft/cometbft/state"
)

func TestDuplicateCompactBlockSkipsVerification(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	const height = int64(3)
	r := newGossipTestReactor(t, height)
	peers := addCompactBlockPeers(r, 4)
	cb, _, _, _ := testCompactBlock(t, sm, pv, height, 0)
	r.handleCompactBlock(cb, peers[0].ID(), false)
	require.True(t, r.getPeer(peers[0].ID()).ConsumePushAllowance(height, 0, 0))

	// From here on, verifying any compact block fails.
	r.pmtx.Lock()
	r.currentProposer = ed25519.GenPrivKey().PubKey()
	r.pmtx.Unlock()

	// A copy is handled as the accepted block: its sender gets the push
	// allowance a verified block grants.
	r.handleCompactBlock(copyCompactBlock(cb), peers[1].ID(), false)
	require.True(t, r.getPeer(peers[1].ID()).ConsumePushAllowance(height, 0, 0))

	// The accepted block is what counts, whatever else a copy with its
	// signature carries.
	altered := copyCompactBlock(cb)
	altered.Blobs = nil
	altered.LastLen = 1
	r.handleCompactBlock(altered, peers[2].ID(), false)
	require.True(t, r.getPeer(peers[2].ID()).ConsumePushAllowance(height, 0, 0))

	// Another signature is still verified, and fails.
	forged := copyCompactBlock(cb)
	forged.Signature = cmtrand.Bytes(64)
	r.handleCompactBlock(forged, peers[3].ID(), false)
	require.False(t, r.getPeer(peers[3].ID()).ConsumePushAllowance(height, 0, 0))

	accepted, _, _, _ := r.getAllState(height, 0, false)
	require.Same(t, cb, accepted)
}

func copyCompactBlock(cb *proptypes.CompactBlock) *proptypes.CompactBlock {
	return &proptypes.CompactBlock{
		Proposal:    cb.Proposal,
		LastLen:     cb.LastLen,
		BpHash:      cb.BpHash,
		Blobs:       cb.Blobs,
		PartsHashes: cb.PartsHashes,
		Signature:   cb.Signature,
	}
}

func TestAcceptedCompactBlockIgnoresUnsignedEntries(t *testing.T) {
	r := newGossipTestReactor(t, 3)
	cb := &proptypes.CompactBlock{}
	cb.Proposal.Height = 3
	for _, entry := range []*proposalData{{}, {compactBlock: &proptypes.CompactBlock{}}} {
		r.proposals[3] = map[int32]*proposalData{0: entry}
		require.Nil(t, r.acceptedCompactBlock(cb))
	}
}

func TestInvalidCompactBlockForTheCurrentRoundIsNotCached(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	const height = int64(3)
	r := newGossipTestReactor(t, height)
	peer := addCompactBlockPeers(r, 1)[0]
	cb, _, _, _ := testCompactBlock(t, sm, pv, height, 0)
	next, _, _, _ := testCompactBlock(t, sm, pv, height, 1)

	forged := copyCompactBlock(cb)
	forged.Signature = cmtrand.Bytes(64)
	r.handleCompactBlock(forged, peer.ID(), false)
	require.Nil(t, r.getPeer(peer.ID()).GetUnverifiedProposal(height))

	// A block for a later round may become valid, so it is still cached.
	r.handleCompactBlock(next, peer.ID(), false)
	require.Same(t, next, r.getPeer(peer.ID()).GetUnverifiedProposal(height))

	// So is one that arrives before the proposer is known.
	r.pmtx.Lock()
	r.currentProposer = nil
	r.pmtx.Unlock()
	other := addCompactBlockPeers(r, 1)[0]
	r.handleCompactBlock(forged, other.ID(), false)
	require.Same(t, forged, r.getPeer(other.ID()).GetUnverifiedProposal(height))
}
