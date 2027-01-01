package blocksync

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/libs/log"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/types"
)

func init() {
	peerTimeout = 2 * time.Second
}

type testPeer struct {
	id        p2p.ID
	base      int64
	height    int64
	inputChan chan inputData // make sure each peer's data is sequential
	malicious bool
}

type inputData struct {
	t       *testing.T
	pool    *BlockPool
	request BlockRequest
}

// Malicious nodes parameters
const MaliciousLie = 5  // This is how much the malicious node claims to be higher than the real height
const BlackholeSize = 3 // This is how many blocks the malicious node will not return (missing) above real height
const MaliciousTestMaximumLength = 5 * time.Minute

func (p testPeer) runInputRoutine() {
	go func() {
		for input := range p.inputChan {
			p.simulateInput(input)
		}
	}()
}

// Request desired, pretend like we got the block immediately.
func (p testPeer) simulateInput(input inputData) {
	block := &types.Block{Header: types.Header{Height: input.request.Height}, LastCommit: &types.Commit{}} // real blocks have LastCommit
	extCommit := &types.ExtendedCommit{
		Height: input.request.Height,
	}
	// If this peer is malicious
	if p.malicious {
		realHeight := p.height - MaliciousLie
		// And the requested height is above the real height
		if input.request.Height > realHeight {
			// Then provide a fake block
			block.LastCommit = nil // Fake block, no LastCommit
			// or provide no block at all, if we are close to the real height
			if input.request.Height <= realHeight+BlackholeSize {
				input.pool.RedoRequestFrom(input.request.Height, p.id)
				return
			}
		}
	}
	err := input.pool.AddBlock(input.request.PeerID, block, extCommit, 123)
	require.NoError(input.t, err)
	// TODO: uncommenting this creates a race which is detected by:
	// https://github.com/golang/go/blob/2bd767b1022dd3254bcec469f0ee164024726486/src/testing/testing.go#L854-L856
	// see: https://github.com/tendermint/tendermint/issues/3390#issue-418379890
	// input.t.Logf("Added block from peer %v (height: %v)", input.request.PeerID, input.request.Height)
}

type testPeers map[p2p.ID]*testPeer

func (ps testPeers) start() {
	for _, v := range ps {
		v.runInputRoutine()
	}
}

func (ps testPeers) stop() {
	for _, v := range ps {
		close(v.inputChan)
	}
}

func makePeers(numPeers int, minHeight, maxHeight int64) testPeers {
	peers := make(testPeers, numPeers)
	for i := 0; i < numPeers; i++ {
		peerID := p2p.ID(cmtrand.Str(12))
		height := minHeight + cmtrand.Int63n(maxHeight-minHeight)
		if i == 0 {
			// The pool only counts peers whose base is at or below its height
			// toward maxPeerHeight. Let the first peer serve the whole range so
			// the pool can always request the next block and does not stall.
			height = maxHeight - 1
		}
		base := minHeight + int64(i)
		if base > height {
			base = height
		}
		peers[peerID] = &testPeer{peerID, base, height, make(chan inputData, 10), false}
	}
	return peers
}

func TestBlockPoolBasic(t *testing.T) {
	var (
		start      = int64(42)
		peers      = makePeers(10, start, 1000)
		errorsCh   = make(chan peerError)
		requestsCh = make(chan BlockRequest)
	)
	pool := NewBlockPool(start, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	err := pool.Start()
	if err != nil {
		t.Error(err)
	}

	t.Cleanup(func() {
		if err := pool.Stop(); err != nil {
			t.Error(err)
		}
	})

	peers.start()
	defer peers.stop()

	// Introduce each peer.
	go func() {
		for _, peer := range peers {
			pool.SetPeerRange(peer.id, peer.base, peer.height)
		}
	}()

	// Start a goroutine to pull blocks
	go func() {
		for {
			if !pool.IsRunning() {
				return
			}
			first, second, _, _, _ := pool.PeekTwoBlocks()
			if first != nil && second != nil {
				pool.PopRequest()
			} else {
				time.Sleep(1 * time.Second)
			}
		}
	}()

	// Pull from channels
	for {
		select {
		case err := <-errorsCh:
			t.Error(err)
		case request := <-requestsCh:
			t.Logf("Pulled new BlockRequest %v", request)
			if request.Height == 300 {
				return // Done!
			}

			peers[request.PeerID].inputChan <- inputData{t, pool, request}
		}
	}
}

func TestBlockPoolTimeout(t *testing.T) {
	var (
		start      = int64(42)
		peers      = makePeers(10, start, 1000)
		errorsCh   = make(chan peerError)
		requestsCh = make(chan BlockRequest)
	)

	pool := NewBlockPool(start, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())
	err := pool.Start()
	if err != nil {
		t.Error(err)
	}
	t.Cleanup(func() {
		if err := pool.Stop(); err != nil {
			t.Error(err)
		}
	})

	for _, peer := range peers {
		t.Logf("Peer %v", peer.id)
	}

	// Introduce each peer.
	go func() {
		for _, peer := range peers {
			// Force uniform base so every peer contributes to maxPeerHeight at pool startup.
			pool.SetPeerRange(peer.id, start, peer.height)
		}
	}()

	// Start a goroutine to pull blocks
	go func() {
		for {
			if !pool.IsRunning() {
				return
			}
			first, second, _, _, _ := pool.PeekTwoBlocks()
			if first != nil && second != nil {
				pool.PopRequest()
			} else {
				time.Sleep(1 * time.Second)
			}
		}
	}()

	// Pull from channels
	counter := 0
	timedOut := map[p2p.ID]struct{}{}
	for {
		select {
		case err := <-errorsCh:
			t.Log(err)
			// consider error to be always timeout here
			if _, ok := timedOut[err.peerID]; !ok {
				counter++
				if counter == len(peers) {
					return // Done!
				}
			}
		case request := <-requestsCh:
			t.Logf("Pulled new BlockRequest %+v", request)
		}
	}
}

// TestBlockPoolTimeoutDoesNotHoldLock is a regression test for #5839: onTimeout
// must not hold pool.mtx while sending on errorsCh, otherwise other pool methods
// block forever.
func TestBlockPoolTimeoutDoesNotHoldLock(t *testing.T) {
	start := int64(42)
	errorsCh := make(chan peerError) // unbuffered, intentionally undrained
	requestsCh := make(chan BlockRequest)

	pool := NewBlockPool(start, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())
	require.NoError(t, pool.Start())
	t.Cleanup(func() { _ = pool.Stop() })

	peerID := p2p.ID("timeout-peer")
	pool.SetPeerRange(peerID, 1, 100)

	pool.mtx.Lock()
	peer := pool.peers[peerID]
	pool.mtx.Unlock()
	require.NotNil(t, peer)

	// Fire the timeout. It will block on the unbuffered, undrained errorsCh.
	// With the fix, pool.mtx is already released by then; without it, the lock
	// is held across the blocked send.
	go peer.onTimeout()

	// Give onTimeout time to acquire the (uncontended) lock and reach the
	// blocking send on errorsCh.
	time.Sleep(300 * time.Millisecond)

	// A method that needs pool.mtx must remain serviceable.
	done := make(chan struct{})
	go func() {
		pool.MaxPeerHeight()
		close(done)
	}()

	select {
	case <-done:
		// good: lock was released before the blocking send.
	case <-time.After(5 * time.Second):
		t.Fatal("pool.mtx held across blocked sendError: deadlock regression (#5839)")
	}

	// Drain the pending error so onTimeout can return and the pool can stop.
	select {
	case err := <-errorsCh:
		require.Error(t, err)
	case <-time.After(time.Second):
	}
}

func TestBlockPoolRemovePeer(t *testing.T) {
	peers := make(testPeers, 10)
	for i := 0; i < 10; i++ {
		peerID := p2p.ID(fmt.Sprintf("%d", i+1))
		height := int64(i + 1)
		peers[peerID] = &testPeer{peerID, 0, height, make(chan inputData), false}
	}
	requestsCh := make(chan BlockRequest)
	errorsCh := make(chan peerError)

	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())
	err := pool.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := pool.Stop(); err != nil {
			t.Error(err)
		}
	})

	// add peers
	for peerID, peer := range peers {
		pool.SetPeerRange(peerID, peer.base, peer.height)
	}
	assert.EqualValues(t, 10, pool.MaxPeerHeight())

	// remove not-existing peer
	assert.NotPanics(t, func() { pool.RemovePeer(p2p.ID("Superman")) })

	// remove peer with biggest height
	pool.RemovePeer(p2p.ID("10"))
	assert.EqualValues(t, 9, pool.MaxPeerHeight())

	// remove all peers
	for peerID := range peers {
		pool.RemovePeer(peerID)
	}

	assert.EqualValues(t, 0, pool.MaxPeerHeight())
}

func TestBlockPoolMaliciousNode(t *testing.T) {
	// Setup:
	// * each peer has blocks 1..N but the malicious peer reports 1..N+5 (block N+1,N+2,N+3 missing, N+4,N+5 fake)
	// * The malicious peer is ahead of the network but not by much, so it does not get dropped from the pool
	//   with a timeout error. (If a peer does not send blocks after 2 seconds, they are disconnected.)
	// * The network creates new blocks every second. The malicious peer will also get ahead with another fake block.
	// * The pool verifies blocks every half second. This ensures that the pool catches up with the network.
	// * When the pool encounters a fake block sent by the malicious peer and has the previous block from a good peer,
	//   it can prove that the block is fake. The malicious peer gets banned, together with the sender of the previous (valid) block.
	// Additional notes:
	// * After a minute of ban, the malicious peer is unbanned. If the pool IsCaughtUp() by then and consensus started,
	//   there is no impact. If blocksync did not catch up yet, the malicious peer can continue its lie until the next ban.
	// * The pool has an initial 3 seconds spin-up time before it starts verifying peers. (So peers have a chance to
	//   connect.) If the initial height is 7 and the block creation is 1/second, verification will start at height 10.
	// * Testing with height 7, the main functionality of banning a malicious peer is tested.
	//   Testing with height 127, a malicious peer can reconnect and the subsequent banning is also tested.
	//   This takes a couple of minutes to complete, so we don't run it.
	const InitialHeight = 7
	peers := testPeers{
		p2p.ID("good"):  &testPeer{p2p.ID("good"), 1, InitialHeight, make(chan inputData), false},
		p2p.ID("bad"):   &testPeer{p2p.ID("bad"), 1, InitialHeight + MaliciousLie, make(chan inputData), true},
		p2p.ID("good1"): &testPeer{p2p.ID("good1"), 1, InitialHeight, make(chan inputData), false},
	}
	errorsCh := make(chan peerError)
	requestsCh := make(chan BlockRequest)

	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	err := pool.Start()
	if err != nil {
		t.Error(err)
	}

	t.Cleanup(func() {
		if err := pool.Stop(); err != nil {
			t.Error(err)
		}
	})

	peers.start()
	t.Cleanup(func() { peers.stop() })

	// Simulate blocks created on each peer regularly and update pool max height.
	go func() {
		// Introduce each peer
		for _, peer := range peers {
			pool.SetPeerRange(peer.id, peer.base, peer.height)
		}

		ticker := time.NewTicker(1 * time.Second) // Speed of new block creation
		defer ticker.Stop()
		for {
			select {
			case <-pool.Quit():
				return
			case <-ticker.C:
				for _, peer := range peers {
					peer.height++                                      // Network height increases on all peers
					pool.SetPeerRange(peer.id, peer.base, peer.height) // Tell the pool that a new height is available
				}
			}
		}
	}()

	// Start a goroutine to verify blocks
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond) // Speed of new block creation
		defer ticker.Stop()
		for {
			select {
			case <-pool.Quit():
				return
			case <-ticker.C:
				first, second, _, _, secondPeerID := pool.PeekTwoBlocks()
				if first != nil && second != nil {
					if second.LastCommit == nil {
						// Second block is fake
						pool.RemovePeerAndRedoAllPeerRequests(secondPeerID)
					} else {
						pool.PopRequest()
					}
				}
			}
		}
	}()

	testTicker := time.NewTicker(200 * time.Millisecond) // speed of test execution
	t.Cleanup(func() { testTicker.Stop() })

	bannedOnce := false // true when the malicious peer was banned at least once
	startTime := time.Now()

	// Pull from channels
	for {
		select {
		case err := <-errorsCh:
			t.Error(err)
		case request := <-requestsCh:
			// Process request
			peers[request.PeerID].inputChan <- inputData{t, pool, request}
		case <-testTicker.C:
			banned := pool.IsPeerBanned("bad")
			bannedOnce = bannedOnce || banned // Keep bannedOnce true, even if the malicious peer gets unbanned
			caughtUp := pool.IsCaughtUp()
			// Success: pool caught up and malicious peer was banned at least once
			if caughtUp && bannedOnce {
				t.Logf("Pool caught up, malicious peer was banned at least once, start consensus.")
				return
			}
			// Failure: the pool caught up without banning the bad peer at least once
			require.False(t, caughtUp, "Network caught up without banning the malicious peer at least once.")
			// Failure: the network could not catch up in the allotted time
			require.True(t, time.Since(startTime) < MaliciousTestMaximumLength, "Network ran too long, stopping test.")
		}
	}
}

func TestBlockPoolMaliciousNodeMaxInt64(t *testing.T) {
	// Setup:
	// * each peer has blocks 1..N but the malicious peer reports 1..max(int64) (blocks N+1... do not exist)
	// * The malicious peer then reports 1..N this time
	// * Afterwards, it can choose to disconnect or stay connected to serve blocks that it has
	// * The node ends up stuck in blocksync forever because max height is never reached (as of 63a2a6458)
	// Additional notes:
	// * When a peer is removed, we only update max height if it equals peer's
	// height. The aforementioned scenario where peer reports its height twice
	// lowering the height was not accounted for.
	const initialHeight = 7
	peers := testPeers{
		p2p.ID("good"):  &testPeer{p2p.ID("good"), 1, initialHeight, make(chan inputData), false},
		p2p.ID("bad"):   &testPeer{p2p.ID("bad"), 1, math.MaxInt64, make(chan inputData), true},
		p2p.ID("good1"): &testPeer{p2p.ID("good1"), 1, initialHeight, make(chan inputData), false},
	}
	errorsCh := make(chan peerError, 3)
	requestsCh := make(chan BlockRequest)

	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	err := pool.Start()
	if err != nil {
		t.Error(err)
	}

	t.Cleanup(func() {
		if err := pool.Stop(); err != nil {
			t.Error(err)
		}
	})

	peers.start()
	t.Cleanup(func() { peers.stop() })

	// Simulate blocks created on each peer regularly and update pool max height.
	go func() {
		// Introduce each peer
		for _, peer := range peers {
			pool.SetPeerRange(peer.id, peer.base, peer.height)
		}

		// Report the lower height
		peers["bad"].height = initialHeight
		pool.SetPeerRange(p2p.ID("bad"), 1, initialHeight)

		ticker := time.NewTicker(1 * time.Second) // Speed of new block creation
		defer ticker.Stop()
		for {
			select {
			case <-pool.Quit():
				return
			case <-ticker.C:
				for _, peer := range peers {
					peer.height++                                      // Network height increases on all peers
					pool.SetPeerRange(peer.id, peer.base, peer.height) // Tell the pool that a new height is available
				}
			}
		}
	}()

	// Start a goroutine to verify blocks
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond) // Speed of new block creation
		defer ticker.Stop()
		for {
			select {
			case <-pool.Quit():
				return
			case <-ticker.C:
				first, second, _, _, secondPeerID := pool.PeekTwoBlocks()
				if first != nil && second != nil {
					if second.LastCommit == nil {
						// Second block is fake
						pool.RemovePeerAndRedoAllPeerRequests(secondPeerID)
					} else {
						pool.PopRequest()
					}
				}
			}
		}
	}()

	testTicker := time.NewTicker(200 * time.Millisecond) // speed of test execution
	t.Cleanup(func() { testTicker.Stop() })

	bannedOnce := false // true when the malicious peer was banned at least once
	startTime := time.Now()

	// Pull from channels
	for {
		select {
		case err := <-errorsCh:
			if err.peerID == "bad" { // ignore errors from the malicious peer
				t.Log(err)
			} else {
				t.Error(err)
			}
		case request := <-requestsCh:
			// Process request
			peers[request.PeerID].inputChan <- inputData{t, pool, request}
		case <-testTicker.C:
			banned := pool.IsPeerBanned("bad")
			bannedOnce = bannedOnce || banned // Keep bannedOnce true, even if the malicious peer gets unbanned
			caughtUp := pool.IsCaughtUp()
			// Success: pool caught up and malicious peer was banned at least once
			if caughtUp && bannedOnce {
				t.Logf("Pool caught up, malicious peer was banned at least once, start consensus.")
				return
			}
			// Failure: the pool caught up without banning the bad peer at least once
			require.False(t, caughtUp, "Network caught up without banning the malicious peer at least once.")
			// Failure: the network could not catch up in the allotted time
			require.True(t, time.Since(startTime) < MaliciousTestMaximumLength, "Network ran too long, stopping test.")
		}
	}
}

// TestBlockPoolMaliciousNodeUnreachableBase tests that the max-height poisoning
// attack described in CELESTIA-188 is structurally prevented.
//
// A malicious peer sends a StatusResponse with an unreachable base/height
// (base=2^60, height=2^60+100). The pool excludes peers whose base is ahead
// of pool.height from maxPeerHeight, so the poison never takes effect.
// RemovePeer is exercised as a follow-up to confirm state remains consistent
// once the P2P layer disconnects the peer.
func TestBlockPoolMaliciousNodeUnreachableBase(t *testing.T) {
	const honestHeight = int64(20)
	var (
		poisonBase   = int64(1) << 60
		poisonHeight = poisonBase + 100
	)

	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)
	pool := NewBlockPool(honestHeight, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	// Add honest peers and one malicious peer with unreachable base.
	pool.SetPeerRange("honest1", 1, honestHeight)
	pool.SetPeerRange("honest2", 1, honestHeight)
	pool.SetPeerRange("poison", poisonBase, poisonHeight)

	// The poison peer's base is ahead of pool.height, so it's excluded from
	// maxPeerHeight. The honest peers determine the sync target and the pool
	// is already caught up.
	require.Equal(t, honestHeight, pool.MaxPeerHeight())
	require.True(t, pool.IsCaughtUp())

	// Simulate the P2P layer disconnecting the malicious peer. State remains
	// consistent: maxPeerHeight still tracks the honest peers.
	pool.RemovePeer("poison")
	require.Equal(t, honestHeight, pool.MaxPeerHeight())
	require.True(t, pool.IsCaughtUp())
}

func TestRecalculateParams(t *testing.T) {
	type testCase struct {
		blockSize    int
		expRetrySecs int
		expReqLimit  int
	}
	const mebibyte = 1024 * 1024
	cases := []testCase{
		{1024, 5, 10},
		{mebibyte, 7, 10},
		{2 * mebibyte, 10, 10},
		{4 * mebibyte, 15, 9},
		{8 * mebibyte, 26, 7},
		{12 * mebibyte, 37, 6},
		{16 * mebibyte, 48, 4},
		{20 * mebibyte, 60, 2},
		{32 * mebibyte, 60, 2},
	}
	for _, tc := range cases {
		pool := BlockPool{lastReceivedBlocks: newBlockStats(1)}
		pool.lastReceivedBlocks.Add(tc.blockSize)
		pool.recalculateParams()
		assert.Equal(t, time.Duration(tc.expRetrySecs)*time.Second, pool.retryTimeout, "expected retry seconds to be equal for block size %d", tc.blockSize)
		assert.Equal(t, tc.expReqLimit, pool.reqLimit, "expected retry limit to be equal for block size %d", tc.blockSize)
	}
	// testing default case
	pool := BlockPool{lastReceivedBlocks: newBlockStats(1)}
	pool.recalculateParams()
	assert.Equal(t, 30*time.Second, pool.retryTimeout, "expected retry seconds to be equal for empty buffer")
	assert.Equal(t, 5, pool.reqLimit, "expected retry limit to be equal for empty buffer")
}

// TestBlockPoolBansPeerWithBaseGreaterThanHeight verifies that a peer whose self-reported base
// exceeds its own height (a structurally impossible state) is banned.
func TestBlockPoolBansPeerWithBaseGreaterThanHeight(t *testing.T) {
	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)

	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	badID := p2p.ID("bad")
	pool.SetPeerRange(badID, 500, 100)

	require.True(t, pool.IsPeerBanned(badID), "peer reporting base > height must be banned")
	require.EqualValues(t, 0, pool.MaxPeerHeight(), "banned peer must not raise maxPeerHeight")
}

// TestBlockPoolMaxPeerHeightRefreshesOnPopRequest covers:
//  1. A peer whose base is ahead of pool.height must not contribute to maxPeerHeight
//  2. When pool.height advances past a pruned peer's base, maxPeerHeight is re-evaluated.
func TestBlockPoolMaxPeerHeightRefreshesOnPopRequest(t *testing.T) {
	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)

	pool := NewBlockPool(10, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	// Peer A's range covers pool.height, so it contributes to maxPeerHeight.
	pool.SetPeerRange(p2p.ID("A"), 1, 20)
	// Peer B is pruned ahead of pool.height and must be excluded until the
	// pool advances past its base.
	pool.SetPeerRange(p2p.ID("B"), 15, 100)
	require.EqualValues(t, 20, pool.MaxPeerHeight(),
		"peer B is pruned ahead of pool.height and must not contribute yet")

	// Advance pool.height from 10 to 15 via PopRequest. Install a dummy
	// requester at each height so PopRequest has something to pop; the
	// requester is never started, so Stop() is a logged no-op.
	for h := int64(10); h < 15; h++ {
		pool.mtx.Lock()
		pool.requesters[h] = newBPRequester(pool, h)
		pool.mtx.Unlock()
		pool.PopRequest()
	}

	// pool.height is now 15, so B (base=15) becomes eligible and must lift
	// maxPeerHeight to its advertised height without B re-sending status.
	require.EqualValues(t, 100, pool.MaxPeerHeight(),
		"peer B must contribute to maxPeerHeight once pool.height reaches its base")
}

// TestBlockPoolIsCaughtUpAllPeersPrunedAhead verifies that a node does NOT
// consider itself caught up when every connected peer advertises a base
// higher than pool.height. In that case updateMaxPeerHeight() filters all
// peers out, leaving maxPeerHeight == 0; IsCaughtUp must still return false
// because peers exist and are in fact ahead of us, just unable to serve.
//
// Regression test for premature blocksync -> consensus switch  when the only available
// peer reports base > pool.height.
func TestBlockPoolIsCaughtUpAllPeersPrunedAhead(t *testing.T) {
	const ourHeight = int64(100)

	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)
	pool := NewBlockPool(ourHeight, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	// Every connected peer is pruned ahead of pool.height — none can serve
	// us blocks at our current height even though their advertised height is
	// higher than ours.
	pool.SetPeerRange(p2p.ID("pruned1"), ourHeight+50, ourHeight+200)
	pool.SetPeerRange(p2p.ID("pruned2"), ourHeight+10, ourHeight+150)

	require.EqualValues(t, 0, pool.MaxPeerHeight(),
		"all peers pruned ahead of pool.height must be excluded from maxPeerHeight")
	require.False(t, pool.IsCaughtUp(),
		"node must not consider itself caught up when no peer can serve blocks at pool.height")
}

// TestBlockPoolIsCaughtUpFreshNetwork verifies that a node DOES consider
// itself caught up when every peer advertises height 0 — i.e. the network
// has not produced any blocks yet. Without this, validators at network
// genesis would stay in blocksync forever, waiting for blocks no one has
// produced yet, and the chain would never start.
//
// pool.height here is state.InitialHeight (the next block to fetch) while
// every peer reports a fresh store: base=0, height=0. maxPeerHeight ends up
// at 0, but the correct answer is "caught up" so consensus can take over.
func TestBlockPoolIsCaughtUpFreshNetwork(t *testing.T) {
	const initialHeight = int64(1000)

	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)
	pool := NewBlockPool(initialHeight, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	// Every peer is at network genesis: no blocks produced yet.
	pool.SetPeerRange(p2p.ID("peer1"), 0, 0)
	pool.SetPeerRange(p2p.ID("peer2"), 0, 0)

	require.EqualValues(t, 0, pool.MaxPeerHeight(),
		"peers without blocks contribute 0 to maxPeerHeight")
	require.True(t, pool.IsCaughtUp(),
		"node must be considered caught up when no peer has any blocks (fresh network)")
}

// TestAddBlockDoesNotDeadlockOnSendError is a regression test for AddBlock
// holding pool.mtx while calling sendError on an unbuffered channel.
func TestAddBlockDoesNotDeadlockOnSendError(t *testing.T) {
	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError) // unbuffered: keeps AddBlock blocked in sendError

	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())
	require.NoError(t, pool.Start())
	t.Cleanup(func() { _ = pool.Stop() })

	pool.mtx.Lock()
	req := newBPRequester(pool, 1)
	req.peerID = "A"
	pool.requesters[1] = req
	pool.mtx.Unlock()

	block := &types.Block{Header: types.Header{Height: 1}, LastCommit: &types.Commit{}}
	extCommit := &types.ExtendedCommit{Height: 1}

	// "B" did not request the block; setBlock fails → sendError while holding pool.mtx.
	go func() { _ = pool.AddBlock("B", block, extCommit, 123) }()
	time.Sleep(50 * time.Millisecond)

	heightDone := make(chan struct{})
	go func() {
		pool.Height()
		close(heightDone)
	}()

	select {
	case <-heightDone:
		require.Error(t, <-errorsCh)
	case <-time.After(500 * time.Millisecond):
		require.Error(t, <-errorsCh)
		<-heightDone
		t.Fatal("deadlock: AddBlock held pool.mtx while blocked in sendError")
	}
}

// TestAddBlockFromReconnectedPeer checks that a block from a peer that was
// removed and added back, after we requested that block from it, does not
// panic in the pending request accounting.
func TestAddBlockFromReconnectedPeer(t *testing.T) {
	requestsCh := make(chan BlockRequest, 10)
	errorsCh := make(chan peerError, 10)
	pool := NewBlockPool(1, requestsCh, errorsCh)
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	pool.mtx.Lock()
	req := newBPRequester(pool, 1)
	req.peerID = "A"
	req.requestedFromPeers["A"] = struct{}{}
	pool.requesters[1] = req
	pool.mtx.Unlock()

	// The peer disconnects and reconnects, so the pool tracks it as a new
	// peer with no pending requests.
	pool.RemovePeer("A")
	pool.SetPeerRange("A", 1, 10)

	block := &types.Block{Header: types.Header{Height: 1}, LastCommit: &types.Commit{}}
	extCommit := &types.ExtendedCommit{Height: 1}
	require.NotPanics(t, func() { _ = pool.AddBlock("A", block, extCommit, 123) })

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	assert.EqualValues(t, 0, pool.peers["A"].numPending)
}

// assignRequest assigns the requester at height to peerID, as
// bpRequester.pickPeerAndSendRequest does. CONTRACT: pool.mtx must not be
// locked.
func assignRequest(t *testing.T, pool *BlockPool, height int64, peerID p2p.ID) {
	t.Helper()
	// Put peerID first so that pickIncrAvailablePeer picks it.
	pool.mtx.Lock()
	for i, p := range pool.sortedPeers {
		if p.id == peerID {
			pool.sortedPeers[0], pool.sortedPeers[i] = pool.sortedPeers[i], pool.sortedPeers[0]
		}
	}
	pool.mtx.Unlock()

	peer := pool.pickIncrAvailablePeer(height, "", "")
	require.NotNil(t, peer)
	require.Equal(t, peerID, peer.id)

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	req := pool.requesters[height]
	if req == nil {
		req = newBPRequester(pool, height)
		pool.requesters[height] = req
	}
	req.peerID = peerID
	req.requestedFromPeers[peerID] = struct{}{}
}

func testBlock(height int64) (*types.Block, *types.ExtendedCommit) {
	return &types.Block{Header: types.Header{Height: height}, LastCommit: &types.Commit{}},
		&types.ExtendedCommit{Height: height}
}

// TestAddBlockUnsolicitedCommittedBlock checks that a block below pool.height
// that was never requested from the sender does not count as an answer to the
// sender's outstanding request, so the sender still times out and its
// advertised height stops counting toward maxPeerHeight.
func TestAddBlockUnsolicitedCommittedBlock(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, math.MaxInt64)
	pool.SetPeerRange("B", 1, 10)

	// Heights below 5 were already applied.
	pool.mtx.Lock()
	pool.height = 5
	pool.mtx.Unlock()
	assignRequest(t, pool, 5, "A")

	block, extCommit := testBlock(3)
	err, removePeer := pool.addBlock("A", block, extCommit, 123)
	require.Error(t, err)
	assert.False(t, removePeer, "an unrequested committed block earns nothing, so it does not disconnect the peer")

	pool.mtx.Lock()
	assert.EqualValues(t, 1, pool.peers["A"].numPending, "the request at height 5 is still outstanding")
	pool.mtx.Unlock()

	// The outstanding request still times out.
	require.Eventually(t, func() bool {
		pool.mtx.Lock()
		defer pool.mtx.Unlock()
		return pool.peers["A"].didTimeout
	}, 3*peerTimeout, 50*time.Millisecond, "peer must time out on its outstanding request")

	pool.removeTimedoutPeers()
	assert.EqualValues(t, 10, pool.MaxPeerHeight())
}

// TestAddBlockDuplicateFromSamePeer checks that a peer resending a block it
// already delivered does not count as an answer to its other outstanding
// requests.
func TestAddBlockDuplicateFromSamePeer(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	assignRequest(t, pool, 1, "A")
	assignRequest(t, pool, 2, "A")

	block, extCommit := testBlock(1)
	err, removePeer := pool.addBlock("A", block, extCommit, 123)
	require.NoError(t, err)
	require.False(t, removePeer)

	err, _ = pool.addBlock("A", block, extCommit, 123)
	require.NoError(t, err)

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	assert.EqualValues(t, 1, pool.peers["A"].numPending, "the request at height 2 is still outstanding")
}

// TestAddBlockLateFromSlowPeer checks that a block delivered by a peer we
// asked for it, after another peer's copy was applied, answers that peer's
// request without disconnecting it.
func TestAddBlockLateFromSlowPeer(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	pool.SetPeerRange("B", 1, 10)
	assignRequest(t, pool, 1, "A")
	assignRequest(t, pool, 1, "B")

	block, extCommit := testBlock(1)
	err, _ := pool.addBlock("B", block, extCommit, 123)
	require.NoError(t, err)
	pool.PopRequest()

	err, removePeer := pool.addBlock("A", block, extCommit, 123)
	require.Error(t, err)
	assert.False(t, removePeer, "a slow peer delivering a block we asked it for must not be disconnected")

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	assert.EqualValues(t, 0, pool.peers["A"].numPending)
}

// TestAddBlockLateAnswerAfterRedo checks that once a request is re-sent to
// another peer, a late block from the first peer does not count as an answer:
// the first peer still times out, so its advertised height stops counting
// toward maxPeerHeight.
func TestAddBlockLateAnswerAfterRedo(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, math.MaxInt64)
	pool.SetPeerRange("B", 1, 10)

	assignRequest(t, pool, 1, "A")
	// A does not answer in time, so the request is re-sent to B.
	pool.mtx.Lock()
	req := pool.requesters[1]
	pool.mtx.Unlock()
	require.EqualValues(t, "A", req.resetAll())
	assignRequest(t, pool, 1, "B")

	pool.mtx.Lock()
	assert.EqualValues(t, 0, pool.peers["A"].numPending, "the re-sent request is no longer pending with A")
	pool.mtx.Unlock()

	block, extCommit := testBlock(1)
	err, _ := pool.addBlock("B", block, extCommit, 123)
	require.NoError(t, err)
	pool.PopRequest()

	// A now answers its old request with any block at that height.
	junk, junkCommit := testBlock(1)
	_, removePeer := pool.addBlock("A", junk, junkCommit, 1<<20)
	assert.False(t, removePeer)

	require.Eventually(t, func() bool {
		pool.mtx.Lock()
		defer pool.mtx.Unlock()
		return pool.peers["A"].didTimeout
	}, 3*peerTimeout, 50*time.Millisecond, "a late answer to a re-sent request must not keep the peer alive")

	pool.removeTimedoutPeers()
	assert.EqualValues(t, 10, pool.MaxPeerHeight())
}

// TestAddBlockDuplicateIsNotCredited checks that a block that is not stored,
// because another peer's copy was stored first, does not reset the sender's
// timeout.
func TestAddBlockDuplicateIsNotCredited(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	pool.SetPeerRange("B", 1, 10)
	assignRequest(t, pool, 1, "A")
	assignRequest(t, pool, 2, "A")
	assignRequest(t, pool, 1, "B")
	requestedAt := time.Now()

	block, extCommit := testBlock(1)
	err, _ := pool.addBlock("B", block, extCommit, 123)
	require.NoError(t, err)

	time.Sleep(peerTimeout * 6 / 10)
	err, removePeer := pool.addBlock("A", block, extCommit, 1<<20)
	require.NoError(t, err)
	require.False(t, removePeer)

	pool.mtx.Lock()
	assert.EqualValues(t, 1, pool.peers["A"].numPending, "the request at height 2 is still outstanding")
	pool.mtx.Unlock()

	// A must time out peerTimeout after its first request, not peerTimeout
	// after the duplicate.
	require.Eventually(t, func() bool {
		pool.mtx.Lock()
		defer pool.mtx.Unlock()
		return pool.peers["A"].didTimeout
	}, peerTimeout*13/10-time.Since(requestedAt), 20*time.Millisecond, "a block that was not stored must not reset the timeout")
}

// TestAddBlockCommittedFromUnknownOrBannedPeer checks that a block below
// pool.height from a peer that is not in the pool, or that was banned, is
// ignored without disconnecting the peer: it can be a response that was in
// flight when the peer was removed.
func TestAddBlockCommittedFromUnknownOrBannedPeer(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	pool.mtx.Lock()
	pool.height = 5
	pool.removePeer("A")
	pool.banPeer("A")
	pool.mtx.Unlock()

	block, extCommit := testBlock(3)
	for _, peerID := range []p2p.ID{"A", "unknown"} {
		err, removePeer := pool.addBlock(peerID, block, extCommit, 123)
		assert.NoError(t, err, peerID)
		assert.False(t, removePeer, peerID)
	}
}

// TestAddBlockDuplicateKeepsPoolNumPending checks that only a stored block
// decrements the pool's count of pending requests.
func TestAddBlockDuplicateKeepsPoolNumPending(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())

	pool.SetPeerRange("A", 1, 10)
	pool.SetPeerRange("B", 1, 10)
	assignRequest(t, pool, 1, "A")
	assignRequest(t, pool, 1, "B")
	// makeNextRequester counts one pending request per requester.
	pool.numPending = 1

	block, extCommit := testBlock(1)
	for _, peerID := range []p2p.ID{"A", "B"} {
		err, _ := pool.addBlock(peerID, block, extCommit, 123)
		require.NoError(t, err)
	}

	_, numPending, _ := pool.GetStatus()
	assert.EqualValues(t, 0, numPending)
}

func TestRetryTimeoutFromRequestLatency(t *testing.T) {
	const mebibyte = 1024 * 1024
	cases := []struct {
		name      string
		blockSize int
		samples   []latencySample
		exp       time.Duration
	}{
		{"no samples: size-based", 32 * mebibyte, nil, 60 * time.Second},
		{"twice the slowest request", 32 * mebibyte, []latencySample{{time.Second, 32 * mebibyte}, {3 * time.Second, 30 * mebibyte}}, 6 * time.Second},
		{"floor", 32 * mebibyte, []latencySample{{100 * time.Millisecond, 32 * mebibyte}}, 5 * time.Second},
		{"capped at size-based", 32 * mebibyte, []latencySample{{40 * time.Second, 32 * mebibyte}}, 60 * time.Second},
		{"small blocks ignored", 32 * mebibyte, []latencySample{{100 * time.Millisecond, 1024}}, 60 * time.Second},
		{"small chain capped", mebibyte, []latencySample{{10 * time.Second, mebibyte}}, 7 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := BlockPool{lastReceivedBlocks: newBlockStats(1)}
			pool.lastReceivedBlocks.Add(tc.blockSize)
			for _, s := range tc.samples {
				pool.requestLatencies.add(s.latency, s.size)
			}
			pool.recalculateParams()
			assert.Equal(t, tc.exp, pool.retryTimeout)
		})
	}
}

func TestLatencyStatsKeepsLatestSamples(t *testing.T) {
	var s latencyStats
	s.add(time.Hour, 1)
	for i := 0; i < blockSizeBufferCapacity; i++ {
		s.add(time.Second, 1)
	}
	assert.Equal(t, time.Second, s.max(1), "the oldest sample should be evicted")
	assert.Zero(t, s.max(2))
}

func TestGetRetryTimeoutBacksOff(t *testing.T) {
	pool := BlockPool{retryTimeout: 5 * time.Second, retryTimeoutCap: 60 * time.Second}
	for retries, exp := range []time.Duration{5, 10, 20, 40, 60, 60} {
		assert.Equal(t, exp*time.Second, pool.getRetryTimeout(retries), "retries=%d", retries)
	}
}

// TestLateAnswerIsTimed checks that a peer whose request was moved to another
// peer is timed from its own request when it answers late, even after the
// height was applied, and only once.
func TestLateAnswerIsTimed(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())
	pool.SetPeerRange("A", 1, 10)
	pool.SetPeerRange("B", 1, 10)

	assignRequest(t, pool, 1, "A")
	pool.mtx.Lock()
	pool.peers["A"].sentAt[1] = time.Now().Add(-8 * time.Second)
	pool.abandonPeerRequest("A", 1) // the retry moves the request to B
	pool.mtx.Unlock()
	assignRequest(t, pool, 1, "B")

	block, extCommit := testBlock(1)
	require.NoError(t, pool.AddBlock("B", block, extCommit, 100))
	pool.PopRequest()
	// A answers after height 1 was applied.
	require.Error(t, pool.AddBlock("A", block, extCommit, 100))
	require.Error(t, pool.AddBlock("A", block, extCommit, 100)) // a resend adds no sample

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	require.Len(t, pool.requestLatencies.samples, 2)
	assert.GreaterOrEqual(t, pool.requestLatencies.max(100), 8*time.Second)
	assert.Empty(t, pool.peers["A"].sentAt)
}

// TestSentAtForgetsOldRequests checks that requests a silent peer never
// answers do not accumulate.
func TestSentAtForgetsOldRequests(t *testing.T) {
	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan peerError, 10))
	pool.SetLogger(log.TestingLogger())
	pool.SetPeerRange("A", 1, 1000)

	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	peer := pool.peers["A"]
	peer.incrPending(1)
	peer.incrPending(2)
	pool.height = 2 + defaultMaxRequesters
	peer.incrPending(pool.height)
	assert.NotContains(t, peer.sentAt, int64(1))
	assert.Contains(t, peer.sentAt, int64(2))
	assert.Contains(t, peer.sentAt, pool.height)
}

// A request re-sent to another peer is still answered by the first peer's
// block if it arrives first, so that peer may still send it.
func TestBlockPoolAwaitsBlockFromAfterRetry(t *testing.T) {
	requestsCh := make(chan BlockRequest, 100)
	pool := NewBlockPool(1, requestsCh, make(chan peerError, 100))
	pool.SetLogger(log.TestingLogger())
	require.NoError(t, pool.Start())
	t.Cleanup(func() { _ = pool.Stop() })
	// Only height 1 is available, so the peer gets exactly one request.
	pool.SetPeerRange("a", 1, 1)
	req := <-requestsCh
	require.Equal(t, BlockRequest{Height: 1, PeerID: "a"}, req)

	pool.mtx.Lock()
	requester := pool.requesters[1]
	pool.mtx.Unlock()
	require.Equal(t, p2p.ID("a"), requester.resetAll(), "retry timer gave up on the peer")
	pool.mtx.Lock()
	require.Zero(t, pool.peers["a"].numPending)
	pool.mtx.Unlock()
	require.True(t, pool.awaitsBlockFrom("a"), "late block would still be stored")

	block := &types.Block{Header: types.Header{Height: 1}, LastCommit: &types.Commit{}}
	require.NoError(t, pool.AddBlock("a", block, &types.ExtendedCommit{Height: 1}, 123))
	require.Equal(t, block, requester.getBlock())
	require.False(t, pool.awaitsBlockFrom("a"), "block stored")
}

// A peer with a request outstanding may send a block; a stopped pool awaits
// none.
func TestBlockPoolAwaitsBlockFrom(t *testing.T) {
	requestsCh := make(chan BlockRequest, 100)
	pool := NewBlockPool(1, requestsCh, make(chan peerError, 100))
	pool.SetLogger(log.TestingLogger())
	require.False(t, pool.awaitsBlockFrom("a"), "not started")

	require.NoError(t, pool.Start())
	pool.SetPeerRange("a", 1, 10)
	require.False(t, pool.awaitsBlockFrom("b"), "unknown peer")

	req := <-requestsCh
	require.Equal(t, p2p.ID("a"), req.PeerID)
	require.True(t, pool.awaitsBlockFrom("a"))

	require.NoError(t, pool.Stop())
	require.False(t, pool.awaitsBlockFrom("a"), "stopped")
}

// TestPeekTwoBlocksReportsSuppliers checks that a failed verification is
// blamed on the peers that sent the verified blocks, even if the pool got
// blocks from another peer at the same heights in the meantime.
func TestPeekTwoBlocksReportsSuppliers(t *testing.T) {
	const sender, other = p2p.ID("sender"), p2p.ID("other")
	requestsCh := make(chan BlockRequest, 100)
	pool := NewBlockPool(1, requestsCh, make(chan peerError, 100))
	pool.SetLogger(log.NewNopLogger())
	require.NoError(t, pool.Start())
	t.Cleanup(func() { require.NoError(t, pool.Stop()) })

	// serve answers the requests for heights 1 and 2 made to peerID.
	serve := func(peerID p2p.ID) {
		for served := 0; served < 2; {
			select {
			case request := <-requestsCh:
				if request.PeerID != peerID || request.Height > 2 {
					continue
				}
				block := &types.Block{Header: types.Header{Height: request.Height}, LastCommit: &types.Commit{}}
				require.NoError(t, pool.AddBlock(peerID, block, nil, 123))
				served++
			case <-time.After(10 * time.Second):
				t.Fatalf("no request to peer %s", peerID)
			}
		}
	}

	pool.SetPeerRange(sender, 1, 2)
	serve(sender)
	first, second, _, firstPeerID, secondPeerID := pool.PeekTwoBlocks()
	require.NotNil(t, first)
	require.NotNil(t, second)
	require.Equal(t, sender, firstPeerID)
	require.Equal(t, sender, secondPeerID)

	// While the two blocks are verified, the pool replaces them.
	pool.SetPeerRange(other, 1, 2)
	pool.RedoRequestFrom(first.Height, sender)
	pool.RedoRequestFrom(second.Height, sender)
	serve(other)

	// The verification fails.
	pool.RemovePeerAndRedoAllPeerRequests(firstPeerID)
	pool.RemovePeerAndRedoAllPeerRequests(secondPeerID)

	require.True(t, pool.IsPeerBanned(sender))
	require.False(t, pool.IsPeerBanned(other))

	// The blocks of the other peer stay in the pool.
	first, second, _, firstPeerID, secondPeerID = pool.PeekTwoBlocks()
	require.NotNil(t, first)
	require.NotNil(t, second)
	require.Equal(t, other, firstPeerID)
	require.Equal(t, other, secondPeerID)
}
