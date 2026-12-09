package cat

import (
	"sync"
	"time"

	"github.com/cometbft/cometbft/types"
)

const (
	// defaultLateResponseWindow is how long a timed-out request is remembered
	// so a late response is still accepted. After seenEntryTTL the tx's seen
	// entry is pruned, so the peer is no longer asked for it anyway.
	defaultLateResponseWindow = seenEntryTTL

	// maxLateRequestsPerPeer bounds the timed-out requests remembered per peer.
	maxLateRequestsPerPeer = 10 * maxRequestsPerPeer
)

// requestScheduler tracks the lifecycle of outbound transaction requests.
type requestScheduler struct {
	mtx sync.Mutex

	// responseTime is how long the scheduler waits for a response before
	// the request times out and the callback is invoked.
	responseTime time.Duration

	// lateResponseWindow is how long a timed-out request is kept in
	// lateByPeer, waiting for a late response.
	lateResponseWindow time.Duration

	// requestsByPeer holds each peer's open requests, which count toward
	// maxRequestsPerPeer. requestsByPeer[peer][key] exists iff
	// requestsByTx[key] == peer.
	requestsByPeer map[uint16]requestSet

	// lateByPeer holds each peer's timed-out requests. They don't count
	// toward maxRequestsPerPeer, but a late response to them is accepted and
	// the peer is not asked for the same tx again while they are kept.
	lateByPeer map[uint16]map[types.TxKey]struct{}

	// requestsByTx is a lookup table for requested txs.
	// There can only be one request per tx.
	requestsByTx map[types.TxKey]uint16
}

type requestSet map[types.TxKey]*time.Timer

func newRequestScheduler(responseTime, lateResponseWindow time.Duration) *requestScheduler {
	return &requestScheduler{
		responseTime:       responseTime,
		lateResponseWindow: lateResponseWindow,
		requestsByPeer:     make(map[uint16]requestSet),
		lateByPeer:         make(map[uint16]map[types.TxKey]struct{}),
		requestsByTx:       make(map[types.TxKey]uint16),
	}
}

// deletePeerRequest removes key from the peer's request set, dropping the
// set itself once empty so requestsByPeer doesn't accumulate idle peer
// entries. Caller must hold r.mtx.
func (r *requestScheduler) deletePeerRequest(peer uint16, key types.TxKey) {
	delete(r.requestsByPeer[peer], key)
	if len(r.requestsByPeer[peer]) == 0 {
		delete(r.requestsByPeer, peer)
	}
}

// deleteLateRequest removes key from the peer's late set, dropping the set
// once empty. Caller must hold r.mtx.
func (r *requestScheduler) deleteLateRequest(peer uint16, key types.TxKey) {
	delete(r.lateByPeer[peer], key)
	if len(r.lateByPeer[peer]) == 0 {
		delete(r.lateByPeer, peer)
	}
}

// timeOut closes peer's open request for key, freeing its slot, and keeps it
// in the late set unless that set is full. It returns whether the request was
// still open and whether it was kept as late. Caller must hold r.mtx.
func (r *requestScheduler) timeOut(key types.TxKey, peer uint16) (open, late bool) {
	if r.requestsByTx[key] != peer {
		return false, false
	}
	delete(r.requestsByTx, key)
	// The peer's empty set is kept for its next request; it is dropped when
	// the peer is removed.
	delete(r.requestsByPeer[peer], key)
	// With the late set full, no marker is kept: a late response is then
	// dropped as unrequested, and the peer is still not asked again because
	// the timeout callback drops it as a source for the tx.
	set := r.lateByPeer[peer]
	if len(set) >= maxLateRequestsPerPeer {
		return true, false
	}
	if set == nil {
		set = make(map[types.TxKey]struct{})
		r.lateByPeer[peer] = set
	}
	set[key] = struct{}{}
	return true, true
}

func (r *requestScheduler) Add(key types.TxKey, peer uint16, onTimeout func(key types.TxKey, peer uint16)) bool {
	if peer == 0 {
		return false
	}
	r.mtx.Lock()
	defer r.mtx.Unlock()

	// not allowed to have more than one outgoing transaction at once
	if _, ok := r.requestsByTx[key]; ok {
		return false
	}

	// the per-peer limit is enforced here, under the lock, so concurrent
	// requesters can't race a peer past it. Only open requests count.
	if len(r.requestsByPeer[peer]) >= maxRequestsPerPeer {
		return false
	}

	// Don't ask a peer again for a tx it timed out on while its late response
	// is still awaited.
	if _, ok := r.lateByPeer[peer][key]; ok {
		return false
	}

	timer := time.AfterFunc(r.responseTime, func() {
		r.mtx.Lock()
		// The request may have been fulfilled or cleared while this callback
		// was waiting on the lock; if so, skip the timeout logic. The slot is
		// freed and the late marker set in one step, so the callback below
		// can't ask the same peer again.
		open, late := r.timeOut(key, peer)
		r.mtx.Unlock()
		if !open {
			return
		}

		// trigger callback. Callback can `Add` the tx back to the scheduler
		if onTimeout != nil {
			onTimeout(key, peer)
		}

		// Forget the late marker after the window. This timer cannot be
		// stopped; it is a no-op if the marker is already gone.
		if late {
			time.AfterFunc(r.lateResponseWindow, func() {
				r.mtx.Lock()
				defer r.mtx.Unlock()
				r.deleteLateRequest(peer, key)
			})
		}
	})
	if _, ok := r.requestsByPeer[peer]; !ok {
		r.requestsByPeer[peer] = requestSet{key: timer}
	} else {
		r.requestsByPeer[peer][key] = timer
	}
	r.requestsByTx[key] = peer
	return true
}

func (r *requestScheduler) ForTx(key types.TxKey) uint16 {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	return r.requestsByTx[key]
}

// Has reports whether key was requested from peer, either still open or timed
// out and awaiting a late response.
func (r *requestScheduler) Has(peer uint16, key types.TxKey) bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	if _, ok := r.requestsByPeer[peer][key]; ok {
		return true
	}
	_, ok := r.lateByPeer[peer][key]
	return ok
}

// CountForPeer returns the number of open requests to a specific peer.
func (r *requestScheduler) CountForPeer(peer uint16) int {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	return len(r.requestsByPeer[peer])
}

// ClearAllRequestsFrom drops every request held by peer and returns its open
// requests. Its timed-out requests, whose tx may have been re-requested from
// another peer, are dropped without touching that peer's request.
func (r *requestScheduler) ClearAllRequestsFrom(peer uint16) requestSet {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	delete(r.lateByPeer, peer)
	requests, ok := r.requestsByPeer[peer]
	if !ok {
		return requestSet{}
	}
	for tx, timer := range requests {
		timer.Stop()
		delete(r.requestsByTx, tx)
	}
	delete(r.requestsByPeer, peer)
	return requests
}

// Remove drops the request for key if it still belongs to peer. This prevents
// a late rollback from removing a newer request for the same transaction.
// Returns true when a request owned by peer was removed.
func (r *requestScheduler) Remove(key types.TxKey, peer uint16) bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	if owner, ok := r.requestsByTx[key]; !ok || owner != peer {
		return false
	}
	if timer, ok := r.requestsByPeer[peer][key]; ok {
		timer.Stop()
		r.deletePeerRequest(peer, key)
	}
	delete(r.requestsByTx, key)
	return true
}

// MarkReceived records peer's response for key and returns whether key was
// requested from peer. A late response leaves any re-request of the tx to
// another peer in flight.
func (r *requestScheduler) MarkReceived(peer uint16, key types.TxKey) bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	if timer, ok := r.requestsByPeer[peer][key]; ok {
		timer.Stop()
		delete(r.requestsByPeer[peer], key)
		delete(r.requestsByTx, key)
		return true
	}
	if _, ok := r.lateByPeer[peer][key]; ok {
		r.deleteLateRequest(peer, key)
		return true
	}
	return false
}

// Close stops all timers and clears all requests.
// Add should never be called after `Close`.
func (r *requestScheduler) Close() {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	for _, requestSet := range r.requestsByPeer {
		for _, timer := range requestSet {
			timer.Stop()
		}
	}
}
