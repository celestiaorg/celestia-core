// Package replies defers reactor replies when a peer's send queue fills.
package replies

import (
	"sync"
	"time"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cosmos/gogoproto/proto"
)

// Queue preserves request order per peer. Only the reactor's Receive loop
// submits keys. A single worker retries one key per peer per round, so the
// number of payloads being rebuilt concurrently is independent of peer count.
type Queue[K comparable] struct {
	channel  byte
	limit    int
	lifetime time.Duration
	send     func(p2p.Peer, K) int

	mu      sync.Mutex
	pending map[p2p.ID][]*request[K]
	quit    chan struct{}
	worker  sync.WaitGroup
}

type request[K comparable] struct {
	peer    p2p.Peer
	key     K
	expires time.Time
	needed  int
}

// New bounds each peer's backlog by its request window and timeout. The
// callback reloads the payload and returns the wire bytes needed to retry,
// or zero if the reply was sent or is no longer available.
func New[K comparable](channel byte, limit int, lifetime time.Duration, send func(p2p.Peer, K) int) *Queue[K] {
	return &Queue[K]{
		channel: channel, limit: limit, lifetime: lifetime, send: send,
		pending: make(map[p2p.ID][]*request[K]), quit: make(chan struct{}),
	}
}

// TrySend returns the required wire size only if the reply could not be queued.
func TrySend(peer p2p.Peer, channel byte, msg p2p.Wrapper) int {
	if peer.TrySend(p2p.Envelope{ChannelID: channel, Message: msg}) {
		return 0
	}
	return proto.Size(msg.Wrap())
}

// Submit sends immediately unless earlier replies are waiting for room.
// Coalesce repeated requests while pending. Drop excess requests from a
// peer that goes beyond the protocol's concurrent request window.
func (q *Queue[K]) Submit(peer p2p.Peer, key K) {
	id := peer.ID()
	q.mu.Lock()
	if q.pending == nil {
		q.mu.Unlock()
		return
	}
	waiting := len(q.pending[id]) != 0
	q.mu.Unlock()
	needed := 0
	if !waiting {
		needed = q.send(peer, key)
		if needed == 0 {
			return
		}
		// A missing channel is permanent for this connection.
		if info, ok := peer.NodeInfo().(p2p.DefaultNodeInfo); ok && !info.HasChannel(q.channel) {
			return
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil || !peer.IsRunning() || len(q.pending[id]) >= q.limit {
		return
	}
	for _, req := range q.pending[id] {
		if req.key == key {
			return
		}
	}
	q.pending[id] = append(q.pending[id], &request[K]{
		peer: peer, key: key, expires: time.Now().Add(q.lifetime), needed: needed,
	})
}

// RemovePeer discards this connection's outstanding replies.
func (q *Queue[K]) RemovePeer(id p2p.ID) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.pending, id)
}

// Start starts the reactor's retry worker.
func (q *Queue[K]) Start() {
	q.worker.Go(func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-q.quit:
				return
			case <-ticker.C:
				q.retry()
			}
		}
	})
}

// Stop joins the worker before the reactor releases its stores.
func (q *Queue[K]) Stop() {
	close(q.quit)
	q.worker.Wait()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = nil
}

func (q *Queue[K]) retry() {
	q.mu.Lock()
	heads := make([]*request[K], 0, len(q.pending))
	for _, requests := range q.pending {
		heads = append(heads, requests[0])
	}
	q.mu.Unlock()

	for _, req := range heads {
		select {
		case <-q.quit:
			return
		default:
		}
		if req.peer.IsRunning() && time.Now().Before(req.expires) {
			if !hasRoom(req.peer, q.channel, req.needed) {
				continue
			}
			req.needed = q.send(req.peer, req.key)
			if req.needed > 0 {
				continue
			}
		}

		q.pop(req)
	}
}

func (q *Queue[K]) pop(req *request[K]) {
	id := req.peer.ID()
	q.mu.Lock()
	defer q.mu.Unlock()
	// The original peer may have disconnected during the send.
	requests := q.pending[id]
	if len(requests) == 0 || requests[0] != req {
		return
	}
	if len(requests) == 1 {
		delete(q.pending, id)
	} else {
		requests[0] = nil
		q.pending[id] = requests[1:]
	}
}

// Match the transport's empty-queue exception for oversized messages.
// TrySend remains authoritative if another sender races this snapshot.
func hasRoom(peer p2p.Peer, channel byte, needed int) bool {
	for _, ch := range peer.Status().Channels {
		if ch.ID == channel {
			return ch.SendQueueSize < ch.SendQueueCapacity &&
				(ch.SendQueueBytes == 0 || ch.SendQueueCapacityBytes == 0 ||
					ch.SendQueueBytes+int64(max(needed, 1)) <= int64(ch.SendQueueCapacityBytes))
		}
	}
	return false
}
