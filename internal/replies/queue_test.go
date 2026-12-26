package replies

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/conn"
	p2pmock "github.com/cometbft/cometbft/p2p/mock"
)

type testPeer struct {
	*p2pmock.Peer
	ch conn.ChannelStatus
}

func (p *testPeer) Status() conn.ConnectionStatus {
	return conn.ConnectionStatus{Channels: []conn.ChannelStatus{p.ch}}
}

func (p *testPeer) NodeInfo() p2p.NodeInfo {
	return p2p.DefaultNodeInfo{Channels: []byte{p.ch.ID}}
}

func newTestPeer(t *testing.T) *testPeer {
	p := &testPeer{Peer: p2pmock.NewPeer(nil), ch: conn.ChannelStatus{ID: 1, SendQueueCapacity: 3, SendQueueCapacityBytes: 10}}
	t.Cleanup(func() { require.NoError(t, p.Stop()) })
	return p
}

func TestBoundedRepliesProgressIndependently(t *testing.T) {
	a, b := newTestPeer(t), newTestPeer(t)
	var attempts []int
	needed := 8
	queue := New(1, 2, time.Minute, func(_ p2p.Peer, key int) int {
		attempts = append(attempts, key)
		return needed
	})
	queue.Submit(a, 1)
	queue.Submit(a, 1) // coalesced
	queue.Submit(a, 2)
	queue.Submit(a, 3) // over the request window
	queue.Submit(b, 4)
	require.Equal(t, []int{1, 4}, attempts)

	needed = 0
	a.ch.SendQueueBytes = 3
	b.ch.SendQueueBytes = 2
	queue.retry()
	require.Equal(t, []int{1, 4, 4}, attempts, "only the second peer has space")
	a.ch.SendQueueBytes = 0
	a.ch.SendQueueSize = a.ch.SendQueueCapacity
	queue.retry()
	require.Len(t, attempts, 3)
	a.ch.SendQueueSize = 0
	needed = 12 // TrySend can still fail after the capacity check.
	queue.retry()
	needed = 0
	queue.retry() // An empty transport queue accepts a single oversized reply.
	queue.retry()
	require.Equal(t, []int{1, 4, 4, 1, 1, 2}, attempts)
	require.Empty(t, queue.pending)
}

func TestDeferredReplyCleanup(t *testing.T) {
	peer := newTestPeer(t)
	attempts := 0
	queue := New(1, 2, time.Minute, func(p2p.Peer, int) int {
		attempts++
		return 1
	})
	queue.Submit(peer, 1)
	queue.RemovePeer(peer.ID())
	queue.retry()
	require.Empty(t, queue.pending)
	queue.Submit(peer, 2)
	queue.pending[peer.ID()][0].expires = time.Time{}
	queue.retry()
	require.Empty(t, queue.pending)
	queue.Submit(peer, 3)
	queue.Stop()
	queue.Submit(peer, 4)
	require.Equal(t, 3, attempts)
	require.Empty(t, queue.pending)
}
