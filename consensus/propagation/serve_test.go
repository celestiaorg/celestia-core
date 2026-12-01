package propagation

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/libs/log"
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

// The served maps keep the highest 16 heights (and 32 rounds per cached
// height), evicting the lowest, and are not pruned on commit. A stored height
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
	require.True(t, ps.admitServe(stored, 0))
	require.False(t, ps.admitServe(stored, 0), "a low stored height is tracked too")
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
