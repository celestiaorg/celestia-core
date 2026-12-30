package propagation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/cometbft/cometbft/crypto"

	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p/conn"

	"github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/p2p"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
)

const (
	maxMsgSize = 512 * 1024 // 512kb

	// DataChannel the propagation reactor channel handling the haves, the compact block,
	// and the recovery parts.
	DataChannel = byte(0x50)

	// WantChannel the propagation reactor channel handling the wants.
	WantChannel = byte(0x51)

	// DataChannelSendQueueBytes is the most one peer's data channel send queue
	// can hold, even if the peer stops reading. Past it, messages are refused:
	// the peer asks for parts again, but compact blocks and haves are not
	// sent again, so the limit has to stay above what a reading peer queues.
	//
	// It fits two 32 MiB blocks (the celestia-app maximum, raise both
	// together): a peer needs half of a block's parts, 32.2 MiB with proofs,
	// and wants two blocks when a failed round is followed by a new block.
	// The rest is room for retried parts, compact blocks and haves.
	DataChannelSendQueueBytes = 80 * 1024 * 1024

	// ReactorIncomingMessageQueueSize the size of the reactor's message queue.
	ReactorIncomingMessageQueueSize = 20000

	// RetryScanInterval is how often unfinished entries expire and claim requests.
	RetryScanInterval = 250 * time.Millisecond

	// RetryWindowMin and RetryWindowMax clamp the catch-up parts asked of one peer per
	// entry to one second of its rate, 2 to 16 MiB of 64 KiB parts.
	RetryWindowMin = 32
	RetryWindowMax = 256

	// RetryClaimants is the most peers holding requests at one catch-up entry.
	RetryClaimants = 8

	// RetryHandOffPeers is how many peers are asked at once for every missing part of a
	// catch-up entry at the current height, its sender first: only it may hold them. A
	// handed-off tip asks one more for each request timeout it gains too few parts, up to
	// RetryClaimants.
	RetryHandOffPeers = 2

	// RetryPeerBacklog bounds the original parts asked of one peer and still missing, across
	// entries, to this long at its held rate capped at RetryWindowMax, and at least
	// RetryBacklogMin.
	RetryPeerBacklog = 2 * time.Second
	RetryBacklogMin  = 4

	// StoredPartsPerSecond is how many block parts per second this node loads
	// from the block store to serve catchup wants, across all peers. At 64 KiB
	// per part this is about 128 MiB/s. The burst is one maximum-size block.
	StoredPartsPerSecond = 2000

	// RequestTimeout is how long tip requests to a peer stay outstanding while it sends no
	// requested part and another peer does; twice that if no peer sends one.
	RequestTimeout = time.Second

	// CatchupRequestTimeout is RequestTimeout for catch-up claims. Two seconds outlast a
	// flow's loss recovery on a congested link.
	CatchupRequestTimeout = 2 * time.Second
)

// tunables are the catch-up timeout, window bounds and claimants the reactor uses. They are
// atomic so tests can override them (export_test.go) while earlier tests' reactors run.
var tunables struct {
	catchupTimeout atomic.Int64
	retryWindowMin atomic.Int64
	retryWindowMax atomic.Int64
	retryClaimants atomic.Int64
}

func init() {
	tunables.catchupTimeout.Store(int64(CatchupRequestTimeout))
	tunables.retryWindowMin.Store(int64(RetryWindowMin))
	tunables.retryWindowMax.Store(int64(RetryWindowMax))
	tunables.retryClaimants.Store(int64(RetryClaimants))
}

func catchupTimeout() time.Duration { return time.Duration(tunables.catchupTimeout.Load()) }
func retryWindowMin() int           { return int(tunables.retryWindowMin.Load()) }
func retryWindowMax() int           { return int(tunables.retryWindowMax.Load()) }
func retryClaimants() int           { return int(tunables.retryClaimants.Load()) }

type Reactor struct {
	p2p.BaseReactor // BaseService + p2p.Switch

	peerstate map[p2p.ID]*PeerState

	// ProposalCache temporarily stores recently active proposals and their
	// block data for gossiping.
	*ProposalCache
	// currentProposer is guarded by the ProposalCache's pmtx so that the
	// proposer, height, and round are always observed together.
	currentProposer crypto.PubKey

	privval types.PrivValidator
	chainID string
	// blockMaxBytes is the Block.MaxBytes consensus param for the height
	// consensus is on. It is guarded by the ProposalCache's pmtx.
	blockMaxBytes int64
	// appVersion is the app version for the height consensus is on. It decides
	// which compact block signature format is used. It is guarded by the
	// ProposalCache's pmtx.
	appVersion uint64

	// storedPartsBudget limits how many block parts this node loads from the
	// block store per second to serve catchup wants, across all peers.
	storedPartsBudget *tokenBucket

	// requestTimeout is how long tip requests to a peer stay outstanding while it sends no
	// requested part.
	requestTimeout time.Duration
	// claimMtx serializes choosing unclaimed parts with sending their wants.
	claimMtx sync.Mutex
	// lastScan is when the last scan ended, and stallEnd when the last one skipping expiry
	// after a stall ran, in Unix nanoseconds, or zero.
	lastScan, stallEnd atomic.Int64

	// mempool access to read the transactions by hash from the mempool
	// and eventually remove it.
	mempool Mempool

	partChan     chan types.PartInfo
	proposalChan chan ProposalAndSrc

	mtx *sync.Mutex
	// requestMtx makes peers take turns when they spend the request budget.
	requestMtx  sync.Mutex
	traceClient trace.Tracer
	self        p2p.ID
	started     atomic.Bool
	ticker      *time.Ticker

	ctx    context.Context
	cancel context.CancelFunc

	// storeReads counts the goroutines that read the block store outside the
	// message processor. OnStop waits for them, because the node closes the
	// store after it stops the reactors and a read on a closed store panics.
	// storeReadsMtx orders a new goroutine against OnStop.
	storeReadsMtx sync.Mutex
	storeReads    stdsync.WaitGroup
}

type Config struct {
	Store         *store.BlockStore
	Mempool       Mempool
	Privval       types.PrivValidator
	ChainID       string
	BlockMaxBytes int64
}

func NewReactor(
	self p2p.ID,
	config Config,
	options ...ReactorOption,
) *Reactor {
	ctx, cancel := context.WithCancel(context.Background())
	reactor := &Reactor{
		self:          self,
		traceClient:   trace.NoOpTracer(),
		peerstate:     make(map[p2p.ID]*PeerState),
		mtx:           &sync.Mutex{},
		ProposalCache: NewProposalCache(config.Store),
		mempool:       config.Mempool,
		started:       atomic.Bool{},
		ctx:           ctx,
		cancel:        cancel,
		privval:       config.Privval,
		chainID:       config.ChainID,
		blockMaxBytes: config.BlockMaxBytes,
		partChan:      make(chan types.PartInfo, 30_000),
		proposalChan:  make(chan ProposalAndSrc, 1000),
		ticker:        time.NewTicker(RetryScanInterval),

		storedPartsBudget: newTokenBucket(StoredPartsPerSecond, float64(types.MaxBlockPartsCount)),
		requestTimeout:    RequestTimeout,
	}
	for _, option := range options {
		option(reactor)
	}
	reactor.BaseReactor = *p2p.NewBaseReactor("Recovery", reactor,
		p2p.WithIncomingQueueSize(ReactorIncomingMessageQueueSize),
		p2p.WithTraceClient(reactor.traceClient),
	)

	// start the catchup routine
	go func() {
		for {
			select {
			case <-reactor.ctx.Done():
				return
			case <-reactor.ticker.C:
				// expire requests and claim the unclaimed parts of catch-up entries.
				reactor.scan()
			}
		}
	}()

	return reactor
}

type ReactorOption func(*Reactor)

func WithTracer(tracer trace.Tracer) func(r *Reactor) {
	return func(r *Reactor) {
		r.traceClient = tracer
		r.SetTraceClient(tracer)
	}
}

func (blockProp *Reactor) SetLogger(logger log.Logger) {
	blockProp.Logger = logger
}

func (blockProp *Reactor) OnStart() error {
	return nil
}

func (blockProp *Reactor) OnStop() {
	blockProp.storeReadsMtx.Lock()
	blockProp.cancel()
	blockProp.storeReadsMtx.Unlock()
	blockProp.storeReads.Wait()
}

// goServeCommitted runs serveCommitted on its own goroutine, unless the
// reactor stopped: after OnStop returns, the block store may be closed.
func (blockProp *Reactor) goServeCommitted(height int64) {
	blockProp.storeReadsMtx.Lock()
	defer blockProp.storeReadsMtx.Unlock()
	if blockProp.ctx.Err() != nil {
		return
	}
	blockProp.storeReads.Add(1)
	go blockProp.serveCommitted(height)
}

func (blockProp *Reactor) GetChannels() []*conn.ChannelDescriptor {
	return []*p2p.ChannelDescriptor{
		{
			ID:                  WantChannel,
			Priority:            145,
			LowLatency:          true,
			SendQueueCapacity:   20000,
			RecvMessageCapacity: maxMsgSize,
			MessageType:         &propproto.Message{},
		},
		{
			ID:                     DataChannel,
			Priority:               140,
			LowLatency:             true,
			SendQueueCapacity:      20000,
			SendQueueCapacityBytes: DataChannelSendQueueBytes,
			RecvMessageCapacity:    maxMsgSize,
			MessageType:            &propproto.Message{},
		},
	}
}

// InitPeer initializes a new peer by checking if it is different from self or already exists in the peer list.
func (blockProp *Reactor) InitPeer(peer p2p.Peer) (p2p.Peer, error) {
	// Ignore the peer if it is ourselves.
	if peer.ID() == blockProp.self {
		return nil, errors.New("cannot connect to self")
	}

	if legacy, err := IsLegacyPropagation(peer); legacy || err != nil {
		if err != nil {
			return nil, fmt.Errorf("peer is only using legacy propagation: %w", err)
		}
		return nil, errors.New("peer is only using legacy propagation")
	}

	// ignore the peer if it already exists.
	if p := blockProp.getPeer(peer.ID()); p != nil {
		return nil, errors.New("peer already exists")
	}

	return peer, nil
}

// AddPeer adds the peer to the block propagation reactor. This should be called when a peer
// is connected. The proposal is sent to the peer so that it can start catchup
// or request data.
func (blockProp *Reactor) AddPeer(peer p2p.Peer) {
	peerState := newPeerState(blockProp.ctx, peer, blockProp.Logger)

	consensusState := peer.Get(types.PeerStateKey)

	if editor, ok := consensusState.(PeerStateEditor); ok {
		peerState.SetConsensusPeerState(editor)
		blockProp.Logger.Debug("loaded consensus peer state editor", "peer", peer.ID())
	} else {
		blockProp.Logger.Error("failed to load consensus peer state", "peer", peer.ID())
		peerState.consensusPeerState = noOpPSE{}
	}

	// The switch stops a peer before calling RemovePeer. A peer that is not
	// running here may already have been removed, and storing its state
	// would keep it forever.
	blockProp.mtx.Lock()
	if !peer.IsRunning() {
		blockProp.mtx.Unlock()
		peerState.cancel()
		return
	}
	blockProp.peerstate[peer.ID()] = peerState
	blockProp.mtx.Unlock()
	go blockProp.requestFromPeer(peerState)

	cb, _, found := blockProp.GetCurrentCompactBlock()
	if !found {
		blockProp.Logger.Debug("failed to get current compact block", "peer", peer.ID())
		return
	}
	if len(cb.PartsHashes) == 0 {
		// this means the compact block was created from catchup and no need to share it.
		// otherwise, we need to correctly populate it.
		return
	}

	// send the current proposal
	e := p2p.Envelope{
		ChannelID: DataChannel,
		Message:   cb.ToProto(),
	}

	if !peer.TrySend(e) {
		blockProp.Logger.Debug("failed to send proposal to peer", "peer", peer.ID())
	}
}

func (blockProp *Reactor) RemovePeer(peer p2p.Peer, reason interface{}) {
	blockProp.mtx.Lock()
	p := blockProp.peerstate[peer.ID()]
	if p != nil {
		p.cancel()
	}
	delete(blockProp.peerstate, peer.ID())
	blockProp.mtx.Unlock()
	// its requests no longer count, so parts it held at the request limit reopen.
	if p != nil {
		for key, reqs := range p.AllRequests() {
			if prop, _, _ := blockProp.entryAt(key.height, key.round); prop != nil {
				blockProp.reopenMaxRequests(prop, key.height, key.round, reqs)
			}
		}
	}
}

func (blockProp *Reactor) ReceiveEnvelope(e p2p.Envelope) {
	if !blockProp.IsRunning() {
		blockProp.Logger.Trace("Receive", "src", e.Src, "chId", e.ChannelID)
		return
	}

	m := e.Message
	if wm, ok := m.(p2p.Wrapper); ok {
		m = wm.Wrap()
	}

	msg, err := proptypes.MsgFromProto(m.(*propproto.Message))
	if err != nil {
		blockProp.Logger.Error("Error decoding message", "src", e.Src, "chId", e.ChannelID, "err", err)
		blockProp.Switch.StopPeerForError(e.Src, err, blockProp.String())
		return
	}

	if err = msg.ValidateBasic(); err != nil {
		blockProp.Logger.Error("Peer sent us invalid msg", "peer", e.Src, "msg", e.Message, "err", err)
		blockProp.Switch.StopPeerForError(e.Src, err, blockProp.String())
		return
	}
	switch e.ChannelID {
	case DataChannel:
		switch msg := msg.(type) {
		case *proptypes.CompactBlock:
			blockProp.handleCompactBlock(msg, e.Src.ID(), false)
			schema.WriteProposal(blockProp.traceClient, msg.Proposal.Height, msg.Proposal.Round, string(e.Src.ID()), schema.Download)
		case *proptypes.HaveParts:
			blockProp.handleHaves(e.Src.ID(), msg)
			// Trace the received HaveParts message
			indexes := make([]int, len(msg.Parts))
			for i, part := range msg.Parts {
				indexes[i] = int(part.Index)
			}
			schema.WriteBlockPartState(blockProp.traceClient, msg.Height, msg.Round, indexes, true, string(e.Src.ID()), schema.Download, "have")
		case *proptypes.RecoveryPart:
			schema.WriteBlockPart(blockProp.traceClient, msg.Height, msg.Round, msg.Index, false, string(e.Src.ID()), schema.Download)
			blockProp.handleRecoveryPart(e.Src.ID(), msg)
		default:
			blockProp.Logger.Error(fmt.Sprintf("Unknown message type %v", reflect.TypeOf(msg)))
		}
	case WantChannel:
		switch msg := msg.(type) {
		case *proptypes.WantParts:
			blockProp.handleWants(e.Src.ID(), msg)
			// Trace the received WantParts message
			schema.WriteBlockPartState(blockProp.traceClient, msg.Height, msg.Round, msg.Parts.GetTrueIndices(), false, string(e.Src.ID()), schema.Download, "want")
		}
	default:
		blockProp.Logger.Error(fmt.Sprintf("Unknown chId %X", e.ChannelID))
	}
}

func (blockProp *Reactor) Receive(e p2p.Envelope) {
	blockProp.ReceiveEnvelope(e)
}

// Prune removes all peer and proposal state from the block propagation reactor.
// This should be called only after a block has been committed.
func (blockProp *Reactor) Prune(committedHeight int64) {
	prunePast := committedHeight
	peers := blockProp.getPeers()
	for _, peer := range peers {
		peer.prune(prunePast)
	}
	blockProp.prune(prunePast)
	blockProp.goServeCommitted(committedHeight)
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()
	blockProp.height = committedHeight
	blockProp.ResetRequestCounts()
}

// setHeightAndRoundLocked installs the height and round. The caller must hold
// pmtx.
func (blockProp *Reactor) setHeightAndRoundLocked(height int64, round int32) {
	committedHeight := int64(0)
	if blockProp.store != nil {
		committedHeight = blockProp.store.Height()
	}

	prevHeight := blockProp.height
	blockProp.round = round
	blockProp.height = height

	// If we already have a verified proposal cached for the current height
	// (committed height + 1), treat it as catchup so delayed precommit is skipped.
	if height > prevHeight && height == committedHeight+1 {
		if props, ok := blockProp.proposals[height]; ok {
			for _, prop := range props {
				prop.catchup = true
			}
		}
	}
}

// SetConsensusState installs the height, round, and proposer atomically, then
// replays any cached proposal once against the complete state.
func (blockProp *Reactor) SetConsensusState(height int64, round int32, proposer crypto.PubKey) {
	blockProp.pmtx.Lock()
	blockProp.currentProposer = proposer
	blockProp.setHeightAndRoundLocked(height, round)
	blockProp.pmtx.Unlock()

	blockProp.ResetRequestCounts()
	// todo: delete the old round data as its no longer relevant don't delete
	// past round data if it has a POL
	blockProp.applyCachedProposalIfAvailable()
}

// SetBlockMaxBytes installs the Block.MaxBytes consensus param that applies to
// the height consensus is entering, so compact blocks are checked against the
// current limit after a governance change.
func (blockProp *Reactor) SetBlockMaxBytes(maxBytes int64) {
	blockProp.pmtx.Lock()
	blockProp.blockMaxBytes = maxBytes
	blockProp.pmtx.Unlock()
}

// SetAppVersion installs the app version that applies to the height consensus
// is entering, so every node switches compact block signature format at the
// same height.
func (blockProp *Reactor) SetAppVersion(appVersion uint64) {
	blockProp.pmtx.Lock()
	blockProp.appVersion = appVersion
	blockProp.pmtx.Unlock()
}

func (blockProp *Reactor) ResetRequestCounts() {
	peers := blockProp.getPeers()
	for _, p := range peers {
		if p == nil {
			// todo: investigate why nil peers can be present
			continue
		}
		p.SetConcurrentReqs(0)
	}
}

func (blockProp *Reactor) StartProcessing() {
	blockProp.started.Store(true)
	// request any parts still missing for proposals applied before processing
	// started (e.g. from the unverified cache during the sync-to-consensus
	// switch) instead of waiting for the next retry tick.
	go blockProp.retryWants()
}

func ConcurrentRequestLimit(peersCount, partsCount int) int64 {
	if peersCount == 0 || partsCount == 0 {
		return 1
	}
	faultyValCount := math.Ceil(float64(peersCount) * 0.33)
	faultyPartCount := float64(partsCount) / 2
	return int64(math.Ceil(faultyPartCount / faultyValCount))
}

// getPeer returns the peer state for the given peer. If the peer does not exist,
// nil is returned.
func (blockProp *Reactor) getPeer(peer p2p.ID) *PeerState {
	blockProp.mtx.Lock()
	defer blockProp.mtx.Unlock()
	return blockProp.peerstate[peer]
}

// getPeers returns a list of all peers that the data routine is aware of.
func (blockProp *Reactor) getPeers() []*PeerState {
	blockProp.mtx.Lock()
	defer blockProp.mtx.Unlock()
	peers := make([]*PeerState, 0, len(blockProp.peerstate))
	for _, peer := range blockProp.peerstate {
		peers = append(peers, peer)
	}
	return peers
}

// setPeer sets the peer state for the given peer.
func (blockProp *Reactor) setPeer(peer p2p.ID, state *PeerState) {
	blockProp.mtx.Lock()
	defer blockProp.mtx.Unlock()
	blockProp.peerstate[peer] = state
}

func IsLegacyPropagation(peer p2p.Peer) (bool, error) {
	ni, ok := peer.NodeInfo().(p2p.DefaultNodeInfo)
	if !ok {
		return false, errors.New("wrong NodeInfo type. Expected DefaultNodeInfo")
	}

	for _, ch := range ni.Channels {
		if ch == DataChannel || ch == WantChannel {
			return false, nil
		}
	}

	return true, nil
}

// GetPartChan returns the channel used for receiving part information.
func (r *Reactor) GetPartChan() <-chan types.PartInfo {
	return r.partChan
}

// GetProposalChan returns the channel used for receiving proposals.
func (r *Reactor) GetProposalChan() <-chan ProposalAndSrc {
	return r.proposalChan
}

// GetUnverifiedProposal returns a cached compact block for the given height
// from any peer. Returns nil if none found. The returned compact block has NOT
// been verified via the consensus reactor's verification function - the caller
// must verify before use.
func (r *Reactor) GetUnverifiedProposal(height int64) *proptypes.CompactBlock {
	peers := r.getPeers()
	for _, peer := range peers {
		if cb := peer.GetUnverifiedProposal(height); cb != nil {
			return cb
		}
	}
	return nil
}

// IsCatchingUp returns true if the node is catching up on block data
// (has unfinished heights that need to be downloaded).
func (r *Reactor) IsCatchingUp() bool {
	// 1) Any unfinished heights (missing parts or marked catchup) => catching up.
	if len(r.unfinishedHeights()) > 0 {
		return true
	}

	return false
}
