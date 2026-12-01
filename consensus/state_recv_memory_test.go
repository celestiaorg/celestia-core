package consensus

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/types"
)

func TestStatePeerMsgReservations(t *testing.T) {
	cs, _ := randState(1)
	limiter := p2p.NewRecvMemoryLimiter(1000, 1000)
	// A part for another height is written to the WAL and then ignored.
	queue := func() {
		r, ok := limiter.TryAcquire("peer", 100)
		require.True(t, ok)
		part := &types.Part{Index: 0, Bytes: []byte("part")}
		cs.queuePeerMsg(msgInfo{Msg: &BlockPartMessage{Height: cs.rs.Height + 100, Part: part}, PeerID: "peer", reservation: r})
	}
	require.NoError(t, cs.Start())

	queue()
	require.Eventually(t, func() bool { return limiter.Used() == 0 }, time.Second, time.Millisecond, "handled message")

	// Hold the state machine in the first message so that the others are
	// still queued when it stops.
	cs.lockAll()
	queue()
	queue()
	queue()
	require.NoError(t, cs.Stop())
	cs.unlockAll()
	cs.Wait()
	require.Zero(t, limiter.Used(), "queued at stop")
	require.Empty(t, cs.peerMsgQueue)

	queue()
	require.Zero(t, limiter.Used(), "queued after stop")
}
