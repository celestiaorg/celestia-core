package cat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/tmhash"
	"github.com/cometbft/cometbft/internal/replies"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/p2p"
	protomem "github.com/cometbft/cometbft/proto/tendermint/mempool"
	"github.com/cometbft/cometbft/types"
)

const (
	// default duration to wait before considering a peer non-responsive
	// and searching for the tx from a new peer
	DefaultGossipDelay = 60 * time.Second

	// MempoolDataChannel channel for SeenTx and blob messages.
	MempoolDataChannel = byte(0x31)

	// MempoolWantsChannel channel for wantTx messages.
	MempoolWantsChannel = byte(0x32)

	// Both transaction channels have room for two 8 MiB transactions per
	// peer, including protobuf framing, with space left for announcements.
	txSendQueueBytes = 17 * 1024 * 1024

	// peerHeightDiff signifies the tolerance in difference in height between the peer and the height
	// the node received the tx
	peerHeightDiff = 10

	// ReactorIncomingMessageQueueSize the size of the reactor's message queue.
	ReactorIncomingMessageQueueSize = 5000

	// maxSeenTxBroadcast defines the maximum number of peers to which a SeenTx message should be broadcasted.
	maxSeenTxBroadcast = 15

	// defaultMaxPersistentStickyPeers caps how many persistent peers are guaranteed
	// to receive SeenTx broadcasts per signer (added on top of the natural sticky
	// set, never displacing it). Used when ReactorOptions.MaxPersistentStickyPeers
	// is unset.
	defaultMaxPersistentStickyPeers = 4

	// maxReceivedBufferSize limits how far ahead of the expected sequence we will
	// request/buffer transactions. Txs with sequence > expected + maxReceivedBufferSize are rejected.
	maxReceivedBufferSize = 30

	// maxRequestsPerPeer limits the number of concurrent outstanding requests to a single peer.
	// When a peer reaches this limit, requests will be sent to alternative peers instead.
	maxRequestsPerPeer = 30

	// maxSignerLength is the maximum allowed length for a signer field in SeenTx messages.
	maxSignerLength = 64
)

var (
	errSignerTooLong = errors.New("signer field exceeds maximum length")
	errMissingSigner = errors.New("SeenTx missing required signer field")
	errTooManyTxs    = errors.New("txs message contains too many transactions")
	errEmptyTx       = errors.New("txs message contains an empty transaction")
)

// Reactor handles mempool tx broadcasting logic amongst peers. For the main
// logic behind the protocol, refer to `ReceiveEnvelope` or to the english
// spec under /.spec.md
type Reactor struct {
	p2p.BaseReactor
	opts           *ReactorOptions
	mempool        *TxPool
	ids            *mempoolIDs
	requests       *requestScheduler
	replies        *replies.Queue[types.TxKey]
	receivedBuffer *receivedTxBuffer // buffer for out-of-order tx arrivals
	traceClient    trace.Tracer
	// stickySalt stores []byte rendezvous salt for sticky peer selection; nil/empty keeps default ordering.
	stickySalt atomic.Value
	// capacityRetryMtx guards the coalescing state of the retries of queued
	// SeenTx announcements after request slots are released.
	capacityRetryMtx       sync.Mutex
	capacityRetryPeers     map[uint16]struct{}
	capacityRetryScheduled bool
	capacityRetryTimer     *time.Timer
	capacityRetryStopped   bool
	capacityRetryWg        sync.WaitGroup
	// capacityRetryCtx bounds the application queries made by a retry pass,
	// so a query on an unresponsive application cannot hold up OnStop.
	capacityRetryCtx    context.Context
	capacityRetryCancel context.CancelFunc
}

type ReactorOptions struct {
	// ListenOnly means that the node will never broadcast any of the transactions that
	// it receives. This is useful for keeping transactions private
	ListenOnly bool

	// MaxTxSize is the maximum size of a transaction that can be received
	MaxTxSize int

	// MaxGossipDelay is the maximum allotted time that the reactor expects a transaction to
	// arrive before issuing a new request to a different peer
	MaxGossipDelay time.Duration

	// TraceClient is the trace client for collecting trace level events
	TraceClient trace.Tracer

	// StickyPeerSalt is used to derive the rendezvous hash for sticky peer selection.
	// If unset, all nodes will derive the same peer ordering.
	StickyPeerSalt []byte

	// MaxPersistentStickyPeers caps how many persistent peers are guaranteed
	// to receive SeenTx broadcasts per signer, added on top of the natural sticky
	// set without displacing it. <= 0 falls back to defaultMaxPersistentStickyPeers.
	MaxPersistentStickyPeers int
}

func (opts *ReactorOptions) VerifyAndComplete() error {
	if opts.MaxTxSize == 0 {
		opts.MaxTxSize = cfg.DefaultMempoolConfig().MaxTxBytes
	}

	if opts.MaxGossipDelay == 0 {
		opts.MaxGossipDelay = DefaultGossipDelay
	}

	if opts.MaxPersistentStickyPeers <= 0 {
		opts.MaxPersistentStickyPeers = defaultMaxPersistentStickyPeers
	}

	if opts.MaxTxSize < 0 {
		return fmt.Errorf("max tx size (%d) cannot be negative", opts.MaxTxSize)
	}

	if opts.MaxGossipDelay < 0 {
		return fmt.Errorf("max gossip delay (%d) cannot be negative", opts.MaxGossipDelay)
	}

	return nil
}

// NewReactor returns a new Reactor with the given config and mempool.
func NewReactor(mempool *TxPool, opts *ReactorOptions) (*Reactor, error) {
	err := opts.VerifyAndComplete()
	if err != nil {
		return nil, err
	}
	traceClient := opts.TraceClient
	if traceClient == nil {
		traceClient = trace.NoOpTracer()
	}
	memR := &Reactor{
		opts:           opts,
		mempool:        mempool,
		ids:            newMempoolIDs(),
		requests:       newRequestScheduler(opts.MaxGossipDelay, defaultLateResponseWindow),
		receivedBuffer: newReceivedTxBuffer(mempool.config.MaxTxsBytes, int64(mempool.config.MaxTxBytes)),
		traceClient:    traceClient,
	}
	// The requester can still accept late replies after opening a new
	// request window. Cover both sets of keys while the connection drains.
	// Our local MaxGossipDelay only governs our own outbound requests.
	memR.replies = replies.New(MempoolDataChannel,
		maxRequestsPerPeer+maxLateRequestsPerPeer,
		DefaultGossipDelay+defaultLateResponseWindow,
		memR.respondToPeer,
	)
	memR.BaseReactor = *p2p.NewBaseReactor("CAT", memR,
		p2p.WithIncomingQueueSize(ReactorIncomingMessageQueueSize),
		p2p.WithQueueingFunc(memR.TryQueueUnprocessedEnvelope),
		p2p.WithTraceClient(traceClient),
	)
	memR.capacityRetryCtx, memR.capacityRetryCancel = context.WithCancel(context.Background())
	memR.stickySalt.Store([]byte(nil)) // establish concrete []byte type for atomic.Value
	memR.SetStickySalt(opts.StickyPeerSalt)
	return memR, nil
}

// SetLogger sets the Logger on the reactor and the underlying mempool.
func (memR *Reactor) SetLogger(l log.Logger) {
	memR.Logger = l
}

// SetStickySalt configures the salt used for sticky peer selection. Passing nil resets it.
func (memR *Reactor) SetStickySalt(salt []byte) {
	if salt == nil {
		memR.stickySalt.Store([]byte(nil))
		return
	}
	cp := make([]byte, len(salt))
	copy(cp, salt)
	memR.stickySalt.Store(cp)
}

func (memR *Reactor) currentStickyPeerSalt() []byte {
	val := memR.stickySalt.Load()
	if val == nil {
		return nil
	}
	salt := val.([]byte)
	if len(salt) == 0 {
		return nil
	}
	return salt
}

// OnStart implements Service.
func (memR *Reactor) OnStart() error {
	if !memR.opts.ListenOnly {
		go func() {
			for {
				select {
				case <-memR.Quit():
					return

				// listen in for any newly verified tx via RPC, then immediately
				// broadcast it to all connected peers.
				case nextTx := <-memR.mempool.next():
					memR.broadcastNewTx(nextTx)
				}
			}
		}()
	} else {
		memR.Logger.Info("Tx broadcasting is disabled")
	}

	memR.replies.Start()
	go memR.heightSignalLoop()

	return nil
}

// OnStop implements Service
func (memR *Reactor) OnStop() {
	memR.stopCapacityRetries()
	memR.replies.Stop()
	// stop all the timers tracking outbound requests
	memR.requests.Close()
}

// GetChannels implements Reactor by returning the list of channels for this
// reactor.
func (memR *Reactor) GetChannels() []*p2p.ChannelDescriptor {
	largestTx := make([]byte, memR.opts.MaxTxSize)
	txMsg := protomem.Message{
		Sum: &protomem.Message_Txs{
			Txs: &protomem.Txs{Txs: [][]byte{largestTx}},
		},
	}

	stateMsg := protomem.Message{
		Sum: &protomem.Message_SeenTx{
			SeenTx: &protomem.SeenTx{
				TxKey: make([]byte, tmhash.Size),
			},
		},
	}

	// Both channels below are sized to hold a maximum-size transaction, so
	// both need the precheck: without it a peer could pack that budget with
	// empty entries and amplify it into a much larger heap allocation.
	return []*p2p.ChannelDescriptor{
		{
			ID:                     mempool.MempoolChannel,
			Priority:               1,
			SendQueueCapacity:      10,
			SendQueueCapacityBytes: txSendQueueBytes,
			RecvMessageCapacity:    txMsg.Size(),
			MessageType:            &protomem.Message{},
			RecvMessagePrecheck:    validateMempoolBytes,
		},
		{
			ID:                     MempoolDataChannel,
			Priority:               3,
			SendQueueCapacity:      1000,
			SendQueueCapacityBytes: txSendQueueBytes,
			RecvMessageCapacity:    txMsg.Size(),
			MessageType:            &protomem.Message{},
			RecvMessagePrecheck:    validateMempoolBytes,
		},
		{
			ID:                  MempoolWantsChannel,
			Priority:            3,
			SendQueueCapacity:   1000,
			RecvMessageCapacity: stateMsg.Size(),
			MessageType:         &protomem.Message{},
		},
	}
}

// InitPeer implements Reactor by creating a state for the peer.
func (memR *Reactor) InitPeer(peer p2p.Peer) (p2p.Peer, error) {
	memR.ids.ReserveForPeer(peer)
	return peer, nil
}

// RemovePeer implements Reactor. For all current outbound requests to this
// peer it will find a new peer to rerequest the same transactions.
func (memR *Reactor) RemovePeer(peer p2p.Peer, reason interface{}) {
	memR.replies.RemovePeer(peer.ID())
	peerID := memR.ids.Reclaim(peer.ID())
	// Clear all memory of seen txs by that peer
	memR.mempool.seenTracker.RemovePeer(peerID)

	// remove and rerequest all pending outbound requests to that peer since we know
	// we won't receive any responses from them.
	outboundRequests := memR.requests.ClearAllRequestsFrom(peerID)
	for key := range outboundRequests {
		memR.mempool.metrics.RequestedTxs.Add(1)
		memR.findNewPeerToRequestTx(key)
	}
}

// handleReceivedTx processes a received transaction, buffering it if it
// arrived ahead of sequence. An empty transaction disconnects the peer.
func (memR *Reactor) handleReceivedTx(tx []byte, e p2p.Envelope) {
	if len(tx) == 0 {
		memR.Logger.Error("received empty tx from peer", "src", e.Src)
		memR.Switch.StopPeerForError(e.Src, errEmptyTx, memR.String())
		return
	}
	peerID := memR.ids.GetIDForPeer(e.Src.ID())
	txInfo := mempool.TxInfo{SenderID: peerID}
	txInfo.SenderP2PID = e.Src.ID()

	ntx := types.Tx(tx)
	key := ntx.Key()

	if !memR.requests.Has(peerID, key) {
		memR.Logger.Debug("dropping unrequested tx from peer", "peerID", peerID, "txKey", key)
		// The peer proved it has the tx, so remember that: it stays a valid
		// re-request target and later SeenTx broadcasts will skip it.
		memR.mempool.PeerHasTx(peerID, key)
		return
	}

	cachedTx := ntx.ToCachedTx()
	schema.WriteMempoolTx(memR.traceClient, string(e.Src.ID()), key[:], len(tx), schema.Download)

	// A late response does not release a request slot; only an open request
	// for this peer does.
	releasedSlot := memR.requests.ForTx(key) == peerID
	// If we requested the transaction we mark it as received.
	memR.requests.MarkReceived(peerID, key)
	memR.Logger.Trace("received a response for a requested transaction", "peerID", peerID, "txKey", key)

	// Buffer the tx if it arrived ahead of the signer's expected sequence;
	// otherwise process it through CheckTx now.
	if memR.processNowOrBuffer(cachedTx, key, txInfo, e.Src) {
		memR.processReceivedTx(cachedTx, key, txInfo, e.Src)
	}

	if releasedSlot {
		memR.signalRequestSlotFreed(peerID)
	}
}

// processNowOrBuffer returns true if the tx can be applied now. Otherwise it
// buffers the tx for later (or drops it if too far ahead) and returns false.
func (memR *Reactor) processNowOrBuffer(cachedTx *types.CachedTx, key types.TxKey, txInfo mempool.TxInfo, src p2p.Peer) bool {
	// Signer/sequence from a SeenTx is unverified until CheckTx, so only the
	// metadata the delivering peer itself announced may hold the tx back.
	signer, sequence, ok := memR.mempool.seenTracker.PendingTxInfoFrom(key, txInfo.SenderID)
	if !ok {
		// No pending signer/sequence from this peer (no prior SeenTx from it
		// carried it, or the entry was demoted from the per-signer queue): we
		// can't tell it is ahead, so process it now.
		return true
	}

	// At the expected sequence or no sequence returned: process it now.
	expectedSeq, haveExpected := memR.querySequenceFromApplication(context.Background(), signer)
	if !haveExpected || sequence == expectedSeq {
		return true
	}

	// The signer's sequence advanced past this tx while our request was in
	// flight. A consumed sequence can never be applied, so drop the tx
	// without running CheckTx. Only the sender's claim is known to be stale:
	// forget it and the sender as a source, and ask another peer.
	if sequence < expectedSeq {
		memR.Logger.Debug(
			"dropping tx with stale sequence",
			"txKey", key,
			"sequence", sequence,
			"expectedSequence", expectedSeq,
		)
		memR.mempool.seenTracker.ClearPendingClaim(key, signer, sequence)
		memR.mempool.seenTracker.RemovePeerFromTx(key, txInfo.SenderID)
		memR.findNewPeerToRequestTx(key)
		return false
	}

	// Ahead of the expected sequence: can't apply yet. Buffer it if it's close
	// enough to apply later, otherwise drop it (we re-request when the gap closes).
	if sequence <= expectedSeq+maxReceivedBufferSize {
		if memR.receivedBuffer.add(signer, sequence, cachedTx, key, txInfo, string(src.ID())) {
			memR.mempool.seenTracker.ClearPendingClaim(key, signer, sequence)
		}
	}
	return false
}

// respondToPeer looks up the transaction again on each retry. Evicted
// transactions can be released even while a peer's send queue is full.
func (memR *Reactor) respondToPeer(peer p2p.Peer, key types.TxKey) int {
	defer memR.ProtectPanic(peer) // Retries run outside the receive loop.
	tx, has := memR.mempool.GetTxByKey(key)
	if !has {
		return 0
	}
	peerID := memR.ids.GetIDForPeer(peer.ID())
	memR.Logger.Trace("sending a tx in response to a want msg", "peer", peerID)
	if needed := replies.TrySend(peer, MempoolDataChannel, &protomem.Txs{Txs: [][]byte{tx.Tx}}); needed != 0 {
		return needed
	}
	memR.mempool.PeerHasTx(peerID, key)
	schema.WriteMempoolTx(memR.traceClient, string(peer.ID()), key[:], len(tx.Tx), schema.Upload)
	return 0
}

// Receive implements Reactor.
// It processes one of three messages: Txs, SeenTx, WantTx.
func (memR *Reactor) Receive(e p2p.Envelope) {
	switch msg := e.Message.(type) {

	// A peer has sent us a transaction. In CAT this is normally a response to
	// a WantTx. Batching is disabled, so at most MaxTxsPerMessage transactions
	// are expected.
	case *protomem.Txs:
		protoTxs := msg.GetTxs()
		if len(protoTxs) == 0 {
			memR.Logger.Error("received empty txs from peer", "src", e.Src)
			memR.Switch.StopPeerForError(e.Src, errEmptyTx, memR.String())
			return
		}
		if len(protoTxs) > mempool.MaxTxsPerMessage {
			memR.Logger.Error("received too many txs from peer", "count", len(protoTxs), "src", e.Src)
			memR.Switch.StopPeerForError(e.Src, errTooManyTxs, memR.String())
			return
		}
		memR.handleReceivedTx(protoTxs[0], e)

	// A peer has indicated to us that it has a transaction. We first verify the txkey and
	// mark that peer as having the transaction. Then we proceed with the following logic:
	//
	// 1. If we have the transaction, we do nothing.
	// 2. If we don't yet have the tx but have an outgoing request for it, we do nothing.
	// 3. If we recently evicted the tx and still don't have space for it, we do nothing.
	// 4. Else, we request the transaction from that peer.
	case *protomem.SeenTx:
		txKey, err := types.TxKeyFromBytes(msg.TxKey)
		if err != nil {
			memR.Logger.Error("peer sent SeenTx with incorrect tx key", "err", err)
			memR.Switch.StopPeerForError(e.Src, err, memR.String())
			return
		}
		if len(msg.Signer) == 0 {
			// SeenTx without signer means peer is running a very old version,
			//  so disconnect from it.
			memR.Logger.Error("peer sent SeenTx without required signer", "txKey", txKey)
			memR.Switch.StopPeerForError(e.Src, errMissingSigner, memR.String())
			return
		}
		if len(msg.Signer) > maxSignerLength {
			memR.Logger.Error("peer sent SeenTx with signer too long", "len", len(msg.Signer))
			memR.Switch.StopPeerForError(e.Src, errSignerTooLong, memR.String())
			return
		}
		schema.WriteMempoolPeerState(
			memR.traceClient,
			string(e.Src.ID()),
			schema.SeenTx,
			txKey[:],
			schema.Download,
		)
		peerID := memR.ids.GetIDForPeer(e.Src.ID())
		// Record peer-has-tx; sequence indexing happens later only when we
		// actually need to hold the entry for gap-fill. This keeps the
		// per-signer queue scoped to txs we cannot yet request.
		memR.mempool.PeerHasTx(peerID, txKey)
		// Keep the queued signer/sequence attributed only to peers whose
		// latest announcement matches it, including while a request is in
		// flight, so a retry to this peer is judged by what it announced.
		memR.mempool.seenTracker.RecordPendingTxAnnouncement(txKey, peerID, msg.Signer, msg.Sequence)

		// Check if we don't already have the transaction
		if memR.mempool.Has(txKey) {
			memR.Logger.Trace("received a seen tx for a tx we already have", "txKey", txKey)
			return
		}

		expectedSeq, haveExpected := memR.querySequenceFromApplication(context.Background(), msg.Signer)
		if !haveExpected {
			memR.Logger.Error("no signer sequence found in application", "signer", fmt.Sprintf("%X", msg.Signer))
			return
		}

		switch {
		case msg.Sequence == expectedSeq:
			// If we are already requesting that tx, we don't need to go any further.
			if memR.requests.ForTx(txKey) != 0 {
				memR.Logger.Trace("received a SeenTx message for a transaction we are already requesting", "txKey", txKey)
				return
			}
			// continue below to request the expected transaction.
		case msg.Sequence > expectedSeq:
			// Hold the tx in the per-signer queue until the gap closes, even
			// while it is being requested: the request may rest on another
			// peer's claim, and this claim must still decide what happens to
			// the tx if the request is retried with this peer or the delivery
			// is rejected as early. The tracker's per-peer cap bounds memory
			// under a malicious flood of future-sequence SeenTx.
			memR.mempool.seenTracker.AddPendingTx(txKey, peerID, msg.Signer, msg.Sequence)
			return
		default:
			memR.Logger.Debug(
				"dropping SeenTx due to lower than expected sequence",
				"txKey", txKey,
				"sequence", msg.Sequence,
				"expectedSequence", expectedSeq,
			)

			return
		}

		// requestTx enforces peer limits atomically. If no request is active,
		// queue the announcement for retry.
		if !memR.requestTx(txKey, e.Src) && memR.requests.ForTx(txKey) == 0 {
			memR.Logger.Debug(
				"tx not requested, queueing SeenTx for retry",
				"peer", peerID,
				"txKey", txKey,
			)
			memR.mempool.seenTracker.AddPendingTx(txKey, peerID, msg.Signer, msg.Sequence)
		}

	// A peer is requesting a transaction that we have claimed to have. Find the specified
	// transaction and broadcast it to the peer. We may no longer have the transaction
	case *protomem.WantTx:
		txKey, err := types.TxKeyFromBytes(msg.TxKey)
		if err != nil {
			memR.Logger.Error("peer sent WantTx with incorrect tx key", "err", err)
			memR.Switch.StopPeerForError(e.Src, err, memR.String())
			return
		}
		schema.WriteMempoolPeerState(
			memR.traceClient,
			string(e.Src.ID()),
			schema.WantTx,
			txKey[:],
			schema.Download,
		)
		if !memR.opts.ListenOnly {
			memR.replies.Submit(e.Src, txKey)
		}

	default:
		memR.Logger.Error("unknown message type", "src", e.Src, "chId", e.ChannelID, "msg", fmt.Sprintf("%T", msg))
		memR.Switch.StopPeerForError(e.Src, fmt.Errorf("mempool cannot handle message of type: %T", msg), memR.String())
		return
	}
}

// PeerState describes the state of a peer.
type PeerState interface {
	GetHeight() int64
}

// broadcastSeenTx broadcasts a SeenTx message to limited peers unless we
// know they have already seen the transaction
func (memR *Reactor) broadcastSeenTx(txKey types.TxKey, signer []byte, sequence uint64) {
	memR.broadcastSeenTxWithHeight(txKey, memR.mempool.Height(), signer, sequence)
}

// broadcastNewTx broadcast new transaction to limited peers unless we are already sure they have seen the tx.
func (memR *Reactor) broadcastNewTx(wtx *wrappedTx) {
	memR.broadcastSeenTxWithHeight(wtx.key(), wtx.height, wtx.sender, wtx.sequence)
}

// broadcastSeenTxWithHeight is a helper that broadcasts a SeenTx message with height checking.
func (memR *Reactor) broadcastSeenTxWithHeight(txKey types.TxKey, height int64, signer []byte, sequence uint64) {
	memR.Logger.Debug("broadcasting seen tx to limited peers", "tx_key", txKey.String())
	msg := &protomem.Message{
		Sum: &protomem.Message_SeenTx{
			SeenTx: &protomem.SeenTx{
				TxKey:    txKey[:],
				Signer:   signer,
				Sequence: sequence,
			},
		},
	}

	peers := memR.ids.GetAll()
	if len(peers) == 0 {
		return
	}

	orderedPeers := selectStickyPeers(signer, peers, len(peers), memR.currentStickyPeerSalt())
	maxPersistent := memR.opts.MaxPersistentStickyPeers
	sent := 0
	sentPersistent := 0
	for _, peerInfo := range orderedPeers {
		// Send to the natural top maxSeenTxBroadcast peers; additionally guarantee
		// up to maxPersistent persistent peers receive the SeenTx, even if they
		// rank outside the top maxSeenTxBroadcast. Persistent peers are appended,
		// never displacing the natural set.
		isPersistent := peerInfo.peer.IsPersistent()
		canSend := sent < maxSeenTxBroadcast || (isPersistent && sentPersistent < maxPersistent)
		if !canSend {
			continue
		}

		id := peerInfo.id
		peer := peerInfo.peer
		if p, ok := peer.Get(types.PeerStateKey).(PeerState); ok {
			// make sure peer isn't too far behind. This can happen
			// if the peer is blocksyncing still and catching up
			// in which case we just skip sending the transaction
			if p.GetHeight() < height-peerHeightDiff {
				memR.Logger.Trace("peer is too far behind us. Skipping broadcast of seen tx")
				continue
			}
		}

		if memR.mempool.seenTracker.Has(txKey, id) {
			continue
		}

		if peer.TrySend(
			p2p.Envelope{
				ChannelID: MempoolDataChannel,
				Message:   msg,
			},
		) {
			memR.mempool.PeerHasTx(id, txKey)
			schema.WriteMempoolPeerState(memR.traceClient, string(peer.ID()), schema.SeenTx, txKey[:], schema.Upload)
			sent++
			if isPersistent {
				sentPersistent++
			}
		}
	}
}

// requestTx reserves the tx in the request scheduler, then sends a WantTx to
// the peer. Reserving first means concurrent requesters can't double-send:
// whoever reserves first sends, everyone else no-ops. Returns true only if
// the WantTx was actually sent.
func (memR *Reactor) requestTx(txKey types.TxKey, peer p2p.Peer) bool {
	if peer == nil {
		// we have disconnected from the peer
		return false
	}

	peerID := memR.ids.GetIDForPeer(peer.ID())
	if !memR.requests.Add(txKey, peerID, memR.onRequestTimeout) {
		memR.Logger.Trace("tx already requested or peer at capacity", "txKey", txKey, "peerID", peer.ID())
		return false
	}

	memR.Logger.Trace("requesting tx", "txKey", txKey, "peerID", peer.ID())
	msg := &protomem.Message{
		Sum: &protomem.Message_WantTx{
			WantTx: &protomem.WantTx{TxKey: txKey[:]},
		},
	}

	success := peer.TrySend(
		p2p.Envelope{
			ChannelID: MempoolWantsChannel,
			Message:   msg,
		},
	)
	if !success {
		// The request may have been reassigned while TrySend was in flight.
		if !memR.requests.Remove(txKey, peerID) {
			return false
		}
		// The reservation is gone, so announcements queued behind this peer's
		// request limit may now fit.
		memR.signalRequestSlotFreed(peerID)
		// Nothing was sent, so retry with another announcer. Drop this peer
		// first so each failed attempt shrinks the source set.
		memR.mempool.seenTracker.RemovePeerFromTx(txKey, peerID)
		memR.findNewPeerToRequestTx(txKey)
		return false
	}
	memR.mempool.metrics.RequestedTxs.Add(1)
	schema.WriteMempoolPeerState(memR.traceClient, string(peer.ID()), schema.WantTx, txKey[:], schema.Upload)
	return true
}

// tryAddNewTx attempts to add a tx delivered by a peer to the mempool, traces
// the result and updates the tx's queued claims. A tx the application rejects
// may only be early: if a claim that puts it ahead of its signer's expected
// sequence stays queued, the rejection is not cached, so the tx is requested
// again when its gap closes.
func (memR *Reactor) tryAddNewTx(cachedTx *types.CachedTx, key types.TxKey, txInfo mempool.TxInfo, peerID string) (*abci.ResponseCheckTx, error) {
	// Find the claims this CheckTx tests before running it, so a sequence
	// that advances in between cannot make an untested claim look tested.
	tested := memR.claimsNotAhead(key)
	rsp, err := memR.mempool.tryAddNewTx(cachedTx, key, txInfo, false)
	switch {
	case err == nil && rsp.Code == abci.CodeTypeOK,
		errors.Is(err, ErrTxInMempool) && memR.mempool.Has(key):
		// Drop the claims but preserve the peer-has-tx record so the SeenTx
		// broadcast that follows skips peers already known to have the tx
		// (including the sender). ErrTxInMempool also means another check
		// of the tx is still in flight; its result decides the claims then.
		memR.mempool.seenTracker.ClearPendingTx(key)
	case err == nil:
		// The application disproved every claim that put the tx at or below
		// its signer's expected sequence. The sender vouched for a tx that
		// failed, so its announcement is withdrawn too; a claim another peer
		// also backs stays queued.
		memR.mempool.seenTracker.ClearPendingClaimFrom(key, txInfo.SenderID)
		for _, claim := range tested {
			memR.mempool.seenTracker.ClearPendingClaim(key, claim.signer, claim.sequence)
		}
		// A bogus far-ahead claim also keeps the tx out of the rejected
		// cache, so each later delivery of it is checked again. This is
		// bounded: the claim goes when its announcer contradicts it, when
		// its signer's sequence passes it, or at the latest when the seen
		// tracker prunes the tx seenEntryTTL after first tracking it (on
		// the next block after that).
		if len(memR.mempool.seenTracker.PendingClaims(key)) == 0 {
			memR.mempool.rejectedTxCache.Push(key, rsp.Code, rsp.Log)
		}
	}
	if err != nil {
		signer, sequence := "", uint64(0)
		if rsp != nil {
			signer = string(rsp.Address)
			sequence = rsp.Sequence
		}
		if errors.Is(err, ErrTxInMempool) {
			schema.WriteMempoolAddResult(memR.traceClient, peerID, key[:], schema.AlreadyInMempool, err, signer, sequence)
			return nil, err
		}
		schema.WriteMempoolAddResult(memR.traceClient, peerID, key[:], schema.Rejected, err, signer, sequence)
		memR.Logger.Debug("Could not add tx", "txKey", key, "err", err)
		return nil, err
	}

	if rsp.Code != 0 {
		schema.WriteMempoolAddResult(memR.traceClient, peerID, key[:], schema.Rejected, fmt.Errorf("execution code: %d", rsp.Code), string(rsp.Address), rsp.Sequence)
	} else {
		schema.WriteMempoolAddResult(memR.traceClient, peerID, key[:], schema.Added, nil, string(rsp.Address), rsp.Sequence)
	}
	return rsp, nil
}

// processReceivedTx handles a received transaction by running CheckTx and then
// draining any buffered transactions for the same signer.
func (memR *Reactor) processReceivedTx(cachedTx *types.CachedTx, key types.TxKey, txInfo mempool.TxInfo, src p2p.Peer) {
	rsp, err := memR.tryAddNewTx(cachedTx, key, txInfo, string(src.ID()))
	if err != nil {
		return
	}

	// A rejection does not advance the signer's sequence, so there is
	// nothing new to drain or request. Requesting now would only fetch the
	// txs that just failed again.
	if rsp.Code != abci.CodeTypeOK {
		return
	}

	if len(rsp.Address) > 0 {
		memR.processReceivedBuffer(rsp.Address)
		memR.processPendingSeenForSigner(context.Background(), rsp.Address)
	}

	if !memR.opts.ListenOnly {
		memR.broadcastSeenTx(key, rsp.Address, rsp.Sequence)
	}
}

// claimsNotAhead returns the claims queued for key whose sequence is at or
// below their signer's expected sequence.
func (memR *Reactor) claimsNotAhead(key types.TxKey) []*PendingTxInfo {
	var out []*PendingTxInfo
	expected := make(map[string]uint64)
	for _, claim := range memR.mempool.seenTracker.PendingClaims(key) {
		seq, ok := expected[claim.signerKey]
		if !ok {
			if seq, ok = memR.querySequenceFromApplication(context.Background(), claim.signer); !ok {
				continue
			}
			expected[claim.signerKey] = seq
		}
		if claim.sequence <= seq {
			out = append(out, claim)
		}
	}
	return out
}

// processReceivedBuffer drains buffered transactions for a signer in sequence order.
// It processes buffered txs as long as they match the next expected sequence.
func (memR *Reactor) processReceivedBuffer(signer []byte) {
	if len(signer) == 0 {
		return
	}

	for {
		expectedSeq, haveExpected := memR.querySequenceFromApplication(context.Background(), signer)
		if !haveExpected {
			break
		}

		// Txs below the expected sequence can never be applied: their
		// sequences were consumed some other way. Drop them even when
		// nothing is buffered at the expected sequence.
		for _, stale := range memR.receivedBuffer.removeBelow(signer, expectedSeq) {
			memR.dropBufferedCopy(stale)
		}

		buffered := memR.receivedBuffer.get(signer, expectedSeq)
		if buffered == nil {
			break
		}
		memR.receivedBuffer.removeLowerSeqs(signer, expectedSeq)

		rsp, err := memR.tryAddNewTx(buffered.tx, buffered.txKey, buffered.txInfo, buffered.peerID)
		if err != nil {
			break
		}

		if !memR.opts.ListenOnly && rsp.Code == 0 {
			memR.broadcastSeenTx(buffered.txKey, signer, expectedSeq)
		}
	}
}

// processPendingSeenForSigner tries to advance the pipeline of queued transactions for a signer.
// It requests consecutive sequences in parallel from different peers whenever we have seen a consecutive sequence numbers,
// buffering out-of-order arrivals for later processing. This allows fast catch-up even when tx sources are distributed.
//
// Signer/sequence from a SeenTx is unverified, so when different txs are
// queued at one sequence the scan cannot tell which claim is true. It
// requests each of them, so a claim for one tx does not stop the request
// for another.
// Requests stay bounded: the scan reads at most the signer's queue
// (seenPerSignerLimit claims), goes less than maxReceivedBufferSize sequences
// ahead, and requestTx asks each peer for at most maxRequestsPerPeer txs. A
// tx is only requested from peers that said they have it.
func (memR *Reactor) processPendingSeenForSigner(ctx context.Context, signer []byte) {
	if len(signer) == 0 {
		return
	}

	entries := memR.mempool.seenTracker.PendingTxsForSigner(signer)
	if len(entries) == 0 {
		return
	}
	expectedSeq, haveExpected := memR.querySequenceFromApplication(ctx, signer)
	if !haveExpected {
		memR.Logger.Error("no signer found in application")
		return
	}

	// Clean up old entries and request consecutive sequences in parallel
	nextSeq := expectedSeq
	requested := 0
	// covered is set once a tx is queued at nextSeq. Only then may the scan
	// go on to the next sequence.
	covered := false

	for _, entry := range entries {
		sequence := entry.pendingTxInfo.sequence
		// Clean up claims for sequences that are already used
		if sequence < expectedSeq {
			memR.mempool.seenTracker.ClearPendingClaim(entry.txKey, signer, sequence)
			continue
		}

		// Entries are in sequence order, so every tx queued at nextSeq was
		// handled when the first entry of a higher sequence shows up. Stop
		// at a gap: a sequence with nothing queued.
		if sequence > nextSeq {
			if !covered || sequence-nextSeq > 1 {
				break
			}
			nextSeq = sequence
		}

		// Stay inside the range of sequences the received buffer can hold.
		if sequence-expectedSeq >= maxReceivedBufferSize {
			break
		}
		covered = true

		// Skip if already in mempool
		if memR.mempool.Has(entry.txKey) {
			memR.mempool.seenTracker.ClearPendingTx(entry.txKey)
			continue
		}

		// Skip if already being requested, but count it
		if memR.requests.ForTx(entry.txKey) != 0 {
			requested++
			continue
		}

		// Request from first available peer
		if memR.tryRequestQueuedTx(entry) {
			requested++
		}
	}

	if requested > 0 {
		memR.Logger.Trace("parallel requests sent", "count", requested)
	}
}

func (memR *Reactor) tryRequestQueuedTx(entry *SeenEntry) bool {
	// Try each peer that has seen this tx, skipping those at capacity
	for _, peerID := range entry.peerIDs() {
		if memR.requests.CountForPeer(peerID) >= maxRequestsPerPeer {
			continue
		}
		peer := memR.ids.GetPeer(peerID)
		if peer == nil {
			continue
		}
		if memR.requestTx(entry.txKey, peer) {
			return true
		}
		// requestTx also fails when another goroutine reserved this tx
		// first; if so, trying more peers would fail the same way.
		if memR.requests.ForTx(entry.txKey) != 0 {
			return true
		}
	}

	// No known peer available, try to find a new one
	memR.findNewPeerToRequestTx(entry.txKey)
	return memR.requests.ForTx(entry.txKey) != 0
}

func (memR *Reactor) onRequestTimeout(txKey types.TxKey, peerID uint16) {
	// The peer failed to respond in time, so stop treating it as a source
	// for this tx unless it announces it again.
	memR.mempool.seenTracker.RemovePeerFromTx(txKey, peerID)
	memR.findNewPeerToRequestTx(txKey)
	memR.signalRequestSlotFreed(peerID)
}

// capacityRetryInterval is the minimum delay between two retries of queued
// SeenTx announcements after request slots are released.
const capacityRetryInterval = time.Second

// signalRequestSlotFreed schedules one retry of the queued SeenTx announcements
// that name peer as a source, after one of peer's request slots was released.
// Entries held back by the per-peer request limit are otherwise only retried
// on the next height signal. Signals are sticky and coalesced: every released
// slot is remembered until a pass runs, passes run at most once per
// capacityRetryInterval, and the pass runs on its own goroutine rather than on
// the peer's receive path.
func (memR *Reactor) signalRequestSlotFreed(peerID uint16) {
	memR.capacityRetryMtx.Lock()
	defer memR.capacityRetryMtx.Unlock()

	if memR.capacityRetryStopped {
		return
	}
	if memR.capacityRetryPeers == nil {
		memR.capacityRetryPeers = make(map[uint16]struct{})
	}
	memR.capacityRetryPeers[peerID] = struct{}{}
	if memR.capacityRetryScheduled {
		return
	}
	memR.scheduleCapacityRetryLocked()
}

// scheduleCapacityRetryLocked starts one retry pass after
// capacityRetryInterval. Caller must hold capacityRetryMtx.
func (memR *Reactor) scheduleCapacityRetryLocked() {
	memR.capacityRetryScheduled = true
	memR.capacityRetryWg.Add(1)
	memR.capacityRetryTimer = time.AfterFunc(capacityRetryInterval, memR.retryPendingSeenOnCapacity)
}

// stopCapacityRetries cancels a pending retry pass, aborts a query that a
// running pass is blocked on, and waits for the pass, so no retry queries the
// application or updates the request scheduler after OnStop returns.
func (memR *Reactor) stopCapacityRetries() {
	memR.capacityRetryMtx.Lock()
	memR.capacityRetryStopped = true
	memR.capacityRetryPeers = nil
	if memR.capacityRetryTimer != nil {
		if memR.capacityRetryTimer.Stop() {
			memR.capacityRetryWg.Done()
		}
		memR.capacityRetryTimer = nil
	}
	memR.capacityRetryMtx.Unlock()
	memR.capacityRetryCancel()
	memR.capacityRetryWg.Wait()
}

// retryPendingSeenOnCapacity retries the queued SeenTx announcements that name
// a peer whose request slot was released since the last pass. Only signers
// with such an entry are scanned, so a released slot does not query the
// application for unrelated queued signers. Slots released while the pass runs
// are kept for a later pass.
func (memR *Reactor) retryPendingSeenOnCapacity() {
	defer memR.capacityRetryWg.Done()

	memR.capacityRetryMtx.Lock()
	if memR.capacityRetryStopped {
		memR.capacityRetryMtx.Unlock()
		return
	}
	peers := memR.capacityRetryPeers
	memR.capacityRetryPeers = nil
	memR.capacityRetryTimer = nil
	memR.capacityRetryMtx.Unlock()

	for _, signer := range memR.mempool.seenTracker.SignersWithPendingTxs() {
		memR.capacityRetryMtx.Lock()
		stopped := memR.capacityRetryStopped
		memR.capacityRetryMtx.Unlock()
		if stopped {
			return
		}
		if memR.hasPendingEntryFromPeers(signer, peers) {
			memR.processPendingSeenForSigner(memR.capacityRetryCtx, signer)
		}
	}

	memR.capacityRetryMtx.Lock()
	defer memR.capacityRetryMtx.Unlock()
	if memR.capacityRetryStopped {
		return
	}
	if len(memR.capacityRetryPeers) > 0 {
		// Slots were released during this pass; retry them in the next one.
		memR.scheduleCapacityRetryLocked()
		return
	}
	memR.capacityRetryScheduled = false
}

// hasPendingEntryFromPeers reports whether signer has a queued SeenTx entry
// that names one of peers as a source.
func (memR *Reactor) hasPendingEntryFromPeers(signer []byte, peers map[uint16]struct{}) bool {
	for _, entry := range memR.mempool.seenTracker.PendingTxsForSigner(signer) {
		for _, id := range entry.peerIDs() {
			if _, ok := peers[id]; ok {
				return true
			}
		}
	}
	return false
}

func (memR *Reactor) heightSignalLoop() {
	heightSignal := memR.mempool.HeightSignal()
	if heightSignal == nil {
		return
	}

	for {
		select {
		case <-memR.Quit():
			return
		case _, ok := <-heightSignal:
			if !ok {
				return
			}
			memR.refreshPendingSeenQueues()
		}
	}
}

func (memR *Reactor) refreshPendingSeenQueues() {
	// Age out stale entries (peer disconnected, gap never filled) before
	// scheduling more work.
	memR.mempool.seenTracker.PruneExpired()
	memR.pruneExpiredBuffered(time.Now())

	// Collect signers from both the tracker's pending queue and the buffer.
	seenSigners := make(map[string][]byte)

	for _, signer := range memR.mempool.seenTracker.SignersWithPendingTxs() {
		seenSigners[string(signer)] = signer
	}
	for _, signer := range memR.receivedBuffer.signerKeys() {
		seenSigners[string(signer)] = signer
	}

	if len(seenSigners) == 0 {
		return
	}

	for _, signer := range seenSigners {
		// First drain any buffered txs that can now be processed
		// (their expected sequence may have advanced due to block commit)
		memR.processReceivedBuffer(signer)
		// Then request more pending txs
		memR.processPendingSeenForSigner(context.Background(), signer)
	}
}

// pruneExpiredBuffered drops buffered txs whose gap was not filled within
// seenEntryTTL, the same lifetime the seen tracker gives pending entries.
func (memR *Reactor) pruneExpiredBuffered(now time.Time) {
	for _, expired := range memR.receivedBuffer.pruneOlderThan(now.Add(-seenEntryTTL)) {
		memR.dropBufferedCopy(expired)
	}
}

// dropBufferedCopy forgets a buffered tx that was dropped. Only the peer that
// delivered it is forgotten, as a source and as an announcer, while other
// peers' claims for the tx stay queued, so it is requested from them when its
// gap closes. With no claim left, the tx is forgotten entirely.
func (memR *Reactor) dropBufferedCopy(buffered *bufferedTx) {
	seen := memR.mempool.seenTracker
	seen.ClearPendingClaimFrom(buffered.txKey, buffered.txInfo.SenderID)
	if len(seen.PendingClaims(buffered.txKey)) == 0 {
		seen.RemoveKey(buffered.txKey)
		return
	}
	seen.RemovePeerFromTx(buffered.txKey, buffered.txInfo.SenderID)
}

func (memR *Reactor) querySequenceFromApplication(ctx context.Context, signer []byte) (uint64, bool) {
	resp, err := memR.mempool.proxyAppConn.QuerySequence(ctx, &abci.RequestQuerySequence{Signer: signer})
	if err != nil || resp == nil {
		return 0, false
	}
	return resp.Sequence, true
}

// findNewPeerToSendTx finds a new peer that has already seen the transaction to
// request a transaction from.
func (memR *Reactor) findNewPeerToRequestTx(txKey types.TxKey) {
	// ensure that we are connected to peers
	if memR.ids.Len() == 0 {
		return
	}
	// a late response may already have delivered the tx
	if memR.mempool.Has(txKey) {
		return
	}

	// Ask peers that announced a claim first, so the delivery is judged by
	// metadata its sender announced.
	for _, peerID := range memR.mempool.seenTracker.RequestCandidates(txKey) {
		peer := memR.ids.GetPeer(peerID)
		if peer == nil {
			continue
		}
		if memR.requestTx(txKey, peer) {
			memR.mempool.metrics.RerequestedTxs.Add(1)
			return
		}
		if memR.requests.ForTx(txKey) != 0 {
			// another goroutine reserved this tx first; nothing left to do
			return
		}
		// this candidate couldn't take the request (e.g. no free request
		// slot); try the remaining candidates
	}

	// No other free peer has the transaction we are looking for.
	// We give up and hope either a peer responds late or the tx
	// is gossiped again
	memR.Logger.Trace("no other peer has the tx we are looking for", "txKey", txKey)
}
