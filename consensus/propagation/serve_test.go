package propagation

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cfg "github.com/cometbft/cometbft/config"
	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/p2p"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

// queuePeer is a recordingPeer that reports a settable data send queue size.
type queuePeer struct {
	*recordingPeer
	dataQueue atomic.Int64
	wantQueue atomic.Int64
}

func (qp *queuePeer) SendQueueSize(chID byte) int {
	switch chID {
	case DataChannel:
		return int(qp.dataQueue.Load())
	case WantChannel:
		return int(qp.wantQueue.Load())
	}
	return 0
}

func addQueuePeer(t *testing.T, r *Reactor) *queuePeer {
	t.Helper()
	qp := &queuePeer{recordingPeer: newRecordingPeer(1_000_000)}
	r.setPeer(qp.ID(), newPeerState(context.Background(), qp, log.NewNopLogger()))
	return qp
}

func budgetTokens(b *tokenBucket) float64 {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.tokens
}

// A part already sent is not sent again while the peer's data queue holds
// messages, and is once the queue drains.
func TestCopyNotResentWhileQueued(t *testing.T) {
	t.Run("cached", func(t *testing.T) {
		r, ps := newStoredBlockReactor(t)
		qp := addQueuePeer(t, r)
		height := cacheTestProposal(t, r, 0, ps)
		total := int(ps.Total())
		want := wantAllParts(height, 0, ps.Total(), true)

		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), total)

		qp.dataQueue.Store(32)
		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), total, "copies still queued are not sent again")

		qp.dataQueue.Store(0)
		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), 2*total, "drained copies are sent again")
	})

	t.Run("stored", func(t *testing.T) {
		r, ps := newStoredBlockReactor(t)
		r.storedPartsBudget = newTokenBucket(0, 1000)
		qp := addQueuePeer(t, r)
		total := int(ps.Total())
		want := storedWant(ps.Total(), int32(total), allOriginal(ps.Total())...)

		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), total)
		tokens := budgetTokens(r.storedPartsBudget)

		qp.dataQueue.Store(32)
		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), total, "copies still queued are not sent again")
		require.Equal(t, tokens, budgetTokens(r.storedPartsBudget), "a refused copy takes no token")

		qp.dataQueue.Store(0)
		r.handleWants(qp.ID(), want)
		require.Len(t, qp.sentParts(), 2*total, "drained copies are sent again")
	})
}

// Problem 2, inverted: a requester whose copies are still queued keeps asking.
// The asks are dropped without counting toward the cap, so it is served in
// full once the queue drains.
func TestServeCapReproInverted(t *testing.T) {
	sReactors, sSwitches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, sSwitches)
	server := sReactors[0]
	ps := storeTestBlock(t, server)
	const h = storedTestHeight
	server.Prune(h)
	server.AddBlock(h, 0, ps)
	toR := addQueuePeer(t, server)
	total := int(ps.Total())
	want := storedWant(ps.Total(), int32(total), allOriginal(ps.Total())...)

	server.handleWants(toR.ID(), want)
	require.Len(t, toR.sentParts(), total)
	toR.dataQueue.Store(int64(total))
	const passes = 10
	for i := 1; i < passes; i++ {
		server.handleWants(toR.ID(), want)
		require.Len(t, toR.sentParts(), total, "pass %d: nothing is queued twice", i)
	}

	toR.dataQueue.Store(0)
	server.handleWants(toR.ID(), want)
	require.Len(t, toR.sentParts(), 2*total, "the requester is served once the queue drains")
}

// A part sent by clearWants counts as served: a later want while it is
// still queued gets nothing.
func TestClearWantsMarksServed(t *testing.T) {
	r, _ := newStoredBlockReactor(t)
	qp := addQueuePeer(t, r)
	ps := makeTestPartSet(t, 1)
	psh := ps.Header()
	total := int(ps.Total())
	r.pmtx.Lock()
	height := r.height
	r.pmtx.Unlock()
	r.AddCommitment(height, 0, &psh)

	want := wantAllParts(height, 0, ps.Total(), true)
	r.handleWants(qp.ID(), want)
	require.Empty(t, qp.sentParts(), "no part is available yet")

	r.AddBlock(height, 0, ps)
	require.Eventually(t, func() bool {
		return len(qp.sentParts()) == total
	}, 5*time.Second, 10*time.Millisecond, "the parked want is served when the block arrives")

	qp.dataQueue.Store(int64(total))
	r.handleWants(qp.ID(), want)
	require.Len(t, qp.sentParts(), total, "parts sent by clearWants are not queued twice")
}

// The served maps hold at most 16 heights (and 32 rounds per cached height),
// evicting the lowest, and are not pruned on commit. A stored height
// below all kept ones is still tracked, so S1 applies to it.
func TestServedPartsKeepHighestHeights(t *testing.T) {
	ps := newTestPeerState()
	stored := &partServer{p: ps, stored: true, blockHash: []byte("block"), size: 4}
	for h := int64(1); h <= 20; h++ {
		stored.height = h
		require.True(t, ps.admitServe(stored, 0))
	}
	require.Len(t, ps.storedServed, MaxPeerStateHeights)
	for h := int64(1); h <= 4; h++ {
		require.NotContains(t, ps.storedServed, h)
	}
	require.False(t, ps.admitServe(stored, 0), "a stored copy is not sent again while queued")
	stored.height = 2
	require.False(t, ps.admitServe(stored, 0), "a height below the lowest tracked one is refused when full")
	require.NotContains(t, ps.storedServed, int64(2))
	require.Empty(t, ps.servedParts, "stored parts never touch the cached map")

	cached := &partServer{p: ps, height: 30, blockHash: []byte("block"), size: 4}
	for r := int32(0); r <= MaxPeerStateRoundsPerHeight; r++ {
		cached.round = r
		ps.admitServe(cached, 0)
	}
	require.Len(t, ps.servedParts[30], MaxPeerStateRoundsPerHeight)
	require.NotContains(t, ps.servedParts[30], int32(0), "the lowest round is evicted")
	for h := int64(31); h <= 50; h++ {
		cached.height = h
		ps.admitServe(cached, 0)
	}
	require.Len(t, ps.servedParts, MaxPeerStateHeights)
	require.NotContains(t, ps.servedParts, int64(34))

	ps.prune(100)
	require.Len(t, ps.storedServed, MaxPeerStateHeights, "commit does not prune served parts")
	require.Len(t, ps.servedParts, MaxPeerStateHeights)
}

// A peer cannot reset its served counts by asking for heights below the ones tracked:
// alternating two low heights would otherwise evict each other's counts, so every
// part would look like a first send again.
func TestServedPartsLowHeightsCannotReset(t *testing.T) {
	for _, stored := range []bool{true, false} {
		ps := newTestPeerState()
		srv := &partServer{p: ps, stored: stored, capped: true, resend: true, blockHash: []byte("block"), size: 4}
		served := func() int {
			if stored {
				return len(ps.storedServed)
			}
			return len(ps.servedParts)
		}
		for h := int64(3); h < 3+MaxPeerStateHeights; h++ {
			srv.height = h
			require.True(t, ps.admitServe(srv, 0))
		}
		require.Equal(t, MaxPeerStateHeights, served())
		for i := 0; i < 10; i++ {
			srv.height = int64(1 + i%2)
			require.False(t, ps.admitServe(srv, 0), "height %d is below the lowest tracked one", srv.height)
		}
		// a higher height still evicts the lowest, which then cannot come back at zero.
		srv.height = 3 + MaxPeerStateHeights
		require.True(t, ps.admitServe(srv, 0))
		srv.height = 3
		require.False(t, ps.admitServe(srv, 0), "an evicted height is not counted from zero again")
		// a tracked height keeps its counts and cap.
		srv.height = 4
		for i := 1; i < MaxServesPerPart; i++ {
			require.True(t, ps.admitServe(srv, 0))
		}
		require.False(t, ps.admitServe(srv, 0), "a tracked height keeps its cap")
		require.Equal(t, MaxPeerStateHeights, served())
	}
}

// Rounds of a height follow the same rule: once a height's counts hold
// MaxPeerStateRoundsPerHeight rounds, an evicted or lower round is refused, not reset.
func TestServedPartsLowRoundsCannotReset(t *testing.T) {
	ps := newTestPeerState()
	srv := &partServer{p: ps, height: 5, capped: true, resend: true, blockHash: []byte("block"), size: 4}
	for r := int32(2); r < 2+MaxPeerStateRoundsPerHeight; r++ {
		srv.round = r
		require.True(t, ps.admitServe(srv, 0))
	}
	require.Len(t, ps.servedParts[5], MaxPeerStateRoundsPerHeight)
	for i := 0; i < 10; i++ {
		srv.round = int32(i % 2)
		require.False(t, ps.admitServe(srv, 0), "round %d is below the lowest tracked one", srv.round)
	}
	srv.round = 2 + MaxPeerStateRoundsPerHeight
	require.True(t, ps.admitServe(srv, 0), "a newer round evicts the lowest")
	srv.round = 2
	require.False(t, ps.admitServe(srv, 0), "an evicted round is not counted from zero again")
	require.Len(t, ps.servedParts[5], MaxPeerStateRoundsPerHeight)
}

// A cached part is sent at most MaxServesPerPart times across want/drain
// cycles; asks while the copy is queued do not count.
func TestServeCapCountsDrainedCopies(t *testing.T) {
	r, ps := newStoredBlockReactor(t)
	qp := addQueuePeer(t, r)
	height := cacheTestProposal(t, r, 0, ps)
	total := int(ps.Total())
	want := wantAllParts(height, 0, ps.Total(), true)

	for cycle := 0; cycle < 5; cycle++ {
		r.handleWants(qp.ID(), want)
		qp.dataQueue.Store(int64(total))
		r.handleWants(qp.ID(), want)
		qp.dataQueue.Store(0)
	}
	require.Len(t, qp.sentParts(), MaxServesPerPart*total)
	r.handleWants(qp.ID(), want)
	require.Len(t, qp.sentParts(), MaxServesPerPart*total, "the cap refuses a fourth copy")
}

// S1 reads the data channel's queue by its ID, not another channel's.
func TestSendQueueSizeByChannelID(t *testing.T) {
	qp := &queuePeer{recordingPeer: newRecordingPeer(0)}
	qp.dataQueue.Store(5)
	require.False(t, sendQueueEmpty(qp))
	qp.dataQueue.Store(0)
	qp.wantQueue.Store(5)
	require.True(t, sendQueueEmpty(qp))
	require.True(t, sendQueueEmpty(newRecordingPeer(0)), "a peer that cannot tell is served as today")
}

// fillingQueuePeer is a queuePeer whose data queue grows with every part queued to it.
type fillingQueuePeer struct {
	*queuePeer
}

func (fp *fillingQueuePeer) TrySend(e p2p.Envelope) bool {
	sent := fp.queuePeer.TrySend(e)
	if _, isPart := e.Message.(*propproto.RecoveryPart); sent && isPart {
		fp.dataQueue.Add(1)
	}
	return sent
}

// oneWant returns a want for one part of a cached proposal of total combined parts.
func oneWant(height int64, round int32, total uint32, index int, prove bool) *proptypes.WantParts {
	parts := bits.NewBitArray(int(total))
	parts.SetIndex(index, true)
	return &proptypes.WantParts{Parts: parts, Height: height, Round: round, Prove: prove, MissingPartsCount: 1}
}

func countSent(parts []*propproto.RecoveryPart, index uint32) int {
	n := 0
	for _, p := range parts {
		if p.Index == index {
			n++
		}
	}
	return n
}

// Concurrent clearWants and a handleWants for the same part and peer queue it once.
func TestConcurrentServesQueueOneCopy(t *testing.T) {
	r, ps := newStoredBlockReactor(t)
	fp := &fillingQueuePeer{queuePeer: &queuePeer{recordingPeer: newRecordingPeer(1_000_000)}}
	r.setPeer(fp.ID(), newPeerState(context.Background(), fp, log.NewNopLogger()))
	peer := r.getPeer(fp.ID())
	height := cacheTestProposal(t, r, 0, ps)
	total := ps.Total() * 2 // original and parity parts

	const clearers = 16
	for index := 0; index < 20; index++ {
		part := ps.GetPart(index)
		peer.Initialize(height, 0, int(total))
		require.NoError(t, peer.SetWant(height, 0, index, true))
		require.True(t, peer.SetRemainingRequests(height, 0, int(total)))
		rpart := &proptypes.RecoveryPart{Height: height, Round: 0, Index: uint32(index), Data: part.Bytes}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < clearers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r.clearWants(rpart, part.Proof)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r.handleWants(fp.ID(), oneWant(height, 0, total, index, true))
		}()
		close(start)
		wg.Wait()
		require.Equal(t, 1, countSent(fp.sentParts(), uint32(index)), "part %d", index)
	}
}

// A refused part in clearWants, a copy of which is already queued, still clears the
// want and counts toward the peer's remaining requests.
func TestClearWantsRefusedClearsWant(t *testing.T) {
	r, ps := newStoredBlockReactor(t)
	qp := addQueuePeer(t, r)
	peer := r.getPeer(qp.ID())
	height := cacheTestProposal(t, r, 0, ps)
	total := ps.Total() * 2 // original and parity parts

	r.handleWants(qp.ID(), oneWant(height, 0, total, 0, true))
	require.Len(t, qp.sentParts(), 1)
	qp.dataQueue.Store(1)

	peer.Initialize(height, 0, int(total))
	require.NoError(t, peer.SetWant(height, 0, 0, true))
	require.True(t, peer.SetRemainingRequests(height, 0, 2))
	part := ps.GetPart(0)
	r.clearWants(&proptypes.RecoveryPart{Height: height, Round: 0, Index: 0, Data: part.Bytes}, part.Proof)

	require.Len(t, qp.sentParts(), 1, "the queued copy is not sent again")
	require.False(t, peer.WantsPart(height, 0, 0), "the want is cleared")
	require.Equal(t, 1, peer.GetRemainingRequests(height, 0))
}

// Proposer pushes are not counted: a want while a pushed part is queued is served,
// and wants are then served up to MaxServesPerPart.
func TestPushedPartIsNotCounted(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, cfg.DefaultP2PConfig())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	qp := addQueuePeer(t, r)

	prop, partSet, _, metaData := createTestProposal(t, sm, pv, 1, 0, 100, 1000)
	pushed := uncoveredParts(metaData, partSet.Total(), types.BlockPartSizeBytes, uint32(len(partSet.GetPart(int(partSet.Total()-1)).Bytes)))
	require.NotEmpty(t, pushed)
	require.NoError(t, r.ProposeBlock(prop, partSet, metaData))
	index := pushed[0]
	require.Equal(t, 1, countSent(qp.sentParts(), index), "the part is pushed")

	want := oneWant(prop.Height, prop.Round, partSet.Total()*2, int(index), false)
	qp.dataQueue.Store(4)
	r.handleWants(qp.ID(), want)
	require.Equal(t, 2, countSent(qp.sentParts(), index), "a want while the push is queued is served")

	qp.dataQueue.Store(0)
	for i := 1; i < MaxServesPerPart; i++ {
		r.handleWants(qp.ID(), want)
	}
	require.Equal(t, 1+MaxServesPerPart, countSent(qp.sentParts(), index))
	r.handleWants(qp.ID(), want)
	require.Equal(t, 1+MaxServesPerPart, countSent(qp.sentParts(), index), "the cap refuses the next copy")
}
