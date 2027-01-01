package blocksync

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync/atomic"
	"time"

	flow "github.com/cometbft/cometbft/libs/flowrate"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/service"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/types"
	cmttime "github.com/cometbft/cometbft/types/time"
)

/*
eg, L = latency = 0.1s
	P = num peers = 10
	FN = num full nodes
	BS = 1kB block size
	CB = 1 Mbit/s = 128 kB/s
	CB/P = 12.8 kB
	B/S = CB/P/BS = 12.8 blocks/s

	12.8 * 0.1 = 1.28 blocks on conn
*/

const (
	requestIntervalMS = 2

	// minBlockSizeBytes is the minimum block size (1 KB) used for dynamic retry timer calculation.
	minBlockSizeBytes = 1024

	// maxBlockSizeBytes is the maximum block size (20 MB) used for dynamic retry timer calculation.
	maxBlockSizeBytes = 20 * 1024 * 1024

	// minRetrySeconds is the minimum retry timeout for small blocks.
	minRetrySeconds = 5

	// maxRetrySeconds is the maximum retry timeout for large blocks.
	maxRetrySeconds = 60

	// retryLatencyFactor scales the slowest recent request latency into the
	// retry timeout.
	retryLatencyFactor = 2

	// minReqLimit is the maximum concurrent requests per peer for large blocks.
	// Large blocks should have fewer to avoid bandwidth saturation.
	minReqLimit = 2

	// maxReqLimit is the maximum concurrent requests per peer for large blocks.
	// Small blocks can have more concurrent requests.
	maxReqLimit = 10

	// blockSizeBufferCapacity is the number of block sizes to track for calculating max or average.
	blockSizeBufferCapacity = 70

	// Minimum recv rate to ensure we're receiving blocks from a peer fast
	// enough. If a peer is not sending us data at at least that rate, we
	// consider them to have timedout and we disconnect.
	//
	// Based on the experiments with [Osmosis](https://osmosis.zone/), the
	// minimum rate could be as high as 500 KB/s. However, we're setting it to
	// 128 KB/s for now to be conservative.
	minRecvRate = 128 * 1024 // 128 KB/s

	// peerConnWait is the time that must have elapsed since the pool routine
	// was created before we start making requests. This is to give the peer
	// routine time to connect to peers.
	peerConnWait = 3 * time.Second

	// defaultMaxRequesters is the default maximum number of concurrent block requesters.
	defaultMaxRequesters = 40
)

var peerTimeout = 120 * time.Second // not const so we can override with tests

/*
	Peers self report their heights when we join the block pool.
	Starting from our latest pool.height, we request blocks
	in sequence from peers that reported higher heights than ours.
	Every so often we ask peers what height they're on so we can keep going.

	Requests are continuously made for blocks of higher heights until
	the limit is reached. If most of the requests have no available peers, and we
	are not at peer limits, we can probably switch to consensus reactor
*/

// BlockPool keeps track of the block sync peers, block requests and block responses.
type BlockPool struct {
	service.BaseService
	startTime   time.Time
	startHeight int64

	mtx cmtsync.Mutex
	// block requests
	requesters map[int64]*bpRequester
	height     int64 // the lowest key in requesters.
	// peers
	peers              map[p2p.ID]*bpPeer
	bannedPeers        map[p2p.ID]time.Time
	sortedPeers        []*bpPeer // sorted by curRate, highest first
	maxPeerHeight      int64     // the biggest reported height
	reqLimit           int
	retryTimeout       time.Duration
	retryTimeoutCap    time.Duration // size-based timeout; caps retryTimeout and backoff
	lastReceivedBlocks *blockStats
	requestLatencies   latencyStats

	// atomic
	numPending int32 // number of requests pending assignment or block response

	requestsCh chan<- BlockRequest
	errorsCh   chan<- peerError

	traceClient trace.Tracer
}

// NewBlockPool returns a new BlockPool with the height equal to start. Block
// requests and errors will be sent to requestsCh and errorsCh accordingly.
func NewBlockPool(start int64, requestsCh chan<- BlockRequest, errorsCh chan<- peerError) *BlockPool {
	return newBlockPoolWithTracer(start, requestsCh, errorsCh, trace.NoOpTracer())
}

// newBlockPoolWithTracer returns a new BlockPool with custom tracer
func newBlockPoolWithTracer(start int64, requestsCh chan<- BlockRequest, errorsCh chan<- peerError, traceClient trace.Tracer) *BlockPool {
	bp := &BlockPool{
		peers:       make(map[p2p.ID]*bpPeer),
		bannedPeers: make(map[p2p.ID]time.Time),
		requesters:  make(map[int64]*bpRequester),
		height:      start,
		startHeight: start,
		numPending:  0,

		requestsCh:         requestsCh,
		errorsCh:           errorsCh,
		traceClient:        traceClient,
		lastReceivedBlocks: newBlockStats(blockSizeBufferCapacity),
	}
	// Initialize with default parameters
	bp.BaseService = *service.NewBaseService(nil, "BlockPool", bp)
	bp.recalculateParams()
	return bp
}

// OnStart implements service.Service by spawning requesters routine and recording
// pool's start time.
func (pool *BlockPool) OnStart() error {
	pool.startTime = time.Now()
	go pool.makeRequestersRoutine()
	return nil
}

// recalculateParams updates request limit and retry timeout based on block size
func (pool *BlockPool) recalculateParams() {
	blockSize := pool.lastReceivedBlocks.GetMax()
	if pool.lastReceivedBlocks.GetSize() == 0 {
		pool.reqLimit = maxReqLimit / 2
		pool.retryTimeout = time.Duration((maxRetrySeconds / 2) * float64(time.Second))
		pool.retryTimeoutCap = pool.retryTimeout
	} else {
		// setting some value between minReqLimit and maxReqLimit to limit the number of requests we send to one peer
		// this is done to maintain peer diversity, using inverse here, because for larger blocks we want to send smaller
		// number of concurrent requests
		pool.reqLimit = interpolate(true, blockSize, minBlockSizeBytes, maxBlockSizeBytes, minReqLimit, maxReqLimit)
		// in the same way finding an adequate timeout given the block size,
		// here for larger blocks we want to have larger timeouts
		pool.retryTimeoutCap = time.Second * time.Duration(
			interpolate(false, blockSize, minBlockSizeBytes, maxBlockSizeBytes, minRetrySeconds, maxRetrySeconds))
		pool.retryTimeout = pool.retryTimeoutCap
		// Shorten it to what requests for blocks of this size actually take, so
		// a lost request or a silent peer does not stall sync for the full cap.
		if slowest := pool.requestLatencies.max(blockSize / 2); slowest > 0 {
			pool.retryTimeout = min(pool.retryTimeoutCap, max(minRetrySeconds*time.Second, retryLatencyFactor*slowest))
		}
	}
}

// spawns requesters as needed
func (pool *BlockPool) makeRequestersRoutine() {
	for {
		if !pool.IsRunning() {
			return
		}

		// Check if we are within peerConnWait seconds of start time
		// This gives us some time to connect to peers before starting a wave of requests
		if time.Since(pool.startTime) < peerConnWait {
			// Calculate the duration to sleep until peerConnWait seconds have passed since pool.startTime
			sleepDuration := peerConnWait - time.Since(pool.startTime)
			time.Sleep(sleepDuration)
		}

		pool.mtx.Lock()

		var (
			maxRequestersCreated = len(pool.requesters) >= defaultMaxRequesters

			nextHeight           = pool.height + int64(len(pool.requesters))
			maxPeerHeightReached = nextHeight > pool.maxPeerHeight
		)
		pool.mtx.Unlock()

		switch {
		case maxRequestersCreated: // If we have enough requesters, wait for them to finish.
			time.Sleep(requestIntervalMS * time.Millisecond)
			pool.removeTimedoutPeers()
		case maxPeerHeightReached: // If we're caught up, wait for a bit so reactor could finish or a higher height is reported.
			time.Sleep(requestIntervalMS * time.Millisecond)
		default:
			// request for more blocks.
			pool.makeNextRequester(nextHeight)
			// Sleep for a bit to make the requests more ordered.
			time.Sleep(requestIntervalMS * time.Millisecond)
		}
	}
}

func (pool *BlockPool) removeTimedoutPeers() {
	pool.mtx.Lock()

	var timedOutPeers []p2p.ID
	for _, peer := range pool.peers {
		if !peer.didTimeout && peer.numPending > 0 {
			curRate := peer.recvMonitor.Status().CurRate
			// curRate can be 0 on start
			if curRate != 0 && curRate < minRecvRate {
				pool.Logger.Error("SendTimeout", "peer", peer.id,
					"reason", "peer is not sending us data fast enough",
					"curRate", fmt.Sprintf("%d KB/s", curRate/1024),
					"minRate", fmt.Sprintf("%d KB/s", minRecvRate/1024))
				peer.didTimeout = true
				timedOutPeers = append(timedOutPeers, peer.id)
			}

			peer.curRate = curRate
		}

		if peer.didTimeout {
			pool.removePeer(peer.id)
		}
	}

	for peerID := range pool.bannedPeers {
		if !pool.isPeerBanned(peerID) {
			delete(pool.bannedPeers, peerID)
		}
	}

	pool.sortPeers()
	pool.mtx.Unlock()

	err := errors.New("peer is not sending us data fast enough")
	for _, peerID := range timedOutPeers {
		pool.sendError(err, peerID)
	}
}

// GetStatus returns pool's height, numPending requests and the number of
// requesters.
func (pool *BlockPool) GetStatus() (height int64, numPending int32, lenRequesters int) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	return pool.height, atomic.LoadInt32(&pool.numPending), len(pool.requesters)
}

// IsCaughtUp returns true if this node is caught up, false - otherwise.
// TODO: relax conditions, prevent abuse.
func (pool *BlockPool) IsCaughtUp() bool {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	// Need at least 1 peer to be considered caught up.
	if len(pool.peers) == 0 {
		pool.Logger.Trace("Blockpool has no peers")
		return false
	}

	// Some conditions to determine if we're caught up.
	// Ensures we've either received a block or waited some amount of time,
	// and that we're synced to the highest known height.
	// Note we use maxPeerHeight - 1 because to sync block H requires block H+1
	// to verify the LastCommit.
	//
	// maxPeerHeight == 0 happens in two distinct cases:
	//   1. Fresh network: no peer has produced any blocks yet (all peer
	//      heights are 0). We are caught up to the network and should switch
	//      to consensus to participate in producing the first block.
	//   2. Stalled: peers exist with blocks but updateMaxPeerHeight filtered
	//      them all out (every peer's base is ahead of pool.height). The
	//      network is ahead of us but no peer can serve our height, so we
	//      are not caught up and must stay in blocksync.
	receivedBlockOrTimedOut := pool.height > 0 || time.Since(pool.startTime) > 5*time.Second
	var ourChainIsLongestAmongPeers bool
	if pool.maxPeerHeight == 0 {
		ourChainIsLongestAmongPeers = !pool.anyPeerHasBlocks()
	} else {
		ourChainIsLongestAmongPeers = pool.height >= (pool.maxPeerHeight - 1)
	}
	isCaughtUp := receivedBlockOrTimedOut && ourChainIsLongestAmongPeers
	return isCaughtUp
}

// anyPeerHasBlocks reports whether any peer in the pool advertises a non-zero
// height. CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) anyPeerHasBlocks() bool {
	for _, peer := range pool.peers {
		if peer.height > 0 {
			return true
		}
	}
	return false
}

// PeekTwoBlocks returns blocks at pool.height and pool.height+1. We need to
// see the second block's Commit to validate the first block. So we peek two
// blocks at a time. We return an extended commit, containing vote extensions
// and their associated signatures, as this is critical to consensus in ABCI++
// as we switch from block sync to consensus mode.
//
// It also returns the peers that sent the two blocks. If verification fails,
// the caller must blame these peers: by then, the pool can hold blocks from
// other peers at the same heights.
//
// The caller will verify the commit.
func (pool *BlockPool) PeekTwoBlocks() (
	first, second *types.Block,
	firstExtCommit *types.ExtendedCommit,
	firstPeerID, secondPeerID p2p.ID,
) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	if r := pool.requesters[pool.height]; r != nil {
		first, firstExtCommit, firstPeerID = r.received()
	}
	if r := pool.requesters[pool.height+1]; r != nil {
		second, _, secondPeerID = r.received()
	}
	return
}

// SetHeight sets the current pool height under the mutex. Used by the
// blocksync reactor when switching from state sync, where pool.height must be
// advanced past the snapshot height before requesters start firing.
func (pool *BlockPool) SetHeight(height int64) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	pool.height = height
}

// PopRequest removes the requester at pool.height and increments pool.height.
func (pool *BlockPool) PopRequest() {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	r := pool.requesters[pool.height]
	if r == nil {
		panic(fmt.Sprintf("Expected requester to pop, got nothing at height %v", pool.height))
	}

	if err := r.Stop(); err != nil {
		pool.Logger.Error("Error stopping requester", "err", err)
	}
	delete(pool.requesters, pool.height)
	pool.height++

	// Re-evaluate maxPeerHeight: peers whose pruned base was just beyond the
	// previous pool.height may now be able to contribute.
	pool.updateMaxPeerHeight()
}

// RemovePeerAndRedoAllPeerRequests removes the peer from the pool, bans it and
// retries all the requests made to it. Blocks from other peers are kept.
func (pool *BlockPool) RemovePeerAndRedoAllPeerRequests(peerID p2p.ID) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	// removePeer will redo all requesters associated with this peer.
	pool.removePeer(peerID)
	pool.banPeer(peerID)
}

// RedoRequestFrom retries the request at the given height. It does not remove the
// peer.
func (pool *BlockPool) RedoRequestFrom(height int64, peerID p2p.ID) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	if requester, ok := pool.requesters[height]; ok { // If we requested this block
		if requester.didRequestFrom(peerID) { // From this specific peer
			requester.redo(peerID)
		}
	}
}

// AddBlock validates that the block comes from the peer it was expected from
// and calls the requester to store it.
//
// This requires an extended commit at the same height as the supplied block -
// the block contains the last commit, but we need the latest commit in case we
// need to switch over from block sync to consensus at this height. If the
// height of the extended commit and the height of the block do not match, we
// do not add the block and return an error.
// TODO: ensure that blocks come in order for each peer.
func (pool *BlockPool) AddBlock(peerID p2p.ID, block *types.Block, extCommit *types.ExtendedCommit, blockSize int) error {
	err, removePeer := pool.addBlock(peerID, block, extCommit, blockSize)

	// Send the error outside pool.mtx: sendError can block on errorsCh, and
	// blocking under the lock would deadlock everyone waiting for pool.mtx.
	if removePeer {
		pool.sendError(err, peerID)
	}
	return err
}

// addBlock applies the block under pool.mtx, returning the error to report and
// whether the peer should be disconnected for it (dispatched by AddBlock() after
// the lock is released).
func (pool *BlockPool) addBlock(peerID p2p.ID, block *types.Block, extCommit *types.ExtendedCommit, blockSize int) (err error, removePeer bool) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	if extCommit != nil && block.Height != extCommit.Height {
		// Peer sent us an invalid block => remove it.
		return fmt.Errorf("block height %d != extCommit height %d", block.Height, extCommit.Height), true
	}

	requester := pool.requesters[block.Height]
	if requester == nil {
		// If the peer sent us a block we clearly didn't request, we disconnect.
		if block.Height > pool.height || block.Height < pool.startHeight {
			return fmt.Errorf("peer sent us block #%d we didn't expect (current height: %d, start height: %d)",
				block.Height, pool.height, pool.startHeight), true
		}
		// The block can be in flight from a peer that was removed or banned
		// since we asked it. Ignore it, as the requester path does.
		peer := pool.peers[peerID]
		if peer == nil || pool.isPeerBanned(peerID) {
			return nil, false
		}
		// A late block answers this peer's request, if it still has one, but
		// does not reset its timeout since it is not stored. We do not
		// disconnect for it: an honest slow peer can send one.
		pool.addLatency(peer.blockReceived(block.Height, blockSize, false), blockSize)
		return fmt.Errorf("got an already committed block #%d (possibly from the slow peer %s)", block.Height, peerID), false
	}

	blockSet, err := requester.setBlock(block, extCommit, peerID)
	if err != nil {
		// Check if this peer was recently banned. If so, this is likely a race condition
		// where the block arrived after the peer was banned and reset from the requester.
		// This is not an error, just a timing issue.
		if pool.isPeerBanned(peerID) {
			pool.Logger.Trace("Ignoring block from recently banned peer", "peer", peerID, "height", block.Height)
			return nil, false
		}
		return fmt.Errorf("requested block #%d from %v, not %s, %w", block.Height, requester.peerID, peerID, err), true
	}

	if blockSet {
		atomic.AddInt32(&pool.numPending, -1)
	}
	peer := pool.peers[peerID]
	if peer != nil {
		pool.addLatency(peer.blockReceived(block.Height, blockSize, blockSet), blockSize)
	}

	if blockSet {
		pool.lastReceivedBlocks.Add(blockSize)
		pool.recalculateParams()
		pool.Logger.Trace("Block added, current maxPending",
			"height", block.Height,
			"peer", peerID,
			"blockSize", fmt.Sprintf("%.2f KB", float64(blockSize)/1024),
			"blockSize", fmt.Sprintf("%.2f KB", float64(blockSize)/1024),
			"maxPending", pool.reqLimit,
			"retryTimeout", pool.retryTimeout.Seconds(),
			"numRequesters", len(pool.requesters),
			"numPeers", len(pool.peers))
	}

	return nil, false
}

// awaitsBlockFrom reports whether the running pool would still store a block
// from peerID: it has a request outstanding to the peer, or a request that
// was re-sent to another peer and is not answered yet.
func (pool *BlockPool) awaitsBlockFrom(peerID p2p.ID) bool {
	if !pool.IsRunning() {
		return false
	}
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	peer := pool.peers[peerID]
	if peer == nil {
		return false
	}
	if peer.numPending > 0 {
		return true
	}
	for _, r := range pool.requesters {
		if r.wouldStoreFrom(peerID) {
			return true
		}
	}
	return false
}

// Height returns the pool's height.
func (pool *BlockPool) Height() int64 {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	return pool.height
}

// MaxPeerHeight returns the highest reported height.
func (pool *BlockPool) MaxPeerHeight() int64 {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	return pool.maxPeerHeight
}

// SetPeerRange sets the peer's alleged blockchain base and height.
func (pool *BlockPool) SetPeerRange(peerID p2p.ID, base int64, height int64) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	// A peer whose own reported base exceeds its own height is structurally
	// impossible and treated as malicious.
	if base > height {
		pool.Logger.Info("Peer reporting base greater than height", "peer", peerID, "base", base, "height", height)
		if _, exists := pool.peers[peerID]; exists {
			pool.removePeer(peerID)
		}
		pool.banPeer(peerID)
		return
	}

	peer := pool.peers[peerID]
	if peer != nil {
		if base < peer.base || height < peer.height {
			pool.Logger.Info("Peer is reporting height/base that is lower than what it previously reported",
				"peer", peerID,
				"height", height, "base", base,
				"prevHeight", peer.height, "prevBase", peer.base)
			// RemovePeer will redo all requesters associated with this peer.
			pool.removePeer(peerID)
			pool.banPeer(peerID)
			return
		}
		peer.base = base
		peer.height = height
	} else {
		if pool.isPeerBanned(peerID) {
			pool.Logger.Trace("Ignoring banned peer", "peer", peerID)
			return
		}
		peer = newBPPeer(pool, peerID, base, height)
		peer.setLogger(pool.Logger.With("peer", peerID))
		pool.peers[peerID] = peer
		// no need to sort because curRate is 0 at start.
		// just add to the beginning so it's picked first by pickIncrAvailablePeer.
		pool.sortedPeers = append([]*bpPeer{peer}, pool.sortedPeers...)
	}

	pool.updateMaxPeerHeight()
}

// RemovePeer removes the peer with peerID from the pool. If there's no peer
// with peerID, function is a no-op.
func (pool *BlockPool) RemovePeer(peerID p2p.ID) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	pool.removePeer(peerID)
}

// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) removePeer(peerID p2p.ID) {
	for _, requester := range pool.requesters {
		if requester.didRequestFrom(peerID) {
			requester.redo(peerID)
		}
	}

	peer, ok := pool.peers[peerID]
	if ok {
		if peer.timeout != nil {
			peer.timeout.Stop()
		}

		delete(pool.peers, peerID)
		for i, p := range pool.sortedPeers {
			if p.id == peerID {
				pool.sortedPeers = append(pool.sortedPeers[:i], pool.sortedPeers[i+1:]...)
				break
			}
		}

		// Find a new peer with the biggest height and update maxPeerHeight if the
		// peer's height was the biggest.
		if peer.height == pool.maxPeerHeight {
			pool.updateMaxPeerHeight()
		}
	}
}

// updateMaxPeerHeight sets maxPeerHeight to the highest height among peers
// whose advertised range still covers pool.height. If no peers are left,
// maxPeerHeight is set to 0.
func (pool *BlockPool) updateMaxPeerHeight() {
	var max int64
	for _, peer := range pool.peers {
		if pool.height > 0 && peer.base > pool.height {
			// Block a malicious peer from poisoning maxPeerHeight with an
			// inflated base/height pair no peer can actually serve, which
			// would stall IsCaughtUp forever.
			continue
		}
		if peer.height > max {
			max = peer.height
		}
	}
	pool.maxPeerHeight = max
}

// IsPeerBanned returns true if the peer is banned.
func (pool *BlockPool) IsPeerBanned(peerID p2p.ID) bool {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	return pool.isPeerBanned(peerID)
}

// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) isPeerBanned(peerID p2p.ID) bool {
	// Todo: replace with cmttime.Since in future versions
	return time.Since(pool.bannedPeers[peerID]) < time.Second*60
}

// abandonPeerRequest releases the request at height from peerID, if the peer is
// still in the pool, because it is re-sent to another peer.
//
// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) abandonPeerRequest(peerID p2p.ID, height int64) {
	if peer := pool.peers[peerID]; peer != nil {
		peer.abandonPending(height)
	}
}

// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) banPeer(peerID p2p.ID) {
	pool.Logger.Debug("Banning peer", peerID)
	pool.bannedPeers[peerID] = cmttime.Now()
}

// addLatency records how long a peer took to answer a request, if it was
// timed. Late answers count too, so a slower honest peer raises the timeout
// instead of having every request to it retried.
// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) addLatency(latency time.Duration, blockSize int) {
	if latency > 0 {
		pool.requestLatencies.add(latency, blockSize)
		pool.recalculateParams()
	}
}

// getRetryTimeout returns the retry timeout for a request that has already
// timed out `retries` times: it doubles with each one, up to the size-based cap.
func (pool *BlockPool) getRetryTimeout(retries int) time.Duration {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()
	timeout := pool.retryTimeout
	for i := 0; i < retries && timeout < pool.retryTimeoutCap; i++ {
		timeout *= 2
	}
	return min(timeout, pool.retryTimeoutCap)
}

// Pick an available peer with the given height available.
// If no peers are available, returns nil.
// prevPeerID is a peer to avoid if possible (e.g., peer used for previous height).
// This promotes peer diversity by alternating between peers across consecutive blocks.
func (pool *BlockPool) pickIncrAvailablePeer(height int64, ignorePeerID, prevPeerID p2p.ID) *bpPeer {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	maxPending := pool.reqLimit
	var fallbackPeer *bpPeer // Peer that matches all criteria except prevPeerID

	for _, peer := range pool.sortedPeers {
		if peer.id == ignorePeerID {
			continue
		}
		if peer.didTimeout {
			pool.removePeer(peer.id)
			continue
		}
		if peer.numPending >= int32(maxPending) {
			continue
		}
		if height < peer.base || height > peer.height {
			continue
		}

		// If this is the prevPeerID, save as fallback but continue looking
		// the idea is that we want to add diversity to peers, so we will try to alternate peers when loading
		// this works a bit better with less amount of peers and large blocks
		if peer.id == prevPeerID {
			if fallbackPeer == nil {
				fallbackPeer = peer
			}
			continue
		}
		peer.incrPending(height)
		return peer
	}

	if fallbackPeer != nil {
		fallbackPeer.incrPending(height)
		return fallbackPeer
	}

	return nil
}

// Sort peers by curRate, highest first.
//
// CONTRACT: pool.mtx must be locked.
func (pool *BlockPool) sortPeers() {
	sort.Slice(pool.sortedPeers, func(i, j int) bool {
		return pool.sortedPeers[i].curRate > pool.sortedPeers[j].curRate
	})
}

func (pool *BlockPool) makeNextRequester(nextHeight int64) {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	request := newBPRequester(pool, nextHeight)

	pool.requesters[nextHeight] = request
	atomic.AddInt32(&pool.numPending, 1)

	if err := request.Start(); err != nil {
		request.Logger.Error("Error starting request", "err", err)
	}
}

func (pool *BlockPool) sendRequest(height int64, peerID p2p.ID) {
	if !pool.IsRunning() {
		return
	}
	pool.requestsCh <- BlockRequest{height, peerID}
}

func (pool *BlockPool) sendError(err error, peerID p2p.ID) {
	if !pool.IsRunning() {
		return
	}
	pool.errorsCh <- peerError{err, peerID}
}

// for debugging purposes
//
//nolint:unused
func (pool *BlockPool) debug() string {
	pool.mtx.Lock()
	defer pool.mtx.Unlock()

	str := ""
	nextHeight := pool.height + int64(len(pool.requesters))
	for h := pool.height; h < nextHeight; h++ {
		if pool.requesters[h] == nil {
			str += fmt.Sprintf("H(%v):X ", h)
		} else {
			str += fmt.Sprintf("H(%v):", h)
			str += fmt.Sprintf("B?(%v) ", pool.requesters[h].block != nil)
			str += fmt.Sprintf("C?(%v) ", pool.requesters[h].extCommit != nil)
		}
	}
	return str
}

//-------------------------------------

type bpPeer struct {
	didTimeout  bool
	curRate     int64
	numPending  int32
	height      int64
	base        int64
	pool        *BlockPool
	id          p2p.ID
	recvMonitor *flow.Monitor

	timeout *time.Timer

	// pendingHeights counts the outstanding requests made to this peer, by
	// height. Its values sum to numPending.
	pendingHeights map[int64]int32

	// sentAt holds when each height was first requested from this peer, until
	// the peer answers. It outlives abandonPending so late answers are timed.
	sentAt map[int64]time.Time

	// abandoned is set when a request to this peer is re-sent to another peer
	// before it answered. Until a block from this peer is stored, its timeout
	// keeps running even when nothing is pending with it, so the peer cannot
	// clear its timeout by failing to answer.
	abandoned bool

	logger log.Logger
}

func newBPPeer(pool *BlockPool, peerID p2p.ID, base int64, height int64) *bpPeer {
	peer := &bpPeer{
		pool:       pool,
		id:         peerID,
		base:       base,
		height:     height,
		numPending: 0,
		logger:     log.NewNopLogger(),
	}
	peer.pendingHeights = make(map[int64]int32)
	peer.sentAt = make(map[int64]time.Time)
	return peer
}

func (peer *bpPeer) setLogger(l log.Logger) {
	peer.logger = l
}

func (peer *bpPeer) resetMonitor() {
	peer.recvMonitor = flow.New(time.Second, time.Second*40)
	initialValue := float64(minRecvRate) * math.E
	peer.recvMonitor.SetREMA(initialValue)
}

func (peer *bpPeer) resetTimeout() {
	if peer.timeout == nil {
		peer.timeout = time.AfterFunc(peerTimeout, peer.onTimeout)
	} else {
		peer.timeout.Reset(peerTimeout)
	}
}

func (peer *bpPeer) incrPending(height int64) {
	if peer.numPending == 0 {
		peer.resetMonitor()
		if !peer.abandoned {
			peer.resetTimeout()
		}
	}
	peer.numPending++
	peer.pendingHeights[height]++
	if _, ok := peer.sentAt[height]; !ok {
		peer.sentAt[height] = time.Now()
	}
	// Forget requests too old to be answered, so a silent peer cannot grow it.
	for h := range peer.sentAt {
		if h < peer.pool.height-defaultMaxRequesters {
			delete(peer.sentAt, h)
		}
	}
}

// releasePending removes one outstanding request at height. It returns false,
// and changes nothing, if no request at height is outstanding with this peer.
func (peer *bpPeer) releasePending(height int64) bool {
	if peer.pendingHeights[height] <= 0 {
		return false
	}
	peer.pendingHeights[height]--
	if peer.pendingHeights[height] == 0 {
		delete(peer.pendingHeights, height)
	}
	peer.numPending--
	return true
}

// abandonPending releases the request at height because it was re-sent to
// another peer. It gives the peer no credit: its timeout keeps running.
func (peer *bpPeer) abandonPending(height int64) {
	if peer.releasePending(height) {
		peer.abandoned = true
	}
}

// blockReceived records a block at height from this peer. Only a stored block
// counts toward the peer's receive rate and resets its timeout. A block that
// is not stored only answers the request at height, if one is outstanding.
// It returns how long the peer took to answer, or 0 if the request was not timed.
func (peer *bpPeer) blockReceived(height int64, recvSize int, stored bool) (latency time.Duration) {
	if sent, ok := peer.sentAt[height]; ok {
		delete(peer.sentAt, height) // a resent block adds no sample
		latency = time.Since(sent)
	}
	wasPending := peer.releasePending(height)
	if stored {
		peer.abandoned = false
		if peer.numPending == 0 {
			peer.stopTimeout()
		} else {
			peer.recvMonitor.Update(recvSize)
			peer.resetTimeout()
		}
		return latency
	}
	if wasPending && peer.numPending == 0 && !peer.abandoned {
		peer.stopTimeout()
	}
	return latency
}

func (peer *bpPeer) stopTimeout() {
	if peer.timeout != nil {
		peer.timeout.Stop()
	}
}

func (peer *bpPeer) onTimeout() {
	peer.pool.mtx.Lock()
	peer.didTimeout = true
	peer.pool.mtx.Unlock()

	err := errors.New("peer did not send us anything")
	peer.pool.sendError(err, peer.id)
	peer.logger.Error("SendTimeout", "reason", err, "timeout", peerTimeout)
}

//-------------------------------------

// bpRequester requests a block from a peer.
//
// If the height is within minBlocksForSingleRequest blocks of the pool's
// height, it will send an additional request to another peer. This is to avoid
// a situation where blocksync is stuck because of a single slow peer. Note
// that it's okay to send a single request when the requested height is far
// from the pool's height. If the peer is slow, it will timeout and be replaced
// with another peer.
type bpRequester struct {
	service.BaseService

	pool               *BlockPool
	height             int64
	gotBlockCh         chan struct{}
	redoCh             chan p2p.ID         // redo may got multiple messages, add peerId to identify repeat
	peerID             p2p.ID              // peerID is the peer currently being requested from ("" if no active request)
	requestedFromPeers map[p2p.ID]struct{} // requestedFromPeers are all peers used by this requester

	mtx          cmtsync.Mutex
	gotBlockFrom p2p.ID
	block        *types.Block
	extCommit    *types.ExtendedCommit
}

func newBPRequester(pool *BlockPool, height int64) *bpRequester {
	bpr := &bpRequester{
		pool:               pool,
		height:             height,
		gotBlockCh:         make(chan struct{}, 1),
		redoCh:             make(chan p2p.ID, 1),
		peerID:             "",
		requestedFromPeers: make(map[p2p.ID]struct{}),

		block: nil,
	}
	bpr.BaseService = *service.NewBaseService(nil, "bpRequester", bpr)
	return bpr
}

func (bpr *bpRequester) OnStart() error {
	go bpr.requestRoutine()
	return nil
}

// Returns true if the peer(s) match and block doesn't already exist.
func (bpr *bpRequester) setBlock(block *types.Block, extCommit *types.ExtendedCommit, peerID p2p.ID) (bool, error) {
	bpr.mtx.Lock()
	_, isRequested := bpr.requestedFromPeers[peerID]
	if !isRequested {
		bpr.mtx.Unlock()
		return false, fmt.Errorf("block not requested from peer")
	}
	if bpr.peerID == peerID {
		bpr.peerID = ""
	}
	if bpr.block != nil {
		bpr.mtx.Unlock()
		return false, nil // already got a block
	}

	bpr.block = block
	bpr.extCommit = extCommit
	bpr.gotBlockFrom = peerID
	bpr.mtx.Unlock()

	select {
	case bpr.gotBlockCh <- struct{}{}:
	default:
	}
	return true, nil
}

func (bpr *bpRequester) getBlock() *types.Block {
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	return bpr.block
}

// received returns the block, its extended commit and the peer that sent them.
// They are read together so that they always belong to the same response.
func (bpr *bpRequester) received() (*types.Block, *types.ExtendedCommit, p2p.ID) {
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	return bpr.block, bpr.extCommit, bpr.gotBlockFrom
}

// wouldStoreFrom reports whether setBlock would store a block from peerID.
func (bpr *bpRequester) wouldStoreFrom(peerID p2p.ID) bool {
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	_, ok := bpr.requestedFromPeers[peerID]
	return ok && bpr.block == nil
}

// Returns true if we've requested a block from the given peer.
func (bpr *bpRequester) didRequestFrom(peerID p2p.ID) bool {
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	_, ok := bpr.requestedFromPeers[peerID]
	return ok
}

// Returns the ID of the peer who sent us the block.
func (bpr *bpRequester) gotBlockFromPeerID() p2p.ID {
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	return bpr.gotBlockFrom
}

// resetAll drops the active request so that it can be re-sent to another
// peer, and releases it from the peer it was sent to.
// CONTRACT: pool.mtx must not be locked.
func (bpr *bpRequester) resetAll() p2p.ID {
	bpr.pool.mtx.Lock()
	defer bpr.pool.mtx.Unlock()
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()
	cur := bpr.peerID
	if bpr.peerID != "" {
		bpr.tryRemoveBlock(bpr.peerID)
		bpr.peerID = ""
		bpr.pool.abandonPeerRequest(cur, bpr.height)
	}
	return cur
}

func (bpr *bpRequester) tryRemoveBlock(peerID p2p.ID) bool {
	if bpr.gotBlockFrom == peerID {
		bpr.block = nil
		bpr.extCommit = nil
		bpr.gotBlockFrom = ""
		atomic.AddInt32(&bpr.pool.numPending, 1)
		return true
	}
	return false
}

// Removes the block (IF we got it from the given peer) and resets the peer.
// If the active request was to peerID, it is released from that peer.
// CONTRACT: pool.mtx must not be locked.
func (bpr *bpRequester) reset(peerID p2p.ID) (removedBlock bool) {
	bpr.pool.mtx.Lock()
	defer bpr.pool.mtx.Unlock()
	bpr.mtx.Lock()
	defer bpr.mtx.Unlock()

	removedBlock = bpr.tryRemoveBlock(peerID)
	if bpr.peerID == peerID {
		bpr.peerID = ""
		bpr.pool.abandonPeerRequest(peerID, bpr.height)
	}
	return removedBlock
}

// Tells bpRequester to pick another peer and try again.
// NOTE: Nonblocking, and does nothing if another redo
// was already requested.
func (bpr *bpRequester) redo(peerID p2p.ID) {
	select {
	case bpr.redoCh <- peerID:
	default:
	}
}

// pickPeerAndSendRequest picks a peer and sends a block request.
// Only sends a request if there is no active request already.
func (bpr *bpRequester) pickPeerAndSendRequest(ignorePeerID p2p.ID) {
	// Check if there's already an active request - if so, don't make another one
	bpr.mtx.Lock()
	if bpr.peerID != "" {
		bpr.mtx.Unlock()
		return
	}
	bpr.mtx.Unlock()

	// Try to get the peer used for the previous height to promote diversity
	var prevPeerID p2p.ID
	bpr.pool.mtx.Lock()
	if prevRequester := bpr.pool.requesters[bpr.height-1]; prevRequester != nil {
		prevPeerID = prevRequester.gotBlockFromPeerID()
	}
	bpr.pool.mtx.Unlock()

	var peer *bpPeer
PICK_PEER_LOOP:
	for {
		if !bpr.IsRunning() || !bpr.pool.IsRunning() {
			return
		}
		peer = bpr.pool.pickIncrAvailablePeer(bpr.height, ignorePeerID, prevPeerID)
		if peer == nil {
			bpr.Logger.Debug("No peers currently available; will retry shortly", "height", bpr.height)
			time.Sleep(requestIntervalMS * time.Millisecond)
			continue PICK_PEER_LOOP
		}
		break PICK_PEER_LOOP
	}
	bpr.mtx.Lock()
	bpr.peerID = peer.id
	bpr.requestedFromPeers[peer.id] = struct{}{}
	bpr.mtx.Unlock()

	schema.WriteBlocksyncBlockRequested(bpr.pool.traceClient, bpr.height, string(peer.id))
	bpr.pool.sendRequest(bpr.height, peer.id)
}

// Responsible for making more requests as necessary
// Returns only when a block is found (e.g. AddBlock() is called)
func (bpr *bpRequester) requestRoutine() {
	gotBlock := false
	retries := 0
	var ignorePeerID p2p.ID
OUTER_LOOP:
	for {
		bpr.pickPeerAndSendRequest(ignorePeerID)
		retryTimeout := bpr.pool.getRetryTimeout(retries)
		retryTimer := time.NewTimer(retryTimeout)
		defer retryTimer.Stop()

		for {
			select {
			case <-bpr.pool.Quit():
				if err := bpr.Stop(); err != nil {
					bpr.Logger.Error("Error stopped requester", "err", err)
				}
				return
			case <-bpr.Quit():
				return
			case <-retryTimer.C:
				if !gotBlock {
					retries++
					ignorePeerID = bpr.resetAll()
					continue OUTER_LOOP
				}
			case peerID := <-bpr.redoCh:
				removedBlock := bpr.reset(peerID)
				if removedBlock {
					gotBlock = false
				}
				// If peers returned NoBlockResponse or bad block, reschedule requests.
				bpr.mtx.Lock()
				peerIDEmpty := bpr.peerID == ""
				bpr.mtx.Unlock()
				if peerIDEmpty {
					retryTimer.Stop()
					ignorePeerID = peerID
					continue OUTER_LOOP
				}
			case <-bpr.gotBlockCh:
				gotBlock = true
				// We got a block!
				// Continue the for-loop and wait til Quit.
			}
		}
	}
}

// BlockRequest stores a block request identified by the block Height and the PeerID responsible for
// delivering the block
type BlockRequest struct {
	Height int64
	PeerID p2p.ID
}

// interpolate performs a linear interpolation between two integer values
// use inverse == true if you want to have an inverse dependency, i.e.
// the closer is the value to maxValue, the closer is out value to minOut
func interpolate(isInverse bool, value, minValue, maxValue, minOut, maxOut int) (out int) {
	var (
		// normalize into [0, 1]
		normalized = float64(value-minValue) / float64(maxValue-minValue)
		// scale back to [minOut, maxOut]
		valBetweenMinMax = int(float64(maxOut-minOut) * normalized)
	)
	if !isInverse {
		out = minOut + valBetweenMinMax
	} else {
		out = maxOut - valBetweenMinMax
	}

	// clamp the out value
	return max(min(out, maxOut), minOut)
}

type latencySample struct {
	latency time.Duration
	size    int
}

// latencyStats keeps the latest request latencies, each with the size of the
// block it fetched.
type latencyStats struct {
	samples []latencySample
	next    int
}

func (s *latencyStats) add(latency time.Duration, size int) {
	if len(s.samples) < blockSizeBufferCapacity {
		s.samples = append(s.samples, latencySample{latency, size})
		return
	}
	s.samples[s.next] = latencySample{latency, size}
	s.next = (s.next + 1) % len(s.samples)
}

// max returns the longest latency among blocks of at least minSize bytes, or 0.
func (s *latencyStats) max(minSize int) time.Duration {
	var out time.Duration
	for _, sample := range s.samples {
		if sample.size >= minSize && sample.latency > out {
			out = sample.latency
		}
	}
	return out
}
