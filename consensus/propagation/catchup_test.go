package propagation

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	cfg "github.com/cometbft/cometbft/config"
	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/log"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
)

func TestGapCatchup(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 3
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "/tmp/test/gap_catchup")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, parityBlock := createCompactBlock(t, prop, ps, metaData)

	added := n1.AddProposal(cb)
	require.True(t, added)

	_, parts, _, has := n1.getAllState(prop.Height, prop.Round, true)
	require.True(t, has)

	parts.SetProposalData(ps, parityBlock)

	// add the partset header to the second node and trigger the call to retry
	// wants
	n2 := reactors[1]
	n3 := reactors[2]

	_, _, has = n2.GetProposal(prop.Height, prop.Round)
	require.False(t, has)
	_, _, has = n3.GetProposal(prop.Height, prop.Round)
	require.False(t, has)

	psh := ps.Header()

	// test two reactors catching up at the same time as that can increase
	// flakiness if something is broken
	n2.AddCommitment(prop.Height, prop.Round, &psh)
	n3.AddCommitment(prop.Height, prop.Round, &psh)

	// a claim on the other catching-up node expires and is asked of n1.
	for _, r := range []*Reactor{n2, n3} {
		require.Eventually(t, func() bool {
			_, caughtUp, has := r.GetProposal(prop.Height, prop.Round)
			return has && caughtUp.IsComplete()
		}, 5*time.Second, 50*time.Millisecond)
	}
}

// After a restart every reactor starts empty: r2 asks for the block too early
// (a catch-up stub, as for a restored lock), r3 has nothing, and r1 re-seeds
// from its replayed proposal. Both must fetch the whole block from r1.
func TestReseedAfterRestart(t *testing.T) {
	for _, handoff := range []bool{true, false} {
		t.Run(fmt.Sprintf("handoff=%v", handoff), func(t *testing.T) {
			reactors, leakedSwitches := createTestReactors(3, defaultTestP2PConf(), false, "")
			stopSwitchesOnCleanup(t, leakedSwitches)
			r1, r2, r3 := reactors[0], reactors[1], reactors[2]
			if !handoff {
				r3.ticker.Stop() // no scan at r3 hands off its idle tip
			}
			cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
			t.Cleanup(func() {
				cleanup(t)
			})

			prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
			psh := ps.Header()
			r2.AddCommitment(prop.Height, prop.Round, &psh)

			require.NoError(t, r1.ProposeBlock(prop, ps, metaData))

			// An immediate catch-up want can arrive before the proposer re-seeds and r3 has
			// nothing: claims at both expire after twice the timeout and are asked again,
			// which can take up to three rounds before one reaches the re-seeded proposer.
			complete := func(r *Reactor) bool {
				_, parts, has := r.GetProposal(prop.Height, prop.Round)
				return has && parts.IsComplete() && parts.Header().Equals(psh)
			}
			require.Eventually(t, func() bool { return complete(r2) }, 3*2*catchupTimeout()+5*time.Second, 50*time.Millisecond)

			// r3's tip entry has no announcer left: r2 is a catch-up stub that relays no
			// haves. Only the idle tip handoff asks for it before a commit.
			if handoff {
				require.Eventually(t, func() bool { return complete(r3) }, 5*time.Second, 50*time.Millisecond)
				return
			}
			time.Sleep(2500 * time.Millisecond)
			require.False(t, complete(r3), "without the handoff the tip is stranded")
		})
	}
}

func TestReceiveHaveOnCatchupBlock(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, _ := createCompactBlock(t, prop, ps, metaData)

	n1.AddCommitment(prop.Height, prop.Round, &cb.Proposal.BlockID.PartSetHeader)
	_, _, _, has := n1.getAllState(prop.Height, prop.Round, true)
	require.True(t, has)

	assert.NotNil(t, n1.getPeer(n2.self))
	// receive a have for this block added via catchup
	n1.handleHaves(n2.self, &proptypes.HaveParts{
		Height: prop.Height,
		Round:  prop.Round,
		Parts: []proptypes.PartMetaData{
			{
				Index: 0,
				Hash:  cb.PartsHashes[0],
			},
		},
	})

	// make sure the error didn't happen, and we didn't disconnect from the peer
	assert.NotNil(t, n1.getPeer(n2.self))
}

// TestCacheCapacityEviction tests that the cache evicts highest heights when full.
func TestCacheCapacityEviction(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// n2 at height 1
	n2.SetConsensusState(1, 0, mockPubKey)

	// Fill cache with proposals for heights 2 through MaxUnverifiedProposals+1
	for h := int64(2); h <= int64(MaxUnverifiedProposals+1); h++ {
		n1.SetConsensusState(h, 0, mockPubKey)
		prop, ps, _, metaData := createTestProposal(t, sm, pv, h, 0, 2, 100000)
		cb, _ := createCompactBlock(t, prop, ps, metaData)
		n2.handleCompactBlock(cb, n1.self, false)
	}

	// All heights 2 to MaxUnverifiedProposals+1 should be cached
	for h := int64(2); h <= int64(MaxUnverifiedProposals+1); h++ {
		cached := n2.GetUnverifiedProposal(h)
		require.NotNil(t, cached, "height %d should be cached", h)
	}

	// Now add a proposal for height MaxUnverifiedProposals+2 (should be rejected - cache full with lower heights)
	n1.SetConsensusState(int64(MaxUnverifiedProposals+2), 0, mockPubKey)
	propHigh, psHigh, _, metaDataHigh := createTestProposal(t, sm, pv, int64(MaxUnverifiedProposals+2), 0, 2, 100000)
	cbHigh, _ := createCompactBlock(t, propHigh, psHigh, metaDataHigh)
	n2.handleCompactBlock(cbHigh, n1.self, false)

	// Height MaxUnverifiedProposals+2 should NOT be cached (rejected)
	cached := n2.GetUnverifiedProposal(int64(MaxUnverifiedProposals + 2))
	require.Nil(t, cached, "highest height should be rejected when cache is full")

	// Height 2 should still be cached
	cached = n2.GetUnverifiedProposal(2)
	require.NotNil(t, cached, "lowest heights should still be cached")
}

// TestHandleCompactBlock_CachesCurrentHeightWrongRound tests that proposals for the
// current height but a different round are cached (not discarded).
func TestHandleCompactBlock_CachesCurrentHeightWrongRound(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// n2 at height 2, round 0
	n2.SetConsensusState(2, 0, mockPubKey)

	// Create proposal for height 2, round 1 (different round)
	prop, ps, _, metaData := createTestProposal(t, sm, pv, 2, 1, 2, 1000000)
	cb, _ := createCompactBlock(t, prop, ps, metaData)

	// n1 sends the proposal for round 1 to n2 (which is at round 0)
	n2.handleCompactBlock(cb, n1.self, false)

	// Proposal should be cached (not in proposal cache, since it failed validation)
	_, _, has := n2.GetProposal(2, 1)
	require.False(t, has, "proposal should not be in proposal cache (failed validation)")

	// But it should be in the unverified cache
	cached := n2.GetUnverifiedProposal(2)
	require.NotNil(t, cached, "proposal should be cached for later retry")
	require.Equal(t, int32(1), cached.Proposal.Round, "cached proposal should be for round 1")
}

// TestApplyCachedProposalIfAvailable tests the positive path of caching a future-height
// proposal and automatically applying it when we catch up to that height/round.
func TestApplyCachedProposalIfAvailable(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 3
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]
	n3 := reactors[2] // This node will "halt" and catch up

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// All nodes start at height 1
	for _, r := range reactors {
		r.SetConsensusState(1, 0, mockPubKey)
	}

	// Setup height 1 for all nodes - use testCompactBlock for proper signing
	cb1, ps1, parityBlock1, _ := testCompactBlock(t, sm, pv, 1, 0)
	for _, r := range reactors {
		added := r.AddProposal(cb1)
		require.True(t, added)
	}
	_, parts1, _, _ := n1.getAllState(1, 0, true)
	parts1.SetProposalData(ps1, parityBlock1)

	// n1 and n2 advance to height 2, n3 stays at height 1 (halted)
	n1.Prune(1)
	n1.SetConsensusState(2, 0, mockPubKey)
	n2.Prune(1)
	n2.SetConsensusState(2, 0, mockPubKey)

	// Create proposal for height 2, round 0 - use testCompactBlock for proper signing
	cb2, ps2, parityBlock2, _ := testCompactBlock(t, sm, pv, 2, 0)

	// n1 and n2 process height 2
	added := n1.AddProposal(cb2)
	require.True(t, added)
	_, parts2, _, _ := n1.getAllState(2, 0, true)
	parts2.SetProposalData(ps2, parityBlock2)
	added = n2.AddProposal(cb2)
	require.True(t, added)

	// n3 receives height 2 proposal while still at height 1 - should cache it
	n3.handleCompactBlock(cb2, n1.self, false)

	// Verify it's cached
	cachedCb := n3.GetUnverifiedProposal(2)
	require.NotNil(t, cachedCb, "proposal should be cached")

	// Proposal should NOT be in proposal cache yet
	_, _, has := n3.GetProposal(2, 0)
	require.False(t, has, "proposal should not be in proposal cache yet")

	// Now n3 catches up to height 2 - SetConsensusState triggers applyCachedProposalIfAvailable
	n3.Prune(1)
	n3.SetConsensusState(2, 0, mockPubKey)

	// Verify proposal is now in the proposal cache (automatically applied)
	_, propData, has := n3.GetProposal(2, 0)
	require.True(t, has, "proposal should now be in proposal cache")
	require.NotNil(t, propData)

	// Wait for catchup to start (retryWants should be triggered)
	time.Sleep(300 * time.Millisecond)

	// The proposal should be marked as catchup
	n3.pmtx.Lock()
	pd := n3.proposals[2][0]
	n3.pmtx.Unlock()
	require.True(t, pd.catchup, "proposal should be marked as catchup")
}

// TestApplyCachedProposalIfAvailable_MultiPeer tests that applyCachedProposalIfAvailable
// iterates through all peers and applies a valid proposal even if earlier peers have invalid ones.
// It verifies:
// 1. First peer has an invalid proposal (bad signature)
// 2. Second peer has a valid proposal
// 3. The function skips the invalid one and applies the valid one
// 4. Invalid peer's cache entry remains, valid peer's entry is deleted
func TestApplyCachedProposalIfAvailable_MultiPeer(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 3
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0] // Will have invalid proposal
	n2 := reactors[1] // Will have valid proposal
	n3 := reactors[2] // The node applying cached proposals

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// All nodes start at height 1
	for _, r := range reactors {
		r.SetConsensusState(1, 0, mockPubKey)
	}

	// n1, n2 advance to height 2
	n1.SetConsensusState(2, 0, mockPubKey)
	n2.SetConsensusState(2, 0, mockPubKey)

	// Create an INVALID proposal (random signature) for peer n1
	prop2Invalid, ps2Invalid, _, metaData2Invalid := createTestProposal(t, sm, pv, 2, 0, 2, 1000000)
	cbInvalid, _ := createCompactBlock(t, prop2Invalid, ps2Invalid, metaData2Invalid)

	// Create a VALID proposal (properly signed) for peer n2
	cbValid, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)

	// n3 receives invalid proposal from n1 first, then valid from n2
	// Note: peer iteration order in getPeers() is not guaranteed, but we cache
	// from both peers and verify the end state
	n3.handleCompactBlock(cbInvalid, n1.self, false)
	n3.handleCompactBlock(cbValid, n2.self, false)

	// Verify both peers cached the proposal
	peer1 := n3.getPeer(n1.self)
	peer2 := n3.getPeer(n2.self)
	require.NotNil(t, peer1.GetUnverifiedProposal(2), "peer1 should have cached proposal")
	require.NotNil(t, peer2.GetUnverifiedProposal(2), "peer2 should have cached proposal")

	// n3 catches up to height 2 - this triggers applyCachedProposalIfAvailable
	n3.Prune(1)
	n3.SetConsensusState(2, 0, mockPubKey)

	// Proposal should now be in the proposal cache (applied from valid peer)
	_, propData, has := n3.GetProposal(2, 0)
	require.True(t, has, "proposal should be in proposal cache")
	require.NotNil(t, propData)

	// The invalid peer's cache entry should REMAIN (validation failed, entry not deleted)
	peer1Cache := peer1.GetUnverifiedProposal(2)
	require.NotNil(t, peer1Cache, "invalid peer's cache entry should remain after failed validation")

	// The valid peer's cache entry should be DELETED (successful apply)
	peer2Cache := peer2.GetUnverifiedProposal(2)
	require.Nil(t, peer2Cache, "valid peer's cache entry should be deleted after successful apply")
}

// TestApplyCachedProposalIfAvailable_KeepOnFailure ensures we don't delete a cached proposal
// if handleCachedCompactBlock fails to apply it.
func TestApplyCachedProposalIfAvailable_KeepOnFailure(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0] // Will have a proposal that fails in handleCachedCompactBlock
	n2 := reactors[1] // The node applying cached proposals

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// n2 at height 1, round 0, with proposer set
	n2.SetConsensusState(1, 0, mockPubKey)

	// Create a compact block with valid signatures but invalid parts hashes.
	cbBad, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	badHash := make([]byte, len(cbBad.PartsHashes[0]))
	copy(badHash, cbBad.PartsHashes[0])
	badHash[0] ^= 0xFF
	cbBad.PartsHashes[0] = badHash
	cbBad.SetProofCache(nil)
	signBytes, err := cbBad.SignBytes()
	require.NoError(t, err)
	sig, err := mockPrivVal.SignRawBytes(TestChainID, CompactBlockUID, signBytes)
	require.NoError(t, err)
	cbBad.Signature = sig

	// n2 receives proposal for height 2 while still at height 1 - should cache it.
	n2.handleCompactBlock(cbBad, n1.self, false)

	peer1 := n2.getPeer(n1.self)
	require.NotNil(t, peer1.GetUnverifiedProposal(2), "peer1 should have cached proposal")

	// Now n2 catches up to height 2 - applyCachedProposalIfAvailable runs and should fail to apply cbBad.
	n2.Prune(1)
	n2.SetConsensusState(2, 0, mockPubKey)

	_, _, has := n2.GetProposal(2, 0)
	require.False(t, has, "proposal should not be applied when proofs are invalid")

	// Cached proposal should remain since handleCachedCompactBlock failed.
	require.NotNil(t, peer1.GetUnverifiedProposal(2), "cached proposal should remain after failed apply")
}

// TestApplyCachedProposalIfAvailable_WrongRound tests that cached proposals for
// a different round are kept cached until we advance to that round.
func TestApplyCachedProposalIfAvailable_WrongRound(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// n2 at height 1, round 0
	n2.SetConsensusState(1, 0, mockPubKey)

	// Create proposal for height 2, round 1
	prop, ps, _, metaData := createTestProposal(t, sm, pv, 2, 1, 2, 1000000)
	cb, _ := createCompactBlock(t, prop, ps, metaData)

	// n1 sends proposal for height 2 round 1 - n2 caches it (future height)
	n2.handleCompactBlock(cb, n1.self, false)
	require.NotNil(t, n2.GetUnverifiedProposal(2), "proposal should be cached")

	// n2 advances to height 2, round 0 - proposal should stay cached (wrong round)
	n2.Prune(1)
	n2.SetConsensusState(2, 0, mockPubKey)

	// Proposal should still be cached (we're at round 0, proposal is for round 1)
	cached := n2.GetUnverifiedProposal(2)
	require.NotNil(t, cached, "proposal should stay cached when at different round")

	// Proposal should NOT be in proposal cache (applyCachedProposalIfAvailable skipped it)
	_, _, has := n2.GetProposal(2, 1)
	require.False(t, has, "proposal should not be applied when at different round")
}

// TestHandleCachedCompactBlockRejectsConflictBeforeForwarding ensures a cached
// proposal that conflicts with an existing proposal for the same height and
// round is rejected before being forwarded to consensus, and that the existing
// entry is left untouched.
func TestHandleCachedCompactBlockRejectsConflictBeforeForwarding(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	reactors, leakedSwitches := createTestReactors(1, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n1.ticker.Stop() // a slow run would hand the idle tip A to the claim pass

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	n1.SetConsensusState(2, 0, mockPubKey)

	// Preload proposal A for height 2, round 0.
	cbA, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	require.True(t, n1.AddProposal(cbA))
	// Drain anything already in the proposal channel.
	for len(n1.GetProposalChan()) > 0 {
		<-n1.GetProposalChan()
	}

	// Create a conflicting proposal B for the same height and round with a
	// different block hash and part set header.
	propB, psB, _, metaDataB := createTestProposal(t, sm, pv, 2, 0, 10, 1000000)
	cbB, _ := createCompactBlock(t, propB, psB, metaDataB)
	require.False(t, cbA.Proposal.BlockID.Equals(cbB.Proposal.BlockID))

	applied := n1.handleCachedCompactBlock(cbB, "")
	require.False(t, applied, "conflicting cached proposal should be rejected")

	// B must not have been forwarded to the consensus proposal channel.
	select {
	case prop := <-n1.GetProposalChan():
		t.Fatalf("conflicting proposal was forwarded to consensus: %v", prop.Proposal)
	default:
	}

	// The stored entry must still be A's, with no parts from B mixed in and
	// without being marked as catchup.
	n1.pmtx.Lock()
	pd := n1.proposals[2][0]
	n1.pmtx.Unlock()
	require.NotNil(t, pd)
	require.True(t, cbA.Proposal.BlockID.Equals(pd.compactBlock.Proposal.BlockID))
	require.True(t, cbA.Proposal.BlockID.PartSetHeader.Equals(pd.block.Original().Header()))
	require.Empty(t, pd.block.BitArray().GetTrueIndices(), "no parts should have been added to A's part set")
	require.False(t, pd.catchup, "existing proposal should not be marked as catchup by a conflicting one")
}

// TestHandleCachedCompactBlockAllowsIdenticalDuplicate ensures an identical
// duplicate of an already stored proposal is still applied and forwarded.
func TestHandleCachedCompactBlockAllowsIdenticalDuplicate(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	reactors, leakedSwitches := createTestReactors(1, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	n1.SetConsensusState(2, 0, mockPubKey)

	cbA, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	require.True(t, n1.AddProposal(cbA))
	for len(n1.GetProposalChan()) > 0 {
		<-n1.GetProposalChan()
	}

	applied := n1.handleCachedCompactBlock(cbA, "")
	require.True(t, applied, "identical duplicate should still be applied")

	select {
	case prop := <-n1.GetProposalChan():
		require.True(t, cbA.Proposal.BlockID.Equals(prop.Proposal.BlockID))
	case <-time.After(5 * time.Second):
		t.Fatal("identical duplicate should have been forwarded to consensus")
	}

	n1.pmtx.Lock()
	pd := n1.proposals[2][0]
	n1.pmtx.Unlock()
	require.NotNil(t, pd)
	require.True(t, pd.catchup, "duplicate apply should mark the proposal as catchup")
}

func TestAddCommitment_ReplaceProposalData(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	nodes := 1
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "/tmp/test/add_commitment_replace_proposal_data")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r1 := reactors[0]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	firstProposal, firstPartset, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	firstPsh := firstPartset.Header()

	// set the first partset header
	r1.AddCommitment(firstProposal.Height, firstProposal.Round, &firstPsh)
	actualFirstPsh := r1.proposals[firstProposal.Height][firstProposal.Round].block.Original().Header()
	require.Equal(t, firstPartset.Total(), actualFirstPsh.Total)
	require.Equal(t, firstPsh.Hash, actualFirstPsh.Hash)

	// replace the existing partset header with a new one
	secondProposal, secondPartset, _, _ := createTestProposal(t, sm, pv, 1, 0, 10, 1000000)
	secondPsh := secondPartset.Header()
	r1.AddCommitment(secondProposal.Height, secondProposal.Round, &secondPsh)

	// verify if the partset header got updated
	actualSecondPsh := r1.proposals[secondProposal.Height][secondProposal.Round].block.Original().Header()
	assert.Equal(t, secondPartset.Total(), actualSecondPsh.Total)
	assert.Equal(t, secondPsh.Hash, actualSecondPsh.Hash)
}

// TestPruneServesCommittedBlockToParkedWants asserts that committing a block
// fills the catch-up stub for it and answers the wants peers parked on that stub.
func TestPruneServesCommittedBlockToParkedWants(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	server, requester := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, block, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	psh := ps.Header()

	// the server only holds an empty stub, so it parks the requester's want.
	server.AddCommitment(prop.Height, prop.Round, &psh)
	requester.AddCommitment(prop.Height, prop.Round, &psh)
	require.Eventually(t, func() bool {
		wants, has := server.getPeer(requester.self).GetWants(prop.Height, prop.Round)
		return has && !wants.IsEmpty()
	}, time.Second, 10*time.Millisecond)

	// the server commits the block without receiving it through propagation.
	server.store.SaveBlock(block, ps, testCommit(block, ps))
	server.Prune(prop.Height)

	require.Eventually(t, func() bool {
		_, parts, has := requester.GetProposal(prop.Height, prop.Round)
		return has && parts.IsComplete()
	}, 2*time.Second, 10*time.Millisecond)
}

// TestRetryWantsReRequestsAfterWrongBlockPart asserts that a catch-up want answered
// with another block's parts is asked again once the request expires.
func TestRetryWantsReRequestsAfterWrongBlockPart(t *testing.T) {
	setCatchupTimeout(t, 100*time.Millisecond)
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	requester, server := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	propX, psX, blockX, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	propY, psY, _, metaY := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	require.Equal(t, psX.Total(), psY.Total())

	// the server holds Y at the round the requester needs X for.
	cbY, parityY := createCompactBlock(t, propY, psY, metaY)
	require.True(t, server.AddProposal(cbY))
	_, partsY, _, has := server.getAllState(propY.Height, propY.Round, true)
	require.True(t, has)
	partsY.SetProposalData(psY, parityY)

	pshX := psX.Header()
	requester.AddCommitment(propX.Height, propX.Round, &pshX)
	require.Eventually(t, func() bool {
		reqs, has := requester.getPeer(server.self).GetRequests(propX.Height, propX.Round)
		return has && !reqs.IsEmpty()
	}, time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	_, parts, _ := requester.GetProposal(propX.Height, propX.Round)
	require.Zero(t, parts.Count(), "Y's parts must not verify against X")

	// once the server commits X, the next retry must reach it again.
	server.store.SaveBlock(blockX, psX, testCommit(blockX, psX))
	server.Prune(propX.Height)
	requester.retryWants()

	require.Eventually(t, func() bool {
		_, parts, has := requester.GetProposal(propX.Height, propX.Round)
		return has && parts.IsComplete()
	}, 2*time.Second, 10*time.Millisecond)
}

// TestRetryWantsWaitsForCatchupRequestExpiry asserts that a catch-up want still in flight
// to a peer is not sent again until the request expires.
func TestRetryWantsWaitsForCatchupRequestExpiry(t *testing.T) {
	setCatchupTimeout(t, time.Hour)
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	rp := addRecordingPeer(t, r, 0)
	peer := r.getPeer(rp.ID())
	peer.SetConsensusPeerState(&MockPeerStateEditor{height: 10})

	psh := types.PartSetHeader{Total: 4, Hash: cmtrand.Bytes(32)}
	r.AddCommitment(1, 0, &psh)
	require.Eventually(t, func() bool {
		reqs, has := peer.GetRequests(1, 0)
		return has && !reqs.IsEmpty()
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, 1, rp.sentWants())

	r.scan()
	require.Equal(t, 1, rp.sentWants(), "in-flight request is not sent again")

	setCatchupTimeout(t, 0)
	r.scan()
	require.Equal(t, 2, rp.sentWants(), "expired request is sent again")
}

// TestCatchupSkipsPeerBelowHeight asserts that a catch-up entry is not requested from a
// peer whose consensus height is below it.
func TestCatchupSkipsPeerBelowHeight(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	behind := addRecordingPeer(t, r, 0)
	r.getPeer(behind.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: 4})

	r.AddCommitment(5, 0, &types.PartSetHeader{Total: 4, Hash: cmtrand.Bytes(32)})
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, behind.sentWants())

	atHeight := addRecordingPeer(t, r, 0)
	r.getPeer(atHeight.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: 5})
	r.retryWants()
	require.Zero(t, behind.sentWants())
	require.Equal(t, 1, atHeight.sentWants())
}

// TestCommitOnDownloadingEntryLeavesItToScan asserts that a commit for a tip entry still
// being fetched marks it catch-up without requesting its parts again at once.
func TestCommitOnDownloadingEntryLeavesItToScan(t *testing.T) {
	reactors, prop, ps, _ := createTestCreatorsWithProposal(t, 2, 1, 2, 1000000)
	r, other := reactors[0], reactors[1]
	for _, rr := range reactors {
		rr.ticker.Stop()
	}
	psh := ps.Header()
	r.AddCommitment(prop.Height, prop.Round, &psh)
	time.Sleep(200 * time.Millisecond)
	reqs, has := r.getPeer(other.self).GetRequests(prop.Height, prop.Round)
	require.True(t, !has || reqs.IsEmpty(), "no immediate want for an entry being fetched")
	r.pmtx.Lock()
	catchup := r.proposals[prop.Height][prop.Round].catchup
	r.pmtx.Unlock()
	require.True(t, catchup)
}

// TestCommitRequestsOnlyItsEntry asserts that a commit requests its own entry at once
// and leaves another entry to the retry scan.
func TestCommitRequestsOnlyItsEntry(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	peers := []*recordingPeer{addRecordingPeer(t, r, 0), addRecordingPeer(t, r, 0), addRecordingPeer(t, r, 0)}
	for _, rp := range peers {
		r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: 10})
	}
	asked := func(height int64) (n int) {
		for _, rp := range peers {
			if reqs, has := r.getPeer(rp.ID()).GetRequests(height, 0); has && !reqs.IsEmpty() {
				n++
			}
		}
		return n
	}

	// small enough for one claimant, so the lower entry leaves room for a claimant above it.
	r.AddCommitment(1, 0, &types.PartSetHeader{Total: 4, Hash: cmtrand.Bytes(32)})
	require.Eventually(t, func() bool { return asked(1) > 0 }, time.Second, 10*time.Millisecond)
	r.AddCommitment(2, 0, &types.PartSetHeader{Total: 4, Hash: cmtrand.Bytes(32)})
	require.Eventually(t, func() bool { return asked(2) > 0 }, time.Second, 10*time.Millisecond)

	// once the lower claim expires, a pass over every entry would ask it of the free peer.
	for _, rp := range peers {
		if ps := r.getPeer(rp.ID()); ps.HasRequests(1, 0) {
			ageRequests(ps, 1, 0, 2*CatchupRequestTimeout)
			r.expireRequests(ps, 1, 0, nil)
		}
	}
	require.Zero(t, asked(1), "the older entry's claim expired")
	r.AddCommitment(3, 0, &types.PartSetHeader{Total: 4, Hash: cmtrand.Bytes(32)})
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, asked(1), "the older entry is not requested again")
}

// TestRecoveryPartForOlderRound asserts that a proven part answering a catch-up want is
// accepted after the reactor moved on to a later round of the same height.
func TestRecoveryPartForOlderRound(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r1, r2 := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	psh := ps.Header()
	r1.AddCommitment(prop.Height, 0, &psh)
	pubKey, err := pv.GetPubKey()
	require.NoError(t, err)
	r1.SetConsensusState(prop.Height, 1, pubKey)

	// the part answers a catch-up want, so it was requested from the peer
	r1.getPeer(r2.self).AddRequests(prop.Height, 0, createBitArray(int(ps.Total())*2, []int{0}))

	part := ps.GetPart(0)
	r1.handleRecoveryPart(r2.self, &proptypes.RecoveryPart{Height: prop.Height, Round: 0, Index: 0, Data: part.Bytes, Proof: &part.Proof})
	_, parts, has := r1.GetProposal(prop.Height, 0)
	require.True(t, has)
	require.True(t, parts.HasPart(0))
}

// TestRetryWantsFetchesOlderPartialProposalOnCommit asserts that a commit for a round whose
// proposal we hold without parts fetches them, even with a newer proposal cached.
func TestRetryWantsFetchesOlderPartialProposalOnCommit(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	requester, server := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	propX, psX, _, metaX := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	propY, psY, _, metaY := createTestProposal(t, sm, pv, 1, 1, 2, 1000000)
	cbX, parityX := createCompactBlock(t, propX, psX, metaX)
	cbY, _ := createCompactBlock(t, propY, psY, metaY)

	require.True(t, server.AddProposal(cbX))
	_, partsX, _, has := server.getAllState(propX.Height, propX.Round, true)
	require.True(t, has)
	partsX.SetProposalData(psX, parityX)

	// the requester holds X's compact block without parts and Y's newer proposal.
	require.True(t, requester.AddProposal(cbX))
	require.True(t, requester.AddProposal(cbY))
	pshX := psX.Header()
	requester.AddCommitment(propX.Height, propX.Round, &pshX)

	require.Eventually(t, func() bool {
		_, parts, has := requester.GetProposal(propX.Height, propX.Round)
		return has && parts.IsComplete()
	}, 2*time.Second, 10*time.Millisecond)
	part := <-requester.GetPartChan()
	require.Equal(t, propX.Round, part.Round)
}

// countingDB counts point reads.
type countingDB struct {
	dbm.DB
	reads atomic.Int64
}

func (d *countingDB) Get(key []byte) ([]byte, error) {
	d.reads.Add(1)
	return d.DB.Get(key)
}

func (d *countingDB) Has(key []byte) (bool, error) {
	d.reads.Add(1)
	return d.DB.Has(key)
}

// TestRecoveryPartReadsNoStore asserts that an unsolicited proven part for a
// committed height is dropped without reading the block store.
func TestRecoveryPartReadsNoStore(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r1, r2 := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, block, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	db := &countingDB{DB: dbm.NewMemDB()}
	r1.pmtx.Lock()
	r1.store = store.NewBlockStore(db)
	r1.pmtx.Unlock()
	r1.store.SaveBlock(block, ps, testCommit(block, ps))
	pubKey, err := pv.GetPubKey()
	require.NoError(t, err)
	r1.SetConsensusState(prop.Height+1, 0, pubKey)

	before := db.reads.Load()
	for i := range ps.Total() {
		part := ps.GetPart(int(i))
		r1.handleRecoveryPart(r2.self, &proptypes.RecoveryPart{Height: prop.Height, Round: 0, Index: i, Data: part.Bytes, Proof: &part.Proof})
	}
	require.Equal(t, before, db.reads.Load())
	_, _, has, _ := r1.getCachedState(prop.Height, 0, true)
	require.False(t, has)
}

func testCommit(block *types.Block, ps *types.PartSet) *types.Commit {
	return &types.Commit{
		Height:     block.Height,
		BlockID:    types.BlockID{Hash: block.Hash(), PartSetHeader: ps.Header()},
		Signatures: []types.CommitSig{types.NewCommitSigAbsent()},
	}
}

// signedCompactBlock returns a compact block for the given height and round
// whose proposal and compact block signatures come from signer.
func signedCompactBlock(t *testing.T, sm state.State, pv types.PrivValidator, signer types.MockPV, height int64, round int32) *proptypes.CompactBlock {
	prop, ps, _, metaData := createTestProposal(t, sm, pv, height, round, 2, 1000000)

	protoProp := prop.ToProto()
	require.NoError(t, signer.SignProposal(TestChainID, protoProp))
	prop.Signature = protoProp.Signature

	cb, _ := createCompactBlock(t, prop, ps, metaData)
	signBytes, err := cb.SignBytes()
	require.NoError(t, err)
	sig, err := signer.SignRawBytes(TestChainID, CompactBlockUID, signBytes)
	require.NoError(t, err)
	cb.Signature = sig
	return cb
}

// captureLogger records log messages so tests can assert on them.
type captureLogger struct {
	mtx     sync.Mutex
	entries []string
}

func (l *captureLogger) record(msg string) {
	l.mtx.Lock()
	l.entries = append(l.entries, msg)
	l.mtx.Unlock()
}

func (l *captureLogger) Trace(msg string, _ ...interface{}) { l.record(msg) }
func (l *captureLogger) Debug(msg string, _ ...interface{}) { l.record(msg) }
func (l *captureLogger) Info(msg string, _ ...interface{})  { l.record(msg) }
func (l *captureLogger) Error(msg string, _ ...interface{}) { l.record(msg) }
func (l *captureLogger) With(_ ...interface{}) log.Logger   { return l }

func (l *captureLogger) count(msg string) int {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	n := 0
	for _, e := range l.entries {
		if e == msg {
			n++
		}
	}
	return n
}

// TestSetConsensusStateReplaysCachedProposalOnce asserts that installing the
// height, round, and proposer atomically replays a cached proposal exactly
// once, against the complete state.
func TestSetConsensusStateReplaysCachedProposalOnce(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1, n2 := reactors[0], reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// both nodes at height 1, round 0 with the round-0 proposer.
	for _, r := range reactors {
		r.SetConsensusState(1, 0, mockPubKey)
	}

	// a round-1 proposal from a proposer different from the round-0 proposer.
	roundOneProposer := types.NewMockPV()
	cb := signedCompactBlock(t, sm, pv, roundOneProposer, 1, 1)

	// while n1 is at round 0, the proposal fails validation and is cached.
	n1.handleCompactBlock(cb, n2.self, false)
	require.NotNil(t, n1.GetUnverifiedProposal(1), "round-1 proposal should be cached")
	_, _, has := n1.GetProposal(1, 1)
	require.False(t, has)

	logger := &captureLogger{}
	n1.SetLogger(logger)

	// transition to round 1 with the round-1 proposer.
	pub, err := roundOneProposer.GetPubKey()
	require.NoError(t, err)
	n1.SetConsensusState(1, 1, pub)

	// the cached proposal was validated once against the complete state and
	// accepted.
	_, _, has = n1.GetProposal(1, 1)
	require.True(t, has, "cached proposal should be applied")
	require.Zero(t, logger.count("cached proposal failed validation"),
		"the cached proposal must not be validated against a partially updated state")
	require.Equal(t, 1, logger.count("applying cached proposal from catchup"),
		"cached proposal should be applied exactly once")
}

func defaultTestP2PConf() *cfg.P2PConfig {
	p2pCfg := cfg.DefaultP2PConfig()
	p2pCfg.SendRate = 100000000
	p2pCfg.RecvRate = 100000000
	return p2pCfg
}

func createCompactBlock(
	t testing.TB,
	prop *types.Proposal,
	ps *types.PartSet,
	metaData []proptypes.TxMetaData,
) (*proptypes.CompactBlock, *types.PartSet) {
	parityBlock, lastLen, err := types.Encode(ps, types.BlockPartSizeBytes)
	require.NoError(t, err)

	partHashes := extractHashes(ps, parityBlock)
	proofs := extractProofs(ps, parityBlock)
	cb := &proptypes.CompactBlock{
		Proposal:    *prop,
		LastLen:     uint32(lastLen),
		Signature:   cmtrand.Bytes(64), // todo: sign the proposal with a real signature
		BpHash:      parityBlock.Hash(),
		Blobs:       metaData,
		PartsHashes: partHashes,
	}
	cb.SetProofCache(proofs)
	return cb, parityBlock
}

// TestHandleCachedCompactBlockForwardsOnce ensures a cached proposal is
// forwarded to consensus at most once, however often it is applied.
func TestHandleCachedCompactBlockForwardsOnce(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	reactors, leakedSwitches := createTestReactors(1, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	n1.SetConsensusState(2, 0, mockPubKey)

	cb, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	require.True(t, n1.AddProposal(cb))
	for len(n1.GetProposalChan()) > 0 {
		<-n1.GetProposalChan()
	}

	for i := 0; i < 10; i++ {
		require.True(t, n1.handleCachedCompactBlock(cb, ""))
	}

	select {
	case prop := <-n1.GetProposalChan():
		require.True(t, cb.Proposal.BlockID.Equals(prop.Proposal.BlockID))
	case <-time.After(5 * time.Second):
		t.Fatal("cached proposal should have been forwarded to consensus")
	}
	select {
	case prop := <-n1.GetProposalChan():
		t.Fatalf("cached proposal was forwarded more than once: %v", prop.Proposal)
	case <-time.After(200 * time.Millisecond):
	}
}

// stopSwitchesOnCleanup stops the switches (and so their reactors) when the
// test ends, so goroutines blocked on a reactor's channels exit.
func stopSwitchesOnCleanup(t *testing.T, switches []*p2p.Switch) {
	t.Cleanup(func() {
		for _, s := range switches {
			_ = s.Stop()
		}
	})
}

// TestCachedCompactBlockRetryAsksOnlyMissing asserts that the retry after a cached compact
// block is applied asks only for the originals the entry lacks, not ones it holds.
func TestCachedCompactBlockRetryAsksOnlyMissing(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 2)
	h, round, total := cb.Proposal.Height, cb.Proposal.Round, int(parts.Total())
	entry := tipEntry(r, h, round)
	for _, i := range []int{0, total - 1} {
		_, err := entry.block.AddOriginalPart(parts.GetPart(i))
		require.NoError(t, err)
	}
	for _, rp := range peers {
		setRate(r.getPeer(rp.ID()), 100)
	}
	r.pmtx.Lock()
	entry.catchup = true
	r.pmtx.Unlock()
	r.deliverCachedCompactBlock(cb, entry, false)
	var asked []int
	for _, rp := range peers {
		if reqs, ok := r.getPeer(rp.ID()).GetRequests(h, round); ok {
			asked = append(asked, reqs.GetTrueIndices()...)
		}
	}
	slices.Sort(asked)
	want := make([]int, 0, total-2)
	for i := 1; i < total-1; i++ {
		want = append(want, i)
	}
	require.Equal(t, want, asked)
}

// TestHandleCachedCompactBlockDoesNotBlock ensures applying a cached proposal
// returns even when consensus is not draining the proposal or part channels,
// since it runs on the consensus receive routine.
func TestHandleCachedCompactBlockDoesNotBlock(t *testing.T) {
	tests := []struct {
		name string
		// fill is the channel to fill before applying the cached proposal.
		fill func(r *Reactor)
	}{
		{
			name: "full proposal channel",
			fill: func(r *Reactor) {
				for len(r.proposalChan) < cap(r.proposalChan) {
					r.proposalChan <- ProposalAndSrc{}
				}
			},
		},
		{
			name: "full part channel",
			fill: func(r *Reactor) {
				for len(r.partChan) < cap(r.partChan) {
					r.partChan <- types.PartInfo{}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p2pCfg := defaultTestP2PConf()
			reactors, switches := createTestReactors(1, p2pCfg, false, "")
			stopSwitchesOnCleanup(t, switches)
			n1 := reactors[0]

			cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
			t.Cleanup(func() {
				cleanup(t)
			})

			n1.SetConsensusState(2, 0, mockPubKey)

			// put the block's transactions in the mempool so that applying
			// the cached proposal recovers parts and sends them to partChan.
			prop, ps, block, metaData := createTestProposal(t, sm, pv, 2, 0, 10, int(types.BlockPartSizeBytes/3))
			mp, ok := n1.mempool.(*mockMempool)
			require.True(t, ok)
			for _, tx := range block.Txs {
				mp.AddTx(tx)
			}
			cb, _ := createCompactBlock(t, prop, ps, metaData)
			require.True(t, n1.AddProposal(cb))

			tt.fill(n1)

			done := make(chan bool, 1)
			go func() {
				done <- n1.handleCachedCompactBlock(cb, "")
			}()
			select {
			case applied := <-done:
				require.True(t, applied)
			case <-time.After(5 * time.Second):
				t.Fatal("handleCachedCompactBlock blocked on a full channel")
			}
		})
	}
}

// TestAddBlockServesWants asserts that a block handed over by consensus answers wants
// parked on a stub for it and replaces another block's entry at that round, unless it is our proposal.
func TestAddBlockServesWants(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	propX, psX, _, metaX := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	propY, psY, _, metaY := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	pshX := psX.Header()

	completeFn := func(r *Reactor) func() bool {
		return func() bool {
			_, parts, has := r.GetProposal(propX.Height, propX.Round)
			return has && parts.IsComplete() && parts.HasHeader(pshX)
		}
	}

	t.Run("parked want", func(t *testing.T) {
		reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
		stopSwitchesOnCleanup(t, leakedSwitches)
		server, requester := reactors[0], reactors[1]
		server.AddCommitment(propX.Height, propX.Round, &pshX)
		requester.AddCommitment(propX.Height, propX.Round, &pshX)
		require.Eventually(t, func() bool {
			wants, has := server.getPeer(requester.self).GetWants(propX.Height, propX.Round)
			return has && !wants.IsEmpty()
		}, time.Second, 10*time.Millisecond)

		server.AddBlock(propX.Height, propX.Round, psX)
		require.Eventually(t, completeFn(requester), 2*time.Second, 10*time.Millisecond)
	})

	t.Run("replaces another block", func(t *testing.T) {
		reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
		stopSwitchesOnCleanup(t, leakedSwitches)
		server, requester := reactors[0], reactors[1]
		cbY, parityY := createCompactBlock(t, propY, psY, metaY)
		require.True(t, server.AddProposal(cbY))
		_, partsY, _, has := server.getAllState(propY.Height, propY.Round, true)
		require.True(t, has)
		partsY.SetProposalData(psY, parityY)

		server.AddBlock(propX.Height, propX.Round, psX)
		require.True(t, completeFn(server)())
		requester.AddCommitment(propX.Height, propX.Round, &pshX)
		require.Eventually(t, completeFn(requester), 2*time.Second, 10*time.Millisecond)
	})

	t.Run("own proposal keeps another block", func(t *testing.T) {
		reactors, leakedSwitches := createTestReactors(1, defaultTestP2PConf(), false, "")
		stopSwitchesOnCleanup(t, leakedSwitches)
		r := reactors[0]
		cbY, _ := createCompactBlock(t, propY, psY, metaY)
		require.True(t, r.AddProposal(cbY))

		r.AddProposedBlock(propX.Height, propX.Round, psX)
		_, parts, has := r.GetProposal(propY.Height, propY.Round)
		require.True(t, has)
		require.True(t, parts.HasHeader(psY.Header()))
	})

	t.Run("keeps forwarded", func(t *testing.T) {
		reactors, leakedSwitches := createTestReactors(1, defaultTestP2PConf(), false, "")
		stopSwitchesOnCleanup(t, leakedSwitches)
		r := reactors[0]
		cbX, _ := createCompactBlock(t, propX, psX, metaX)
		require.True(t, r.AddProposal(cbX))
		require.True(t, r.claimForward(cbX))

		r.AddBlock(propX.Height, propX.Round, psX)
		require.True(t, completeFn(r)())
		require.False(t, r.claimForward(cbX), "the proposal was forwarded a second time")
	})
}

// TestAddBlockReplacingAnotherBlockDropsPeerRound asserts that peers' wants and
// requests for the replaced block's round are dropped with it.
func TestAddBlockReplacingAnotherBlockDropsPeerRound(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	propX, psX, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	propY, psY, _, metaY := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	reactors, switches := createTestReactors(1, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	cbY, _ := createCompactBlock(t, propY, psY, metaY)
	require.True(t, r.AddProposal(cbY))
	ps := r.getPeer(addRecordingPeer(t, r, 1_000_000).ID())
	h, round := propY.Height, propY.Round
	ba := bits.NewBitArray(int(psY.Total() * 2))
	ba.SetIndex(0, true)
	ps.AddWants(h, round, ba)
	ps.AddRequests(h, round, ba)
	ps.SetRemainingRequests(h, round, 1)

	r.AddBlock(propX.Height, propX.Round, psX)
	_, hasWants := ps.GetWants(h, round)
	_, hasRequests := ps.GetRequests(h, round)
	require.False(t, hasWants)
	require.False(t, hasRequests)
	require.Zero(t, ps.GetRemainingRequests(h, round))
}

// TestAddBlockCompletesEntry asserts that AddBlock completing an entry keeps its
// compact block and catchup flag, and ignores an incomplete part set.
func TestAddBlockCompletesEntry(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, ps, _, meta := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	psh := ps.Header()
	newEntry := func(t *testing.T) (*Reactor, *proptypes.CompactBlock) {
		reactors, switches := createTestReactors(1, defaultTestP2PConf(), false, "")
		stopSwitchesOnCleanup(t, switches)
		cb, _ := createCompactBlock(t, prop, ps, meta)
		require.True(t, reactors[0].AddProposal(cb))
		reactors[0].AddCommitment(prop.Height, prop.Round, &psh) // marks it catchup
		return reactors[0], cb
	}
	entry := func(r *Reactor) *proposalData {
		r.pmtx.Lock()
		defer r.pmtx.Unlock()
		return r.proposals[prop.Height][prop.Round]
	}

	t.Run("complete", func(t *testing.T) {
		r, cb := newEntry(t)
		r.AddBlock(prop.Height, prop.Round, ps)
		got, parts, has := r.GetProposal(prop.Height, prop.Round)
		require.True(t, has)
		require.True(t, parts.IsComplete())
		require.Equal(t, cb.Proposal, *got)
		require.True(t, entry(r).catchup)
	})

	t.Run("incomplete", func(t *testing.T) {
		r, _ := newEntry(t)
		before := entry(r)
		partial := types.NewPartSetFromHeader(psh, types.BlockPartSizeBytes)
		added, err := partial.AddPart(ps.GetPart(0))
		require.NoError(t, err)
		require.True(t, added)
		r.AddBlock(prop.Height, prop.Round, partial)
		require.Same(t, before, entry(r))
		r.AddBlock(prop.Height, prop.Round, nil)
		require.Same(t, before, entry(r))
		require.False(t, entry(r).block.IsComplete())
	})
}

// TestAddCommitmentForHeldPartSetDoesNotAllocate asserts that a repeated
// AddCommitment for the part set an entry already holds builds no new part set.
// Consensus calls it on every commit of a block it does not hold.
func TestAddCommitmentForHeldPartSetDoesNotAllocate(t *testing.T) {
	// A reactor that is not started and has no switch runs no background
	// work, so the process-wide count below is the calls' own allocations.
	r := NewReactor("self", Config{Store: store.NewBlockStore(dbm.NewMemDB())})
	t.Cleanup(r.cancel)
	psh := types.PartSetHeader{Total: 64, Hash: cmtrand.Bytes(32)}
	r.AddCommitment(1, 0, &psh)

	// One rebuilt part set of 64 parts is about 4 MiB, so the limit is far
	// below one rebuild and far above any unrelated allocation.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < 10; i++ {
		r.AddCommitment(1, 0, &psh)
	}
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "a repeated AddCommitment built a new part set")
}

// pebbleBlockStore returns a block store on PebbleDB, the backend nodes run
// on. PebbleDB panics on a read after Close; MemDB does not.
func pebbleBlockStore(t *testing.T) *store.BlockStore {
	t.Helper()
	db, err := dbm.NewDB("blockstore", dbm.PebbleDBBackend, t.TempDir())
	require.NoError(t, err)
	return store.NewBlockStore(db)
}

// setStore replaces the block store of a running reactor. The retry loop
// reads the store under pmtx.
func setStore(r *Reactor, bs *store.BlockStore) {
	r.pmtx.Lock()
	defer r.pmtx.Unlock()
	r.store = bs
}

// TestPruneAfterStopDoesNotReadStore asserts that a commit that lands after
// the reactor stopped does not read the block store: the node closes the
// store after it stops the reactors, and a read on a closed store panics.
func TestPruneAfterStopDoesNotReadStore(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	server := reactors[0]
	setStore(server, pebbleBlockStore(t))
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, block, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	server.store.SaveBlock(block, ps, testCommit(block, ps))

	require.NoError(t, server.Stop())
	require.NoError(t, server.store.Close())

	server.Prune(prop.Height)
	// a read of the closed store would panic on its own goroutine.
	time.Sleep(200 * time.Millisecond)
}

// TestStopWaitsForServeCommitted asserts that stopping the reactor waits for
// a running serveCommitted, so the node cannot close the block store under it.
func TestStopWaitsForServeCommitted(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	server := reactors[0]
	setStore(server, pebbleBlockStore(t))
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, block, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	psh := ps.Header()
	server.AddCommitment(prop.Height, prop.Round, &psh)
	server.store.SaveBlock(block, ps, testCommit(block, ps))

	// hold serveCommitted between its two reads of the store.
	server.pmtx.Lock()
	server.goServeCommitted(prop.Height)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		assert.NoError(t, server.Stop())
		assert.NoError(t, server.store.Close())
	}()
	select {
	case <-stopped:
		server.pmtx.Unlock()
		t.Fatal("Stop returned while serveCommitted was running")
	case <-time.After(200 * time.Millisecond):
	}

	server.pmtx.Unlock()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after serveCommitted finished")
	}
}
