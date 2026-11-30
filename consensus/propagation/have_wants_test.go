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
	reactors, _ := createTestReactors(nodes, p2pCfg, false, "")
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
	reactors, _ := createTestReactors(nodes, p2pCfg, false, "")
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
	n1.store.SaveBlock(block, ps, &types.Commit{Height: 1})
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

// TestFailedDecodeFallsBackToRequestingOriginals checks that a node whose
// decode failed, because the compact block it holds has a wrong last part
// length, requests the missing original from a peer and completes the block.
func TestFailedDecodeFallsBackToRequestingOriginals(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	victim, honest := reactors[0], reactors[1]
	victim.requestTimeout = 100 * time.Millisecond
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

	// on v0.42.x a failed Decode keeps none of the rebuilt originals, so after
	// the fallback every original is missing and still counts as remaining.
	require.False(t, victimParts.IsComplete())
	require.Len(t, victimParts.MissingOriginal().GetTrueIndices(), total)
	require.True(t, victimParts.MissingOriginal().GetIndex(lastOriginal))
	heldParts := len(victimParts.BitArray().GetTrueIndices())
	require.Equal(t, int32(total), countRemainingParts(int(victimParts.Total()), heldParts), "the missing originals must still count as remaining")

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
	requested := func(index int) bool {
		reqs, has := peer.GetRequests(1, 0)
		return has && reqs.GetIndex(index)
	}
	require.Eventually(t, func() bool {
		return requested(originalIndex)
	}, 2*time.Second, 10*time.Millisecond, "the original part was never requested")
	require.False(t, requested(parityIndex), "the parity part must not be requested")
}

// TestFailedParityCheckForwardsRebuiltOriginals checks that originals a decode
// rebuilt before its parity check failed still reach consensus. Here the
// proposer committed to parity whose last part is wrong, so the other parity
// parts rebuild valid originals but the re-encoded parity does not match.
func TestFailedParityCheckForwardsRebuiltOriginals(t *testing.T) {
	reactors, switches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, switches)
	victim, sender := reactors[0], reactors[1]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	prop, ps, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	total := int(ps.Total())
	require.Greater(t, total, 1)

	// commit to parity whose last part is wrong.
	parity, lastLen, err := types.Encode(ps, types.BlockPartSizeBytes)
	require.NoError(t, err)
	var parityBytes []byte
	for i := 0; i < int(parity.Total()); i++ {
		parityBytes = append(parityBytes, parity.GetPart(i).Bytes...)
	}
	parityBytes[len(parityBytes)-1] ^= 0xFF
	badParity, err := types.NewPartSetFromData(parityBytes, types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.Equal(t, parity.Total(), badParity.Total())
	cb := &proptypes.CompactBlock{
		BpHash:      badParity.Hash(),
		LastLen:     uint32(lastLen),
		Blobs:       metaData,
		PartsHashes: extractHashes(ps, badParity),
		Proposal:    *prop,
	}
	cb.SetProofCache(extractProofs(ps, badParity))
	signBytes, err := cb.SignBytes()
	require.NoError(t, err)
	cb.Signature, err = mockPrivVal.SignRawBytes("test", CompactBlockUID, signBytes)
	require.NoError(t, err)

	require.True(t, victim.AddProposal(cb))
	_, victimParts, _, has := victim.getAllState(1, 0, false)
	require.True(t, has)

	// one original and every parity part but the bad one: enough to decode.
	indexes := []int{0}
	for i := 0; i < total-1; i++ {
		indexes = append(indexes, total+i)
	}
	victim.getPeer(sender.self).AddRequests(1, 0, createBitArray(2*total, indexes))
	for _, index := range indexes {
		data := ps.GetPart(0).Bytes
		if index >= total {
			data = badParity.GetPart(index - total).Bytes
		}
		victim.handleRecoveryPart(sender.self, &proptypes.RecoveryPart{Height: 1, Round: 0, Index: uint32(index), Data: data})
	}

	require.True(t, victimParts.IsComplete(), "the decode rebuilt every original")
	require.Equal(t, total, len(victimParts.BitArray().GetTrueIndices()), "only the originals count")

	forwarded := map[uint32]bool{}
	deadline := time.After(2 * time.Second)
	for len(forwarded) < total {
		select {
		case p := <-victim.partChan:
			forwarded[p.Index] = true
		case <-deadline:
			t.Fatalf("consensus got %d of %d originals", len(forwarded), total)
		}
	}
}
