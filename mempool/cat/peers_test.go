package cat

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/mocks"
)

func TestPeerLifecycle(t *testing.T) {
	ids := newMempoolIDs()
	peer1 := &mocks.Peer{}
	peerID := p2p.ID("peer1")
	peer1.On("ID").Return(peerID)

	require.Nil(t, ids.GetPeer(1))
	require.Zero(t, ids.GetIDForPeer(peerID))
	require.Len(t, ids.GetAll(), 0)
	ids.ReserveForPeer(peer1)

	id := ids.GetIDForPeer(peerID)
	require.Equal(t, uint16(1), id)
	require.Equal(t, peer1, ids.GetPeer(id))
	require.Len(t, ids.GetAll(), 1)

	// duplicate peer should be handled gracefully (no panic)
	require.NotPanics(t, func() {
		ids.ReserveForPeer(peer1)
	})

	// peer should still have the same ID and be present
	require.Equal(t, id, ids.GetIDForPeer(peerID))
	require.Equal(t, peer1, ids.GetPeer(id))
	require.Len(t, ids.GetAll(), 1)

	// Test that peer object gets replaced when reserving with same ID
	peer2 := &mocks.Peer{}
	peer2.On("ID").Return(peerID) // same ID as peer1
	peer1.On("IsRunning").Return(false)

	require.NotPanics(t, func() {
		ids.ReserveForPeer(peer2)
	})

	// Should still have the same ID but now with the new peer object
	require.Equal(t, id, ids.GetIDForPeer(peerID))
	require.Equal(t, peer2, ids.GetPeer(id)) // peer2 should have replaced peer1
	require.Len(t, ids.GetAll(), 1)

	require.Equal(t, ids.Reclaim(peerID), id)
	require.Nil(t, ids.GetPeer(id))
	require.Zero(t, ids.GetIDForPeer(peerID))
	require.Len(t, ids.GetAll(), 0)
}

// TestPeerConcurrentReservation tests the fix for the duplicate peer panic
// by attempting to reserve the same peer concurrently, which could happen
// in a high load scenario with rapid peer additions/removals
func TestPeerConcurrentReservation(t *testing.T) {
	ids := newMempoolIDs()
	peer1 := &mocks.Peer{}
	peerID := p2p.ID("peer1")
	peer1.On("ID").Return(peerID)

	const numGoroutines = 20
	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	// Try to reserve the same peer multiple times concurrently
	for i := 0; i < numGoroutines; i++ {
		go func() {
			defer wg.Done()
			// This should not panic and should be handled gracefully
			require.NotPanics(t, func() {
				ids.ReserveForPeer(peer1)
			})
		}()
	}

	wg.Wait()

	// Verify that the peer was added exactly once
	require.Len(t, ids.GetAll(), 1)
	id := ids.GetIDForPeer(peerID)
	require.NotZero(t, id)
	require.Equal(t, peer1, ids.GetPeer(id))
}

// TestReserveForPeerKeepsRunningPeer checks that a second connection with the
// same ID does not replace a running peer.
func TestReserveForPeerKeepsRunningPeer(t *testing.T) {
	ids := newMempoolIDs()
	peerID := p2p.ID("peer1")
	running, second := &mocks.Peer{}, &mocks.Peer{}
	running.On("ID").Return(peerID)
	running.On("IsRunning").Return(true)
	second.On("ID").Return(peerID)

	ids.ReserveForPeer(running)
	ids.ReserveForPeer(second)
	require.True(t, ids.GetPeer(ids.GetIDForPeer(peerID)) == p2p.Peer(running))
}
