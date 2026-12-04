package propagation

import (
	"testing"
	"time"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/state"
)

func TestRequestFromPeer(t *testing.T) {
	t.Run("maximum concurrent request count - want not sent", func(t *testing.T) {
		reactors, prop, _, _ := createTestCreatorsWithProposal(t, 2, 1, 2, 1000000)
		reactor1 := reactors[0]
		reactor2 := reactors[1]

		p2 := reactor1.getPeer(reactor2.self)
		require.NotNil(t, p2)

		// set the concurrent limit to the max
		p2.concurrentReqs.Store(ConcurrentRequestLimit(len(reactor1.getPeers()), int(prop.BlockID.PartSetHeader.Total)*2))

		// send a have
		p2.receivedHaves <- request{
			height: prop.Height,
			round:  prop.Round,
			index:  uint32(0),
		}
		time.Sleep(200 * time.Millisecond)

		p1 := reactor2.getPeer(reactor1.self)
		require.NotNil(t, p1)
		wants, has := p1.GetWants(prop.Height, prop.Round)
		if has {
			assert.True(t, wants.IsEmpty())
		}
	})

	t.Run("maximum concurrent request count - want sent after receiving a part", func(t *testing.T) {
		reactors, prop, _, _ := createTestCreatorsWithProposal(t, 2, 1, 2, 1000000)
		reactor1 := reactors[0]
		reactor2 := reactors[1]

		p2 := reactor1.getPeer(reactor2.self)
		require.NotNil(t, p2)

		p2.concurrentReqs.Store(ConcurrentRequestLimit(len(reactor1.getPeers()), int(prop.BlockID.PartSetHeader.Total)*2))
		p2.receivedHaves <- request{
			height: prop.Height,
			round:  prop.Round,
			index:  0,
		}
		p2.receivedParts <- partData{height: prop.Height, round: prop.Round}
		time.Sleep(200 * time.Millisecond)

		p1 := reactor2.getPeer(reactor1.self)
		require.NotNil(t, p1)
		wants, has := p1.GetWants(prop.Height, prop.Round)
		require.True(t, has)
		assert.False(t, wants.IsEmpty())
		assert.True(t, wants.GetIndex(0))
	})

	t.Run("not requesting part - already requested from another peer", func(t *testing.T) {
		reactors, prop, _, _ := createTestCreatorsWithProposal(t, 3, 1, 2, 1000000)
		reactor1 := reactors[0]
		reactor2 := reactors[1]
		reactor3 := reactors[2]

		// set the request to be sent from another peer
		p3 := reactor1.getPeer(reactor3.self)
		require.NotNil(t, p3)
		p3.initialize(prop.Height, prop.Round, int(prop.BlockID.PartSetHeader.Total))
		reqs, has := p3.GetRequests(prop.Height, prop.Round)
		require.True(t, has)
		reqs.SetIndex(0, true)

		p2 := reactor1.getPeer(reactor2.self)
		require.NotNil(t, p2)

		p2.concurrentReqs.Store(0)
		p2.receivedHaves <- request{
			height: prop.Height,
			round:  prop.Round,
			index:  0,
		}
		time.Sleep(200 * time.Millisecond)

		p1 := reactor2.getPeer(reactor1.self)
		require.NotNil(t, p1)
		wants, has := p1.GetWants(prop.Height, prop.Round)
		if has {
			assert.False(t, wants.GetIndex(0))
		}
	})
	t.Run("part requested successfully + checking if haves were broadcasted", func(t *testing.T) {
		reactors, prop, _, _ := createTestCreatorsWithProposal(t, 3, 1, 2, 1000000)
		reactor1 := reactors[0]
		reactor2 := reactors[1]
		reactor3 := reactors[2]

		p2 := reactor1.getPeer(reactor2.self)
		require.NotNil(t, p2)
		p2.concurrentReqs.Store(0)
		p2.receivedHaves <- request{
			height: prop.Height,
			round:  prop.Round,
			index:  0,
		}
		p2.RequestsReady()

		time.Sleep(200 * time.Millisecond)

		p1 := reactor2.getPeer(reactor1.self)
		require.NotNil(t, p1)
		wants, has := p1.GetWants(prop.Height, prop.Round)
		require.True(t, has)
		assert.False(t, wants.IsEmpty())
		assert.True(t, wants.GetIndex(0))

		// check if haves have been received by the third reactor
		p1 = reactor3.getPeer(reactor1.self)
		require.NotNil(t, p1)
		haves, has := p1.GetHaves(prop.Height, prop.Round)
		require.True(t, has)
		assert.False(t, haves.IsEmpty())
		assert.True(t, haves.GetIndex(0))
	})
	t.Run("batch parts requested successfully + checking if haves were broadcasted", func(t *testing.T) {
		reactors, prop, _, _ := createTestCreatorsWithProposal(t, 3, 1, 2, 1000000)
		reactor1 := reactors[0]
		reactor2 := reactors[1]
		reactor3 := reactors[2]

		p2 := reactor1.getPeer(reactor2.self)
		require.NotNil(t, p2)
		p2.concurrentReqs.Store(0)

		for i := 0; i < 10; i++ {
			p2.receivedHaves <- request{
				height: prop.Height,
				round:  prop.Round,
				index:  uint32(i),
			}
		}
		p2.RequestsReady()
		time.Sleep(200 * time.Millisecond)

		p1 := reactor2.getPeer(reactor1.self)
		require.NotNil(t, p1)
		wants, has := p1.GetWants(prop.Height, prop.Round)
		require.True(t, has)
		assert.False(t, wants.IsEmpty())
		for i := 0; i < 10; i++ {
			assert.True(t, wants.GetIndex(i), i)
		}

		// check if haves have been received by the third reactor
		p1 = reactor3.getPeer(reactor1.self)
		require.NotNil(t, p1)
		haves, has := p1.GetHaves(prop.Height, prop.Round)
		require.True(t, has)
		assert.False(t, haves.IsEmpty())
		for i := 0; i < 10; i++ {
			assert.True(t, haves.GetIndex(i), i)
		}
	})
}

func TestReqLimit(t *testing.T) {
	tests := []struct {
		name       string
		partsCount int
		expected   int
	}{
		{
			name:       "single part",
			partsCount: 1,
			expected:   34,
		},
		{
			name:       "multiple parts exact division",
			partsCount: 2,
			expected:   17,
		},
		{
			name:       "multiple parts rounding up",
			partsCount: 3,
			expected:   12,
		},
		{
			name:       "parts count exceeds 34",
			partsCount: 35,
			expected:   1,
		},
		{
			name:       "minimum allowed value",
			partsCount: 34,
			expected:   1,
		},
		{
			name:       "very large parts count",
			partsCount: 1000,
			expected:   1,
		},
		{
			name:       "zero parts count",
			partsCount: 0,
			expected:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ReqLimit(tt.partsCount)
			if got != tt.expected {
				t.Errorf("ReqLimit(%d) = %d, want %d", tt.partsCount, got, tt.expected)
			}
		})
	}
}

func TestMultipleRequestsPerPart(t *testing.T) {
	reactors, prop, _, cb := createTestCreatorsWithProposal(t, 3, 1, 1, 10)
	reactor1 := reactors[0]
	reactor2 := reactors[1]
	reactor3 := reactors[2]

	reactor1.handleHaves(reactor2.self, &proptypes.HaveParts{
		Height: prop.Height,
		Round:  prop.Round,
		Parts: []proptypes.PartMetaData{{
			Index: 0,
			Hash:  cb.PartsHashes[0],
		}},
	})

	reactor1.handleHaves(reactor3.self, &proptypes.HaveParts{
		Height: prop.Height,
		Round:  prop.Round,
		Parts: []proptypes.PartMetaData{{
			Index: 0,
			Hash:  cb.PartsHashes[0],
		}},
	})

	time.Sleep(200 * time.Millisecond)

	// verify that two wants has been sent
	p1 := reactor2.getPeer(reactor1.self)
	haves, has := p1.GetWants(prop.Height, prop.Round)
	require.True(t, has)
	assert.True(t, haves.GetIndex(0))

	p1 = reactor3.getPeer(reactor1.self)
	haves, has = p1.GetWants(prop.Height, prop.Round)
	require.True(t, has)
	assert.True(t, haves.GetIndex(0))
}

// ageRequests moves the peer's last request and last received part back by d, and its
// credited parts at least as far.
func ageRequests(ps *PeerState, height int64, round int32, d time.Duration) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	at := time.Now().Add(-d) // one instant, so the aged ask reads as unserved
	ps.state[height][round].requestedAt = at
	ps.state[height][round].lastPartAt = at
	if ps.lastCreditAt.After(time.Now().Add(-d)) {
		ps.lastCreditAt = time.Now().Add(-d) // and the peer silent for d
	}
	if ps.strikeAt.After(time.Now().Add(-d)) {
		ps.strikeAt = ps.strikeAt.Add(-d) // still before the aged ask
	}
	for i := range ps.credits {
		if ps.credits[i].at.After(time.Now().Add(-d)) {
			ps.credits[i].at = time.Now().Add(-d)
		}
	}
}

// ageServedRequests is ageRequests for a peer that kept serving the claim: its last part
// lands just after the aged ask.
func ageServedRequests(ps *PeerState, height int64, round int32, d time.Duration) {
	ageRequests(ps, height, round, d)
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	ps.state[height][round].lastPartAt = ps.state[height][round].requestedAt.Add(time.Millisecond)
}

// TestTipExpiryRequeuesHaves asserts that a tip part at the request limit is requested
// from another peer that announced it once the first request expires, with no new have.
func TestTipExpiryRequeuesHaves(t *testing.T) {
	reactors, prop, _, cb := createTestCreatorsWithProposal(t, 3, 1, 2, 1000000)
	for _, r := range reactors {
		r.ticker.Stop()
	}
	receiver, first, second := reactors[0], reactors[1], reactors[2]
	h, round := prop.Height, prop.Round
	require.Equal(t, 1, ReqLimit(len(cb.PartsHashes)))
	have := func(from *Reactor) {
		receiver.handleHaves(from.self, &proptypes.HaveParts{Height: h, Round: round,
			Parts: []proptypes.PartMetaData{{Index: 5, Hash: cb.PartsHashes[5]}}})
	}
	wanted := func(from *Reactor) bool {
		w, has := from.getPeer(receiver.self).GetWants(h, round)
		return has && w.GetIndex(5)
	}

	have(first)
	require.Eventually(t, func() bool { return wanted(first) }, 2*time.Second, 10*time.Millisecond)
	have(second)
	time.Sleep(300 * time.Millisecond)
	require.False(t, wanted(second), "the part is at the request limit")
	_, _, maxRequests, _ := receiver.getAllState(h, round, false)
	require.True(t, maxRequests.GetIndex(5))

	// no peer sends a requested part for twice the request timeout
	ageRequests(receiver.getPeer(first.self), h, round, 2*receiver.requestTimeout)
	receiver.scan()
	require.False(t, maxRequests.GetIndex(5), "expiry reopens the part")
	require.Eventually(t, func() bool { return wanted(second) }, 2*time.Second, 10*time.Millisecond)
}

func createTestCreatorsWithProposal(t *testing.T, reactorsCount int, height int64, txCount, txSize int) (
	[]*Reactor,
	*types.Proposal,
	*types.PartSet,
	*proptypes.CompactBlock,
) {
	reactors, leakedSwitches := createTestReactors(reactorsCount, cfg.DefaultP2PConfig(), false, "/tmp/test")
	stopSwitchesOnCleanup(t, leakedSwitches)

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	prop, ps, _, metaData := createTestProposal(t, sm, pv, height, 0, txCount, txSize)
	cb, _ := createCompactBlock(t, prop, ps, metaData)

	for _, reactor := range reactors {
		added := reactor.AddProposal(cb)
		require.True(t, added)
	}
	return reactors, prop, ps, cb
}

// copyFixture is a catch-up entry missing parts 0 and 1, whose first peer was asked for
// both, sent part 0, and then nothing for twice the request timeout.
type copyFixture struct {
	r      *Reactor
	peers  []*recordingPeer
	parts  *types.PartSet
	height int64
}

func newCopyFixture(t *testing.T, peers int) *copyFixture {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	entry := addCatchupEntry(r, prop.Height, 0, parts.Header())
	// part 0 arrived from elsewhere after peer 0 was asked for parts 0 and 1.
	for i := 0; i < int(parts.Total()); i++ {
		if i == 1 {
			continue
		}
		_, err := entry.block.AddOriginalPart(parts.GetPart(i))
		require.NoError(t, err)
	}
	f := &copyFixture{r: r, parts: parts, height: prop.Height}
	for i := 0; i < peers; i++ {
		rp := addRecordingPeer(t, r, 0)
		r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: 10})
		f.peers = append(f.peers, rp)
	}
	x := f.ps(0)
	x.AddRequests(f.height, 0, createBitArray(int(parts.Total())*2, []int{0, 1}))
	require.Equal(t, []int{0, 1}, f.outstanding(0))
	ageRequests(x, f.height, 0, 2*catchupTimeout())
	return f
}

// addCatchupEntry adds a catch-up entry for psh at height and round, as AddCommitment does
// without its immediate request.
func addCatchupEntry(r *Reactor, height int64, round int32, psh types.PartSetHeader) *proposalData {
	entry := newProposalData(&proptypes.CompactBlock{Proposal: types.Proposal{Height: height, Round: round}},
		proptypes.NewCombinedPartSetFromOriginal(types.NewPartSetFromHeader(psh, types.BlockPartSizeBytes), true))
	entry.catchup = true
	r.pmtx.Lock()
	defer r.pmtx.Unlock()
	if r.proposals[height] == nil {
		r.proposals[height] = make(map[int32]*proposalData)
	}
	r.proposals[height][round] = entry
	return entry
}

func (f *copyFixture) ps(peer int) *PeerState { return f.r.getPeer(f.peers[peer].ID()) }

// deliver hands the reactor part i from the given peer, with one byte changed if flip.
func (f *copyFixture) deliver(peer, i int, flip bool) {
	part := f.parts.GetPart(i)
	data := append([]byte(nil), part.Bytes...)
	if flip {
		data[0] ^= 1
	}
	f.r.handleRecoveryPart(f.peers[peer].ID(), &proptypes.RecoveryPart{Height: f.height, Round: 0, Index: part.Index, Data: data, Proof: &part.Proof})
}

func (f *copyFixture) outstanding(peer int) []int {
	reqs, has := f.ps(peer).GetRequests(f.height, 0)
	if !has {
		return nil
	}
	return reqs.GetTrueIndices()
}

func (f *copyFixture) sent() (n int) {
	for _, rp := range f.peers {
		n += rp.sentWants()
	}
	return n
}

// TestRequestedCopyDoesNotHoldClaim asserts that a matching copy of a part we asked the
// peer for clears that request but keeps none of its others outstanding: we held the part.
func TestRequestedCopyDoesNotHoldClaim(t *testing.T) {
	f := newCopyFixture(t, 2)
	f.deliver(0, 0, false)
	require.Equal(t, []int{1}, f.outstanding(0))
	f.r.scan()
	require.Empty(t, f.outstanding(0))
	require.Equal(t, 1, f.peers[1].sentWants(), "the part it held back is asked elsewhere")
}

// TestRepeatedCopyDoesNotHoldClaim asserts that a copy credits its request once, so a
// peer resending it cannot keep its claim alive.
func TestRepeatedCopyDoesNotHoldClaim(t *testing.T) {
	f := newCopyFixture(t, 2)
	f.deliver(0, 0, false)
	ageRequests(f.ps(0), f.height, 0, 2*catchupTimeout())
	f.deliver(0, 0, false)
	f.r.scan()
	require.Empty(t, f.outstanding(0))
	require.Equal(t, 1, f.peers[1].sentWants())
}

// TestUnsolicitedCopyDoesNotHoldClaim asserts that a copy from a peer never asked for the
// part does not keep another peer's claim alive.
func TestUnsolicitedCopyDoesNotHoldClaim(t *testing.T) {
	f := newCopyFixture(t, 2)
	f.deliver(1, 0, false)
	f.r.scan()
	require.Empty(t, f.outstanding(0))
	require.Equal(t, 1, f.peers[1].sentWants())
}

// TestMismatchedCopyDoesNotHoldClaim asserts that a copy whose bytes differ from the held
// part does not keep the peer's claim alive.
func TestMismatchedCopyDoesNotHoldClaim(t *testing.T) {
	f := newCopyFixture(t, 2)
	f.deliver(0, 0, true)
	f.r.scan()
	require.Empty(t, f.outstanding(0))
	require.Equal(t, 1, f.peers[1].sentWants())
}
