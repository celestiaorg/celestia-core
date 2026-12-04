package statesync

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/p2p"
	ssproto "github.com/cometbft/cometbft/proto/tendermint/statesync"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

// recvMemoryLimit bounds the decoded bytes of received messages this reactor
// holds. See PROTOCO-3314 for how the values were chosen.
var recvMemoryLimit = p2p.RecvMemoryLimit{
	PerPeer: 32 << 20,
	Total:   64 << 20,
	Factor:  2,
}

const (
	// maxUnrequestedMsgSize bounds statesync messages when we are not
	// syncing: snapshot and chunk requests.
	maxUnrequestedMsgSize = 1024
)

const (
	// SnapshotChannel exchanges snapshot metadata
	SnapshotChannel = byte(0x60)
	// ChunkChannel exchanges chunk contents
	ChunkChannel = byte(0x61)
	// recentSnapshots is the number of recent snapshots to send and receive per peer.
	recentSnapshots = 10

	// ReactorIncomingMessageQueueSize the size of the reactor's message queue.
	ReactorIncomingMessageQueueSize = 100
)

// Reactor handles state sync, both restoring snapshots for the local node and serving snapshots
// for other nodes.
type Reactor struct {
	p2p.BaseReactor

	cfg       config.StateSyncConfig
	conn      proxy.AppConnSnapshot
	connQuery proxy.AppConnQuery
	tempDir   string
	metrics   *Metrics

	// This will only be set when a state sync is in progress. It is used to feed received
	// snapshots and chunks into the sync.
	mtx    cmtsync.RWMutex
	syncer *syncer
	// syncing mirrors syncer != nil without the lock, for the receive path.
	syncing atomic.Bool
}

// NewReactor creates a new state sync reactor.
func NewReactor(
	cfg config.StateSyncConfig,
	conn proxy.AppConnSnapshot,
	connQuery proxy.AppConnQuery,
	metrics *Metrics,
) *Reactor {
	r := &Reactor{
		cfg:       cfg,
		conn:      conn,
		connQuery: connQuery,
		metrics:   metrics,
	}
	r.BaseReactor = *p2p.NewBaseReactor("StateSync", r, p2p.WithIncomingQueueSize(ReactorIncomingMessageQueueSize), p2p.WithRecvMemoryLimit(recvMemoryLimit))

	return r
}

// recvCapacityFn allows messages up to capacity while a sync is running and
// only small requests otherwise.
func (r *Reactor) recvCapacityFn(capacity int) func(string) int {
	return func(string) int {
		if r.syncing.Load() {
			return capacity
		}
		return maxUnrequestedMsgSize
	}
}

// GetChannels implements p2p.Reactor.
func (r *Reactor) GetChannels() []*p2p.ChannelDescriptor {
	return []*p2p.ChannelDescriptor{
		{
			ID:                  SnapshotChannel,
			Priority:            5,
			SendQueueCapacity:   10,
			RecvMessageCapacity: snapshotMsgSize,
			MessageType:         &ssproto.Message{},
			// Snapshots and chunks only answer our requests while syncing.
			PeerRecvMessageCapacity: r.recvCapacityFn(snapshotMsgSize),
		},
		{
			ID:                      ChunkChannel,
			Priority:                3,
			SendQueueCapacity:       10,
			RecvMessageCapacity:     chunkMsgSize,
			MessageType:             &ssproto.Message{},
			PeerRecvMessageCapacity: r.recvCapacityFn(chunkMsgSize),
		},
	}
}

// OnStart implements p2p.Reactor.
func (r *Reactor) OnStart() error {
	return nil
}

// AddPeer implements p2p.Reactor.
func (r *Reactor) AddPeer(peer p2p.Peer) {
	r.mtx.RLock()
	defer r.mtx.RUnlock()
	if r.syncer != nil {
		r.syncer.AddPeer(peer)
	}
}

// RemovePeer implements p2p.Reactor.
func (r *Reactor) RemovePeer(peer p2p.Peer, _ interface{}) {
	r.mtx.RLock()
	defer r.mtx.RUnlock()
	if r.syncer != nil {
		r.syncer.RemovePeer(peer)
	}
}

// Receive implements p2p.Reactor.
func (r *Reactor) Receive(e p2p.Envelope) {
	if !r.IsRunning() {
		return
	}

	err := validateMsg(e.Message, r.cfg.MaxSnapshotChunks)
	if err != nil {
		if errors.Is(err, ErrExceedsMaxSnapshotChunks) {
			r.mtx.RLock()
			if r.syncer != nil {
				r.syncer.RejectPeer(e.Src)
			}
			r.mtx.RUnlock()
		}
		r.Logger.Error("Invalid message", "peer", e.Src, "msg", e.Message, "err", err)
		r.Switch.StopPeerForError(e.Src, err, r.String())
		return
	}

	switch e.ChannelID {
	case SnapshotChannel:
		switch msg := e.Message.(type) {
		case *ssproto.SnapshotsRequest:
			if sendQueueFull(e.Src, SnapshotChannel) {
				r.Logger.Debug("Skipped snapshots request, send queue is full", "peer", e.Src.ID())
				r.countReplyNotSent(msgTypeSnapshotsResponse, reasonSendQueueFull)
				return
			}
			snapshots, err := r.recentSnapshots(recentSnapshots)
			if err != nil {
				r.Logger.Error("Failed to fetch snapshots", "err", err)
				return
			}
			for _, snapshot := range snapshots {
				r.Logger.Trace("Advertising snapshot", "height", snapshot.Height,
					"format", snapshot.Format, "peer", e.Src.ID())
				// Use a non-blocking send so a slow peer cannot hold up Receive.
				// The peer asks again if the response is dropped.
				if !e.Src.TrySend(p2p.Envelope{
					ChannelID: e.ChannelID,
					Message: &ssproto.SnapshotsResponse{
						Height:   snapshot.Height,
						Format:   snapshot.Format,
						Chunks:   snapshot.Chunks,
						Hash:     snapshot.Hash,
						Metadata: snapshot.Metadata,
					},
				}) {
					r.Logger.Debug("Dropped snapshot response, send queue is full", "peer", e.Src.ID())
					r.countReplyNotSent(msgTypeSnapshotsResponse, reasonTrySendFailed)
				}
			}

		case *ssproto.SnapshotsResponse:
			r.mtx.RLock()
			defer r.mtx.RUnlock()
			if r.syncer == nil {
				r.Logger.Debug("Received unexpected snapshot, no state sync in progress")
				return
			}
			r.Logger.Trace("Received snapshot", "height", msg.Height, "format", msg.Format, "peer", e.Src.ID())
			_, err := r.syncer.AddSnapshot(e.Src, &snapshot{
				Height:   msg.Height,
				Format:   msg.Format,
				Chunks:   msg.Chunks,
				Hash:     msg.Hash,
				Metadata: msg.Metadata,
			})
			// TODO: We may want to consider punishing the peer for certain errors
			if err != nil {
				r.Logger.Error("Failed to add snapshot", "height", msg.Height, "format", msg.Format,
					"peer", e.Src.ID(), "err", err)
				return
			}

		default:
			r.Logger.Error("Received unknown message %T", msg)
		}

	case ChunkChannel:
		switch msg := e.Message.(type) {
		case *ssproto.ChunkRequest:
			r.Logger.Trace("Received chunk request", "height", msg.Height, "format", msg.Format,
				"chunk", msg.Index, "peer", e.Src.ID())
			if sendQueueFull(e.Src, ChunkChannel) {
				r.Logger.Debug("Skipped chunk request, send queue is full", "height", msg.Height,
					"format", msg.Format, "chunk", msg.Index, "peer", e.Src.ID())
				r.countReplyNotSent(msgTypeChunkResponse, reasonSendQueueFull)
				return
			}
			resp, err := r.conn.LoadSnapshotChunk(context.TODO(), &abci.RequestLoadSnapshotChunk{
				Height: msg.Height,
				Format: msg.Format,
				Chunk:  msg.Index,
			})
			if err != nil {
				r.Logger.Error("Failed to load chunk", "height", msg.Height, "format", msg.Format,
					"chunk", msg.Index, "err", err)
				return
			}
			r.Logger.Trace("Sending chunk", "height", msg.Height, "format", msg.Format,
				"chunk", msg.Index, "peer", e.Src.ID())
			// Use a non-blocking send so a slow peer cannot hold up Receive.
			// The peer asks again if the response is dropped.
			if !e.Src.TrySend(p2p.Envelope{
				ChannelID: ChunkChannel,
				Message: &ssproto.ChunkResponse{
					Height:  msg.Height,
					Format:  msg.Format,
					Index:   msg.Index,
					Chunk:   resp.Chunk,
					Missing: resp.Chunk == nil,
				},
			}) {
				r.Logger.Debug("Dropped chunk response, send queue is full", "height", msg.Height,
					"format", msg.Format, "chunk", msg.Index, "peer", e.Src.ID())
				r.countReplyNotSent(msgTypeChunkResponse, reasonTrySendFailed)
			}

		case *ssproto.ChunkResponse:
			r.mtx.RLock()
			defer r.mtx.RUnlock()
			if r.syncer == nil {
				r.Logger.Debug("Received unexpected chunk, no state sync in progress", "peer", e.Src.ID())
				return
			}
			r.Logger.Trace("Received chunk, adding to sync", "height", msg.Height, "format", msg.Format,
				"chunk", msg.Index, "peer", e.Src.ID())
			_, err := r.syncer.AddChunk(&chunk{
				Height: msg.Height,
				Format: msg.Format,
				Index:  msg.Index,
				Chunk:  msg.Chunk,
				Sender: e.Src.ID(),
			})
			if err != nil {
				r.Logger.Error("Failed to add chunk", "height", msg.Height, "format", msg.Format,
					"chunk", msg.Index, "err", err)
				return
			}

		default:
			r.Logger.Error("Received unknown message %T", msg)
		}

	default:
		r.Logger.Error("Received message on invalid channel %x", e.ChannelID)
	}
}

// Label values for the RepliesNotSent metric.
const (
	msgTypeSnapshotsResponse = "snapshots_response"
	msgTypeChunkResponse     = "chunk_response"

	reasonSendQueueFull = "send_queue_full"
	reasonTrySendFailed = "try_send_failed"
)

// countReplyNotSent counts a reply that was not sent to the peer.
func (r *Reactor) countReplyNotSent(messageType, reason string) {
	r.metrics.RepliesNotSent.With("message_type", messageType, "reason", reason).Add(1)
}

// sendQueueFull reports whether the peer's send queue for chID has no room.
// Receive checks it before it asks the app for data, so a peer that does not
// read its replies cannot make the node load data that TrySend then drops.
// The queue size also counts the message that is being sent, so the check can
// report full when one slot is still free.
func sendQueueFull(p p2p.Peer, chID byte) bool {
	for _, ch := range p.Status().Channels {
		if ch.ID == chID {
			return ch.SendQueueSize >= ch.SendQueueCapacity
		}
	}
	return false
}

// recentSnapshots fetches the n most recent snapshots from the app
func (r *Reactor) recentSnapshots(n uint32) ([]*snapshot, error) {
	resp, err := r.conn.ListSnapshots(context.TODO(), &abci.RequestListSnapshots{})
	if err != nil {
		return nil, err
	}
	snapshots := make([]*snapshot, 0, n)
	for _, s := range abci.RecentSnapshots(resp.Snapshots, n) {
		snapshots = append(snapshots, &snapshot{
			Height:   s.Height,
			Format:   s.Format,
			Chunks:   s.Chunks,
			Hash:     s.Hash,
			Metadata: s.Metadata,
		})
	}
	return snapshots, nil
}

// Sync runs a state sync, returning the new state and last commit at the snapshot height.
// The caller must store the state and commit in the state database and block store.
func (r *Reactor) Sync(stateProvider StateProvider, discoveryTime time.Duration) (sm.State, *types.Commit, error) {
	r.mtx.Lock()
	if r.syncer != nil {
		r.mtx.Unlock()
		return sm.State{}, nil, errors.New("a state sync is already in progress")
	}
	r.metrics.Syncing.Set(1)
	r.syncing.Store(true)
	r.syncer = newSyncer(r.cfg, r.Logger, r.conn, r.connQuery, stateProvider, r.tempDir)
	r.syncer.setOnPeerRejected(func(peerID p2p.ID) {
		peer := r.Switch.Peers().Get(peerID)
		if peer != nil {
			r.Switch.StopPeerForError(peer, "chunk sender rejected by ABCI application", r.String())
		}
	})
	r.mtx.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rpcPeers := make([]*rpcSnapshotPeer, 0, len(r.cfg.RPCServers))
	for i, server := range r.cfg.RPCServers {
		rpcPeers = append(rpcPeers, newRPCSnapshotPeer(ctx, i, server, r.syncer, r.cfg))
	}
	hook := func() {
		for _, peer := range rpcPeers {
			peer.discover()
		}
		r.Logger.Trace("Requesting snapshots from known peers")
		// Request snapshots from all currently connected peers

		r.Switch.Broadcast(p2p.Envelope{
			ChannelID: SnapshotChannel,
			Message:   &ssproto.SnapshotsRequest{},
		})
	}

	hook()

	state, commit, err := r.syncer.SyncAny(discoveryTime, hook)

	r.mtx.Lock()
	r.syncer = nil
	r.syncing.Store(false)
	r.metrics.Syncing.Set(0)
	r.mtx.Unlock()
	return state, commit, err
}
