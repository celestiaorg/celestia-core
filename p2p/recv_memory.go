package p2p

import (
	"context"
	"errors"
	"sync"

	"github.com/go-kit/kit/metrics"
)

var (
	// ErrRecvMemoryLimiterClosed is returned by Acquire once the limiter is
	// closed.
	ErrRecvMemoryLimiterClosed = errors.New("receive memory limiter closed")
	// ErrRecvMemoryWaitStopped is returned by Acquire when its stop channel closes.
	ErrRecvMemoryWaitStopped = errors.New("receive memory wait stopped")
)

// RecvMemoryLimiter bounds the bytes of received messages a reactor holds at
// once: each peer may hold at most its share, and all peers together at most
// the total. Reservations are estimates of decoded size, not measured heap,
// and it limits memory held, not receive rate.
//
// A peer holding nothing may always reserve one message, even one larger
// than its share; likewise an empty limiter admits one message larger than
// the total. Otherwise a single maximum-size message could never be
// admitted.
//
// Waiters blocked on the total are served in arrival order, so a large
// message cannot be starved by a stream of small ones. A waiter blocked only
// by its own share never delays other peers.
type RecvMemoryLimiter struct {
	perPeer, total int64

	mtx      sync.Mutex
	used     int64
	peak     int64
	peerPeak int64
	peers    map[ID]int64
	waiters  []*recvMemoryWaiter
	closed   bool

	// metrics is nil until the reactor joins a switch.
	metrics *recvMemoryMetrics
	// onChange is a test hook; nil in production.
	onChange func(used int64)
}

// recvMemoryMetrics holds the limiter's metrics with the reactor label
// applied, so that the hot path does no label lookups.
type recvMemoryMetrics struct {
	used, peak, peerPeak metrics.Gauge
	waits, drops         metrics.Counter
}

type recvMemoryWaiter struct {
	peer  ID
	n     int64
	res   *RecvMemoryReservation
	ready chan struct{}
}

// RecvMemoryReservation is a held part of a RecvMemoryLimiter.
type RecvMemoryReservation struct {
	limiter *RecvMemoryLimiter
	peer    ID
	n       int64
	done    bool
	// taken is set when Receive takes the reservation from its envelope.
	// Only the reactor's processor goroutine touches it.
	taken bool
}

// NewRecvMemoryLimiter returns a limiter with the given per-peer share and
// total.
func NewRecvMemoryLimiter(perPeer, total int64) *RecvMemoryLimiter {
	return &RecvMemoryLimiter{perPeer: perPeer, total: total, peers: make(map[ID]int64)}
}

func (l *RecvMemoryLimiter) fitsPeer(peer ID, n int64) bool {
	held := l.peers[peer]
	return held == 0 || n <= l.perPeer-held
}

func (l *RecvMemoryLimiter) fitsTotal(n int64) bool {
	return l.used == 0 || n <= l.total-l.used
}

// waitingOnTotal reports whether an earlier waiter is blocked by the total,
// in which case a newcomer must queue behind it.
func (l *RecvMemoryLimiter) waitingOnTotal() bool {
	for _, w := range l.waiters {
		if l.fitsPeer(w.peer, w.n) {
			return true
		}
	}
	return false
}

func (l *RecvMemoryLimiter) admissible(peer ID, n int64) bool {
	return !l.closed && l.fitsPeer(peer, n) && l.fitsTotal(n) && !l.waitingOnTotal()
}

func (l *RecvMemoryLimiter) reserveLocked(peer ID, n int64) *RecvMemoryReservation {
	l.used += n
	l.peers[peer] += n
	l.peak = max(l.peak, l.used)
	l.peerPeak = max(l.peerPeak, l.peers[peer])
	l.reportLocked()
	return &RecvMemoryReservation{limiter: l, peer: peer, n: n}
}

func (l *RecvMemoryLimiter) reportLocked() {
	if l.onChange != nil {
		l.onChange(l.used)
	}
	if l.metrics != nil {
		l.metrics.used.Set(float64(l.used))
		l.metrics.peak.Set(float64(l.peak))
		l.metrics.peerPeak.Set(float64(l.peerPeak))
	}
}

// observe reports this limiter's usage to m under the reactor label.
func (l *RecvMemoryLimiter) observe(m *Metrics, reactor string) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.metrics = &recvMemoryMetrics{
		used:     m.RecvMemoryReservedBytes.With("reactor", reactor),
		peak:     m.RecvMemoryReservedPeakBytes.With("reactor", reactor),
		peerPeak: m.RecvMemoryReservedPeerPeakBytes.With("reactor", reactor),
		waits:    m.RecvMemoryWaits.With("reactor", reactor),
		drops:    m.RecvMemoryDrops.With("reactor", reactor),
	}
	l.reportLocked()
}

// dropped counts a message dropped for lack of memory.
func (l *RecvMemoryLimiter) dropped() {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if l.metrics != nil {
		l.metrics.drops.Add(1)
	}
}

// TryAcquire reserves n bytes for peer if that is possible without waiting.
func (l *RecvMemoryLimiter) TryAcquire(peer ID, n int64) (*RecvMemoryReservation, bool) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if !l.admissible(peer, n) {
		return nil, false
	}
	return l.reserveLocked(peer, n), true
}

// Acquire reserves n bytes for peer, waiting until they fit, ctx is done,
// stop is closed (for example when the peer disconnects; nil never closes)
// or the limiter is closed.
func (l *RecvMemoryLimiter) Acquire(ctx context.Context, stop <-chan struct{}, peer ID, n int64) (*RecvMemoryReservation, error) {
	l.mtx.Lock()
	if l.closed {
		l.mtx.Unlock()
		return nil, ErrRecvMemoryLimiterClosed
	}
	if l.admissible(peer, n) {
		r := l.reserveLocked(peer, n)
		l.mtx.Unlock()
		return r, nil
	}
	w := &recvMemoryWaiter{peer: peer, n: n, ready: make(chan struct{})}
	l.waiters = append(l.waiters, w)
	if l.metrics != nil {
		l.metrics.waits.Add(1)
	}
	l.mtx.Unlock()

	var err error
	select {
	case <-w.ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-stop:
		err = ErrRecvMemoryWaitStopped
	}
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if w.res != nil {
		if err == nil {
			return w.res, nil
		}
		// Granted while giving up: hand it back.
		l.releaseLocked(w.res)
		return nil, err
	}
	l.removeLocked(w)
	// w may have been the head waiter holding back smaller ones that fit.
	l.wakeLocked()
	if l.closed {
		return nil, ErrRecvMemoryLimiterClosed
	}
	return nil, err
}

func (l *RecvMemoryLimiter) removeLocked(w *recvMemoryWaiter) {
	for i, x := range l.waiters {
		if x == w {
			l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
			return
		}
	}
}

// wakeLocked grants waiters in arrival order, skipping those still blocked
// by their own share and stopping at the first one blocked by the total.
func (l *RecvMemoryLimiter) wakeLocked() {
	for i := 0; i < len(l.waiters); {
		w := l.waiters[i]
		if !l.fitsPeer(w.peer, w.n) {
			i++
			continue
		}
		if !l.fitsTotal(w.n) {
			return
		}
		l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
		w.res = l.reserveLocked(w.peer, w.n)
		close(w.ready)
	}
}

func (l *RecvMemoryLimiter) setLocked(r *RecvMemoryReservation, n int64) {
	delta := n - r.n
	r.n = n
	l.used += delta
	if held := l.peers[r.peer] + delta; held > 0 {
		l.peers[r.peer] = held
	} else {
		delete(l.peers, r.peer)
	}
	l.reportLocked()
	l.wakeLocked()
}

func (l *RecvMemoryLimiter) releaseLocked(r *RecvMemoryReservation) {
	if r.done {
		return
	}
	r.done = true
	l.setLocked(r, 0)
}

// Close fails current and future Acquire calls with ErrRecvMemoryLimiterClosed.
// Outstanding reservations can still be released.
func (l *RecvMemoryLimiter) Close() {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.closed = true
	for _, w := range l.waiters {
		close(w.ready)
	}
	l.waiters = nil
}

// Used returns the bytes currently reserved.
func (l *RecvMemoryLimiter) Used() int64 {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	return l.used
}

// Shrink lowers the reservation to n bytes, for example once the decoded
// size is known. It never grows a reservation.
func (r *RecvMemoryReservation) Shrink(n int64) {
	if r == nil {
		return
	}
	l := r.limiter
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if r.done || n >= r.n {
		return
	}
	l.setLocked(r, max(n, 0))
}

// Size returns the bytes currently reserved; zero once released or for nil.
func (r *RecvMemoryReservation) Size() int64 {
	if r == nil {
		return 0
	}
	r.limiter.mtx.Lock()
	defer r.limiter.mtx.Unlock()
	return r.n
}

// Release returns the reservation. It is idempotent and safe on nil.
func (r *RecvMemoryReservation) Release() {
	if r == nil {
		return
	}
	r.limiter.mtx.Lock()
	defer r.limiter.mtx.Unlock()
	r.limiter.releaseLocked(r)
}
