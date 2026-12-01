package propagation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
)

// tipEntry returns the entry at height and round.
func tipEntry(r *Reactor, height int64, round int32) *proposalData {
	r.pmtx.Lock()
	defer r.pmtx.Unlock()
	return r.proposals[height][round]
}

// parityHave announces the first parity part of cb.
func parityHave(cb *proptypes.CompactBlock) (*proptypes.HaveParts, int) {
	index := len(cb.PartsHashes) / 2
	return &proptypes.HaveParts{Height: cb.Proposal.Height, Round: cb.Proposal.Round,
		Parts: []proptypes.PartMetaData{{Index: uint32(index), Hash: cb.PartsHashes[index]}}}, index
}

// askedIndex reports whether any want sent to rp asks for index.
func askedIndex(rp *recordingPeer, index int) bool {
	for _, want := range rp.sentWantMsgs() {
		ba := new(bits.BitArray)
		ba.FromProto(&want.Parts)
		if ba.GetIndex(index) {
			return true
		}
	}
	return false
}

// TestHavesSkipParityOfPeerAbove asserts that a parity part is not asked of a peer above the
// entry's height, whose store holds originals only, while an original is, and that the parity
// part is asked of a peer at the height.
func TestHavesSkipParityOfPeerAbove(t *testing.T) {
	r, peers, cb, _ := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 1})
	for _, rp := range peers {
		ps := r.getPeer(rp.ID())
		t.Cleanup(ps.cancel)
		go r.requestFromPeer(ps)
	}
	parity, index := parityHave(cb)
	original := &proptypes.HaveParts{Height: h, Round: round, Parts: []proptypes.PartMetaData{{Index: 0, Hash: cb.PartsHashes[0]}}}
	r.handleHaves(peers[0].ID(), parity)
	r.handleHaves(peers[0].ID(), original)
	require.Eventually(t, func() bool { return askedIndex(peers[0], 0) }, time.Second, 5*time.Millisecond)
	require.False(t, askedIndex(peers[0], index), "a peer above the height serves no parity")

	r.handleHaves(peers[1].ID(), parity)
	require.Eventually(t, func() bool { return askedIndex(peers[1], index) }, time.Second, 5*time.Millisecond)
}

// TestStalledScanSkipsExpiry reproduces a resume after SIGSTOP, with 20 s old tip requests:
// the first scan expires nothing, so no have asks again, and the next one expires them. A
// scan after a short gap expires at once.
func TestStalledScanSkipsExpiry(t *testing.T) {
	for _, stalled := range []bool{true, false} {
		r, peers, cb, total := newTipFixture(t, 2)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		holder, announcer := r.getPeer(peers[0].ID()), r.getPeer(peers[1].ID())
		asked := createBitArray(total, []int{0, 1, 2})
		holder.AddRequests(h, round, asked)
		announcer.AddHaves(h, round, asked)
		ageRequests(holder, h, round, 20*time.Second)
		gap := 100 * time.Millisecond
		if stalled {
			gap = 5 * time.Second
		}
		r.lastScan.Store(time.Now().Add(-gap).UnixNano())
		r.scan()
		reqs, _ := holder.OutstandingRequests(h, round)
		if !stalled {
			require.True(t, reqs.IsEmpty(), "a scan after a short gap expires")
			require.NotEmpty(t, announcer.receivedHaves)
			continue
		}
		require.Equal(t, []int{0, 1, 2}, reqs.GetTrueIndices(), "the scan after a stall expires nothing")
		require.Empty(t, announcer.receivedHaves)
		require.Zero(t, peers[0].sentWants()+peers[1].sentWants())

		r.scan()
		reqs, _ = holder.OutstandingRequests(h, round)
		require.True(t, reqs.IsEmpty(), "the stalled requests expire a scan later")
	}
}

// TestSlowScanKeepsExpiry asserts that the stall gap runs from the end of the last scan: a
// scan slower than the request timeout must not turn expiry off for the next one.
func TestSlowScanKeepsExpiry(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	holder := r.getPeer(peers[0].ID())
	r.tipHandoff.Store(false) // the slow scan would hand the idle tip to the claim pass
	locked := make(chan struct{})
	go func() {
		r.claimMtx.Lock()
		close(locked)
		time.Sleep(r.requestTimeout + 200*time.Millisecond)
		r.claimMtx.Unlock()
	}()
	<-locked
	r.scan() // waits for the claim lock
	holder.AddRequests(h, round, createBitArray(total, []int{0}))
	ageRequests(holder, h, round, 20*time.Second)
	r.scan()
	reqs, _ := holder.OutstandingRequests(h, round)
	require.True(t, reqs.IsEmpty())
}
