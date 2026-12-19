package propagation

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sort"
	"sync/atomic"
	"time"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/types"
)

const (
	// MaxUnverifiedProposals is the maximum number of compact blocks
	// that can be cached per peer. Keeps the lowest heights when full.
	MaxUnverifiedProposals = 24

	// MaxPeerStateHeights caps the heights a PeerState tracks part state and
	// request counters for. The reactor only tracks heights it holds a
	// proposal for, from the last committed height up, and pruning on commit
	// drops lower ones, so honest use needs a few heights. A full PeerState
	// keeps its lowest heights, which are the next ones to commit, and refuses
	// higher ones.
	MaxPeerStateHeights = 16

	// MaxPeerStateRoundsPerHeight caps the rounds a PeerState tracks per
	// height. Consensus reaches round 32 at one height only after a stall of
	// several minutes. A full height evicts its lowest round to admit a new
	// one. Rounds are never refused: after a long stall the node must still
	// request parts for the current round, which is the highest, and for an
	// older round that delayed precommits commit. The highest round is never
	// the lowest of a full height, so it is never evicted.
	MaxPeerStateRoundsPerHeight = 32

	// MaxServesPerPart is how many times one part of a cached proposal is
	// sent to one peer. It is above one so that honest retries still work.
	MaxServesPerPart = 3

	// rateSamples is how many of a peer's last credited parts its rate is measured over.
	rateSamples = 32
)

type request struct {
	height int64
	round  int32
	index  uint32
}

// PeerState keeps track of haves and wants for each peer. This is used for
// block prop and catchup.
type PeerState struct {
	ctx    context.Context
	cancel context.CancelFunc
	peer   p2p.Peer

	mtx *sync.RWMutex
	// state organized the haves and wants for each data is indexed by height
	// and round.
	state map[int64]map[int32]*partState

	concurrentReqs    atomic.Int64
	receivedParts     chan partData
	receivedHaves     chan request
	canRequest        chan struct{}
	remainingRequests map[int64]map[int32]int

	// servedParts counts the cached parts sent to the peer, by height and round, and
	// storedServed the stored parts, by height. Each holds at most 16 heights (x 32
	// rounds for cached), evicting the lowest, one byte per part, and is not pruned
	// on commit.
	servedParts  map[int64]map[int32]*servedParts
	storedServed map[int64]*servedParts
	// serveMtx serializes the partServers of this peer, so two cannot both see an
	// empty send queue and queue the same part. Take it before mtx.
	serveMtx sync.Mutex

	logger log.Logger

	// consensusPeerState allows the propagation reactor to update peer state
	// in the consensus reactor. This enables both reactors to gossip data
	// while minimizing redundant bandwidth.
	consensusPeerState PeerStateEditor

	// unverifiedProposals stores compact blocks received from this peer
	// for heights we weren't ready to process. Indexed by height.
	// These have NOT been verified via the consensus reactor's verification
	// function. Limited to MaxUnverifiedProposals entries, keeping lowest heights.
	unverifiedProposals map[int64]*proptypes.CompactBlock

	// lastCreditAt is when the peer last sent a requested part at any entry, and credits the
	// last rateSamples of those parts, the nth at credits[n%rateSamples], of nCredits.
	lastCreditAt time.Time
	credits      [rateSamples]credit
	nCredits     int
	// freshAt is when the peer last sent a requested part we lacked. unserved counts the
	// catch-up claims that expired unserved since then, and strikeAt is when the last of
	// them was counted.
	freshAt  time.Time
	unserved int
	strikeAt time.Time
}

type partData struct {
	height int64
	round  int32
}

// credit is a requested part the peer sent at, busy for the time since the later of its
// entry's first outstanding ask and the peer's previous credited part.
type credit struct {
	at   time.Time
	busy time.Duration
}

// newPeerState initializes and returns a new PeerState. This should be
// called for each peer.
func newPeerState(ctx context.Context, peer p2p.Peer, logger log.Logger) *PeerState {
	ctx, cancel := context.WithCancel(ctx)
	return &PeerState{
		ctx:                 ctx,
		cancel:              cancel,
		mtx:                 &sync.RWMutex{},
		state:               make(map[int64]map[int32]*partState),
		peer:                peer,
		logger:              logger,
		receivedHaves:       make(chan request, 20_000),
		receivedParts:       make(chan partData, 20_000),
		canRequest:          make(chan struct{}, 1),
		remainingRequests:   make(map[int64]map[int32]int),
		servedParts:         make(map[int64]map[int32]*servedParts),
		storedServed:        make(map[int64]*servedParts),
		consensusPeerState:  noOpPSE{},
		unverifiedProposals: make(map[int64]*proptypes.CompactBlock),
	}
}

// SetConsensusPeerState sets the consensus peer state editor for this peer
func (ps *PeerState) SetConsensusPeerState(editor PeerStateEditor) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	ps.consensusPeerState = editor
}

// GetConsensusPeerState returns the consensus peer state editor if available
func (ps *PeerState) GetConsensusPeerState() PeerStateEditor {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	return ps.consensusPeerState
}

// Initialize initializes the state for a given height and round in a
// thread-safe way.
func (d *PeerState) Initialize(height int64, round int32, size int) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	d.initialize(height, round, size)
}

// initialize initializes the state for a given height and round and returns
// it, or returns nil if the cap on tracked heights refuses it. This method is
// not thread-safe.
func (d *PeerState) initialize(height int64, round int32, size int) *partState {
	if !admitLowest(d.state, height, MaxPeerStateHeights) {
		return nil
	}
	rounds := d.state[height]
	if rounds == nil {
		rounds = make(map[int32]*partState)
		d.state[height] = rounds
	}
	admitEvictLowest(rounds, round, MaxPeerStateRoundsPerHeight)
	if rounds[round] == nil {
		rounds[round] = newpartState(size, height, round)
	}
	return rounds[round]
}

// admitLowest reports whether key may be stored in m, which holds at most
// limit keys. A full map keeps its lowest keys: admitLowest evicts the highest
// key to make room for a lower one and refuses a key above all present ones.
func admitLowest[V any](m map[int64]V, key int64, limit int) bool {
	if _, ok := m[key]; ok || len(m) < limit {
		return true
	}
	highest := key
	for k := range m {
		if k > highest {
			highest = k
		}
	}
	if highest == key {
		return false
	}
	delete(m, highest)
	return true
}

// admitEvictLowest makes room for key in m, which holds at most limit keys,
// by evicting the lowest key when m is full and key is not present.
func admitEvictLowest[K int32 | int64, V any](m map[K]V, key K, limit int) {
	if _, ok := m[key]; ok || len(m) < limit {
		return
	}
	delete(m, lowestKey(m))
}

// admitAboveLowest is admitEvictLowest that refuses a key below the lowest when m is
// full, so a peer cannot evict counts and have them start again at zero.
func admitAboveLowest[K int32 | int64, V any](m map[K]V, key K, limit int) bool {
	if _, ok := m[key]; ok || len(m) < limit {
		return true
	}
	lowest := lowestKey(m)
	if key < lowest {
		return false
	}
	delete(m, lowest)
	return true
}

// lowestKey returns the lowest key of a non-empty m.
func lowestKey[K int32 | int64, V any](m map[K]V) K {
	first := true
	var lowest K
	for k := range m {
		if first || k < lowest {
			lowest, first = k, false
		}
	}
	return lowest
}

func (d *PeerState) IncreaseConcurrentReqs(add int64) {
	d.concurrentReqs.Add(add)
}

func (d *PeerState) SetConcurrentReqs(count int64) {
	d.concurrentReqs.Store(count)
}

func (d *PeerState) DecreaseRemainingRequests(height int64, round int32, sub int) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if d.remainingRequests[height] == nil {
		return
	}
	remainingRequests := d.remainingRequests[height][round]
	if remainingRequests == 0 {
		return
	}
	if remainingRequests < sub {
		d.remainingRequests[height][round] = 0
		return
	}
	d.remainingRequests[height][round] -= sub
}

// SetRemainingRequests sets the request counter for a given height and round.
// It reports false, storing nothing, if the cap on tracked heights refuses it.
func (d *PeerState) SetRemainingRequests(height int64, round int32, count int) bool {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if !admitLowest(d.remainingRequests, height, MaxPeerStateHeights) {
		return false
	}
	rounds := d.remainingRequests[height]
	if rounds == nil {
		rounds = make(map[int32]int)
		d.remainingRequests[height] = rounds
	}
	admitEvictLowest(rounds, round, MaxPeerStateRoundsPerHeight)
	rounds[round] = count
	return true
}

func (d *PeerState) GetRemainingRequests(height int64, round int32) int {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if d.remainingRequests[height] == nil {
		return 0
	}
	return d.remainingRequests[height][round]
}

// DecreaseConcurrentReqs lowers the concurrent request count by sub, to zero at least. It
// may run concurrently with other updates of the count.
func (d *PeerState) DecreaseConcurrentReqs(sub int64) {
	for {
		current := d.concurrentReqs.Load()
		if current == 0 || d.concurrentReqs.CompareAndSwap(current, max(current-sub, 0)) {
			return
		}
	}
}

// AddHaves sets the haves for a given height and round.
func (d *PeerState) AddHaves(height int64, round int32, haves *bits.BitArray) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if ps := d.initialize(height, round, haves.Size()); ps != nil {
		ps.addHaves(haves)
	}
}

// AddWants sets the wants for a given height and round.
func (d *PeerState) AddWants(height int64, round int32, wants *bits.BitArray) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if ps := d.initialize(height, round, wants.Size()); ps != nil {
		ps.addWants(wants)
	}
}

// AddRequests sets the requests for a given height and round.
func (d *PeerState) AddRequests(height int64, round int32, requests *bits.BitArray) {
	if requests == nil || requests.Size() == 0 {
		d.logger.Error("peer state requests is nil or empty")
		return
	}
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if ps := d.initialize(height, round, requests.Size()); ps != nil {
		ps.addRequests(requests)
	}
}

// RequestParts records the parts as requested from the peer and sends the
// want. Recording first means a fast reply is never treated as unrequested; a
// failed send rolls back only the parts this call added. It sends nothing and
// returns false if the cap on tracked heights refuses the state.
func (d *PeerState) RequestParts(height int64, round int32, partsToRequest *bits.BitArray, wantMessage p2p.Envelope) bool {
	if partsToRequest == nil || partsToRequest.Size() == 0 {
		d.logger.Error("peer state requests is nil or empty")
		return false
	}

	d.mtx.Lock()
	defer d.mtx.Unlock()

	// a part that arrives without a recorded request is dropped, so a want
	// the caps refuse to record is not sent.
	partState := d.initialize(height, round, partsToRequest.Size())
	if partState == nil {
		return false
	}

	// remember what was already marked, so a failed send can undo only its
	// own marks
	addedToRequests := partsToRequest.Sub(partState.requests)
	addedToEverRequested := partsToRequest.Sub(partState.everRequested)
	previousRequestedAt, previousAskedAt, previousBusySince := partState.requestedAt, partState.askedAt, partState.busySince

	// mark the parts as requested before sending, so a fast reply isn't
	// treated as unrequested
	partState.addRequests(partsToRequest)

	sent := d.peer.TrySend(wantMessage)
	if sent {
		return true
	}

	// the peer never got the request, so undo this call's marks. Earlier
	// marks stay: those requests did go out.
	for _, partIndex := range addedToRequests.GetTrueIndices() {
		partState.requests.SetIndex(partIndex, false)
	}
	for _, partIndex := range addedToEverRequested.GetTrueIndices() {
		partState.everRequested.SetIndex(partIndex, false)
	}
	partState.requestedAt, partState.askedAt, partState.busySince = previousRequestedAt, previousAskedAt, previousBusySince
	return false
}

// SetHave sets the have bit for a given part.
// Returns an error if the state is not initialized.
func (d *PeerState) SetHave(height int64, round int32, part int) error {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	if d.state == nil {
		return errors.New("peer state: nil state")
	}
	if d.state[height] == nil {
		return errors.New("peer state: height not found")
	}
	if d.state[height][round] == nil {
		return errors.New("peer state: round not found")
	}
	d.state[height][round].setHave(part, true)
	return nil
}

// SetWant sets the want bit for a given part.
// Returns an error if the state is not initialized.
func (d *PeerState) SetWant(height int64, round int32, part int, wants bool) error {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	if d.state == nil {
		return errors.New("peer state: nil state")
	}
	if d.state[height] == nil {
		return errors.New("peer state: height not found")
	}
	if d.state[height][round] == nil {
		return errors.New("peer state: round not found")
	}
	d.state[height][round].setWant(part, wants)
	return nil
}

// GetHaves retrieves the haves for a given height and round.
func (d *PeerState) GetHaves(height int64, round int32) (empty *bits.BitArray, has bool) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	// create the maps if they don't exist
	hdata, has := d.state[height]
	if !has {
		return empty, false
	}
	rdata, has := hdata[round]
	if !has {
		return empty, false
	}
	return rdata.haves, true
}

// GetWants retrieves the wants for a given height and round.
func (d *PeerState) GetWants(height int64, round int32) (empty *bits.BitArray, has bool) {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	// create the maps if they don't exist
	hdata, has := d.state[height]
	if !has {
		return empty, false
	}
	rdata, has := hdata[round]
	if !has {
		return empty, false
	}
	return rdata.wants, true
}

// GetRequests retrieves the requests for a given height and round.
func (d *PeerState) GetRequests(height int64, round int32) (empty *bits.BitArray, has bool) {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	// create the maps if they don't exist
	hdata, has := d.state[height]
	if !has {
		return empty, false
	}
	rdata, has := hdata[round]
	if !has {
		return empty, false
	}
	return rdata.requests, true
}

// WantsPart checks if the peer wants a given part.
func (d *PeerState) WantsPart(height int64, round int32, part uint32) bool {
	w, has := d.GetWants(height, round)
	if !has {
		return false
	}
	return w.GetIndex(int(part))
}

// DeleteHeight removes all haves and wants for a given height.
func (d *PeerState) DeleteHeight(height int64) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	delete(d.state, height)
	delete(d.servedParts, height)
}

// DeleteRound removes all part state for a given height and round.
func (d *PeerState) DeleteRound(height int64, round int32) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if d.state[height] != nil {
		delete(d.state[height], round)
	}
	if d.remainingRequests[height] != nil {
		delete(d.remainingRequests[height], round)
	}
	if d.servedParts[height] != nil {
		delete(d.servedParts[height], round)
	}
}

func (d *PeerState) RequestsReady() {
	select {
	case d.canRequest <- struct{}{}:
	default:
	}
}

// requeueHaves puts haves back in the queue, so the parts can be requested
// from this peer later.
//
// The whole queue is put back in part order. Otherwise these haves would go
// behind the parity parts, and we'd ask for parity before the original parts
// we still need. Then the node has to rebuild the originals, which is slow
// for big blocks.
//
// Only the peer's request routine may call this, since it is the only reader
// of the queue.
func (d *PeerState) requeueHaves(height int64, round int32, partIndexes []int) {
	if len(partIndexes) == 0 {
		return
	}

	haves := make([]request, 0, len(partIndexes)+len(d.receivedHaves))
	for _, partIndex := range partIndexes {
		haves = append(haves, request{height: height, round: round, index: uint32(partIndex)})
	}
	haves = append(haves, d.drainReceivedHaves()...)

	sort.SliceStable(haves, func(i, j int) bool {
		if haves[i].height != haves[j].height {
			return haves[i].height < haves[j].height
		}
		if haves[i].round != haves[j].round {
			return haves[i].round < haves[j].round
		}
		return haves[i].index < haves[j].index
	})

	for _, have := range haves {
		select {
		case d.receivedHaves <- have:
		default:
			// the queue is full. The retry will ask for this part.
		}
	}
}

// drainReceivedHaves takes every have that is waiting in the queue.
func (d *PeerState) drainReceivedHaves() []request {
	waiting := make([]request, 0, len(d.receivedHaves))
	for {
		select {
		case have := <-d.receivedHaves:
			waiting = append(waiting, have)
		default:
			return waiting
		}
	}
}

func (d *PeerState) CanRequest() chan struct{} {
	return d.canRequest
}

// prune removes all haves and wants for heights less than the given height,
// while keeping the last keepRecentRounds for the current height.
func (d *PeerState) prune(prunePastHeight int64) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	for height := range d.state {
		if height < prunePastHeight {
			delete(d.state, height)
		}
	}
	// A want that needs no new wants recorded sets a request counter without a
	// part state entry, so prune the counters on their own.
	for height := range d.remainingRequests {
		if height < prunePastHeight {
			delete(d.remainingRequests, height)
		}
	}
	// Prune unverified proposals for heights <= prunePastHeight
	for height := range d.unverifiedProposals {
		if height <= prunePastHeight {
			delete(d.unverifiedProposals, height)
		}
	}
	// todo: prune rounds separately from heights. Until then the caps in
	// initialize and SetRemainingRequests bound the rounds kept per height.
}

// StoreUnverifiedProposal caches a compact block for a future height.
// Returns true if stored, false if rejected (cache full with lower heights).
func (d *PeerState) StoreUnverifiedProposal(cb *proptypes.CompactBlock) bool {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	height := cb.Proposal.Height

	// If we already have a proposal for this height, replace it (last write wins)
	if _, exists := d.unverifiedProposals[height]; exists {
		d.unverifiedProposals[height] = cb
		return true
	}

	// If cache has room, store directly
	if len(d.unverifiedProposals) < MaxUnverifiedProposals {
		d.unverifiedProposals[height] = cb
		return true
	}

	// Cache is full - find the highest height
	var maxHeight int64 = -1
	for h := range d.unverifiedProposals {
		if h > maxHeight {
			maxHeight = h
		}
	}

	// Only store if this height is lower than the highest cached
	// (we prioritize catching up on nearest heights first)
	if height < maxHeight {
		delete(d.unverifiedProposals, maxHeight)
		d.unverifiedProposals[height] = cb
		return true
	}

	// Reject - cache is full with lower heights
	return false
}

// GetUnverifiedProposal returns cached compact block for height, or nil.
func (d *PeerState) GetUnverifiedProposal(height int64) *proptypes.CompactBlock {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	return d.unverifiedProposals[height]
}

// DeleteUnverifiedProposal removes a cached compact block for a specific height.
func (d *PeerState) DeleteUnverifiedProposal(height int64) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	delete(d.unverifiedProposals, height)
}

// GrantPushAllowance lets the peer that sent cb push the parts no mempool can
// rebuild, unrequested. Only the first grant counts, so resending the compact
// block does not refill it.
func (d *PeerState) GrantPushAllowance(cb *proptypes.CompactBlock) {
	height, round := cb.Proposal.Height, cb.Proposal.Round
	totalParts := cb.Proposal.BlockID.PartSetHeader.Total

	d.mtx.Lock()
	defer d.mtx.Unlock()

	ps := d.initialize(height, round, int(totalParts)*2)
	if ps == nil {
		return
	}
	if !ps.pushGranted {
		ps.pushGranted = true
		ps.pushAllowance = uncoveredParts(cb.Blobs, totalParts, types.BlockPartSizeBytes, cb.LastLen)
	}
}

// ConsumePushAllowance reports whether the peer may push the part with this
// index unrequested. Each part can be pushed once.
func (d *PeerState) ConsumePushAllowance(height int64, round int32, index uint32) bool {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	ps := d.state[height][round]
	if ps == nil {
		return false
	}
	for i, allowed := range ps.pushAllowance {
		if allowed == index {
			ps.pushAllowance = append(ps.pushAllowance[:i], ps.pushAllowance[i+1:]...)
			return true
		}
	}
	return false
}

// Requested reports whether this node has ever requested the part from the
// peer, including requests that have since expired.
func (d *PeerState) Requested(height int64, round int32, index uint32) bool {
	d.mtx.RLock()
	defer d.mtx.RUnlock()

	partState := d.state[height][round]
	if partState == nil {
		return false
	}
	return partState.everRequested.GetIndex(int(index))
}

// servedParts counts how many times each part of one block was sent to one
// peer. Each PeerState has its own, so the counts are never shared by peers.
type servedParts struct {
	// blockHash is the part set hash of the block the counts belong to.
	blockHash []byte
	// counts has one counter per part: counts[i] is how many times part i was
	// sent to the peer.
	counts []uint8
}

// admitServe reports whether part index may be sent to the peer for s and, if
// so, counts it as sent. A part sent before needs s.resend, and, if s.capped,
// fewer than MaxServesPerPart sends.
func (d *PeerState) admitServe(s *partServer, index int) bool {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	served := d.servedPartsFor(s)
	if served == nil || index < 0 || index >= len(served.counts) {
		return false
	}
	count := served.counts[index]
	if count > 0 && (!s.resend || s.capped && count >= MaxServesPerPart) {
		return false
	}
	if count < math.MaxUint8 {
		served.counts[index]++
	}
	return true
}

// unserve takes back admitServe's count of a part that was not sent.
func (d *PeerState) unserve(s *partServer, index int) {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	served := d.lookupServedLocked(s)
	if served == nil || index < 0 || index >= len(served.counts) {
		return
	}
	if served.counts[index] > 0 {
		served.counts[index]--
	}
}

// servedPartsFor returns this peer's counts for the block s serves, started at zero if
// none exist or they are for another block, evicting the lowest height or round when full.
// It returns nil for a height or round below the lowest one tracked when full: honest
// peers ask for at most MaxPeerStateHeights heights above their commit, so only committed
// heights are evicted, and only rounds MaxPeerStateRoundsPerHeight behind the newest. The
// caller must hold mtx.
func (d *PeerState) servedPartsFor(s *partServer) *servedParts {
	if existing := d.lookupServedLocked(s); existing != nil {
		return existing
	}
	if s.stored {
		if !admitAboveLowest(d.storedServed, s.height, MaxPeerStateHeights) {
			return nil
		}
		fresh := &servedParts{blockHash: s.blockHash, counts: make([]uint8, s.size)}
		d.storedServed[s.height] = fresh
		return fresh
	}

	if !admitAboveLowest(d.servedParts, s.height, MaxPeerStateHeights) {
		return nil
	}
	rounds := d.servedParts[s.height]
	if rounds == nil {
		rounds = make(map[int32]*servedParts)
		d.servedParts[s.height] = rounds
	}
	// First send of this block, or the block at this round was replaced:
	// nothing has been sent yet, so every counter starts at zero.
	if !admitAboveLowest(rounds, s.round, MaxPeerStateRoundsPerHeight) {
		return nil
	}
	fresh := &servedParts{blockHash: s.blockHash, counts: make([]uint8, s.size)}
	rounds[s.round] = fresh
	return fresh
}

// lookupServedLocked returns this peer's counts for the block s serves, or nil if
// none exist or they are for another block. The caller must hold mtx.
func (d *PeerState) lookupServedLocked(s *partServer) *servedParts {
	var served *servedParts
	if s.stored {
		served = d.storedServed[s.height]
	} else {
		served = d.servedParts[s.height][s.round]
	}
	if served == nil || !served.isForBlock(s.blockHash, s.size) {
		return nil
	}
	return served
}

// isForBlock reports whether the counts belong to the block with this part set
// hash and number of parts.
func (s *servedParts) isForBlock(blockHash []byte, partCount int) bool {
	sameHash := bytes.Equal(s.blockHash, blockHash)
	sameSize := len(s.counts) == partCount
	return sameHash && sameSize
}

type partState struct {
	haves *bits.BitArray
	wants *bits.BitArray
	// requests are outstanding until the part arrives or the peer sends no requested part
	// for the request timeout. Haves request a part only below ReqLimit outstanding
	// requests; maxRequests marks the parts at that limit and is cleared when they expire.
	requests *bits.BitArray
	// requestedAt is when requests were last added to none, or while the peer was serving
	// (see addRequests), askedAt when they were last added, busySince when they were added
	// to none, and lastPartAt when the peer last sent a requested part we lacked.
	requestedAt time.Time
	askedAt     time.Time
	busySince   time.Time
	lastPartAt  time.Time
	// everRequested is every part we have asked this peer for. Unlike
	// requests it is never cleared, so a reply that arrives after its request
	// expired is still recognized as requested.
	everRequested *bits.BitArray
	// credited is the requested parts the peer was credited for, so each counts once.
	credited *bits.BitArray
	// pushAllowance is the parts the peer may still send unrequested. It is
	// granted once, when the peer sends the compact block.
	pushAllowance []uint32
	pushGranted   bool
	// expired is the requests that expired here and were not asked of another peer since;
	// refused is set when they expired while the peer sent parts at another entry.
	expired *bits.BitArray
	refused bool
}

// newpartState initializes and returns a new partState
func newpartState(size int, _ int64, _ int32) *partState {
	return &partState{
		haves:    bits.NewBitArray(size),
		wants:    bits.NewBitArray(size),
		requests: bits.NewBitArray(size),

		everRequested: bits.NewBitArray(size),
		credited:      bits.NewBitArray(size),
		expired:       bits.NewBitArray(size),
	}
}

func (p *partState) addHaves(haves *bits.BitArray) {
	p.haves.AddBitArray(haves)
}

func (p *partState) addWants(wants *bits.BitArray) {
	p.wants.AddBitArray(wants)
}

// addRequests adds the requests. They extend older ones only if the peer sent a part we
// lacked since those were asked: asking a silent peer for more must not keep it claimant.
func (p *partState) addRequests(requests *bits.BitArray) {
	now := time.Now()
	if p.requests.IsEmpty() {
		p.busySince = now
	}
	if p.requests.IsEmpty() || !p.lastPartAt.Before(p.requestedAt) {
		p.requestedAt = now
	}
	p.askedAt = now
	p.requests.AddBitArray(requests)
	p.everRequested.AddBitArray(requests)
}

// SetHave sets the have bit for a given part.
// TODO support setting the hash and the proof
func (p *partState) setHave(index int, has bool) {
	p.haves.SetIndex(index, has)
}

// SetWant sets the want bit for a given part.
func (p *partState) setWant(part int, wants bool) {
	p.wants.SetIndex(part, wants)
}

// claimClockLocked returns when the peer's requests at height and round were last
// refreshed: their last request, or a requested part we lacked at any entry up to them.
// The caller must hold mtx.
func (d *PeerState) claimClockLocked(height int64, round int32) time.Time {
	var clock time.Time
	if rdata := d.state[height][round]; rdata != nil {
		clock = rdata.requestedAt
	}
	for h, rounds := range d.state {
		if h > height {
			continue
		}
		for r, rdata := range rounds {
			if (h < height || r <= round) && rdata.lastPartAt.After(clock) {
				clock = rdata.lastPartAt
			}
		}
	}
	return clock
}

// claim is a snapshot of the peer's requests at one entry.
type claim struct {
	requests *bits.BitArray // outstanding requests, nil if never asked
	expired  *bits.BitArray // requests that expired and were not asked elsewhere since
	refused  bool
	// clock is when the requests were last refreshed, see claimClockLocked, askedAt when
	// requests were last added, and lastPartAt when a requested part last arrived here.
	clock, askedAt, lastPartAt time.Time
}

// outstanding returns the number of outstanding requests.
func (c claim) outstanding() int {
	return countSetParts(c.requests)
}

// Claim returns a snapshot of the peer's requests at height and round.
func (d *PeerState) Claim(height int64, round int32) claim {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	rdata := d.state[height][round]
	if rdata == nil {
		return claim{}
	}
	return claim{
		requests:   rdata.requests.Copy(),
		expired:    rdata.expired.Copy(),
		refused:    rdata.refused,
		clock:      d.claimClockLocked(height, round),
		askedAt:    rdata.askedAt,
		lastPartAt: rdata.lastPartAt,
	}
}

// LastCredit returns when the peer last sent a requested part at any entry.
func (d *PeerState) LastCredit() time.Time {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	return d.lastCreditAt
}

// Rate returns the requested parts per second the peer sends now, over the last one or two
// seconds, so a trickler reads 1, not 0, and a burst counts at once.
func (d *PeerState) Rate(now time.Time) int {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	second, two, oldest := 0, 0, now
	for _, c := range d.credits[:min(d.nCredits, rateSamples)] {
		if age := now.Sub(c.at); age < 2*time.Second {
			two++
			if age < time.Second {
				second++
			}
			if c.at.Before(oldest) {
				oldest = c.at
			}
		}
	}
	if two == rateSamples {
		return int(float64(two) / max(now.Sub(oldest), time.Millisecond).Seconds())
	}
	return max(second, (two+1)/2)
}

// Unserved reports whether a catch-up claim of the peer expired unserved since it last sent
// a requested part we lacked.
func (d *PeerState) Unserved() bool {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	return d.unserved > 0
}

// HeldRate returns the parts per second the peer sent while busy serving us, however long
// ago. Two unserved catch-up claims in a row reset it.
func (d *PeerState) HeldRate() int {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	n, busy := d.busyLocked()
	if n == 0 {
		return 0
	}
	// the parts of one read share a gap, so a burst reads no more than the parts it delivered.
	return min(int(float64(n)/max(busy, time.Millisecond).Seconds()), d.nCredits)
}

// busyLocked returns how many credits the rate samples and the time they kept the peer busy.
// The caller must hold mtx.
func (d *PeerState) busyLocked() (n int, busy time.Duration) {
	n = min(d.nCredits, rateSamples)
	for _, c := range d.credits[:n] {
		busy += c.busy
	}
	return n, busy
}

// ExpireClaim clears the requests at height and round unless they were refreshed after
// clock, and returns them, or nil. With mark, they are remembered as expired here and
// refused records whether the peer sent parts at another entry meanwhile. With strike, an
// unserved expiry counts against the peer's rate.
func (d *PeerState) ExpireClaim(height int64, round int32, clock time.Time, mark, refused, strike bool) *bits.BitArray {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	rdata := d.state[height][round]
	if rdata == nil || rdata.requests.IsEmpty() || d.claimClockLocked(height, round).After(clock) {
		return nil
	}
	cleared := rdata.requests
	rdata.requests = bits.NewBitArray(cleared.Size())
	if mark {
		rdata.expired = rdata.expired.Or(cleared)
		rdata.refused = refused
	}
	// unserved: the peer sent no requested part we lacked anywhere since the claim's oldest
	// ask. The second such expiry in a row voids its rate; one alone may be a lost want.
	// Claims asked before the last counted expiry count with it, as one scan expires them
	// together.
	if strike && !d.freshAt.After(rdata.busySince) && rdata.requestedAt.After(d.strikeAt) {
		d.strikeAt = time.Now()
		if d.unserved++; d.unserved >= 2 {
			d.nCredits = 0
		}
	}
	return cleared
}

// AllRequests returns the outstanding requests at every entry that has some.
func (d *PeerState) AllRequests() map[partData]*bits.BitArray {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	all := make(map[partData]*bits.BitArray)
	for height, rounds := range d.state {
		for round, rdata := range rounds {
			if !rdata.requests.IsEmpty() {
				all[partData{height: height, round: round}] = rdata.requests.Copy()
			}
		}
	}
	return all
}

// ClearExpired forgets that the parts expired at the peer, once another peer is asked.
func (d *PeerState) ClearExpired(height int64, round int32, parts *bits.BitArray) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	if rdata := d.state[height][round]; rdata != nil {
		rdata.expired = rdata.expired.Sub(parts)
	}
}

// HasRequests reports whether requests to the peer are outstanding at height and round.
func (d *PeerState) HasRequests(height int64, round int32) bool {
	d.mtx.RLock()
	defer d.mtx.RUnlock()
	rdata := d.state[height][round]
	return rdata != nil && !rdata.requests.IsEmpty()
}

// ReceivedPart records a part the peer sent for any request, even an expired one. Its first
// copy clears refused and is credited to the peer's rate, see creditLocked. Only a fresh part
// (one we lacked at an entry the scan still fetches) keeps the peer's requests outstanding
// and clears its unserved strikes.
func (d *PeerState) ReceivedPart(height int64, round int32, index uint32, from time.Time, paused, fresh bool) {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	rdata := d.state[height][round]
	if rdata == nil || !rdata.everRequested.GetIndex(int(index)) {
		return
	}
	rdata.requests.SetIndex(int(index), false)
	if rdata.credited.GetIndex(int(index)) {
		return
	}
	rdata.credited.SetIndex(int(index), true)
	now := time.Now()
	rdata.refused = false
	// a copy of a part we hold keeps no claim alive: dripping copies would hold its parts.
	if fresh {
		rdata.lastPartAt = now
	}
	d.creditLocked(now, rdata.busySince, from, paused, fresh)
}

// creditLocked credits a part at now, busy since the latest of askedAt, from and the last
// credit, or for the mean busy time if we paused. A fresh part clears the unserved strikes;
// a copy from a struck peer is not credited. The caller must hold mtx.
func (d *PeerState) creditLocked(now, askedAt, from time.Time, paused, fresh bool) {
	// a struck peer rebuilds its rate only by serving a part we need, not with copies.
	if !fresh && d.unserved > 0 {
		return
	}
	since := d.lastCreditAt
	if askedAt.After(since) {
		since = askedAt
	}
	if from.After(since) {
		since = from
	}
	d.lastCreditAt = now
	if fresh {
		d.freshAt, d.unserved = now, 0
	}
	busy := now.Sub(since)
	if paused {
		n, total := d.busyLocked()
		if n == 0 {
			return
		}
		busy = total / time.Duration(n)
	}
	d.credits[d.nCredits%rateSamples] = credit{at: now, busy: busy}
	d.nCredits++
}
