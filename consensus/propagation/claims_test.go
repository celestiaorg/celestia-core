package propagation

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

// claimFixture is a catch-up entry for a real block with peers at its height and the
// retry scan stopped.
type claimFixture struct {
	r      *Reactor
	peers  []*recordingPeer
	parts  *types.PartSet
	entry  *proposalData
	height int64
}

// newClaimFixture returns a fixture with a fixed window and the given peers, each of which
// may claim, holding every part but missing.
func newClaimFixture(t *testing.T, peers, window int, missing ...int) *claimFixture {
	setRetryClaimants(t, max(peers, 1))
	setRetryWindow(t, window, window)
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	f := &claimFixture{r: r, parts: parts, height: prop.Height}
	f.entry = addCatchupEntry(r, prop.Height, 0, parts.Header())
	if missing != nil {
		skip := make(map[int]bool)
		for _, i := range missing {
			skip[i] = true
		}
		for i := 0; i < int(parts.Total()); i++ {
			if !skip[i] {
				_, err := f.entry.block.AddOriginalPart(parts.GetPart(i))
				require.NoError(t, err)
			}
		}
	}
	for i := 0; i < peers; i++ {
		f.addPeer(t, 10)
	}
	return f
}

func (f *claimFixture) addPeer(t *testing.T, height int64) *PeerState {
	rp := addRecordingPeer(t, f.r, 0)
	ps := f.r.getPeer(rp.ID())
	ps.SetConsensusPeerState(&MockPeerStateEditor{height: height})
	f.peers = append(f.peers, rp)
	return ps
}

func (f *claimFixture) ps(peer int) *PeerState { return f.r.getPeer(f.peers[peer].ID()) }

// asked returns the parts outstanding at the peer at height.
func (f *claimFixture) asked(peer int, height int64) []int {
	reqs, has := f.ps(peer).GetRequests(height, 0)
	if !has {
		return nil
	}
	return reqs.GetTrueIndices()
}

// deliver hands the reactor part i of the entry from the given peer.
func (f *claimFixture) deliver(peer, i int) {
	f.deliverAt(peer, f.height, i)
}

// deliverAt hands the reactor part i of the entry at height from the given peer.
func (f *claimFixture) deliverAt(peer int, height int64, i int) {
	part := f.parts.GetPart(i)
	f.r.handleRecoveryPart(f.peers[peer].ID(), &proptypes.RecoveryPart{Height: height, Round: 0, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
}

// age moves the peer's last request and requested part at height back by d.
func (f *claimFixture) age(peer int, height int64, d time.Duration) {
	ageRequests(f.ps(peer), height, 0, d)
}

// setRate makes n both the peer's rate and its held rate, see fillRate.
func setRate(ps *PeerState, n int) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	fillRate(ps, n, time.Now())
}

// fillRate replaces the peer's credited parts by rateSamples, or n if fewer, each 1/n s after
// the one before, the last at last, as if it had sent n. The caller must hold mtx.
func fillRate(ps *PeerState, n int, last time.Time) {
	ps.nCredits = 0
	if n == 0 {
		return
	}
	gap := time.Second / time.Duration(n)
	for i := range min(n, rateSamples) {
		ps.credits[i] = credit{at: last.Add(-time.Duration(min(n, rateSamples)-1-i) * gap), busy: gap}
	}
	ps.nCredits = n
}

func requireDisjoint(t *testing.T, a, b []int) {
	t.Helper()
	for _, x := range a {
		require.NotContains(t, b, x)
	}
}

// claimants returns the peers holding requests at height and every part asked of them.
func (f *claimFixture) claimants(height int64) (n int, all []int) {
	for i := range f.peers {
		if asked := f.asked(i, height); len(asked) > 0 {
			n++
			all = append(all, asked...)
		}
	}
	return n, all
}

// TestClaimWindowBoundsWant asserts that a catch-up want asks one peer for at most its
// window of the lowest missing parts.
func TestClaimWindowBoundsWant(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	require.Greater(t, int(f.parts.Total()), 4)
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
	require.Equal(t, 1, f.peers[0].sentWants())
}

// TestClaimantsHoldDisjointSlices asserts that at most the claimant limit of peers hold
// requests at an entry, each a disjoint window.
func TestClaimantsHoldDisjointSlices(t *testing.T) {
	f := newClaimFixture(t, 6, 4)
	setRetryClaimants(t, 4)
	require.Greater(t, int(f.parts.Total()), 6*4)
	f.r.retryWants()
	n, all := f.claimants(f.height)
	require.Equal(t, 4, n)
	require.ElementsMatch(t, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, all)

	f.r.retryWants()
	n, all = f.claimants(f.height)
	require.Equal(t, 4, n, "full windows are not topped up")
	require.Len(t, all, 16)
}

// TestCatchupDefaults asserts the shipped catch-up bounds: adaptive windows of 32 to 256
// parts, 8 claimants and a 2 s claim timeout.
func TestCatchupDefaults(t *testing.T) {
	require.Equal(t, 32, RetryWindowMin)
	require.Equal(t, 256, RetryWindowMax)
	require.Equal(t, 8, RetryClaimants)
	require.Equal(t, 2*time.Second, CatchupRequestTimeout)
}

// TestRefillAtHalfWindow asserts that a claimant is asked for the next unclaimed parts
// once half its window arrived, up to its window.
func TestRefillAtHalfWindow(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	t.Cleanup(f.ps(0).cancel)
	go f.r.requestFromPeer(f.ps(0))
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))

	f.deliver(0, 0)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, f.peers[0].sentWants(), "three of four outstanding is above half")

	f.deliver(0, 1)
	require.Eventually(t, func() bool { return f.peers[0].sentWants() == 2 }, time.Second, 5*time.Millisecond)
	require.Equal(t, []int{2, 3, 4, 5}, f.asked(0, f.height))
}

// TestSortedUnfinishedAscending asserts that the scan visits entries by ascending height,
// then round, although the cache is a map.
func TestSortedUnfinishedAscending(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	for _, h := range []int64{7, 3, 5, 1, 6, 2, 4} {
		addCatchupEntry(r, h, 0, types.PartSetHeader{Total: 4, Hash: []byte{byte(h)}})
	}
	addCatchupEntry(r, 4, 2, types.PartSetHeader{Total: 4, Hash: []byte{42}})
	entries := r.sortedUnfinished()
	got := make([][2]int64, 0, len(entries))
	for _, prop := range entries {
		got = append(got, [2]int64{prop.compactBlock.Proposal.Height, int64(prop.compactBlock.Proposal.Round)})
	}
	require.Equal(t, [][2]int64{{1, 0}, {2, 0}, {3, 0}, {4, 0}, {4, 2}, {5, 0}, {6, 0}, {7, 0}}, got)
}

// TestHigherEntryWaitsForLowerClaims asserts that an entry gains claimants only once no
// lower entry has unclaimed parts.
func TestHigherEntryWaitsForLowerClaims(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
	require.Empty(t, f.asked(0, next), "the lower entry still has unclaimed parts")

	setRetryWindow(t, 64, 64)
	setRate(f.ps(0), 100) // a backlog above both entries
	f.r.retryWants()
	require.Len(t, f.asked(0, f.height), int(f.parts.Total()))
	require.Len(t, f.asked(0, next), int(f.parts.Total()), "the lower entry is fully claimed")
}

// TestClaimExpiresOnlyIfAnotherPeerDelivered asserts that a claim expires after the
// timeout only if another peer sent a requested part meanwhile, else after twice it.
func TestClaimExpiresOnlyIfAnotherPeerDelivered(t *testing.T) {
	timeout := CatchupRequestTimeout
	t.Run("another peer delivered", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		first := f.asked(0, f.height)
		f.age(0, f.height, 3*timeout/2)
		f.r.scan()
		require.Equal(t, first, f.asked(0, f.height), "no peer delivered: the link may be stalled")

		f.deliver(1, f.asked(1, f.height)[0])
		f.r.scan()
		requireDisjoint(t, f.asked(0, f.height), first)
	})
	t.Run("global stall", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		first := f.asked(0, f.height)
		f.age(0, f.height, 2*timeout)
		f.r.scan()
		requireDisjoint(t, f.asked(0, f.height), first)
		require.False(t, f.ps(0).Claim(f.height, 0).refused)
	})
}

// TestRefillNeverAsksDeliveredPart asserts that a refill does not ask for a part another
// claimant delivered while the refill read the claims: added, then its request cleared.
func TestRefillNeverAsksDeliveredPart(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1)
	claimant, refiller, total := f.ps(0), f.ps(1), int(f.parts.Total())
	claimant.AddRequests(f.height, 0, createBitArray(2*total, []int{0}))
	refiller.AddRequests(f.height, 0, createBitArray(2*total, []int{1}))
	claimant.mtx.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.r.refill(refiller, f.height, 0)
	}()
	time.Sleep(100 * time.Millisecond) // the refill waits to read the claimant's claim
	_, err := f.entry.block.AddOriginalPart(f.parts.GetPart(0))
	require.NoError(t, err)
	claimant.state[f.height][0].requests.SetIndex(0, false)
	claimant.mtx.Unlock()
	<-done
	require.Zero(t, f.peers[1].sentWants(), "part 0 is held")
}

// TestRefusedOnlyWhenDeliveringElsewhere asserts that an expired peer is refused at an
// entry only if it sent parts at another entry meanwhile, until a late part arrives.
func TestRefusedOnlyWhenDeliveringElsewhere(t *testing.T) {
	f := newClaimFixture(t, 3, 4)
	f.r.retryWants()
	next := f.height + 1
	for _, peer := range []int{0, 1, 2} {
		f.age(peer, f.height, 3*CatchupRequestTimeout/2)
	}
	// peer 0 serves a higher entry, peer 1 delivers nothing, peer 2 delivers here.
	busy := f.ps(0)
	busy.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
	busy.ReceivedPart(next, 0, 0, time.Time{}, false, true)
	f.deliver(2, f.asked(2, f.height)[0])

	silent, busyAsked := f.asked(1, f.height), f.asked(0, f.height)
	f.r.scan()
	require.Empty(t, f.asked(0, f.height))
	require.True(t, busy.Claim(f.height, 0).refused)
	require.Equal(t, 1, f.peers[0].sentWants(), "a refused peer gets no new parts while others have room")
	require.False(t, f.ps(1).Claim(f.height, 0).refused)
	require.NotEmpty(t, f.asked(1, f.height), "an expired peer is asked for other parts")
	requireDisjoint(t, f.asked(1, f.height), silent)

	// a late part clears refused.
	f.deliver(0, busyAsked[0])
	require.False(t, busy.Claim(f.height, 0).refused)
}

// TestExpiredPartsAskedOfAnotherPeer asserts that parts expired at a peer are asked of a
// different peer, and of the same peer only when it is alone.
func TestExpiredPartsAskedOfAnotherPeer(t *testing.T) {
	for range 8 {
		f := newClaimFixture(t, 1, 4, 0, 1, 2, 3)
		f.r.retryWants()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
		f.addPeer(t, 10)
		f.age(0, f.height, 2*CatchupRequestTimeout)
		f.r.scan()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(1, f.height))
		require.Empty(t, f.asked(0, f.height))
		require.Equal(t, 1, f.peers[0].sentWants())
	}

	f := newClaimFixture(t, 1, 4, 0, 1, 2, 3)
	f.r.retryWants()
	f.age(0, f.height, 2*CatchupRequestTimeout)
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height), "a lone peer is asked again")
}

// TestLowerEntryPartsHoldHigherClaim asserts that a peer still sending parts of a lower
// entry keeps its claim at a higher one, which expires once it stops.
func TestLowerEntryPartsHoldHigherClaim(t *testing.T) {
	f := newClaimFixture(t, 2, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps := f.ps(0)
	ps.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	f.age(0, next, 3*CatchupRequestTimeout)
	f.age(0, f.height, 3*CatchupRequestTimeout)
	f.deliver(0, 0) // still draining the lower entry
	f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{4}))
	f.deliver(1, 4) // another peer delivers

	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, next), "the higher claim waits behind the lower one")

	f.age(0, f.height, 2*CatchupRequestTimeout)
	f.r.scan()
	require.Empty(t, f.asked(0, next))
	require.Empty(t, f.asked(0, f.height))
}

// newTipFixture returns a reactor whose current entry is a tip entry for a real compact
// block, with recording peers at its height and the scan stopped.
func newTipFixture(t *testing.T, peers int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, int) {
	r, rps, cb, parts := newTipFixtureParts(t, peers)
	return r, rps, cb, int(parts.Total()) * 2
}

// newTipFixtureParts is newTipFixture that returns the block's parts.
func newTipFixtureParts(t *testing.T, peers int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, *types.PartSet) {
	return newTipFixtureSized(t, peers, 1000000)
}

// newTipFixtureSized is newTipFixtureParts for a block of two txs of txSize bytes.
func newTipFixtureSized(t *testing.T, peers, txSize int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, *types.PartSet) {
	setRetryClaimants(t, max(peers, 1)) // every peer may claim
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, txSize)
	cb, _ := createCompactBlock(t, prop, parts, metaData)
	require.True(t, r.AddProposal(cb))
	rps := make([]*recordingPeer, 0, peers)
	for i := 0; i < peers; i++ {
		rp := addRecordingPeer(t, r, 0)
		r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: prop.Height})
		rps = append(rps, rp)
	}
	return r, rps, cb, parts
}

// setTipProgress starts the entry's progress window d ago.
func setTipProgress(r *Reactor, height int64, round int32, d time.Duration) {
	r.claimMtx.Lock()
	defer r.claimMtx.Unlock()
	r.proposals[height][round].windowAt = time.Now().Add(-d)
}

// TestIdleTipHandedToClaimPass asserts that a tip entry that gained no part in a window of
// the request timeout is asked for by the claim pass, with proofs, though a peer holds a
// request there, and not before the window ends.
func TestIdleTipHandedToClaimPass(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(total, []int{5}))
	others := func() (wants []*propproto.WantParts) {
		return append(peers[1].sentWantMsgs(), peers[2].sentWantMsgs()...)
	}
	for _, rp := range peers[1:] {
		setRate(r.getPeer(rp.ID()), 20) // a backlog above the missing parts
	}

	setTipProgress(r, h, round, r.requestTimeout/2)
	r.scan()
	require.Empty(t, others(), "the window has not ended")

	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	asked := map[uint32]bool{}
	for _, want := range others() {
		require.True(t, want.Prove)
		ba := new(bits.BitArray)
		ba.FromProto(&want.Parts)
		for _, i := range ba.GetTrueIndices() {
			asked[uint32(i)] = true
		}
	}
	require.True(t, asked[5], "though a request is outstanding")
}

// TestStalledScanSkipsHandOff asserts that the first scan after a stall does not hand off
// an idle tip, as its parts sent meanwhile are not read yet, but restarts its window.
func TestStalledScanSkipsHandOff(t *testing.T) {
	r, _, cb, _ := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setTipProgress(r, h, round, time.Hour)
	r.lastScan.Store(time.Now().Add(-2 * time.Second).UnixNano())
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.False(t, entry.catchup || entry.handedOff, "the scan after a stall hands off nothing")
	r.pmtx.Unlock()
	r.claimMtx.Lock()
	require.Less(t, time.Since(entry.windowAt), r.requestTimeout, "the window restarts")
	r.claimMtx.Unlock()
}

// TestStalledWantKeepsRequests asserts that a want sent after a stall does not expire the
// peer's older requests, as their parts may be read but not yet handled; once scans resume
// it does.
func TestStalledWantKeepsRequests(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	want := func(index int) *proptypes.WantParts {
		return &proptypes.WantParts{Height: h, Round: round, Parts: createBitArray(total, []int{index}), MissingPartsCount: 1}
	}
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 3*r.requestTimeout)

	r.lastScan.Store(time.Now().Add(-2 * time.Second).UnixNano())
	r.sendWant(ps, want(6))
	reqs, _ := ps.GetRequests(h, round)
	require.True(t, reqs.GetIndex(5), "a want after a stall keeps the older request")

	ageRequests(ps, h, round, 3*r.requestTimeout)
	r.lastScan.Store(time.Now().UnixNano())
	r.sendWant(ps, want(7))
	reqs, _ = ps.GetRequests(h, round)
	require.False(t, reqs.GetIndex(5), "without a stall the expired request is cleared")
}

// TestRemovedPeerReopensRequestLimit asserts that a part held at the request limit by a
// removed peer is requested from a fresh have.
func TestRemovedPeerReopensRequestLimit(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(total, []int{5}))
	_, _, maxRequests, _ := r.getAllState(h, round, false)
	maxRequests.SetIndex(5, true) // as a second announcer's have at the limit does

	r.RemovePeer(peers[0], nil)
	require.False(t, maxRequests.GetIndex(5))

	third := r.getPeer(peers[2].ID())
	t.Cleanup(third.cancel)
	go r.requestFromPeer(third)
	r.handleHaves(peers[2].ID(), &proptypes.HaveParts{Height: h, Round: round,
		Parts: []proptypes.PartMetaData{{Index: 5, Hash: cb.PartsHashes[5]}}})
	require.Eventually(t, func() bool { return peers[2].sentWants() == 1 }, time.Second, 5*time.Millisecond)
}

// TestTipWantFailedSendNotRecorded asserts that a tip want whose send fails leaves no request
// at the peer, so the part is asked of the next peer that announces it.
func TestTipWantFailedSendNotRecorded(t *testing.T) {
	r, peers, cb, _ := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	peers[0].refuseWants = true
	for _, rp := range peers {
		ps := r.getPeer(rp.ID())
		t.Cleanup(ps.cancel)
		go r.requestFromPeer(ps)
	}
	have := &proptypes.HaveParts{Height: h, Round: round, Parts: []proptypes.PartMetaData{{Index: 5, Hash: cb.PartsHashes[5]}}}
	r.handleHaves(peers[0].ID(), have)
	require.Eventually(t, func() bool {
		return peers[0].sentWants() == 1 && len(r.countRequests(h, round, 5)) == 0
	}, time.Second, 5*time.Millisecond, "the failed want left a request")
	require.False(t, r.getPeer(peers[0].ID()).Requested(h, round, 5))

	r.handleHaves(peers[1].ID(), have)
	require.Eventually(t, func() bool { return peers[1].sentWants() == 1 }, time.Second, 5*time.Millisecond)
	require.Equal(t, []int{5}, askedIndices(peers[1]))
}

// askedIndices returns every part index asked of rp, once per want.
func askedIndices(rp *recordingPeer) []int {
	wants := rp.sentWantMsgs()
	all := make([]int, 0, len(wants))
	for _, want := range wants {
		ba := new(bits.BitArray)
		ba.FromProto(&want.Parts)
		all = append(all, ba.GetTrueIndices()...)
	}
	return all
}

// TestHavesSkipAskedParts asserts that a have never re-asks a peer for a part asked of it,
// still asks a tip part of a second peer below ReqLimit 2, and asks no one for a part
// claimed at a catch-up entry, such as one a cached compact block made.
func TestHavesSkipAskedParts(t *testing.T) {
	setup := func(t *testing.T) (*Reactor, []*recordingPeer, *proptypes.CompactBlock) {
		r, peers, cb, parts := newTipFixtureSized(t, 2, 450000)
		require.Equal(t, 2, ReqLimit(int(parts.Total())*2))
		for _, rp := range peers {
			ps := r.getPeer(rp.ID())
			t.Cleanup(ps.cancel)
			go r.requestFromPeer(ps)
		}
		return r, peers, cb
	}
	have := func(r *Reactor, rp *recordingPeer, cb *proptypes.CompactBlock, indices ...int) {
		msg := &proptypes.HaveParts{Height: cb.Proposal.Height, Round: cb.Proposal.Round}
		for _, i := range indices {
			msg.Parts = append(msg.Parts, proptypes.PartMetaData{Index: uint32(i), Hash: cb.PartsHashes[i]})
		}
		r.handleHaves(rp.ID(), msg)
	}
	wait := func(t *testing.T, rp *recordingPeer, wants int) {
		require.Eventually(t, func() bool { return rp.sentWants() == wants }, time.Second, 5*time.Millisecond)
	}

	t.Run("tip", func(t *testing.T) {
		r, peers, cb := setup(t)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(len(cb.PartsHashes), []int{5}))
		have(r, peers[0], cb, 5, 6)
		wait(t, peers[0], 1)
		require.Equal(t, []int{6}, askedIndices(peers[0]), "part 5 is already asked of the peer")
		have(r, peers[1], cb, 5)
		wait(t, peers[1], 1)
		require.Equal(t, []int{5}, askedIndices(peers[1]), "below ReqLimit a second peer is asked")
	})
	t.Run("cached compact block", func(t *testing.T) {
		r, peers, cb := setup(t)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setRetryClaimants(t, 1)
		setRetryWindow(t, 4, 4)
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		entry.catchup = true
		r.pmtx.Unlock()
		r.retry(entry)
		claimant, other := peers[0], peers[1]
		if claimant.sentWants() == 0 {
			claimant, other = other, claimant
		}
		require.Equal(t, []int{0, 1, 2, 3}, askedIndices(claimant))
		have(r, claimant, cb, 0, 1, 2, 3, 4)
		wait(t, claimant, 2)
		require.Equal(t, []int{0, 1, 2, 3, 4}, askedIndices(claimant), "claimed parts are not asked again")
		have(r, other, cb, 0, 1, 2, 3, 5)
		wait(t, other, 1)
		require.Equal(t, []int{5}, askedIndices(other), "claimed parts are asked of no one else")
	})
}

// TestTipExpiryWaitsWhileNoneDeliver asserts that a silent tip request no other peer
// delivered since is kept past the timeout, for twice it.
func TestTipExpiryWaitsWhileNoneDeliver(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 3*r.requestTimeout/2)
	r.scan()
	reqs, _ := ps.GetRequests(h, round)
	require.Equal(t, []int{5}, reqs.GetTrueIndices())
}

// TestRefillSkipsRemovedPeer asserts that a part event of a peer removed meanwhile
// sends it nothing.
func TestRefillSkipsRemovedPeer(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	f.r.retryWants()
	ps := f.ps(0)
	ps.ReceivedPart(f.height, 0, 0, time.Time{}, false, true)
	ps.ReceivedPart(f.height, 0, 1, time.Time{}, false, true)
	f.r.RemovePeer(f.peers[0], nil)
	f.r.refill(ps, f.height, 0)
	require.Equal(t, 1, f.peers[0].sentWants())
}

// credits returns when the peer was last credited and how many parts it was credited for.
func credits(ps *PeerState) (time.Time, int) {
	ps.mtx.RLock()
	defer ps.mtx.RUnlock()
	n := 0
	for _, rounds := range ps.state {
		for _, rdata := range rounds {
			n += len(rdata.credited.GetTrueIndices())
		}
	}
	return ps.lastCreditAt, n
}

// TestPrunedPartCreditsNothing asserts that a part asked of a peer at an entry pruned since
// credits nothing and keeps none of its claims.
func TestPrunedPartCreditsNothing(t *testing.T) {
	f := newClaimFixture(t, 2, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps, total := f.ps(0), int(f.parts.Total())
	ps.AddRequests(f.height, 0, createBitArray(2*total, []int{0, 1, 2}))
	ps.AddRequests(next, 0, createBitArray(2*total, []int{0, 1, 2, 3}))
	f.r.Prune(next)

	f.age(0, next, 3*CatchupRequestTimeout)
	f.deliver(0, 0)
	at, n := credits(ps)
	require.True(t, at.IsZero())
	require.Zero(t, n)
	f.r.scan()
	requireDisjoint(t, []int{0, 1, 2, 3}, f.asked(0, next)) // the claim there expired
}

// TestCopyAfterExpiryCreditsOnce asserts that a copy of a held part asked of a peer
// credits it although its request expired without a strike, and only the first copy does.
func TestCopyAfterExpiryCreditsOnce(t *testing.T) {
	f := newClaimFixture(t, 2, 4, 0, 1, 2, 3)
	ps := f.ps(0)
	ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	f.age(0, f.height, 3*CatchupRequestTimeout)
	// without a strike: a struck peer's copies credit nothing.
	require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, false))
	f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
	f.deliver(1, 0)

	f.deliver(0, 0)
	at, count := credits(ps)
	require.False(t, at.IsZero(), "the late copy credits the peer")
	require.Equal(t, 1, count)

	f.deliver(0, 0)
	again, count := credits(ps)
	require.Equal(t, at, again, "a second copy credits nothing")
	require.Equal(t, 1, count)
}

// TestCreditCopySkipsUnaskedFirst asserts that a copy of a part never asked of the peer is
// dropped before the entry's part set is read: a nil one here would panic.
func TestCreditCopySkipsUnaskedFirst(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	part := f.parts.GetPart(0)
	copyOf := &proptypes.RecoveryPart{Height: f.height, Round: 0, Index: part.Index, Data: part.Bytes}
	require.NotPanics(t, func() { f.r.creditCopy(f.ps(0), nil, nil, copyOf) })
	at, _ := credits(f.ps(0))
	require.True(t, at.IsZero())
}

// TestDeliveredPartCredits asserts that a part asked of a peer credits it and clears its
// request whenever it arrives: at an entry the node moved past but still caches, held or
// proven by the compact block, and in a race with another copy.
func TestDeliveredPartCredits(t *testing.T) {
	t.Run("tip part after the height moved on", func(t *testing.T) {
		r, peers, cb, parts := newTipFixtureParts(t, 2)
		h, round, total := cb.Proposal.Height, cb.Proposal.Round, int(parts.Total())
		parity, _, err := types.Encode(parts, types.BlockPartSizeBytes)
		require.NoError(t, err)
		held := parts.GetPart(1)
		r.getPeer(peers[1].ID()).AddRequests(h, round, createBitArray(2*total, []int{1}))
		r.handleRecoveryPart(peers[1].ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: 1, Data: held.Bytes, Proof: &held.Proof})
		require.True(t, tipEntry(r, h, round).block.HasPart(1))
		ps := r.getPeer(peers[0].ID())
		ps.AddRequests(h, round, createBitArray(2*total, []int{0, 1, total}))
		r.pmtx.Lock()
		r.setHeightAndRoundLocked(h+1, 0)
		r.pmtx.Unlock()

		for index, part := range map[int]*types.Part{0: parts.GetPart(0), 1: held, total: parity.GetPart(0)} {
			r.handleRecoveryPart(peers[0].ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: uint32(index), Data: part.Bytes})
		}
		_, count := credits(ps)
		require.Equal(t, 3, count, "a proven, a held and a proven parity part")
		reqs, _ := ps.GetRequests(h, round)
		require.Empty(t, reqs.GetTrueIndices())
	})
	t.Run("copy racing another copy", func(t *testing.T) {
		for range 50 {
			f := newClaimFixture(t, 2, 4, 0)
			for peer := range f.peers {
				f.ps(peer).AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
			}
			var wg sync.WaitGroup
			for peer := range f.peers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					f.deliver(peer, 0)
				}()
			}
			wg.Wait()
			for peer := range f.peers {
				_, count := credits(f.ps(peer))
				require.Equal(t, 1, count, "peer %d sent the part", peer)
			}
		}
	})
}

// TestLoneClaimExpiresAtTimeout asserts that a catch-up claim expires after the timeout
// though no peer delivered when no other peer holds requests at the entry, and waits for
// twice it when one does.
func TestLoneClaimExpiresAtTimeout(t *testing.T) {
	for _, othersWaiting := range []bool{false, true} {
		f := newClaimFixture(t, 2, 4)
		parts := createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3})
		f.ps(0).AddRequests(f.height, 0, parts)
		if othersWaiting {
			f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{4}))
			f.age(1, f.height, 3*CatchupRequestTimeout/2)
		}
		f.age(0, f.height, 3*CatchupRequestTimeout/2)
		f.r.scan()
		if othersWaiting {
			require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height), "a peer still waits there: the link may be stalled")
			continue
		}
		requireDisjoint(t, f.asked(0, f.height), []int{0, 1, 2, 3})
		require.Subset(t, f.asked(1, f.height), []int{0, 1, 2, 3}, "the expired parts are asked of the other peer")
	}
}

// TestRequestTimeoutDefault asserts that catch-up claims stay outstanding for two seconds
// of silence by default, and tip requests for one.
func TestRequestTimeoutDefault(t *testing.T) {
	require.Equal(t, time.Second, RequestTimeout)
	require.Equal(t, 2*time.Second, CatchupRequestTimeout)
	f := newClaimFixture(t, 2, 4)
	require.Equal(t, time.Second, f.r.requestTimeout)
	require.Equal(t, 2*time.Second, catchupTimeout())
	f.r.retryWants()
	asked := f.asked(0, f.height)
	f.deliver(1, f.asked(1, f.height)[0])
	f.age(0, f.height, 1500*time.Millisecond)
	f.r.scan()
	require.Equal(t, asked, f.asked(0, f.height), "1.5 s of silence is within the catch-up timeout")

	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 2500*time.Millisecond)
	r.scan()
	reqs, _ := ps.GetRequests(h, round)
	require.Empty(t, reqs.GetTrueIndices(), "a silent tip request expires after twice the tip timeout")
}

// pauseFixture is a reactor with recording peers one height above it that never sent a
// part, a real block at height and its parts, and the scan stopped.
type pauseFixture struct {
	r      *Reactor
	peers  []*PeerState
	block  *types.Block
	parts  *types.PartSet
	cb     *proptypes.CompactBlock
	height int64
}

func newPauseFixture(t *testing.T, peers int) *pauseFixture {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, block, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, _ := createCompactBlock(t, prop, parts, metaData)
	f := &pauseFixture{r: r, block: block, parts: parts, cb: cb, height: prop.Height}
	for i := 0; i < peers; i++ {
		rp := addRecordingPeer(t, r, 0)
		ps := r.getPeer(rp.ID())
		ps.SetConsensusPeerState(&MockPeerStateEditor{height: prop.Height + 1})
		f.peers = append(f.peers, ps)
	}
	return f
}

// TestPartExpiredAtEveryPeerIsAskedAgain reproduces a stall after a pause: both peers'
// tip requests for the one missing part expire in one scan after the height commits; the
// part is asked again of one, then of the other once that expires, whatever the timeout.
func TestPartExpiredAtEveryPeerIsAskedAgain(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 2 * time.Second} {
		setCatchupTimeout(t, timeout)
		f := newPauseFixture(t, 2)
		h, total := f.height, int(f.parts.Total())
		require.True(t, f.r.AddProposal(f.cb))
		f.r.pmtx.Lock()
		entry := f.r.proposals[h][0]
		f.r.pmtx.Unlock()
		for i := 1; i < total; i++ {
			_, err := entry.block.AddOriginalPart(f.parts.GetPart(i))
			require.NoError(t, err)
		}
		for _, ps := range f.peers {
			ps.AddRequests(h, 0, createBitArray(2*total, []int{0}))
		}
		psh := f.parts.Header()
		f.r.AddCommitment(h, 0, &psh)
		for _, ps := range f.peers {
			ageRequests(ps, h, 0, 3*timeout)
		}
		f.r.scan()
		asked := -1
		for i, ps := range f.peers {
			if ps.HasRequests(h, 0) {
				asked = i
			}
		}
		require.NotEqual(t, -1, asked, "T=%v: the part expired at every peer is asked again", timeout)

		ageRequests(f.peers[asked], h, 0, 2*timeout)
		f.r.scan()
		require.True(t, f.peers[1-asked].HasRequests(h, 0), "T=%v: then of the other peer", timeout)
		require.False(t, f.peers[asked].HasRequests(h, 0))
	}
}

// TestCommittedRoundAloneUnfinished asserts that once a round is committed, an incomplete
// catch-up entry for another round at that height is no longer unfinished, while a polka
// alone (AddCommitment without MarkCommitted) leaves it unfinished.
func TestCommittedRoundAloneUnfinished(t *testing.T) {
	f := newClaimFixture(t, 0, 4)
	psh := f.parts.Header()
	f.r.AddCommitment(f.height, 1, &psh)
	require.Len(t, f.r.sortedUnfinished(), 2, "a polka keeps the other rounds fetched")
	f.r.MarkCommitted(f.height, 1, &psh)
	entries := f.r.sortedUnfinished()
	require.Len(t, entries, 1)
	require.Equal(t, int32(1), entries[0].compactBlock.Proposal.Round)
}

// TestRequeueExpiredSurvivesDeletedRound asserts that requeueing expired parts does not
// panic when an announcer's round is deleted meanwhile, as by a prune.
func TestRequeueExpiredSurvivesDeletedRound(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	expired, announcer := r.getPeer(peers[0].ID()), r.getPeer(peers[1].ID())
	parts := createBitArray(total, []int{0, 1, 2})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20000; i++ {
			announcer.AddHaves(h, round, parts)
			announcer.DeleteRound(h, round)
		}
	}()
	require.NotPanics(t, func() {
		for {
			select {
			case <-done:
				return
			default:
				r.requeueExpired(expired, h, round, parts)
				for len(announcer.receivedHaves) > 0 {
					<-announcer.receivedHaves
				}
			}
		}
	})
}

// newRoundsFixture is a claim fixture whose round 0 entry is a never served catch-up entry
// of 100 parts, as for a cached compact block, with the fixture's block as round 1.
func newRoundsFixture(t *testing.T) *claimFixture {
	f := newClaimFixture(t, 2, 4)
	setRetryClaimants(t, 1)
	addCatchupEntry(f.r, f.height, 0, types.PartSetHeader{Total: 100, Hash: cmtrand.Bytes(32)})
	f.r.retryWants()
	n, _ := f.claimants(f.height)
	require.Equal(t, 1, n, "round 0 has its claimant")
	return f
}

// roundWants returns how many wants were sent for round.
func (f *claimFixture) roundWants(round int32) int {
	n := 0
	for _, rp := range f.peers {
		for _, want := range rp.sentWantMsgs() {
			if want.Round == round {
				n++
			}
		}
	}
	return n
}

// fillRound delivers every part asked at round until its entry completes.
func (f *claimFixture) fillRound(t *testing.T, entry *proposalData, round int32) {
	require.Eventually(t, func() bool {
		for i, rp := range f.peers {
			reqs, ok := f.ps(i).GetRequests(f.height, round)
			if !ok {
				continue
			}
			for _, index := range reqs.GetTrueIndices() {
				part := f.parts.GetPart(index)
				f.r.handleRecoveryPart(rp.ID(), &proptypes.RecoveryPart{Height: f.height, Round: round, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
			}
		}
		f.r.retryWants()
		return entry.block.IsComplete()
	}, 5*time.Second, 10*time.Millisecond)
}

// TestOtherRoundDoesNotHoldClaims asserts that a round with unclaimed parts does not keep
// another round of its height from gaining claimants, and that once a round is committed
// no other round of its height is asked for.
func TestOtherRoundDoesNotHoldClaims(t *testing.T) {
	t.Run("uncommitted", func(t *testing.T) {
		f := newRoundsFixture(t)
		entry := addCatchupEntry(f.r, f.height, 1, f.parts.Header())
		f.r.retryWants()
		require.Positive(t, f.roundWants(1), "round 1 gains a claimant on the first pass")
		f.fillRound(t, entry, 1)
	})
	t.Run("committed", func(t *testing.T) {
		f := newRoundsFixture(t)
		before := f.roundWants(0)
		psh := f.parts.Header()
		f.r.AddCommitment(f.height, 1, &psh)
		f.r.MarkCommitted(f.height, 1, &psh)
		f.r.retryWants()
		require.Positive(t, f.roundWants(1), "round 1 gains a claimant on the first pass")
		f.fillRound(t, tipEntry(f.r, f.height, 1), 1)
		aged := 0
		for i := range f.peers { // round 0's claim expires, so only the commit keeps it from being asked again
			if _, ok := f.ps(i).GetRequests(f.height, 0); ok {
				ageRequests(f.ps(i), f.height, 0, 2*CatchupRequestTimeout)
				aged++
			}
		}
		require.Equal(t, 1, aged, "round 0 has one claimant")
		f.r.scan()
		require.Equal(t, before, f.roundWants(0), "no want goes to round 0 after the commit")
	})
}

// TestHandedOffTipRequeuesExpiredClaim reproduces a withheld proposal: the idle tip's
// hand-off claim goes to a silent peer, then another peer announces every part. The
// silent claim expires at the tip timeout, its parts are asked of the announcer, and the
// block completes.
func TestHandedOffTipRequeuesExpiredClaim(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 1)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	silent := r.getPeer(peers[0].ID())
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	claimed, ok := silent.GetRequests(h, round)
	require.True(t, ok)
	require.NotEmpty(t, claimed.GetTrueIndices(), "the hand-off claim goes to the silent peer")
	claimed = claimed.Copy()

	rp := addRecordingPeer(t, r, 0)
	announcer := r.getPeer(rp.ID())
	announcer.SetConsensusPeerState(&MockPeerStateEditor{height: h})
	t.Cleanup(announcer.cancel)
	go r.requestFromPeer(announcer)
	deliver := func() {
		reqs, ok := announcer.GetRequests(h, round)
		if !ok {
			return
		}
		for _, index := range reqs.GetTrueIndices() {
			part := parts.GetPart(index)
			r.handleRecoveryPart(rp.ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
		}
	}
	// it announces only the claimed parts, so nothing else spends its request budget.
	all := &proptypes.HaveParts{Height: h, Round: round}
	for _, i := range claimed.GetTrueIndices() {
		all.Parts = append(all.Parts, proptypes.PartMetaData{Index: uint32(i), Hash: cb.PartsHashes[i]})
	}
	r.handleHaves(rp.ID(), all)
	time.Sleep(100 * time.Millisecond)
	for _, index := range claimed.GetTrueIndices() {
		require.False(t, askedIndex(rp, index), "part %d is held by the silent claim", index)
	}

	// expiry alone, without a claim pass that could ask the announcer: only the requeue can.
	ageRequests(silent, h, round, 2*r.requestTimeout)
	r.expireRequests(silent, h, round, nil)
	require.False(t, silent.HasRequests(h, round), "the silent claim expired")
	require.Eventually(t, func() bool {
		deliver() // the announcer's request budget refills as it serves
		for _, index := range claimed.GetTrueIndices() {
			if !askedIndex(rp, index) {
				return false
			}
		}
		return true
	}, time.Second, 5*time.Millisecond, "the expired claim is asked of the announcer")

	entry := tipEntry(r, h, round)
	require.Eventually(t, func() bool {
		deliver()
		if silent.HasRequests(h, round) {
			ageRequests(silent, h, round, r.requestTimeout)
		}
		r.scan()
		return entry.block.IsComplete()
	}, 5*time.Second, 20*time.Millisecond)
}

// TestRefusedPeerAskedOnceOthersExpired asserts that a peer refused at an entry is a
// candidate again once every other peer there expired, and that the scan then asks it.
func TestRefusedPeerAskedOnceOthersExpired(t *testing.T) {
	t.Run("candidates", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		refused, other := f.ps(0), f.ps(1)
		expired := createBitArray(2*int(f.parts.Total()), []int{0})
		ec := &entryClaims{height: f.height, claims: map[*PeerState]claim{
			refused: {refused: true, expired: expired},
			other:   {expired: expired},
		}}
		require.Contains(t, ec.candidates(f.r.getPeers()), refused, "the other peer expired")
		ec.claims[other] = claim{}
		require.NotContains(t, ec.candidates(f.r.getPeers()), refused, "the other peer is fresh")
	})
	t.Run("scan", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		next := f.height + 1
		addCatchupEntry(f.r, next, 0, f.parts.Header())
		f.age(0, f.height, 2*CatchupRequestTimeout)
		f.age(1, f.height, 3*CatchupRequestTimeout/2)
		// peer 0 serves a higher entry, peer 1 delivers nothing.
		busy := f.ps(0)
		busy.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
		busy.ReceivedPart(next, 0, 0, time.Time{}, false, true)
		f.r.scan()
		require.True(t, busy.Claim(f.height, 0).refused)
		require.NotEmpty(t, f.asked(0, f.height), "the refused peer is asked once the other expired")
	})
}

// TestRefillSkipsTipAndEmptiedClaim asserts that a part event at a tip entry does not wait
// for the claim lock, and that a refill sends nothing to a peer whose requests expired
// while it waited for the lock.
func TestRefillSkipsTipAndEmptiedClaim(t *testing.T) {
	t.Run("tip", func(t *testing.T) {
		r, peers, cb, total := newTipFixture(t, 1)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		ps := r.getPeer(peers[0].ID())
		ps.AddRequests(h, round, createBitArray(total, []int{0, 1}))
		r.claimMtx.Lock()
		defer r.claimMtx.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.refill(ps, h, round)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("a tip part event waited for the claim lock")
		}
	})
	t.Run("emptied claim", func(t *testing.T) {
		f := newClaimFixture(t, 1, 4)
		ps := f.ps(0)
		ps.AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
		f.r.claimMtx.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.r.refill(ps, f.height, 0)
		}()
		time.Sleep(100 * time.Millisecond) // the refill waits for the claim lock
		f.age(0, f.height, 3*CatchupRequestTimeout)
		require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, true))
		f.r.claimMtx.Unlock()
		<-done
		require.Zero(t, f.peers[0].sentWants(), "a peer with no request left is no claimant")
	})
}

// TestPartEventAfterRequestCleared asserts that a part event reaches the peer's request
// loop only once the part's request is cleared, so a refill counts it as arrived.
func TestPartEventAfterRequestCleared(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	f.r.retryWants()
	ps := f.ps(0)
	ps.mtx.RLock() // holds back the request clearing, not the reads before it
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.deliver(0, 0)
	}()
	time.Sleep(100 * time.Millisecond)
	events := len(ps.receivedParts)
	ps.mtx.RUnlock()
	<-done
	require.Zero(t, events, "no part event before the request is cleared")
	require.Len(t, ps.receivedParts, 1)
}

// TestCopiesDoNotKeepClaimAlive asserts that a claimant sending copies of parts this node
// holds does not keep its claim on the missing parts from expiring.
func TestCopiesDoNotKeepClaimAlive(t *testing.T) {
	f := newClaimFixture(t, 2, 4, 0, 1, 2, 3)
	f.ps(0).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3, 4, 5}))
	f.age(0, f.height, 3*CatchupRequestTimeout/2)
	// parts 4 and 5 are held: their copies are credited but refresh nothing.
	f.deliver(0, 4)
	f.deliver(0, 5)
	require.True(t, f.ps(0).state[f.height][0].credited.GetIndex(4), "a held copy is still credited")
	f.r.scan()
	requireDisjoint(t, f.asked(0, f.height), []int{0, 1, 2, 3})
	require.Subset(t, f.asked(1, f.height), []int{0, 1, 2, 3}, "the expired parts are asked of the other peer")
}

// TestClaimClockBorrowsOnlyFreshParts asserts that a part credited at a lower entry
// refreshes a later claim only if this node lacked it.
func TestClaimClockBorrowsOnlyFreshParts(t *testing.T) {
	ps := newTestPeerState()
	const h = int64(5)
	ps.AddRequests(h-1, 0, createBitArray(8, []int{0, 1}))
	ps.AddRequests(h, 0, createBitArray(8, []int{0}))
	ageRequests(ps, h-1, 0, time.Minute)
	ageRequests(ps, h, 0, time.Minute)
	before := ps.Claim(h, 0).clock

	ps.ReceivedPart(h-1, 0, 0, time.Time{}, false, false)
	require.Equal(t, before, ps.Claim(h, 0).clock, "a copy at a lower entry refreshes nothing")
	ps.ReceivedPart(h-1, 0, 1, time.Time{}, false, true)
	require.True(t, ps.Claim(h, 0).clock.After(before), "a part we lacked at a lower entry refreshes the claim")
}

// TestPartAtAbandonedRoundNotFresh asserts that a part we lacked at an entry the scan no
// longer fetches, a round other than the committed one, is credited but refreshes no claim.
func TestPartAtAbandonedRoundNotFresh(t *testing.T) {
	for _, committedElsewhere := range []bool{false, true} {
		f := newClaimFixture(t, 1, 4, 0, 1)
		if committedElsewhere {
			psh := f.parts.Header()
			addCatchupEntry(f.r, f.height, 1, psh)
			f.r.MarkCommitted(f.height, 1, &psh)
		}
		ps := f.ps(0)
		ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1}))
		ageRequests(ps, f.height, 0, time.Minute)
		f.deliver(0, 0)
		rdata := ps.state[f.height][0]
		require.True(t, rdata.credited.GetIndex(0))
		require.Equal(t, !committedElsewhere, time.Since(rdata.lastPartAt) < time.Minute,
			"fresh only while the scan fetches the entry (committed elsewhere: %v)", committedElsewhere)
	}
}

// TestAskingSilentPeerDoesNotExtendClaim asserts that new requests extend a peer's older
// requests at an entry only if it sent a part we needed since they were asked.
func TestAskingSilentPeerDoesNotExtendClaim(t *testing.T) {
	ps := newTestPeerState()
	const h = int64(5)
	ps.AddRequests(h, 0, createBitArray(8, []int{0, 1}))
	ageRequests(ps, h, 0, time.Minute)
	ps.mtx.Lock()
	ps.state[h][0].lastPartAt = time.Time{} // silent since the ask
	ps.mtx.Unlock()
	before := ps.Claim(h, 0).clock

	ps.AddRequests(h, 0, createBitArray(8, []int{2}))
	require.Equal(t, before, ps.Claim(h, 0).clock, "asking a silent peer for more extends nothing")
	ps.ReceivedPart(h, 0, 0, time.Time{}, false, true)
	ps.AddRequests(h, 0, createBitArray(8, []int{3}))
	require.True(t, ps.Claim(h, 0).clock.After(before))
	require.Equal(t, []int{1, 2, 3}, ps.Claim(h, 0).requests.GetTrueIndices())
}

// TestHandedOffTipExpiryReleasesConcurrentReqs asserts that expiring a handed-off tip's
// have-path requests releases the concurrent request count they took.
func TestHandedOffTipExpiryReleasesConcurrentReqs(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 3) // a hand-off asks at most two claimants
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	_, catchup, handedOff := r.entryAt(h, round)
	require.True(t, catchup && handedOff, "the idle tip is handed off")

	var announcer *PeerState
	for _, p := range peers {
		if ps := r.getPeer(p.ID()); !ps.HasRequests(h, round) {
			announcer = ps
		}
	}
	require.NotNil(t, announcer, "a peer without the hand-off claim")
	last := int(parts.Total()) - 1
	r.sendWant(announcer, &proptypes.WantParts{Height: h, Round: round, Parts: createBitArray(2*int(parts.Total()), []int{last}), MissingPartsCount: 1})
	require.EqualValues(t, 1, announcer.concurrentReqs.Load())
	ageRequests(announcer, h, round, 2*r.requestTimeout)
	r.expireRequests(announcer, h, round, nil)
	require.False(t, announcer.HasRequests(h, round))
	require.Zero(t, announcer.concurrentReqs.Load())
}
