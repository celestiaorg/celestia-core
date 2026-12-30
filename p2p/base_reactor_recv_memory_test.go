package p2p

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/p2p/conn"
	p2pproto "github.com/cometbft/cometbft/proto/tendermint/p2p"
)

const recvMemoryChannel = 0x78

type recvMemoryReactor struct {
	BaseReactor
	unblock   chan struct{}
	received  chan struct{}
	prechecks atomic.Int32
	// onPrecheck, if set, runs while a message is being decoded.
	onPrecheck func()
}

func newRecvMemoryReactor(t *testing.T, perPeer, total int64, opts ...ReactorOptions) *recvMemoryReactor {
	r := &recvMemoryReactor{unblock: make(chan struct{}), received: make(chan struct{}, 100)}
	opts = append([]ReactorOptions{WithIncomingQueueSize(10), WithRecvMemoryLimit(RecvMemoryLimit{PerPeer: perPeer, Total: total, Factor: 2})}, opts...)
	r.BaseReactor = *NewBaseReactor("RecvMemory", r, opts...)
	startReactor(t, r)
	return r
}

// startReactor starts r, whose processor only runs once started, and stops
// it when the test ends.
func startReactor(t *testing.T, r Reactor) {
	t.Helper()
	require.NoError(t, r.Start())
	t.Cleanup(func() { _ = r.Stop() })
}

func (r *recvMemoryReactor) GetChannels() []*conn.ChannelDescriptor {
	return []*conn.ChannelDescriptor{{
		ID:                  recvMemoryChannel,
		Priority:            1,
		RecvMessageCapacity: 1 << 20,
		MessageType:         &p2pproto.PexAddrs{},
		RecvMessagePrecheck: func(b []byte) error {
			r.prechecks.Add(1)
			if r.onPrecheck != nil {
				r.onPrecheck()
			}
			if len(b) > 0 && b[len(b)-1] == 'R' {
				return errors.New("rejected")
			}
			return nil
		},
	}}
}

func (r *recvMemoryReactor) Receive(Envelope) {
	r.received <- struct{}{}
	<-r.unblock
}

func (r *recvMemoryReactor) OnStop() {}

// addrs returns an encoded PexAddrs of exactly size bytes ending in last.
func addrs(t *testing.T, size int, last byte) []byte {
	t.Helper()
	id := make([]byte, size-4)
	for i := range id {
		id[i] = 'a'
	}
	id[len(id)-1] = last
	b, err := (&p2pproto.PexAddrs{Addrs: []p2pproto.NetAddress{{ID: string(id)}}}).Marshal()
	require.NoError(t, err)
	require.Len(t, b, size)
	return b
}

func newRecvMemoryPeer() testPeer { return testPeer{CreateRandomPeer(false)} }

func queueAsync(r *recvMemoryReactor, p testPeer, msg []byte) chan struct{} {
	done := make(chan struct{})
	go func() {
		r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: msg, ChannelID: recvMemoryChannel})
		close(done)
	}()
	return done
}

func requireDone(t *testing.T, ch chan struct{}, want bool) {
	t.Helper()
	select {
	case <-ch:
		require.True(t, want, "returned, expected to block")
	case <-time.After(100 * time.Millisecond):
		require.False(t, want, "blocked, expected to return")
	}
}

func TestBaseReactorRecvMemoryBlocksOnlyTheSamePeer(t *testing.T) {
	// 100 wire bytes at factor 2 reserve 200; the share fits one message.
	r := newRecvMemoryReactor(t, 300, 10_000)
	a, b := newRecvMemoryPeer(), newRecvMemoryPeer()
	msg := addrs(t, 100, 'x')

	requireDone(t, queueAsync(r, a, msg), true)
	<-r.received // processor holds a's first message in Receive
	second := queueAsync(r, a, msg)
	requireDone(t, second, false)
	requireDone(t, queueAsync(r, b, msg), true)
	require.Equal(t, int64(400), r.recvMemory.Used())

	close(r.unblock)
	requireDone(t, second, true)
	require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 }, time.Second, 5*time.Millisecond)
}

func TestBaseReactorRecvMemoryReleasesOnPrecheckAndDecodeErrors(t *testing.T) {
	r := newRecvMemoryReactor(t, 1000, 1000)
	close(r.unblock)
	p := newRecvMemoryPeer()
	r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: addrs(t, 100, 'R'), ChannelID: recvMemoryChannel})
	r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: []byte{0x0a, 0x05, 'x'}, ChannelID: recvMemoryChannel})
	require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 && len(r.incoming) == 0 }, time.Second, 5*time.Millisecond)
}

func TestBaseReactorRecvMemoryTryQueueDropsBeforeDecoding(t *testing.T) {
	r := &recvMemoryReactor{unblock: make(chan struct{}), received: make(chan struct{}, 100)}
	r.BaseReactor = *NewBaseReactor("RecvMemory", r, WithIncomingQueueSize(10), WithRecvMemoryLimit(RecvMemoryLimit{PerPeer: 300, Total: 300, Factor: 2}),
		WithQueueingFunc(func(e UnprocessedEnvelope) { r.TryQueueUnprocessedEnvelope(e) }))
	startReactor(t, r)
	p := newRecvMemoryPeer()
	msg := addrs(t, 100, 'x')

	r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: msg, ChannelID: recvMemoryChannel})
	<-r.received
	require.Equal(t, int32(1), r.prechecks.Load())
	r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: msg, ChannelID: recvMemoryChannel})
	require.Equal(t, int32(1), r.prechecks.Load(), "dropped message must not be prechecked or decoded")
	require.Equal(t, int64(200), r.recvMemory.Used())
	close(r.unblock)
	require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 }, time.Second, 5*time.Millisecond)
}

func TestBaseReactorRecvMemoryStopReleasesEverything(t *testing.T) {
	r := newRecvMemoryReactor(t, 10_000, 10_000)
	p := newRecvMemoryPeer()
	msg := addrs(t, 100, 'x')
	for i := 0; i < 5; i++ {
		requireDone(t, queueAsync(r, p, msg), true)
	}
	<-r.received
	waiting := queueAsync(r, newRecvMemoryPeer(), addrs(t, 100, 'x'))
	require.NoError(t, r.Stop())
	requireDone(t, waiting, true)
	close(r.unblock)
	require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 }, time.Second, 5*time.Millisecond)
}

func TestBaseReactorRecvMemoryReleasesMessagesQueuedAfterStop(t *testing.T) {
	for name, queue := range map[string]func(*recvMemoryReactor, UnprocessedEnvelope){
		"blocking": func(r *recvMemoryReactor, e UnprocessedEnvelope) { r.QueueUnprocessedEnvelope(e) },
		"try":      func(r *recvMemoryReactor, e UnprocessedEnvelope) { r.TryQueueUnprocessedEnvelope(e) },
		"try envelope": func(r *recvMemoryReactor, e UnprocessedEnvelope) {
			_, err := r.TryQueueEnvelope(e)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Once stopped, the final select may either queue the message
			// or give up, so repeat to cover the queued case.
			for i := 0; i < 50; i++ {
				r := newRecvMemoryReactor(t, 10_000, 10_000)
				r.onPrecheck = func() {
					require.NoError(t, r.Stop())
					// Let the processor drain the queue and exit first.
					time.Sleep(time.Millisecond)
				}
				queue(r, UnprocessedEnvelope{Src: newRecvMemoryPeer(), Message: addrs(t, 100, 'x'), ChannelID: recvMemoryChannel})
				require.Zero(t, r.recvMemory.Used())
				require.Empty(t, r.incoming)
			}
		})
	}
}

// quitPeer is a test peer whose Quit channel the test closes.
type quitPeer struct {
	testPeer
	quit chan struct{}
}

func (p quitPeer) Quit() <-chan struct{} { return p.quit }

func TestBaseReactorRecvMemoryPeerStopEndsWait(t *testing.T) {
	r := newRecvMemoryReactor(t, 300, 10_000)
	p := quitPeer{testPeer: newRecvMemoryPeer(), quit: make(chan struct{})}
	msg := addrs(t, 100, 'x')
	queue := func() chan struct{} {
		done := make(chan struct{})
		go func() {
			r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: msg, ChannelID: recvMemoryChannel})
			close(done)
		}()
		return done
	}
	requireDone(t, queue(), true)
	<-r.received
	waiting := queue()
	requireDone(t, waiting, false)
	close(p.quit)
	requireDone(t, waiting, true)
	close(r.unblock)
	require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 }, time.Second, 5*time.Millisecond)
}

// takingReactor keeps every message's reservation after Receive returns, as
// a reactor that queues decoded messages for another goroutine does.
type takingReactor struct {
	recvMemoryReactor
	taken       chan *RecvMemoryReservation
	secondTaken atomic.Bool
}

func (r *takingReactor) Receive(e Envelope) {
	first := e.TakeReservation()
	r.secondTaken.Store(e.TakeReservation() != nil)
	r.taken <- first
}

func TestBaseReactorRecvMemoryTransferredReservation(t *testing.T) {
	r := &takingReactor{taken: make(chan *RecvMemoryReservation, 10)}
	r.BaseReactor = *NewBaseReactor("taking", r, WithIncomingQueueSize(10), WithRecvMemoryLimit(RecvMemoryLimit{PerPeer: 10_000, Total: 10_000, Factor: 2}))
	startReactor(t, r)
	p := newRecvMemoryPeer()
	r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: p, Message: addrs(t, 100, 'x'), ChannelID: recvMemoryChannel})
	res := <-r.taken
	require.NotNil(t, res)
	require.False(t, r.secondTaken.Load(), "a reservation can be taken once")
	time.Sleep(50 * time.Millisecond)
	require.Positive(t, r.recvMemory.Used(), "a taken reservation outlives Receive")
	res.Release()
	require.Zero(t, r.recvMemory.Used())
}

// A panic while prechecking or decoding is recovered further up the
// connection; the reservation must not leak with it.
func TestBaseReactorRecvMemoryReleasesOnDecodePanic(t *testing.T) {
	r := &recvMemoryReactor{unblock: make(chan struct{}), received: make(chan struct{}, 100)}
	r.BaseReactor = *NewBaseReactor("RecvMemory", r, WithIncomingQueueSize(10), WithRecvMemoryLimit(RecvMemoryLimit{PerPeer: 1000, Total: 1000, Factor: 2}))
	r.chPrechecks[recvMemoryChannel] = func([]byte) error { panic("precheck") }
	startReactor(t, r)
	p := newRecvMemoryPeer()
	msg := addrs(t, 100, 'x')

	for _, queue := range []func(UnprocessedEnvelope){
		r.QueueUnprocessedEnvelope,
		r.TryQueueUnprocessedEnvelope,
		func(e UnprocessedEnvelope) { _, _ = r.TryQueueEnvelope(e) },
	} {
		require.Panics(t, func() { queue(UnprocessedEnvelope{Src: p, Message: msg, ChannelID: recvMemoryChannel}) })
		require.Zero(t, r.recvMemory.Used())
	}
}

// Reservations above minShrinkFactor shrink to the decoded size; at or
// below it they keep wire size times the factor.
func TestBaseReactorRecvMemoryShrinksOnlyHighFactors(t *testing.T) {
	for _, tc := range []struct {
		factor int64
		shrunk bool
	}{{minShrinkFactor, false}, {8, true}} {
		r := newRecvMemoryReactor(t, 1<<20, 1<<20)
		r.recvMemoryFactor = tc.factor
		msg, err := (&p2pproto.PexAddrs{Addrs: []p2pproto.NetAddress{{ID: strings.Repeat("a", 1000)}}}).Marshal()
		require.NoError(t, err)
		wire := int64(len(msg))
		r.QueueUnprocessedEnvelope(UnprocessedEnvelope{Src: newRecvMemoryPeer(), Message: msg, ChannelID: recvMemoryChannel})
		<-r.received
		if tc.shrunk {
			require.Less(t, r.recvMemory.Used(), 2*wire)
		} else {
			require.Equal(t, wire*tc.factor, r.recvMemory.Used())
		}
		close(r.unblock)
		require.Eventually(t, func() bool { return r.recvMemory.Used() == 0 }, time.Second, 5*time.Millisecond)
	}
}
