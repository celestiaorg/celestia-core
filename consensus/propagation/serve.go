package propagation

import (
	"github.com/cometbft/cometbft/p2p"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
)

// serveResult is what partServer.send did with one part.
type serveResult int

const (
	served  serveResult = iota // queued to the peer
	refused                    // not sent; the next part may be
	stopped                    // not sent; send no more parts of this want
)

// partServer sends the parts of one block, for one want, to one peer. Every part
// sent in answer to a want goes through it, so the peer's served parts count each
// copy. Proposer pushes do not, so a pushed part reaches a peer at most
// 1 + MaxServesPerPart times. Hold the peer's serveMtx from newPartServer through
// the last send.
type partServer struct {
	p         *PeerState
	height    int64
	round     int32
	stored    bool // served from the block store, kept by height only
	blockHash []byte
	size      int
	// capped applies MaxServesPerPart; budget, if set, is charged for every send.
	capped bool
	budget *tokenBucket
	// resend allows a part sent before to be sent again: the peer's data queue
	// was empty when the want arrived, so the earlier copy had left it.
	resend bool
}

func newPartServer(p *PeerState, height int64, round int32, blockHash []byte, size int) *partServer {
	return &partServer{
		p:         p,
		height:    height,
		round:     round,
		blockHash: blockHash,
		size:      size,
		capped:    true,
		resend:    sendQueueEmpty(p.peer),
	}
}

// sendQueueEmpty reports whether the peer's data queue is empty; it also holds haves
// and compact blocks, which delay a re-send by one drain. Nothing is dropped after
// enqueue, so a queued copy will arrive. Peers that cannot tell count as empty.
func sendQueueEmpty(peer p2p.Peer) bool {
	q, ok := peer.(p2p.SendQueueSizer)
	return !ok || q.SendQueueSize(DataChannel) == 0
}

// send queues the part that build returns, unless the peer was already sent it
// and may not get it again. build is called only for a part that will be sent.
func (s *partServer) send(index int, build func() *propproto.RecoveryPart) serveResult {
	if !s.p.admitServe(s, index) {
		return refused
	}
	if s.budget != nil && !s.budget.allow() {
		s.p.unserve(s, index)
		return stopped
	}
	msg := build()
	if msg == nil || !s.p.peer.TrySend(p2p.Envelope{ChannelID: DataChannel, Message: msg}) {
		s.p.unserve(s, index)
		s.p.logger.Debug("failed to send part", "peer", s.p.peer.ID(), "height", s.height, "part", index)
		return stopped
	}
	return served
}
