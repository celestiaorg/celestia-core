package p2p

import (
	"context"
	"errors"
	"fmt"

	"github.com/cometbft/cometbft/internal/codec"
	"github.com/cometbft/cometbft/libs/trace"

	"github.com/cometbft/cometbft/libs/service"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p/conn"
	"github.com/cosmos/gogoproto/proto"
)

// ProcessorFunc is the message processor function type.
type ProcessorFunc func(context.Context, <-chan UnmarshalResult)

// Reactor is responsible for handling incoming messages on one or more
// Channel. Switch calls GetChannels when reactor is added to it. When a new
// peer joins our node, InitPeer and AddPeer are called. RemovePeer is called
// when the peer is stopped. Receive is called when a message is received on a
// channel associated with this reactor.
//
// Peer#Send or Peer#TrySend should be used to send the message to a peer.
type Reactor interface {
	service.Service // Start, Stop

	// SetSwitch allows setting a switch.
	SetSwitch(*Switch)

	// GetChannels returns the list of MConnection.ChannelDescriptor. Make sure
	// that each ID is unique across all the reactors added to the switch.
	GetChannels() []*conn.ChannelDescriptor

	// InitPeer is called by the switch before the peer is started. Use it to
	// initialize data for the peer (e.g. peer state).
	//
	// NOTE: The switch won't call AddPeer nor RemovePeer if it fails to start
	// the peer. Do not store any data associated with the peer in the reactor
	// itself unless you don't want to have a state, which is never cleaned up.
	InitPeer(peer Peer) (Peer, error)

	// AddPeer is called by the switch after the peer is added and successfully
	// started. Use it to start goroutines communicating with the peer.
	AddPeer(peer Peer)

	// RemovePeer is called by the switch when the peer is stopped (due to error
	// or other reason).
	RemovePeer(peer Peer, reason interface{})

	// Receive is called by the switch when an envelope is received from any connected
	// peer on any of the channels registered by the reactor
	Receive(Envelope)

	// QueueUnprocessedEnvelope is called by the switch when an unprocessed
	// envelope is received. Unprocessed envelopes are immediately buffered in a
	// queue to avoid blocking. Incoming messages are then passed to a
	// processing function. The default processing function unmarshals the
	// messages in the order the sender sent them and then calls Receive on the
	// reactor. The queue size and the processing function can be changed via
	// passing options to the base reactor.
	QueueUnprocessedEnvelope(e UnprocessedEnvelope)
}

//--------------------------------------

type UnmarshalResult struct {
	Src           IntrospectivePeer
	Msg           proto.Message
	BytesReceived int
	ChannelID     byte
	Err           error

	reservation *RecvMemoryReservation
}

// Release returns the receive memory reserved for this message. A processor
// must call it once it no longer holds Msg; it is idempotent.
func (r UnmarshalResult) Release() { r.reservation.Release() }

type BaseReactor struct {
	service.BaseService // Provides Start, Stop, .Quit
	Switch              *Switch

	incoming     chan UnmarshalResult
	queueingFunc func(UnprocessedEnvelope)
	unmarshalSem chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	chIDs  map[byte]proto.Message
	// chPrechecks maps a channel ID to its optional precheck function that validates the wire
	// proto before unmarshalling
	chPrechecks map[byte]func([]byte) error
	// recvMemory is nil unless WithRecvMemoryLimit is set. A pointer, so
	// copies share it.
	recvMemory       *RecvMemoryLimiter
	recvMemoryFactor int64
	// processor is called with the incoming channel and is responsible for
	// unmarshalling the messages and calling Receive on the reactor. Nil
	// means ProcessorWithReactor.
	processor   ProcessorFunc
	impl        Reactor
	name        string
	traceClient trace.Tracer
}

type ReactorOptions func(*BaseReactor)

// minShrinkFactor is the largest factor at which a reservation keeps wire
// size times the factor instead of shrinking to the decoded size.
const minShrinkFactor = 2

func NewBaseReactor(name string, impl Reactor, opts ...ReactorOptions) *BaseReactor {
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	implChannels := impl.GetChannels()

	chIDs := make(map[byte]proto.Message, len(implChannels))
	chPrechecks := make(map[byte]func([]byte) error, len(implChannels))
	for _, chDesc := range implChannels {
		chIDs[chDesc.ID] = chDesc.MessageType
		if chDesc.RecvMessagePrecheck != nil {
			chPrechecks[chDesc.ID] = chDesc.RecvMessagePrecheck
		}
	}
	base := &BaseReactor{
		ctx:         ctx,
		cancel:      cancel,
		BaseService: *service.NewBaseService(nil, name, impl),
		Switch:      nil, // set by the switch later
		incoming:    make(chan UnmarshalResult, 100),
		chIDs:       chIDs,
		chPrechecks: chPrechecks,
		impl:        impl,
		name:        name,
		traceClient: trace.NoOpTracer(),
	}
	for _, opt := range opts {
		opt(base)
	}
	return base
}

// Start starts the reactor and its processor. The processor starts here, not
// in NewBaseReactor, because reactors embed a copy of the BaseReactor that
// NewBaseReactor returns, and only that copy is configured by the switch.
func (br *BaseReactor) Start() error {
	if err := br.BaseService.Start(); err != nil {
		return err
	}
	processor := br.processor
	if processor == nil {
		processor = ProcessorWithReactor(br.impl, br)
	}
	ctx, incoming := br.ctx, br.incoming
	go func() {
		defer func() {
			if r := recover(); r != nil {
				br.Logger.Error("processor panicked", "err", r)
				if br.IsRunning() {
					if err := br.impl.Stop(); err != nil {
						br.Logger.Error("failed to stop reactor after panic", "err", err)
					}
				}
			}
		}()
		processor(ctx, incoming)
	}()
	return nil
}

// Stop stops the reactor and its processor. The processor is canceled here
// because many reactors override OnStop without calling BaseReactor.OnStop.
func (br *BaseReactor) Stop() error {
	err := br.BaseService.Stop()
	if !errors.Is(err, service.ErrNotStarted) {
		br.cancel()
		if br.recvMemory != nil {
			br.recvMemory.Close()
		}
	}
	return err
}

// WithProcessor sets the processor function for the reactor. The processor
// function is called with the incoming channel and is responsible for
// calling Receive on the reactor.
func WithProcessor(processor ProcessorFunc) ReactorOptions {
	return func(br *BaseReactor) {
		br.processor = processor
	}
}

// WithTraceClient sets the tracing client using options
func WithTraceClient(traceClient trace.Tracer) ReactorOptions {
	return func(br *BaseReactor) {
		br.traceClient = traceClient
	}
}

// SetTraceClient sets the tracing client.
func (br *BaseReactor) SetTraceClient(traceClient trace.Tracer) {
	br.traceClient = traceClient
}

// WithQueueingFunc sets the queuing function to use when receiving a message.
func WithQueueingFunc(queuingFunc func(UnprocessedEnvelope)) ReactorOptions {
	return func(br *BaseReactor) {
		br.queueingFunc = queuingFunc
	}
}

// WithIncomingQueueSize sets the size of the incoming message queue for a
// reactor.
func WithIncomingQueueSize(size int) ReactorOptions {
	return func(br *BaseReactor) {
		br.incoming = make(chan UnmarshalResult, size)
	}
}

// RecvMemoryLimit bounds the estimated decoded bytes of received messages a
// reactor holds.
type RecvMemoryLimit struct {
	// PerPeer and Total are the most one peer and all peers may hold.
	PerPeer, Total int64
	// Factor multiplies the wire size to give the initial reservation. Values
	// below 1 mean 1.
	Factor int64
}

// WithRecvMemoryLimit applies limit to the reactor. Each message reserves its
// wire size times limit.Factor before it is prechecked or decoded, and keeps
// the reservation until Receive returns. On the blocking path the peer waits
// for memory; on the non-blocking paths the message is dropped undecoded.
//
// Receive must not retain decoded data beyond the reservation unless the
// retaining component bounds it separately.
func WithRecvMemoryLimit(limit RecvMemoryLimit) ReactorOptions {
	return func(br *BaseReactor) {
		br.recvMemory = NewRecvMemoryLimiter(limit.PerPeer, limit.Total)
		br.recvMemoryFactor = max(limit.Factor, 1)
	}
}

// WithUnmarshalConcurrency limits concurrent prechecks, decoding and delivery
// on the blocking queue path, so peer receive loops cannot decode past a full queue.
func WithUnmarshalConcurrency(limit int) ReactorOptions {
	return func(br *BaseReactor) {
		if limit <= 0 {
			panic("unmarshal concurrency must be positive")
		}
		br.unmarshalSem = make(chan struct{}, limit)
	}
}

// QueueUnprocessedEnvelope is called by the switch when an unprocessed
// envelope is received. It uses the queueing function set via
// WithQueueingFunc, if any, and otherwise blocks until the envelope fits in
// the incoming queue. The size of the queue can be changed by passing options
// to the base reactor.
func (br *BaseReactor) QueueUnprocessedEnvelope(e UnprocessedEnvelope) {
	if br.queueingFunc != nil {
		br.queueingFunc(e)
		return
	}
	br.queueUnprocessedEnvelopeBlocking(e)
}

// queueUnprocessedEnvelopeBlocking queues an unprocessed envelope, blocking
// while the incoming queue is full.
func (br *BaseReactor) queueUnprocessedEnvelopeBlocking(e UnprocessedEnvelope) {
	if br.ctx.Err() != nil {
		return
	}
	reservation, ok := br.reserve(e, true)
	if !ok {
		return
	}
	queued := false
	defer releaseUnlessQueued(reservation, &queued)
	if br.unmarshalSem != nil {
		select {
		case <-br.ctx.Done():
			return
		case br.unmarshalSem <- struct{}{}:
			defer func() { <-br.unmarshalSem }()
		}
	}
	if len(br.incoming) == cap(br.incoming) {
		schema.WriteQueueLimit(br.traceClient, e.ChannelID, br.name, true)
	}
	res := br.unmarshalEnvelope(e, reservation)
	select {
	case <-br.ctx.Done():
	case br.incoming <- res:
		queued = true
		br.drainIfStopped()
	}
}

// drainIfStopped releases what is left in the incoming queue if the reactor
// stopped while a message was being queued: the processor may have drained
// the queue and exited before the message reached it.
func (br *BaseReactor) drainIfStopped() {
	if br.recvMemory == nil {
		return
	}
	select {
	case <-br.ctx.Done():
		drainIncoming(br.incoming)
	default:
	}
}

// releaseUnlessQueued releases a reservation that did not reach the
// processor, including when decoding panics.
func releaseUnlessQueued(r *RecvMemoryReservation, queued *bool) {
	if !*queued {
		r.Release()
	}
}

// reserve takes receive memory for e, waiting for it when wait is set. It
// reports false when the envelope must be dropped.
func (br *BaseReactor) reserve(e UnprocessedEnvelope, wait bool) (*RecvMemoryReservation, bool) {
	if br.recvMemory == nil {
		return nil, true
	}
	n := int64(len(e.Message)) * br.recvMemoryFactor
	if !wait {
		r, ok := br.recvMemory.TryAcquire(e.Src.ID(), n)
		if !ok {
			br.recvMemory.dropped()
			schema.WriteQueueLimit(br.traceClient, e.ChannelID, br.name, true)
		}
		return r, ok
	}
	r, err := br.recvMemory.Acquire(br.ctx, e.Src.Quit(), e.Src.ID(), n)
	return r, err == nil
}

// TryQueueUnprocessedEnvelope an alternative to QueueUnprocessedEnvelope that attempts to queue an unprocessed envelope.
// If the queue is full, it drops the envelope.
func (br *BaseReactor) TryQueueUnprocessedEnvelope(e UnprocessedEnvelope) {
	if br.ctx.Err() != nil {
		return
	}
	if len(br.incoming) == cap(br.incoming) {
		// Drop before decoding: the queue has no room for the result.
		schema.WriteQueueLimit(br.traceClient, e.ChannelID, br.name, true)
		return
	}
	reservation, ok := br.reserve(e, false)
	if !ok {
		return
	}
	queued := false
	defer releaseUnlessQueued(reservation, &queued)
	res := br.unmarshalEnvelope(e, reservation)
	select {
	case <-br.ctx.Done():
	case br.incoming <- res:
		queued = true
		br.drainIfStopped()
	default:
	}
}

// TryQueueEnvelope queues an envelope without blocking and reports whether
// it was queued. An envelope is dropped if the queue is full, or if it fails
// to decode, in which case the error is returned.
func (br *BaseReactor) TryQueueEnvelope(e UnprocessedEnvelope) (bool, error) {
	if br.ctx.Err() != nil {
		return false, nil
	}
	if len(br.incoming) == cap(br.incoming) {
		schema.WriteQueueLimit(br.traceClient, e.ChannelID, br.name, true)
		return false, nil
	}
	reservation, ok := br.reserve(e, false)
	if !ok {
		return false, nil
	}
	queued := false
	defer releaseUnlessQueued(reservation, &queued)
	decoded := br.unmarshalEnvelope(e, reservation)
	if decoded.Err != nil {
		return false, decoded.Err
	}
	select {
	case <-br.ctx.Done():
		return false, nil
	case br.incoming <- decoded:
		queued = true
		br.drainIfStopped()
		return true, nil
	default:
		return false, nil
	}
}

// unmarshalEnvelope decodes e. A failed result carries no message and its
// reservation is already released.
func (br *BaseReactor) unmarshalEnvelope(e UnprocessedEnvelope, reservation *RecvMemoryReservation) UnmarshalResult {
	var (
		mt  = br.chIDs[e.ChannelID]
		res = UnmarshalResult{
			Src:           e.Src,
			BytesReceived: len(e.Message),
			ChannelID:     e.ChannelID,
		}
	)
	if mt == nil {
		reservation.Release()
		res.Err = fmt.Errorf("no message type registered for channel %d", e.ChannelID)
		return res
	}

	// Run the channel's raw-bytes precheck (if configured) before unmarshalling, so a
	// bad message can be rejected before unmarshalling
	if precheck := br.chPrechecks[e.ChannelID]; precheck != nil {
		if err := precheck(e.Message); err != nil {
			reservation.Release()
			res.Err = err
			return res
		}
	}

	msg := proto.Clone(mt)
	if err := proto.Unmarshal(e.Message, msg); err != nil {
		reservation.Release()
		res.Err = err
		return res
	}
	if reservation != nil && br.recvMemoryFactor > minShrinkFactor {
		// Hold only the estimated decoded size.
		reservation.Shrink(codec.DecodedSize(msg, reservation.Size()))
	}
	res.Msg = msg
	res.reservation = reservation
	return res
}

func (br *BaseReactor) OnStop() {
	br.cancel()
}

// ProcessorWithReactor unmarshalls the message and calls Receive on the reactor.
// This preserves the sender's original order for all messages and supports panic recovery with peer disconnection.
func ProcessorWithReactor(impl Reactor, baseReactor *BaseReactor) ProcessorFunc {
	return func(ctx context.Context, incoming <-chan UnmarshalResult) {
		for {
			select {
			case <-ctx.Done():
				drainIncoming(incoming)
				return
			case res, ok := <-incoming:
				if !ok {
					// this means the channel was closed.
					return
				}
				// select picks randomly when the reactor stopped while a
				// message was waiting; do not deliver after Stop.
				if ctx.Err() != nil {
					res.Release()
					drainIncoming(incoming)
					return
				}
				// Process message with panic recovery for individual peer
				process := func(res UnmarshalResult) error {
					defer func() {
						// Receive may have taken the reservation.
						if r := res.reservation; r == nil || !r.taken {
							res.Release()
						}
					}()
					defer baseReactor.ProtectPanic(res.Src)
					if res.Err != nil {
						return res.Err
					}
					var (
						err              error
						msg              = res.Msg
						logBytesReceived = float64(res.BytesReceived)
					)
					if w, ok := msg.(Unwrapper); ok {
						msg, err = w.Unwrap()
						if err != nil {
							return err
						}
					}

					labels := []string{ //nolint:prealloc // hot path; left unchanged in the lint upgrade.
						"peer_id", string(res.Src.ID()),
						"chID", fmt.Sprintf("%#x", res.ChannelID),
					}

					res.Src.Metrics().PeerReceiveBytesTotal.With(labels...).Add(logBytesReceived)
					res.Src.Metrics().MessageReceiveBytesTotal.With(append(labels, "message_type", res.Src.ValueToMetricLabel(msg))...).Add(logBytesReceived)
					schema.WriteReceivedBytes(res.Src.TraceClient(), string(res.Src.ID()), res.ChannelID, res.BytesReceived)
					impl.Receive(Envelope{
						ChannelID:   res.ChannelID,
						Src:         res.Src,
						Message:     msg,
						reservation: res.reservation,
					})

					return nil
				}

				err := process(res)
				if err != nil {
					disconnectPeer(baseReactor, res.Src, fmt.Sprintf("error in reactor processing: %v", err), impl.String())
				}
			}
		}
	}
}

// drainIncoming releases the memory reserved for messages left in the queue
// when the reactor stops.
func drainIncoming(incoming <-chan UnmarshalResult) {
	for {
		select {
		case res, ok := <-incoming:
			if !ok {
				return
			}
			res.Release()
		default:
			return
		}
	}
}

// ProtectPanic provides panic recovery for reactor operations involving a specific peer.
// If a panic occurs, it will disconnect the peer with an appropriate error message.
// Usage: defer baseReactor.ProtectPanic(peer)
func (br *BaseReactor) ProtectPanic(peer Peer) {
	if r := recover(); r != nil {
		disconnectPeer(br, peer, fmt.Sprintf("panic in reactor: %v", r), br.String())
	}
}

func disconnectPeer(baseReactor *BaseReactor, peer Peer, reason, reactor string) {
	// the switch is added for all reactors so should be here. the worst case if not is
	// that the peer doesn't get disconnected.
	if baseReactor != nil && baseReactor.Switch != nil {
		baseReactor.Switch.StopPeerForError(peer, reason, reactor)
	}
}

func (br *BaseReactor) SetSwitch(sw *Switch) {
	br.Switch = sw
	if br.recvMemory != nil && sw != nil && sw.metrics != nil {
		br.recvMemory.observe(sw.metrics, br.name)
	}
}

func (*BaseReactor) GetChannels() []*conn.ChannelDescriptor { return nil }
func (*BaseReactor) AddPeer(Peer)                           {}
func (*BaseReactor) RemovePeer(Peer, interface{})           {}
func (*BaseReactor) Receive(Envelope)                       {}
func (*BaseReactor) InitPeer(peer Peer) (Peer, error)       { return peer, nil }
