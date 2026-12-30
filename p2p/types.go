package p2p

import (
	"github.com/cosmos/gogoproto/proto"

	"github.com/cometbft/cometbft/p2p/conn"
	tmp2p "github.com/cometbft/cometbft/proto/tendermint/p2p"
)

type ChannelDescriptor = conn.ChannelDescriptor
type ConnectionStatus = conn.ConnectionStatus

type UnprocessedEnvelope struct {
	Src       IntrospectivePeer
	Message   []byte
	ChannelID byte
}

// Envelope contains a message with sender routing info.
type Envelope struct {
	Src       Peer          // sender (empty if outbound)
	Message   proto.Message // message payload
	ChannelID byte
	// Lazy messages sent with Peer.Send never trigger a low-latency flush; they
	// leave with the next one or with the flush throttle. Local only, not on the wire.
	Lazy bool

	reservation *RecvMemoryReservation
}

// TakeReservation hands the inbound message's receive memory reservation to
// the caller, which must Release it once it no longer holds data decoded from
// the message. Without this, the reservation is released when Receive
// returns, so a reactor that queues the message must take it. It must be
// called from Receive and returns nil when the reactor has no receive memory
// limit.
func (e Envelope) TakeReservation() *RecvMemoryReservation {
	r := e.reservation
	if r == nil || r.taken {
		return nil
	}
	r.taken = true
	return r
}

// Unwrapper is a Protobuf message that can contain a variety of inner messages
// (e.g. via oneof fields). If a Channel's message type implements Unwrapper, the
// p2p layer will automatically unwrap inbound messages so that reactors do not have to do this themselves.
type Unwrapper interface {
	proto.Message

	// Unwrap will unwrap the inner message contained in this message.
	Unwrap() (proto.Message, error)
}

// Wrapper is a companion type to Unwrapper. It is a Protobuf message that can contain a variety of inner messages. The p2p layer will automatically wrap outbound messages so that the reactors do not have to do it themselves.
type Wrapper interface {
	proto.Message

	// Wrap will take the underlying message and wrap it in its wrapper type.
	Wrap() proto.Message
}

var (
	_ Wrapper = &tmp2p.PexRequest{}
	_ Wrapper = &tmp2p.PexAddrs{}
)
