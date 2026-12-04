package propagation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
)

// setPeerHeights reports every peer of r at height.
func setPeerHeights(r *Reactor, height int64) {
	for _, ps := range r.getPeers() {
		ps.SetConsensusPeerState(&MockPeerStateEditor{height: height})
	}
}

// setCreated moves the creation of the entry at height and round back by d.
func setCreated(r *Reactor, height int64, round int32, d time.Duration) {
	r.claimMtx.Lock()
	defer r.claimMtx.Unlock()
	r.proposals[height][round].created = time.Now().Add(-d)
}

// tipEntry returns the entry at height and round.
func tipEntry(r *Reactor, height int64, round int32) *proposalData {
	r.pmtx.Lock()
	defer r.pmtx.Unlock()
	return r.proposals[height][round]
}

// TestBehindTipBecomesCatchup asserts that the tip entry is fetched as a catch-up entry once
// two peers are two heights ahead, or one height ahead with the entry incomplete for the
// request timeout, and never at the true tip or for a cached proposal two heights ahead.
func TestBehindTipBecomesCatchup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ahead  int64 // height of two peers above the entry's, the other at it
		cached bool  // a peer sent a proposal two heights ahead
		age    time.Duration
		want   bool
	}{
		{name: "true tip", ahead: 0, age: time.Hour, want: false},
		{name: "peers at h+1, fresh entry", ahead: 1, age: 0, want: false},
		{name: "peers at h+1, entry incomplete for the timeout", ahead: 1, age: RequestTimeout, want: true},
		{name: "peers at h+2", ahead: 2, age: 0, want: true},
		{name: "cached proposal at h+2", cached: true, age: 0, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, peers, cb, _ := newTipFixture(t, 3)
			h, round := cb.Proposal.Height, cb.Proposal.Round
			for _, rp := range peers[:2] {
				r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + tc.ahead})
			}
			if tc.cached {
				require.True(t, r.getPeer(peers[2].ID()).StoreUnverifiedProposal(newTestCompactBlock(h+2, 0)))
			}
			setCreated(r, h, round, tc.age)
			entry := tipEntry(r, h, round)
			require.Equal(t, tc.want, r.behind(entry, r.getPeers(), time.Now()))
			r.scan()
			r.pmtx.Lock()
			catchup, behind := entry.catchup, entry.behind
			r.pmtx.Unlock()
			require.Equal(t, tc.want, catchup)
			require.Equal(t, tc.want, behind)
		})
	}
}

// TestBehindTipLeavesCatchingUpOnceComplete asserts that a tip fetched as catch-up counts
// as catching up only while incomplete, completed by its parts or by consensus adding the
// block: peers must not turn off the precommit delay.
func TestBehindTipLeavesCatchingUpOnceComplete(t *testing.T) {
	for _, added := range []bool{false, true} {
		r, _, cb, parts := newTipFixtureParts(t, 2)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setPeerHeights(r, h+2)
		r.scan()
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		require.True(t, entry.catchup && entry.behind)
		r.pmtx.Unlock()
		require.True(t, r.IsCatchingUp(), "an incomplete entry")
		if added {
			r.AddBlock(h, round, parts)
		} else {
			for i := 0; i < int(parts.Total()); i++ {
				_, err := entry.block.AddOriginalPart(parts.GetPart(i))
				require.NoError(t, err)
			}
		}
		require.True(t, tipEntry(r, h, round).block.IsComplete())
		require.False(t, r.IsCatchingUp())
	}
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

// commit marks the entry at height and round committed, as consensus does on +2/3 votes.
func commit(r *Reactor, height int64, round int32) {
	psh := tipEntry(r, height, round).block.Original().Header()
	r.AddCommitment(height, round, &psh)
}

// TestBehindTipHavesRecordedNotRequested asserts that a have at an entry the node is behind
// on is recorded, for gossip, but sends no want, from a new have or one queued before, once
// a commit verified the entry. Until then peers' heights are unverified, so a behind tip, like
// an idle tip handed to the claim pass, still sends one.
func TestBehindTipHavesRecordedNotRequested(t *testing.T) {
	for _, tc := range []struct {
		name              string
		behind, committed bool
	}{
		{name: "behind, committed", behind: true, committed: true},
		{name: "behind, not committed", behind: true},
		{name: "handed off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, peers, cb, _ := newTipFixture(t, 3)
			h, round := cb.Proposal.Height, cb.Proposal.Round
			announcer := r.getPeer(peers[1].ID())
			editor := &MockPeerStateEditor{height: h - 1} // never a claimant, so its request budget stays free
			announcer.SetConsensusPeerState(editor)
			if tc.behind {
				r.getPeer(peers[0].ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 2})
				r.getPeer(peers[2].ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 2})
			} else {
				setTipProgress(r, h, round, time.Hour)
			}
			r.scan()
			if tc.committed {
				commit(r, h, round)
			}
			entry := tipEntry(r, h, round)
			r.pmtx.Lock()
			require.True(t, entry.catchup)
			require.Equal(t, tc.behind, entry.behind)
			r.pmtx.Unlock()

			have, index := parityHave(cb)
			r.handleHaves(peers[1].ID(), have)
			haves, _ := announcer.GetHaves(h, round)
			require.True(t, haves.GetIndex(index), "the have is recorded")
			require.Contains(t, editor.blockParts, BlockPartCall{Height: h, Round: round, Index: index})
			t.Cleanup(announcer.cancel)
			if !tc.committed {
				require.Len(t, announcer.receivedHaves, 1)
				go r.requestFromPeer(announcer)
				require.Eventually(t, func() bool { return askedIndex(peers[1], index) }, time.Second, 5*time.Millisecond,
					"an entry no commit verified keeps the have path")
				return
			}
			require.Empty(t, announcer.receivedHaves, "a have at a committed behind entry is not queued")

			// a have queued before the entry was committed sends no want either.
			announcer.receivedHaves <- request{height: h, round: round, index: uint32(index)}
			go r.requestFromPeer(announcer)
			announcer.RequestsReady()
			time.Sleep(200 * time.Millisecond)
			require.False(t, askedIndex(peers[1], index), "a queued have at a committed behind entry sends no want")
		})
	}
}

// TestBehindTipRestoredOnceNotBehind asserts that a behind tip no commit verified turns back
// into the tip once peers no longer report it behind, as when lying peers leave, and that a
// committed one stays a catch-up entry.
func TestBehindTipRestoredOnceNotBehind(t *testing.T) {
	for _, committed := range []bool{false, true} {
		r, peers, cb, _ := newTipFixture(t, 3)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		for _, rp := range peers[:2] {
			r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 2})
		}
		r.scan()
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		require.True(t, entry.catchup && entry.behind)
		r.pmtx.Unlock()
		if committed {
			commit(r, h, round)
		}
		setPeerHeights(r, h)
		r.scan()
		r.pmtx.Lock()
		catchup, behind := entry.catchup, entry.behind
		r.pmtx.Unlock()
		require.Equal(t, committed, catchup, "committed %v", committed)
		require.Equal(t, committed, behind, "committed %v", committed)
		require.Equal(t, !committed, r.isCurrentTip(entry), "committed %v", committed)
		require.Equal(t, !committed, r.requestsHaves(h, round), "committed %v", committed)
	}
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

// TestBehindTipNoReaskStorm reproduces a re-ask storm: 3 of 7 announcers hold the tip requests
// at a pause, the network moves 2 heights on, its commit for the tip arrives, and on resume
// parts trickle in, each peer silent 1.2 s every other round. Tip expiry re-asks each round;
// as committed catch-up, each part once at most.
func TestBehindTipNoReaskStorm(t *testing.T) {
	// 1.2 s of silence must stay within catch-up's timeout however slow the scan is to start.
	setCatchupTimeout(t, 5*time.Second)
	r, peers, cb, parts := newTipFixtureParts(t, 7)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	states := make([]*PeerState, len(peers))
	for i, rp := range peers {
		states[i] = r.getPeer(rp.ID())
		t.Cleanup(states[i].cancel)
		go r.requestFromPeer(states[i])
	}
	originals := len(cb.PartsHashes) / 2
	all := &proptypes.HaveParts{Height: h, Round: round}
	for i := 0; i < originals; i++ {
		all.Parts = append(all.Parts, proptypes.PartMetaData{Index: uint32(i), Hash: cb.PartsHashes[i]})
	}
	settle := func() {
		prev := -1
		require.Eventually(t, func() bool {
			n := 0
			for _, rp := range peers {
				n += rp.sentWants()
			}
			stable := n == prev
			prev = n
			return stable
		}, 2*time.Second, 50*time.Millisecond)
	}
	for _, rp := range peers {
		r.handleHaves(rp.ID(), all)
		settle()
	}
	outstanding := 0
	for _, ps := range states {
		if reqs, ok := ps.GetRequests(h, round); ok {
			outstanding += len(reqs.GetTrueIndices())
		}
	}
	require.Equal(t, originals, outstanding, "the tip asks for each part once")

	// copies returns the most peers asked for one original part.
	copies := func() (most int) {
		for i := 0; i < originals; i++ {
			n := 0
			for _, rp := range peers {
				if askedIndex(rp, i) {
					n++
				}
			}
			most = max(most, n)
		}
		return most
	}

	before := make([]int, len(peers))
	for i, rp := range peers {
		before[i] = rp.sentWants()
	}
	setPeerHeights(r, h+2) // paused: the network commits two heights
	for _, ps := range states {
		if _, ok := ps.GetRequests(h, round); ok {
			ageRequests(ps, h, round, 20*time.Second)
		}
	}
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.True(t, entry.behind)
	r.pmtx.Unlock()
	commit(r, h, round) // consensus receives the commit from the peers ahead
	settle()
	for step := 0; step < 8; step++ {
		for i, ps := range states {
			reqs, ok := ps.GetRequests(h, round)
			if !ok {
				continue
			}
			if indices := reqs.GetTrueIndices(); (i+step)%2 == 0 && len(indices) > 0 {
				part := parts.GetPart(indices[0])
				r.handleRecoveryPart(peers[i].ID(), &proptypes.RecoveryPart{Height: h, Round: round,
					Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
			}
		}
		// the others are silent for 1.2 s at the scan, past the tip timeout, within catch-up's.
		for i, ps := range states {
			if _, ok := ps.GetRequests(h, round); ok && (i+step)%2 != 0 {
				ageServedRequests(ps, h, round, 1200*time.Millisecond)
			}
		}
		r.scan()
		settle()
	}
	require.LessOrEqual(t, copies(), 2, "each part is asked again at most once after the pause")
	for i, rp := range peers {
		for _, want := range rp.sentWantMsgs()[before[i]:] {
			require.True(t, want.Prove, "after the pause only the claim pass asks")
		}
	}
}

// TestStalledScanSkipsExpiry reproduces a resume after SIGSTOP, with 20 s old tip requests:
// the first scan expires nothing, so no have asks again; once peers are two heights ahead
// only the claim pass fetches the entry. A scan after a short gap still expires.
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
		reqs, _ := holder.GetRequests(h, round)
		if !stalled {
			require.True(t, reqs.IsEmpty(), "a scan after a short gap expires")
			require.NotEmpty(t, announcer.receivedHaves)
			continue
		}
		require.Equal(t, []int{0, 1, 2}, reqs.GetTrueIndices(), "the scan after a stall expires nothing")
		require.Empty(t, announcer.receivedHaves)
		require.Zero(t, peers[0].sentWants()+peers[1].sentWants())

		setPeerHeights(r, h+2)
		r.scan()
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		require.True(t, entry.behind)
		r.pmtx.Unlock()
		require.Empty(t, announcer.receivedHaves)
		require.Empty(t, holder.receivedHaves)
		wants := append(peers[0].sentWantMsgs(), peers[1].sentWantMsgs()...)
		require.NotEmpty(t, wants)
		for _, want := range wants {
			require.True(t, want.Prove, "only the claim pass asks")
		}
		reqs, _ = announcer.GetRequests(h, round)
		require.Subset(t, reqs.GetTrueIndices(), []int{0, 1, 2}, "the stalled requests expire a scan later")
	}
}

// TestSlowScanKeepsExpiry asserts that the stall gap runs from the end of the last scan: a
// scan slower than the request timeout must not turn expiry off for the next one.
func TestSlowScanKeepsExpiry(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	holder := r.getPeer(peers[0].ID())
	// progress a minute ahead keeps the tip from idling through the slow scan, which would
	// hand it to the claim pass.
	setTipProgress(r, h, round, -time.Minute)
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
	reqs, _ := holder.GetRequests(h, round)
	require.True(t, reqs.IsEmpty())
}

// TestHandedOffTipLeavesCatchingUpOnceComplete asserts that an idle tip handed to the claim
// pass counts as catching up only while incomplete, also once consensus adds the block.
func TestHandedOffTipLeavesCatchingUpOnceComplete(t *testing.T) {
	for _, added := range []bool{false, true} {
		r, _, cb, parts := newTipFixtureParts(t, 2)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setTipProgress(r, h, round, r.requestTimeout)
		r.scan()
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		require.True(t, entry.catchup && entry.handedOff && !entry.behind)
		r.pmtx.Unlock()
		require.True(t, r.IsCatchingUp(), "an incomplete entry")
		if added {
			r.AddBlock(h, round, parts)
		} else {
			for i := 0; i < int(parts.Total()); i++ {
				_, err := entry.block.AddOriginalPart(parts.GetPart(i))
				require.NoError(t, err)
			}
		}
		require.True(t, tipEntry(r, h, round).block.IsComplete())
		require.False(t, r.IsCatchingUp(), "added %v: a complete handed-off tip keeps the precommit delay", added)
	}
}

// TestBehindNeedsSeveralPeers asserts that the node counts as behind only once enough peers
// of known height, two of several and a third, report a height above the entry: one peer's
// height is unverified.
func TestBehindNeedsSeveralPeers(t *testing.T) {
	for _, tc := range []struct {
		peers, ahead int
		want         bool
	}{
		{peers: 1, ahead: 1, want: true},
		{peers: 2, ahead: 2, want: true},
		{peers: 2, ahead: 1, want: false},
		{peers: 7, ahead: 2, want: false},
		{peers: 7, ahead: 3, want: true},
	} {
		r, peers, cb, _ := newTipFixture(t, tc.peers)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		for _, rp := range peers[:tc.ahead] {
			r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 2})
		}
		entry := tipEntry(r, h, round)
		require.Equal(t, tc.want, r.behind(entry, r.getPeers(), time.Now()), "%d of %d peers ahead", tc.ahead, tc.peers)
		setCreated(r, h, round, time.Hour)
		for _, rp := range peers[:tc.ahead] {
			r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 1})
		}
		require.Equal(t, tc.want, r.behind(entry, r.getPeers(), time.Now()), "%d of %d peers one height ahead", tc.ahead, tc.peers)
	}

	// peers that reported no height yet count as not ahead: two peers ahead of seven, while
	// the other five have not reported, are not a third.
	for _, tc := range []struct {
		peers, unknown int
		want           bool
	}{{peers: 3, unknown: 1, want: true}, {peers: 7, unknown: 4, want: true}, {peers: 7, unknown: 5, want: false}, {peers: 7, unknown: 6, want: false}} {
		r, peers, cb, _ := newTipFixture(t, tc.peers)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		for i, rp := range peers {
			height := h + 2
			if i < tc.unknown {
				height = 0
			}
			r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: height})
		}
		require.Equal(t, tc.want, r.behind(tipEntry(r, h, round), r.getPeers(), time.Now()), "%d of %d peers without a height", tc.unknown, tc.peers)
	}

	// one peer announcing a far height does not turn the tip into a catch-up entry.
	r, peers, cb, _ := newTipFixture(t, 4)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).SetConsensusPeerState(&MockPeerStateEditor{height: 1e12})
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.False(t, entry.catchup || entry.behind)
	r.pmtx.Unlock()
	require.True(t, r.requestsHaves(h, round), "the tip still requests haves")
}
