package cat

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/types"
)

func TestRequestSchedulerRerequest(t *testing.T) {
	var (
		requests        = newRequestScheduler(10*time.Millisecond, 1*time.Minute)
		tx              = types.Tx("tx")
		key             = tx.Key()
		peerA    uint16 = 1 // should be non-zero
		peerB    uint16 = 2
	)
	t.Cleanup(requests.Close)

	// check zero state
	require.Zero(t, requests.ForTx(key))
	require.False(t, requests.Has(peerA, key))
	// marking a tx that was never requested should return false
	require.False(t, requests.MarkReceived(peerA, key))

	// create a request
	closeCh := make(chan struct{})
	require.True(t, requests.Add(key, peerA, func(cbKey types.TxKey, timedOutPeer uint16) {
		require.Equal(t, key, cbKey)
		require.Equal(t, peerA, timedOutPeer)
		// the first peer times out to respond so we ask the second peer
		require.True(t, requests.Add(cbKey, peerB, func(retryKey types.TxKey, retryPeer uint16) {
			require.Equal(t, cbKey, retryKey)
			require.Equal(t, peerB, retryPeer)
			t.Fatal("did not expect to timeout")
		}))
		close(closeCh)
	}))

	// check that the request was added
	require.Equal(t, peerA, requests.ForTx(key))
	require.True(t, requests.Has(peerA, key))

	// should not be able to add the same request again
	require.False(t, requests.Add(key, peerA, nil))

	// wait for the scheduler to invoke the timeout
	<-closeCh

	// check that the request stil exists
	require.True(t, requests.Has(peerA, key))
	// check that peerB was requested
	require.True(t, requests.Has(peerB, key))

	// There should still be a request for the Tx
	require.Equal(t, peerB, requests.ForTx(key))

	// record a response from peerB
	require.True(t, requests.MarkReceived(peerB, key))

	// peerA comes in later with a response but it's still
	// considered a response from an earlier request
	require.True(t, requests.MarkReceived(peerA, key))
}

func TestRequestSchedulerLateResponseDoesNotClobberRerequest(t *testing.T) {
	var (
		requests        = newRequestScheduler(10*time.Millisecond, 1*time.Minute)
		tx              = types.Tx("tx")
		key             = tx.Key()
		peerA    uint16 = 1
		peerB    uint16 = 2
	)
	t.Cleanup(requests.Close)

	rerequested := make(chan struct{})
	require.True(t, requests.Add(key, peerA, func(cbKey types.TxKey, _ uint16) {
		// Only peerA's request should time out; give peerB's re-request a
		// long timeout so the checks below don't race its timer.
		requests.mtx.Lock()
		requests.responseTime = time.Minute
		requests.mtx.Unlock()
		require.True(t, requests.Add(cbKey, peerB, nil))
		close(rerequested)
	}))

	// peerA times out and the tx is re-requested from peerB
	<-rerequested
	require.Equal(t, peerB, requests.ForTx(key))

	// peerA responds late, while peerB's request is still in flight. It is
	// recognized as a response to the earlier request, but must not clear
	// peerB's reservation.
	require.True(t, requests.MarkReceived(peerA, key))
	require.Equal(t, peerB, requests.ForTx(key))

	// peerB's request concludes normally
	require.True(t, requests.MarkReceived(peerB, key))
	require.Zero(t, requests.ForTx(key))
}

// TestRequestSchedulerTimedOutPeerCannotBeReAdded checks that a timed-out peer
// cannot be added again while its timeout callback is still running.
func TestRequestSchedulerTimedOutPeerCannotBeReAdded(t *testing.T) {
	var (
		requests        = newRequestScheduler(10*time.Millisecond, time.Minute)
		key             = types.Tx("tx").Key()
		peerA    uint16 = 1
		peerB    uint16 = 2
	)
	t.Cleanup(requests.Close)

	entered := make(chan struct{})
	release := make(chan struct{})
	require.True(t, requests.Add(key, peerA, func(types.TxKey, uint16) {
		close(entered)
		<-release
	}))

	// the timeout fired: the current peer is cleared, but the callback is
	// still in flight and peerA's request slot is kept for a late response
	<-entered
	defer close(release)
	require.Zero(t, requests.ForTx(key))
	require.True(t, requests.Has(peerA, key))

	require.False(t, requests.Add(key, peerA, nil))
	require.True(t, requests.Add(key, peerB, nil))
}

func TestRequestSchedulerNonResponsivePeer(t *testing.T) {
	var (
		requests        = newRequestScheduler(10*time.Millisecond, time.Millisecond)
		tx              = types.Tx("tx")
		key             = tx.Key()
		peerA    uint16 = 1 // should be non-zero
	)

	require.True(t, requests.Add(key, peerA, nil))
	require.Eventually(t, func() bool {
		return requests.ForTx(key) == 0
	}, 100*time.Millisecond, 5*time.Millisecond)
}

func TestRequestSchedulerConcurrencyAddsAndReads(t *testing.T) {
	leaktest.CheckTimeout(t, time.Second)()
	requests := newRequestScheduler(10*time.Millisecond, time.Millisecond)
	defer requests.Close()

	N := 5
	keys := make([]types.TxKey, N)
	for i := 0; i < N; i++ {
		tx := types.Tx(fmt.Sprintf("tx%d", i))
		keys[i] = tx.Key()
	}

	addWg := sync.WaitGroup{}
	receiveWg := sync.WaitGroup{}
	doneCh := make(chan struct{})
	for i := 1; i < N*N; i++ {
		addWg.Add(1)
		go func(peer uint16) {
			defer addWg.Done()
			requests.Add(keys[int(peer)%N], peer, nil)
		}(uint16(i))
	}
	for i := 1; i < N*N; i++ {
		receiveWg.Add(1)
		go func(peer uint16) {
			defer receiveWg.Done()
			markReceived := func() {
				for _, key := range keys {
					if requests.Has(peer, key) {
						requests.MarkReceived(peer, key)
					}
				}
			}
			for {
				select {
				case <-doneCh:
					// need to ensure this is run
					// at least once after all adds
					// are done
					markReceived()
					return
				default:
					markReceived()
				}
			}
		}(uint16(i))
	}
	addWg.Wait()
	close(doneCh)

	receiveWg.Wait()

	for _, key := range keys {
		require.Zero(t, requests.ForTx(key))
	}
}

func TestRequestSchedulerRemove(t *testing.T) {
	requests := newRequestScheduler(time.Minute, time.Minute)
	t.Cleanup(requests.Close)

	var peerA uint16 = 1
	var peerB uint16 = 2
	key := types.Tx("tx").Key()

	// removing an unknown key is a no-op
	requests.Remove(key, peerA)

	require.True(t, requests.Add(key, peerA, nil))

	// removing with the wrong peer is a no-op: the request still belongs to peerA
	requests.Remove(key, peerB)
	require.Equal(t, peerA, requests.ForTx(key))
	require.True(t, requests.Has(peerA, key))

	requests.Remove(key, peerA)

	require.Zero(t, requests.ForTx(key))
	require.False(t, requests.Has(peerA, key))
	require.Equal(t, 0, requests.CountForPeer(peerA))

	// the key can be reserved again after removal
	require.True(t, requests.Add(key, peerA, nil))
}

func TestRequestSchedulerRemoveDoesNotRemoveAnotherPeersRequest(t *testing.T) {
	requests := newRequestScheduler(time.Minute, time.Minute)
	t.Cleanup(requests.Close)

	var peerA uint16 = 1
	var peerB uint16 = 2
	key := types.Tx("tx").Key()

	// peerA reserves the request, then disconnects before its send completes
	require.True(t, requests.Add(key, peerA, nil))
	requests.ClearAllRequestsFrom(peerA)

	// the tx is re-requested from peerB
	require.True(t, requests.Add(key, peerB, nil))

	// peerA's failed send now rolls back its reservation. It must not touch
	// peerB's request.
	requests.Remove(key, peerA)

	require.Equal(t, peerB, requests.ForTx(key))
	require.True(t, requests.Has(peerB, key))
}

func TestRequestSchedulerPerPeerLimit(t *testing.T) {
	requests := newRequestScheduler(time.Minute, time.Minute)
	t.Cleanup(requests.Close)

	var peerA uint16 = 1
	var peerB uint16 = 2

	keys := make([]types.TxKey, maxRequestsPerPeer)
	for i := 0; i < maxRequestsPerPeer; i++ {
		keys[i] = types.Tx(fmt.Sprintf("tx-%d", i)).Key()
		require.True(t, requests.Add(keys[i], peerA, nil))
	}

	// peerA is at capacity so you can no longer reserve the request spot
	overflow := types.Tx("overflow").Key()
	require.False(t, requests.Add(overflow, peerA, nil))
	// but the same tx can still be requested from another peer
	require.True(t, requests.Add(overflow, peerB, nil))

	// receiving a response frees a slot
	require.True(t, requests.MarkReceived(peerA, keys[0]))
	extra := types.Tx("extra").Key()
	require.True(t, requests.Add(extra, peerA, nil))
}

func TestRequestSchedulerCountForPeer(t *testing.T) {
	requests := newRequestScheduler(time.Minute, time.Minute)
	t.Cleanup(requests.Close)

	var peerA uint16 = 1
	var peerB uint16 = 2

	// Initially zero
	require.Equal(t, 0, requests.CountForPeer(peerA))
	require.Equal(t, 0, requests.CountForPeer(peerB))

	// Add requests to peerA
	for i := 0; i < 5; i++ {
		tx := types.Tx(fmt.Sprintf("tx-a-%d", i))
		require.True(t, requests.Add(tx.Key(), peerA, nil))
	}

	require.Equal(t, 5, requests.CountForPeer(peerA))
	require.Equal(t, 0, requests.CountForPeer(peerB))

	// Add requests to peerB
	for i := 0; i < 3; i++ {
		tx := types.Tx(fmt.Sprintf("tx-b-%d", i))
		require.True(t, requests.Add(tx.Key(), peerB, nil))
	}

	require.Equal(t, 5, requests.CountForPeer(peerA))
	require.Equal(t, 3, requests.CountForPeer(peerB))

	// Mark some as received
	tx := types.Tx("tx-a-0")
	requests.MarkReceived(peerA, tx.Key())

	require.Equal(t, 4, requests.CountForPeer(peerA))

	// Clear all from peerB
	requests.ClearAllRequestsFrom(peerB)

	require.Equal(t, 4, requests.CountForPeer(peerA))
	require.Equal(t, 0, requests.CountForPeer(peerB))
}

// TestRequestSchedulerClearAllRequestsFromKeepsOtherPeersRequest checks that
// clearing a peer only drops requests that peer still owns: a slot kept for a
// late response must not clear the re-request made to another peer.
func TestRequestSchedulerClearAllRequestsFromKeepsOtherPeersRequest(t *testing.T) {
	requests := newRequestScheduler(10*time.Millisecond, time.Minute)
	t.Cleanup(requests.Close)

	var (
		peerA uint16 = 1
		peerB uint16 = 2
		key          = types.Tx("tx").Key()
	)

	rerequested := make(chan struct{})
	require.True(t, requests.Add(key, peerA, func(cbKey types.TxKey, _ uint16) {
		// Only peerA's request should time out; give peerB's re-request a
		// long timeout so the checks below don't race its timer.
		requests.mtx.Lock()
		requests.responseTime = time.Minute
		requests.mtx.Unlock()
		require.True(t, requests.Add(cbKey, peerB, nil))
		close(rerequested)
	}))
	<-rerequested
	require.True(t, requests.Has(peerA, key)) // timed out, awaiting a late response

	// the timed-out request is dropped but not returned for re-request
	require.Empty(t, requests.ClearAllRequestsFrom(peerA))
	require.False(t, requests.Has(peerA, key))
	require.Equal(t, 0, requests.CountForPeer(peerA))
	require.Equal(t, peerB, requests.ForTx(key))
	require.True(t, requests.Has(peerB, key))
	requests.mtx.Lock()
	require.NotContains(t, requests.lateByPeer, peerA)
	requests.mtx.Unlock()

	// a request the peer still owns is cleared and returned
	owned := newRequestScheduler(time.Minute, time.Minute)
	t.Cleanup(owned.Close)
	require.True(t, owned.Add(key, peerA, nil))
	cleared := owned.ClearAllRequestsFrom(peerA)
	require.Len(t, cleared, 1)
	require.Contains(t, cleared, key)
	require.Zero(t, owned.ForTx(key))
}

// timeOutAll adds a request to peer for each key and waits until all of them
// timed out.
func timeOutAll(t *testing.T, requests *requestScheduler, peer uint16, keys []types.TxKey) {
	var wg sync.WaitGroup
	wg.Add(len(keys))
	for _, key := range keys {
		require.True(t, requests.Add(key, peer, func(types.TxKey, uint16) { wg.Done() }))
	}
	wg.Wait()
}

func testKeys(prefix string, n int) []types.TxKey {
	keys := make([]types.TxKey, n)
	for i := range keys {
		keys[i] = types.Tx(fmt.Sprintf("%s-%d", prefix, i)).Key()
	}
	return keys
}

// TestRequestSchedulerTimedOutRequestsFreeSlots checks that timed-out requests
// don't count toward maxRequestsPerPeer while their late responses are still
// accepted.
func TestRequestSchedulerTimedOutRequestsFreeSlots(t *testing.T) {
	requests := newRequestScheduler(time.Millisecond, time.Minute)
	t.Cleanup(requests.Close)
	var peerA, peerB uint16 = 1, 2

	keys := testKeys("timed-out", maxRequestsPerPeer)
	timeOutAll(t, requests, peerA, keys)
	require.Zero(t, requests.CountForPeer(peerA))

	// the peer can be asked for other txs, but not again for these
	requests.mtx.Lock()
	requests.responseTime = time.Minute
	requests.mtx.Unlock()
	require.True(t, requests.Add(types.Tx("new").Key(), peerA, nil))
	require.Equal(t, 1, requests.CountForPeer(peerA))
	require.False(t, requests.Add(keys[0], peerA, nil))

	// a late response is still recognized and leaves a re-request in flight
	require.True(t, requests.Add(keys[0], peerB, nil))
	require.True(t, requests.Has(peerA, keys[0]))
	require.True(t, requests.MarkReceived(peerA, keys[0]))
	require.False(t, requests.Has(peerA, keys[0]))
	require.False(t, requests.MarkReceived(peerA, keys[0]))
	require.Equal(t, peerB, requests.ForTx(keys[0]))

	// clearing the peer returns only its open request
	cleared := requests.ClearAllRequestsFrom(peerA)
	require.Len(t, cleared, 1)
	require.Contains(t, cleared, types.Tx("new").Key())
	require.False(t, requests.Has(peerA, keys[1]))
}

// TestRequestSchedulerTimeoutMarksLateBeforeCallback checks that when the
// timeout callback runs, the slot is already free and the same peer can't be
// asked for the tx again.
func TestRequestSchedulerTimeoutMarksLateBeforeCallback(t *testing.T) {
	requests := newRequestScheduler(time.Millisecond, time.Minute)
	t.Cleanup(requests.Close)
	var peerA uint16 = 1
	key := types.Tx("tx").Key()

	done := make(chan struct{})
	require.True(t, requests.Add(key, peerA, func(cbKey types.TxKey, peer uint16) {
		defer close(done)
		assert.Zero(t, requests.CountForPeer(peer))
		assert.True(t, requests.Has(peer, cbKey))
		assert.False(t, requests.Add(cbKey, peer, nil))
	}))
	<-done
}

// TestRequestSchedulerLateRequestsBounded checks that at most
// maxLateRequestsPerPeer timed-out requests are kept per peer.
func TestRequestSchedulerLateRequestsBounded(t *testing.T) {
	requests := newRequestScheduler(time.Millisecond, time.Minute)
	t.Cleanup(requests.Close)
	var peerA uint16 = 1

	keys := testKeys("late", maxLateRequestsPerPeer+maxRequestsPerPeer)
	for i := 0; i < len(keys); i += maxRequestsPerPeer {
		timeOutAll(t, requests, peerA, keys[i:i+maxRequestsPerPeer])
	}
	requests.mtx.Lock()
	require.Len(t, requests.lateByPeer[peerA], maxLateRequestsPerPeer)
	requests.mtx.Unlock()
	require.True(t, requests.Has(peerA, keys[0]))
	require.False(t, requests.Has(peerA, keys[len(keys)-1]))
}

// TestRequestSchedulerLateRequestExpires checks that a timed-out request is
// forgotten after the late response window.
func TestRequestSchedulerLateRequestExpires(t *testing.T) {
	requests := newRequestScheduler(time.Millisecond, 5*time.Millisecond)
	t.Cleanup(requests.Close)
	var peerA uint16 = 1
	key := types.Tx("tx").Key()

	timeOutAll(t, requests, peerA, []types.TxKey{key})
	require.Eventually(t, func() bool { return !requests.Has(peerA, key) }, time.Second, time.Millisecond)
	requests.mtx.Lock()
	require.Empty(t, requests.lateByPeer)
	requests.mtx.Unlock()
	require.True(t, requests.Add(key, peerA, nil))
}

// TestRequestSchedulerConcurrentTimeouts races timeouts against every other
// operation and checks the scheduler's maps stay consistent.
func TestRequestSchedulerConcurrentTimeouts(t *testing.T) {
	requests := newRequestScheduler(100*time.Microsecond, time.Millisecond)
	t.Cleanup(requests.Close)

	const peers = 4
	keys := testKeys("race", 64)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				key := keys[(i*7+w)%len(keys)]
				peer := uint16(1 + (i+w)%peers)
				switch (i + w) % 5 {
				case 0, 1:
					requests.Add(key, peer, func(k types.TxKey, _ uint16) {
						requests.Add(k, peer%peers+1, nil)
					})
				case 2:
					requests.MarkReceived(peer, key)
				case 3:
					requests.Remove(key, peer)
				case 4:
					if i%50 == 0 {
						requests.ClearAllRequestsFrom(peer)
					} else {
						requests.Has(peer, key)
					}
				}
			}
		}(w)
	}
	wg.Wait()

	requests.mtx.Lock()
	defer requests.mtx.Unlock()
	for key, owner := range requests.requestsByTx {
		require.Contains(t, requests.requestsByPeer[owner], key)
	}
	for peer, set := range requests.requestsByPeer {
		require.NotEmpty(t, set)
		require.LessOrEqual(t, len(set), maxRequestsPerPeer)
		for key := range set {
			require.Equal(t, peer, requests.requestsByTx[key])
		}
	}
	for peer, set := range requests.lateByPeer {
		require.NotEmpty(t, set)
		for key := range set {
			require.NotContains(t, requests.requestsByPeer[peer], key)
		}
	}
}
