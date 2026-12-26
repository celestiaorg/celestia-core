package propagation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/cometbft/cometbft/config"
	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

func TestInvalidHavePartHash(t *testing.T) {
	t.Skip("skipping TestInvalidHavePartHash until the issue is fixed")
	p2pCfg := cfg.DefaultP2PConfig()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r1, r2 := reactors[0], reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})
	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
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

	added := r1.AddProposal(cb)
	require.True(t, added)

	// make sure the peers are connected
	p1 := r1.getPeer(r2.self)
	require.NotNil(t, p1)

	// send a valid have
	haves := &proptypes.HaveParts{
		Height: prop.Height,
		Round:  prop.Round,
		Parts:  []proptypes.PartMetaData{{Index: 0, Hash: partHashes[0]}},
	}
	r1.handleHaves(r2.self, haves)
	time.Sleep(100 * time.Millisecond)

	// make sure r1 processed the have and is still connected
	p1 = r1.getPeer(r2.self)
	require.NotNil(t, p1)
	p1Haves, has := p1.GetHaves(prop.Height, prop.Round)
	require.True(t, has)
	assert.True(t, p1Haves.GetIndex(0))

	// send an invalid have
	haves = &proptypes.HaveParts{
		Height: prop.Height,
		Round:  prop.Round,
		Parts:  []proptypes.PartMetaData{{Index: 1, Hash: []byte{0x01}}},
	}
	r1.handleHaves(r2.self, haves)
	time.Sleep(100 * time.Millisecond)

	// make sure r1 disconnected from r2
	p1 = r1.getPeer(r2.self)
	assert.Nil(t, p1)
}

// TestHandleHavesDoesNotBlock verifies that handleHaves does not block the
// calling goroutine when the peer's receivedHaves channel is full. This is a
// regression test for a vulnerability where a missing default case in the
// select statement could allow a malicious peer to halt the propagation
// reactor's message-processing goroutine.
func TestHandleHavesDoesNotBlock(t *testing.T) {
	p2pCfg := cfg.DefaultP2PConfig()
	nodes := 2
	reactors, leakedSwitches := createTestReactors(nodes, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r1, r2 := reactors[0], reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})
	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	parityBlock, lastLen, err := types.Encode(ps, types.BlockPartSizeBytes)
	require.NoError(t, err)
	partHashes := extractHashes(ps, parityBlock)
	proofs := extractProofs(ps, parityBlock)
	cb := &proptypes.CompactBlock{
		Proposal:    *prop,
		LastLen:     uint32(lastLen),
		Signature:   cmtrand.Bytes(64),
		BpHash:      parityBlock.Hash(),
		Blobs:       metaData,
		PartsHashes: partHashes,
	}
	cb.SetProofCache(proofs)

	added := r1.AddProposal(cb)
	require.True(t, added)

	p1 := r1.getPeer(r2.self)
	require.NotNil(t, p1)

	// Fill the peer's receivedHaves channel to capacity.
	for i := 0; i < cap(p1.receivedHaves); i++ {
		p1.receivedHaves <- request{height: 1, round: 0, index: uint32(i % len(partHashes))}
	}
	require.Equal(t, cap(p1.receivedHaves), len(p1.receivedHaves))

	// Call handleHaves from a goroutine. With the default case, this should
	// return almost immediately. Without it, this would block indefinitely.
	done := make(chan struct{})
	go func() {
		defer close(done)
		haves := &proptypes.HaveParts{
			Height: prop.Height,
			Round:  prop.Round,
			Parts:  []proptypes.PartMetaData{{Index: 0, Hash: partHashes[0]}},
		}
		r1.handleHaves(r2.self, haves)
	}()

	select {
	case <-done:
		// handleHaves returned without blocking.
	case <-time.After(time.Second):
		t.Fatal("handleHaves blocked when receivedHaves channel was full")
	}
}

func TestCountRemainingParts(t *testing.T) {
	tests := []struct {
		name           string
		totalParts     int
		existingParts  int
		expectedResult int32
	}{
		{
			name:           "Exactly half parts - should need one more",
			totalParts:     10,
			existingParts:  5,
			expectedResult: 0,
		},
		{
			name:           "More than threshold - should need 0",
			totalParts:     10,
			existingParts:  7,
			expectedResult: 0,
		},
		{
			name:           "Exactly threshold - should need 0",
			totalParts:     8,
			existingParts:  4,
			expectedResult: 0,
		},
		{
			name:           "Zero existing parts - need full threshold",
			totalParts:     8,
			existingParts:  0,
			expectedResult: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := countRemainingParts(tt.totalParts, tt.existingParts)
			if got != tt.expectedResult {
				t.Errorf("countRemainingParts(%d, %d) = %d; want %d",
					tt.totalParts, tt.existingParts, got, tt.expectedResult)
			}
		})
	}
}

// TestHandleWantsTracksOnlyCachedRounds checks that wants for heights and
// rounds this node has no cached proposal for do not grow the peer's state,
// while a want for a committed block is still served from the block store.
func TestHandleWantsTracksOnlyCachedRounds(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	n1, n2 := reactors[0], reactors[1]
	require.Eventually(t, func() bool {
		return n1.getPeer(n2.self) != nil && n2.getPeer(n1.self) != nil
	}, 5*time.Second, 10*time.Millisecond)

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	// n1 has committed height 1 and moved on to height 2.
	prop, ps, block, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000)
	n1.store.SaveBlock(block, ps, testCommit(block, ps))
	n1.pmtx.Lock()
	n1.height = 2
	n1.pmtx.Unlock()

	combinedTotal := int(ps.Total()) * 2
	want := func(height int64, round int32) *proptypes.WantParts {
		parts := bits.NewBitArray(combinedTotal)
		parts.Fill()
		return &proptypes.WantParts{Height: height, Round: round, Prove: true, Parts: parts, MissingPartsCount: 1}
	}
	for r := int32(0); r < 100; r++ {
		n1.handleWants(n2.self, want(1, r))    // committed height, served from the store
		n1.handleWants(n2.self, want(2, r))    // current height, nothing cached
		n1.handleWants(n2.self, want(1000, r)) // far future height
	}

	peer := n1.getPeer(n2.self)
	require.NotNil(t, peer)
	peer.mtx.RLock()
	require.Empty(t, peer.state, "peer part state grew for uncached rounds")
	require.Empty(t, peer.remainingRequests, "peer request counters grew for uncached rounds")
	peer.mtx.RUnlock()

	// A node still waiting for the committed block catches up from n1's store.
	psh := ps.Header()
	n2.AddCommitment(prop.Height, prop.Round, &psh)
	require.Eventually(t, func() bool {
		_, parts, has := n2.GetProposal(prop.Height, prop.Round)
		return has && parts.IsComplete()
	}, 5*time.Second, 50*time.Millisecond)
}

// TestHandleWantsServesWhenPeerStateFull checks that a want for a cached
// proposal is still served when the peer's state is at its height cap and
// cannot track a request counter for it.
func TestHandleWantsServesWhenPeerStateFull(t *testing.T) {
	r, ps := newStoredBlockReactor(t)
	rp := addRecordingPeer(t, r, 1_000_000)

	r.pmtx.Lock()
	height := r.height + MaxPeerStateHeights
	round := int32(0)
	r.proposals[height] = map[int32]*proposalData{
		round: {block: proptypes.NewCombinedPartSetFromOriginal(ps, false)},
	}
	r.pmtx.Unlock()

	p := r.getPeer(rp.ID())
	require.NotNil(t, p)
	// fill the peer state with heights below the wanted one, so the cap
	// refuses it
	for h := r.height; h < height; h++ {
		require.True(t, p.SetRemainingRequests(h, round, 1))
	}

	parts := bits.NewBitArray(int(ps.Total()) * 2)
	parts.SetIndex(0, true)
	parts.SetIndex(1, true)
	r.handleWants(rp.ID(), &proptypes.WantParts{Height: height, Round: round, Parts: parts, MissingPartsCount: 1})

	require.Len(t, rp.sentParts(), 1, "want must be served, limited by its missing parts count")
	require.Zero(t, p.GetRemainingRequests(height, round))
	_, has := p.GetWants(height, round)
	require.False(t, has)
}

// TestRelayBuildsParityAfterCompleting checks that a relay builds parity once
// its originals complete and serves a want parked on it, without the proposer
// sending parity or the retry ticker.
func TestRelayBuildsParityAfterCompleting(t *testing.T) {
	reactors, switches := createTestReactors(3, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	proposer, relay, leaf := reactors[0], reactors[1], reactors[2]
	for _, r := range reactors {
		r.ticker.Stop()
	}
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	cb, ps, _, _ := testCompactBlock(t, sm, pv, 1, 0)
	for _, r := range reactors {
		require.True(t, r.AddProposal(cb))
	}
	total := int(ps.Total())
	_, relayParts, _, _ := relay.getAllState(1, 0, false)
	_, leafParts, _, _ := leaf.getAllState(1, 0, false)

	// the leaf misses its last original and wants the first parity part.
	for i := 0; i < total-1; i++ {
		_, err := leafParts.AddOriginalPart(ps.GetPart(i))
		require.NoError(t, err)
	}
	want := createBitArray(2*total, []int{total})
	leaf.getPeer(relay.self).AddRequests(1, 0, want)
	relay.handleWants(leaf.self, &proptypes.WantParts{Height: 1, Round: 0, Parts: want, MissingPartsCount: 1})

	originals := make([]int, total)
	for i := range originals {
		originals[i] = i
	}
	relay.getPeer(proposer.self).AddRequests(1, 0, createBitArray(2*total, originals))
	for i := 0; i < total; i++ {
		relay.handleRecoveryPart(proposer.self, &proptypes.RecoveryPart{Height: 1, Round: 0, Index: uint32(i), Data: ps.GetPart(i).Bytes})
	}
	require.Eventually(t, func() bool { return relayParts.Parity().IsComplete() }, 2*time.Second, 10*time.Millisecond, "the relay built no parity")
	require.Eventually(t, leafParts.IsComplete, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return leafParts.Parity().IsComplete() }, 2*time.Second, 10*time.Millisecond, "the leaf built no parity")
}

// TestFailedDecodeFallsBackToRequestingOriginals checks that a node whose
// decode failed, because the compact block it holds has a wrong last part
// length, requests the missing original from a peer and completes the block.
func TestFailedDecodeFallsBackToRequestingOriginals(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	victim, honest := reactors[0], reactors[1]
	// above RetryScanInterval, else every scan counts as after a stall and hands off nothing.
	victim.requestTimeout = 500 * time.Millisecond
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	honestCompactBlock, parity, _ := compactBlockFor(t, prop, ps, metaData)
	badCompactBlock, _, _ := compactBlockFor(t, prop, ps, metaData)
	require.Greater(t, badCompactBlock.LastLen, uint32(1))
	badCompactBlock.LastLen--
	total := int(ps.Total())
	lastOriginal := total - 1

	// the honest peer holds the whole block.
	require.True(t, honest.AddProposal(honestCompactBlock))
	_, honestParts, _, has := honest.getAllState(1, 0, false)
	require.True(t, has)
	honestParts.SetProposalData(ps, parity)

	// the victim got the bad compact block and then every parity part.
	require.True(t, victim.AddProposal(badCompactBlock))
	_, victimParts, _, has := victim.getAllState(1, 0, false)
	require.True(t, has)
	parityIndexes := make([]int, 0, total)
	for index := total; index < 2*total; index++ {
		parityIndexes = append(parityIndexes, index)
	}
	victim.getPeer(honest.self).AddRequests(1, 0, createBitArray(2*total, parityIndexes))
	for _, index := range parityIndexes {
		victim.handleRecoveryPart(honest.self, &proptypes.RecoveryPart{
			Height: 1,
			Round:  0,
			Index:  uint32(index),
			Data:   parity.GetPart(index - total).Bytes,
		})
	}

	// the decode rebuilt every original except the last one, which does not
	// match its hash when cut to the wrong length.
	require.False(t, victimParts.IsComplete())
	require.Equal(t, []int{lastOriginal}, victimParts.MissingOriginal().GetTrueIndices())
	heldParts := len(victimParts.BitArray().GetTrueIndices())
	require.Equal(t, int32(1), countRemainingParts(int(victimParts.Total()), heldParts), "the missing original must still count as remaining")

	victim.retryWants()

	require.Eventually(t, victimParts.IsComplete, 2*time.Second, 10*time.Millisecond, "the victim never fetched the missing original")
}

// TestParityHavesAreNotRequestedAfterFallback checks that a node whose part set
// fell back to originals does not request the parity parts a peer advertises,
// since it would drop them on arrival.
func TestParityHavesAreNotRequestedAfterFallback(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	node, advertiser := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	compactBlock, ps, _, _ := testCompactBlock(t, sm, pv, 1, 0)
	require.True(t, node.AddProposal(compactBlock))
	_, parts, _, has := node.getAllState(1, 0, false)
	require.True(t, has)
	parts.FallBackToOriginals()

	originalIndex := 0
	parityIndex := int(ps.Total())
	advertise := func(index int) {
		node.handleHaves(advertiser.self, &proptypes.HaveParts{
			Height: 1,
			Round:  0,
			Parts:  []proptypes.PartMetaData{{Index: uint32(index), Hash: compactBlock.PartsHashes[index]}},
		})
	}

	// haves are handled in order, so once the original is requested the
	// parity have before it was handled too.
	advertise(parityIndex)
	advertise(originalIndex)

	peer := node.getPeer(advertiser.self)
	require.Eventually(t, func() bool {
		return peer.Requested(1, 0, uint32(originalIndex))
	}, 2*time.Second, 10*time.Millisecond, "the original part was never requested")
	require.False(t, peer.Requested(1, 0, uint32(parityIndex)), "the parity part must not be requested")
}

// TestMempoolRecoveryServesParkedWants checks that a want parked for a part
// is served when that part is later rebuilt from the mempool.
func TestMempoolRecoveryServesParkedWants(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	relay, leaf := reactors[0], reactors[1]
	for _, r := range reactors {
		r.ticker.Stop()
	}
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, block, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, _, _ := compactBlockFor(t, prop, ps, metaData)
	require.True(t, relay.AddProposal(cb))
	require.True(t, leaf.AddProposal(cb))
	total := int(ps.Total())
	mid := total / 2

	want := createBitArray(2*total, []int{mid})
	leaf.getPeer(relay.self).AddRequests(1, 0, want)
	relay.handleWants(leaf.self, &proptypes.WantParts{Height: 1, Round: 0, Parts: want, MissingPartsCount: 1})
	// with the edge parts in hand, the mempool rebuild completes the block.
	_, relayParts, _, _ := relay.getAllState(1, 0, false)
	for _, i := range []int{0, total - 1} {
		_, err := relayParts.AddOriginalPart(ps.GetPart(i))
		require.NoError(t, err)
	}
	relay.mempool = mempoolWith(block.Txs)
	relay.recoverPartsFromMempool(cb)
	require.True(t, relayParts.IsComplete())

	_, leafParts, _, _ := leaf.getAllState(1, 0, false)
	require.Eventually(t, func() bool { return leafParts.HasPart(mid) }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return relayParts.Parity().IsComplete() }, 2*time.Second, 10*time.Millisecond, "the relay built no parity")
}
