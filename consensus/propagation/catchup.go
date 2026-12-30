package propagation

import (
	"bytes"
	"math/rand"
	"sort"
	"time"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p"
	protoprop "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/types"
)

// retryWants asks for the unclaimed missing parts of every unfinished catch-up entry.
func (blockProp *Reactor) retryWants() {
	blockProp.retry(nil)
}

// retry runs a claim pass that asks for the unclaimed parts of only, or of every
// unfinished catch-up entry if only is nil.
func (blockProp *Reactor) retry(only *proposalData) {
	if !blockProp.started.Load() {
		return
	}
	peers := blockProp.getPeers()
	blockProp.claimMtx.Lock()
	defer blockProp.claimMtx.Unlock()
	blockProp.claimPass(blockProp.sortedUnfinished(), peers, only)
}

// scan expires requests of every unfinished entry, then claims the unclaimed parts of
// catch-up entries.
func (blockProp *Reactor) scan() {
	if !blockProp.started.Load() {
		return
	}
	defer func() { blockProp.lastScan.Store(time.Now().UnixNano()) }()
	entries := blockProp.sortedUnfinished()
	peers := blockProp.getPeers()
	// before expiry, so a behind tip's expired requests are not asked of other announcers.
	blockProp.catchUpBehindTip(entries, peers)
	// after a stall, such as a paused process, expiry and hand-off wait a scan: the heights
	// and parts peers sent meanwhile are not read yet.
	stalled := blockProp.stalled()
	if !stalled {
		credits := lastCredits(peers)
		for _, prop := range entries {
			for _, peer := range peers {
				blockProp.expireRequests(peer, prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round, credits)
			}
		}
	}
	blockProp.claimMtx.Lock()
	defer blockProp.claimMtx.Unlock()
	blockProp.handOffIdleTip(entries, peers, stalled)
	blockProp.claimPass(entries, peers, nil)
}

// stalled reports whether no scan ended within requestTimeout, or two scan intervals if
// longer, as after a paused process.
func (blockProp *Reactor) stalled() bool {
	last := blockProp.lastScan.Load()
	return last != 0 && time.Since(time.Unix(0, last)) > max(blockProp.requestTimeout, 2*RetryScanInterval)
}

// isCurrentTip reports whether prop is the entry at the current height and round and
// not a catch-up entry.
func (blockProp *Reactor) isCurrentTip(prop *proposalData) bool {
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()
	return blockProp.isCurrentTipLocked(prop)
}

// isCurrentTipLocked is isCurrentTip for a caller holding pmtx.
func (blockProp *Reactor) isCurrentTipLocked(prop *proposalData) bool {
	height, round := prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round
	return blockProp.proposals[height][round] == prop && !prop.catchup &&
		height == blockProp.height && round == blockProp.round
}

// handOffIdleTip makes the current tip a catch-up entry once no peer holds a request there
// and it gained no part for requestTimeout: nothing else asks for it when its requester
// left, a want failed to send or no peer announced it. After a stall it restarts every
// entry's progress window instead. The caller must hold claimMtx.
func (blockProp *Reactor) handOffIdleTip(entries []*proposalData, peers []*PeerState, stalled bool) {
	now := time.Now()
	for _, prop := range entries {
		if stalled {
			prop.partCount, prop.lastProgress = prop.block.Count(), now
			continue
		}
		if count := prop.block.Count(); count != prop.partCount {
			prop.partCount, prop.lastProgress = count, now
		}
		height, round := prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round
		if now.Sub(prop.lastProgress) < blockProp.requestTimeout ||
			!blockProp.isCurrentTip(prop) || prop.block.IsComplete() {
			continue
		}
		outstanding := 0
		for _, peer := range peers {
			outstanding += peer.Claim(height, round).outstanding()
		}
		if outstanding > 0 {
			continue
		}
		blockProp.catchUpTip(prop, false)
	}
}

// catchUpBehindTip makes the tip entry a catch-up entry the claim pass also fetches once the
// node is behind, and turns a behind entry not yet committed back into the tip once it is
// not: peer heights are unverified, so they cannot keep it a catch-up entry.
func (blockProp *Reactor) catchUpBehindTip(entries []*proposalData, peers []*PeerState) {
	now := time.Now()
	for _, prop := range entries {
		if prop.block.IsComplete() {
			continue
		}
		blockProp.pmtx.Lock()
		tip := blockProp.isCurrentTipLocked(prop)
		unverified := prop.behind && !prop.committed
		blockProp.pmtx.Unlock()
		if !tip && !unverified {
			continue
		}
		behind := blockProp.behind(prop, peers, now)
		switch {
		case tip && behind:
			blockProp.catchUpTip(prop, true)
		case unverified && !behind:
			blockProp.restoreTip(prop)
		}
	}
}

// behind reports whether the node is behind at the tip entry prop: enough peers, two if it
// has several and a third of all of them, are two heights above it, or one height above and
// prop is incomplete for requestTimeout. Peer heights are unverified, so one peer is not
// enough, and a peer that reported no height counts as not ahead.
func (blockProp *Reactor) behind(prop *proposalData, peers []*PeerState, now time.Time) bool {
	if len(peers) == 0 {
		return false
	}
	height := prop.compactBlock.Proposal.Height
	one, two := 0, 0
	for _, peer := range peers {
		peerHeight := peer.consensusPeerState.GetHeight()
		if peerHeight >= height+2 {
			two++
		}
		if peerHeight >= height+1 {
			one++
		}
	}
	need := max(min(2, len(peers)), (len(peers)+2)/3)
	return two >= need || one >= need && now.Sub(prop.created) >= blockProp.requestTimeout
}

// restoreTip turns prop back into the current tip entry if it is still a behind entry at
// the current height and round that no commit verified.
func (blockProp *Reactor) restoreTip(prop *proposalData) {
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()
	height, round := prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round
	if blockProp.proposals[height][round] == prop && prop.behind && !prop.committed &&
		height == blockProp.height && round == blockProp.round {
		prop.catchup, prop.behind = false, false
	}
}

// catchUpTip makes prop, if still the current tip entry, a catch-up entry, marked behind
// if behind, else handed off.
func (blockProp *Reactor) catchUpTip(prop *proposalData, behind bool) {
	blockProp.pmtx.Lock()
	tip := blockProp.isCurrentTipLocked(prop)
	if tip {
		prop.catchup, prop.behind, prop.handedOff = true, behind, !behind
	}
	blockProp.pmtx.Unlock()
	if !tip {
		return
	}
	missing := prop.block.MissingOriginal()
	for _, index := range missing.And(prop.maxRequests).GetTrueIndices() {
		prop.maxRequests.SetIndex(index, false)
	}
}

// sortedUnfinished returns the unfinished entries by ascending height, then round.
func (blockProp *Reactor) sortedUnfinished() []*proposalData {
	entries := blockProp.unfinishedHeights()
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].compactBlock.Proposal, entries[j].compactBlock.Proposal
		return a.Height < b.Height || (a.Height == b.Height && a.Round < b.Round)
	})
	return entries
}

// entryClaims is the request state of every peer at one catch-up entry.
type entryClaims struct {
	prop          *proposalData
	height        int64
	round         int32
	claims        map[*PeerState]claim
	unclaimed     *bits.BitArray
	claimantCount int
}

// loadClaims returns the claims at prop if it is a current, incomplete catch-up entry.
// The caller must hold claimMtx.
func (blockProp *Reactor) loadClaims(prop *proposalData, peers []*PeerState) *entryClaims {
	height, round := prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round
	if prop.block.IsComplete() {
		return nil
	}
	// skip an entry another block replaced since it was picked, and tip entries.
	blockProp.pmtx.Lock()
	current := blockProp.proposals[height][round] == prop && prop.catchup
	blockProp.pmtx.Unlock()
	if !current {
		return nil
	}
	ec := &entryClaims{prop: prop, height: height, round: round, claims: make(map[*PeerState]claim, len(peers))}
	for _, peer := range peers {
		c := peer.Claim(height, round)
		ec.claims[peer] = c
		if c.outstanding() > 0 {
			ec.claimantCount++
		}
	}
	// only original parts are requested, not parity parts. Read after the claims, a part
	// delivered meanwhile is held here, as its request is cleared only once it is added.
	ec.unclaimed = prop.block.MissingOriginal()
	for _, c := range ec.claims {
		if c.outstanding() > 0 {
			ec.unclaimed = ec.unclaimed.Sub(c.requests)
		}
	}
	return ec
}

// candidates returns the accepted peers, existing claimants first, the others in random
// order.
func (ec *entryClaims) candidates(peers []*PeerState) []*PeerState {
	accepted := shuffle(ec.accepted(peers))
	sort.SliceStable(accepted, func(i, j int) bool {
		return ec.claims[accepted[i]].outstanding() > 0 && ec.claims[accepted[j]].outstanding() == 0
	})
	return accepted
}

// accepted returns, in a new slice, the peers at or above the entry's height without the
// ones refused there while another is fresh: asked, or with nothing expired.
func (ec *entryClaims) accepted(peers []*PeerState) []*PeerState {
	var eligible, accepted []*PeerState
	fresh := false
	for _, peer := range peers {
		if peer.consensusPeerState.GetHeight() < ec.height {
			continue
		}
		eligible = append(eligible, peer)
		if c := ec.claims[peer]; !c.refused {
			accepted = append(accepted, peer)
			fresh = fresh || c.outstanding() > 0 || c.expired.IsEmpty()
		}
	}
	if !fresh {
		return eligible
	}
	return accepted
}

// claimPass asks peers for the unclaimed parts of the catch-up entries, in order. An entry
// gains claimants only while no entry at a lower height has unclaimed parts; another round
// of its height does not hold it. Only the entry only is asked, or every entry if only is nil.
func (blockProp *Reactor) claimPass(entries []*proposalData, peers []*PeerState, only *proposalData) {
	lower, here, cur := false, false, int64(-1)
	for _, prop := range entries {
		ec := blockProp.loadClaims(prop, peers)
		if ec == nil {
			continue
		}
		if ec.height != cur {
			lower, here, cur = lower || here, false, ec.height
		}
		if only == nil || prop == only {
			cands := ec.candidates(peers)
			expiredAll := ec.expiredAtAll(cands)
			for _, peer := range cands {
				blockProp.claimFor(ec, peer, expiredAll, !lower)
			}
		}
		here = here || !ec.unclaimed.IsEmpty()
	}
}

// expiredAtAll returns the parts that expired at every candidate, or nil.
func (ec *entryClaims) expiredAtAll(cands []*PeerState) *bits.BitArray {
	var all *bits.BitArray
	for i, peer := range cands {
		expired := ec.claims[peer].expired
		if expired == nil {
			return nil
		}
		if i == 0 {
			all = expired.Copy() // a BitArray op on itself would lock it twice
		} else {
			all = all.And(expired)
		}
	}
	return all
}

// claimFor asks peer for the lowest unclaimed parts of the entry, up to the window, once half
// its window there arrived; a new claimant only if newClaimant and the entry has room. Parts
// expired at the peer only if in expiredAll.
func (blockProp *Reactor) claimFor(ec *entryClaims, peer *PeerState, expiredAll *bits.BitArray, newClaimant bool) {
	c := ec.claims[peer]
	outstanding, window := c.outstanding(), retryWindow()
	if outstanding > window/2 {
		return
	}
	if outstanding == 0 && (!newClaimant || ec.claimantCount >= retryClaimants()) {
		return
	}
	parts := ec.unclaimed
	if excluded := c.expired; excluded != nil {
		if expiredAll != nil {
			excluded = excluded.Sub(expiredAll)
		}
		parts = parts.Sub(excluded)
	}
	indices := parts.GetTrueIndices()
	if len(indices) > window-outstanding {
		indices = indices[:window-outstanding]
	}
	if len(indices) == 0 {
		return
	}
	asked := bits.NewBitArray(parts.Size())
	for _, index := range indices {
		asked.SetIndex(index, true)
	}
	if !blockProp.askParts(ec, peer, asked) {
		return
	}
	if outstanding == 0 {
		ec.claimantCount++
	}
	ec.unclaimed = ec.unclaimed.Sub(asked)
}

// askParts sends peer a catch-up want for parts at the entry and records the claim.
func (blockProp *Reactor) askParts(ec *entryClaims, peer *PeerState, parts *bits.BitArray) bool {
	block := ec.prop.block
	missingPartsCount := countRemainingParts(int(block.Total()), len(block.BitArray().GetTrueIndices()))
	if missingPartsCount == 0 {
		return false
	}
	e := p2p.Envelope{
		ChannelID: WantChannel,
		Message: &protoprop.WantParts{
			Parts:             *parts.ToProto(),
			Height:            ec.height,
			Round:             ec.round,
			Prove:             true,
			MissingPartsCount: missingPartsCount,
		},
	}
	if !peer.RequestParts(ec.height, ec.round, parts, e) {
		blockProp.Logger.Error("failed to send want part", "peer", peer.peer.ID(), "height", ec.height, "round", ec.round)
		return false
	}
	if blockProp.traceClient.IsCollecting(schema.CatchupRequestsTable) {
		schema.WriteCatchupRequest(blockProp.traceClient, ec.height, ec.round, parts.String(), string(peer.peer.ID()))
	}
	c := ec.claims[peer]
	if c.requests == nil {
		c.requests = parts.Copy()
	} else {
		c.requests = c.requests.Or(parts)
	}
	ec.claims[peer] = c
	for other := range ec.claims {
		if other != peer {
			other.ClearExpired(ec.height, ec.round, parts)
		}
	}
	return true
}

// refill asks peer for the next unclaimed parts of a catch-up entry it holds requests at,
// once half its window there arrived.
func (blockProp *Reactor) refill(peer *PeerState, height int64, round int32) {
	prop, catchup, _ := blockProp.entryAt(height, round)
	if !catchup {
		return
	}
	c := peer.Claim(height, round)
	if c.refused || c.outstanding() == 0 || c.outstanding() > retryWindow()/2 {
		return
	}
	blockProp.claimMtx.Lock()
	defer blockProp.claimMtx.Unlock()
	peers := blockProp.getPeers()
	ec := blockProp.loadClaims(prop, peers)
	if ec == nil {
		return
	}
	// the peer may have been removed, refused or left with no request since its part arrived.
	if c := ec.claims[peer]; c.refused || c.outstanding() == 0 {
		return
	}
	blockProp.claimFor(ec, peer, ec.expiredAtAll(ec.accepted(peers)), true)
}

// AddBlock stores a complete block that has a polka or commit at (height, round), so peers'
// wants there are served without a compact block. Like AddCommitment, it replaces an entry
// for another block, whose proposal lost that round.
func (blockProp *Reactor) AddBlock(height int64, round int32, parts *types.PartSet) {
	blockProp.addBlock(height, round, parts, true)
}

// AddProposedBlock stores our own complete proposal block for (height, round). It has no
// polka or commit, so an entry for another block there is kept.
func (blockProp *Reactor) AddProposedBlock(height int64, round int32, parts *types.PartSet) {
	blockProp.addBlock(height, round, parts, false)
}

func (blockProp *Reactor) addBlock(height int64, round int32, parts *types.PartSet, replace bool) {
	if parts == nil || !parts.IsComplete() {
		return
	}
	psh := parts.Header()
	entry := newProposalData(
		&proptypes.CompactBlock{Proposal: types.Proposal{Height: height, Round: round}},
		proptypes.NewCombinedPartSetFromOriginal(parts, true),
	)
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()
	if blockProp.proposals[height] == nil {
		blockProp.proposals[height] = make(map[int32]*proposalData)
	}
	switch prop := blockProp.proposals[height][round]; {
	case prop == nil:
	case !prop.block.Original().Header().Equals(psh):
		if !replace {
			return
		}
		for _, peer := range blockProp.getPeers() {
			peer.DeleteRound(height, round)
		}
	case prop.block.IsComplete():
		return
	default:
		entry.compactBlock, entry.catchup, entry.behind, entry.forwarded = prop.compactBlock, prop.catchup, prop.behind, prop.forwarded
		entry.handedOff, entry.committed = prop.handedOff, prop.committed
	}
	blockProp.proposals[height][round] = entry

	// answer the wants peers parked on the incomplete entry.
	go func() {
		for i := 0; i < int(parts.Total()); i++ {
			part := parts.GetPart(i)
			blockProp.clearWants(&proptypes.RecoveryPart{Height: height, Round: round, Index: part.Index, Data: part.Bytes}, part.Proof)
		}
	}()
}

func (blockProp *Reactor) AddCommitment(height int64, round int32, psh *types.PartSetHeader) {
	blockProp.Logger.Info("adding commitment", "height", height, "round", round, "psh", psh)
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()

	schema.WriteGap(blockProp.traceClient, height, round)

	if blockProp.proposals[height] == nil {
		blockProp.proposals[height] = make(map[int32]*proposalData)
	}

	if blockProp.proposals[height][round] != nil {
		existingPSH := blockProp.proposals[height][round].block.Original().Header()
		if existingPSH.Total == psh.Total && bytes.Equal(existingPSH.Hash, psh.Hash) {
			// a proposal we hold only partly may be committed after we moved on to a later round.
			// Its parts may still be arriving, so the scan, not an immediate retry, re-requests it.
			existing := blockProp.proposals[height][round]
			if !existing.catchup && !existing.block.IsComplete() {
				existing.catchup = true
			}
			return
		}
		blockProp.Logger.Error("replacing existing proposal with new one", "height", height, "round", round, "psh", psh, "existingPSH", existingPSH)
		// the replaced entry's per-peer part state is bound to a different
		// identity: wipe it so stale have, want, and request bits are never
		// applied to the committed part set. Stale request bits in particular
		// would stop the claim pass from re-requesting the committed
		// block's parts.
		for _, peer := range blockProp.getPeers() {
			peer.DeleteRound(height, round)
		}
	}

	// built only now: an entry that already holds this part set needs none.
	combinedSet := proptypes.NewCombinedPartSetFromOriginal(types.NewPartSetFromHeader(*psh, types.BlockPartSizeBytes), true)
	entry := newProposalData(&proptypes.CompactBlock{Proposal: types.Proposal{Height: height, Round: round}}, combinedSet)
	entry.catchup = true
	blockProp.proposals[height][round] = entry

	// increment the local copies of the height and round
	blockProp.height = height
	blockProp.round = 0
	go blockProp.retry(entry)
}

// MarkCommitted marks the entry at height and round as the height's committed block, if it
// holds the part set psh. A polka or a lock calls only AddCommitment: other rounds stay live.
func (blockProp *Reactor) MarkCommitted(height int64, round int32, psh *types.PartSetHeader) {
	blockProp.pmtx.Lock()
	defer blockProp.pmtx.Unlock()
	if prop := blockProp.proposals[height][round]; prop != nil && prop.block.Original().HasHeader(*psh) {
		prop.committed = true
	}
}

// serveCommitted fills incomplete entries of the committed block from the store and
// answers the wants parked on them: a node that committed from its locked block never
// receives those parts, so nothing else would. Start it with goServeCommitted,
// which counts it in storeReads.
func (blockProp *Reactor) serveCommitted(height int64) {
	defer blockProp.storeReads.Done()
	meta := blockProp.store.LoadBlockMeta(height)
	if meta == nil {
		return
	}
	blockProp.pmtx.Lock()
	entries := make(map[int32]*proptypes.CombinedPartSet)
	for round, prop := range blockProp.proposals[height] {
		if !prop.block.IsComplete() && prop.block.Original().Header().Equals(meta.BlockID.PartSetHeader) {
			entries[round] = prop.block
		}
	}
	blockProp.pmtx.Unlock()
	if len(entries) == 0 {
		return
	}

	parts, _, err := blockProp.store.LoadPartSet(height)
	if err != nil {
		blockProp.Logger.Error("failed to load committed parts", "height", height, "err", err)
		return
	}
	for round, block := range entries {
		for i := 0; i < int(parts.Total()); i++ {
			part := parts.GetPart(i)
			if _, err := block.AddOriginalPart(part); err != nil {
				blockProp.Logger.Error("failed to add committed part", "height", height, "round", round, "part", i, "err", err)
				return
			}
			blockProp.clearWants(&proptypes.RecoveryPart{Height: height, Round: round, Index: part.Index, Data: part.Bytes}, part.Proof)
		}
	}
}

func shuffle[T any](slice []T) []T {
	n := len(slice)
	for i := n - 1; i > 0; i-- {
		j := rand.Intn(i + 1)
		slice[i], slice[j] = slice[j], slice[i]
	}
	return slice
}

// applyCachedProposalIfAvailable checks for cached proposals at the current height/round
// and applies the first valid one. Called automatically after SetConsensusState
// to enable fast catchup when a node falls behind.
//
// This function iterates through ALL peers' cached proposals for the current height/round,
// trying each one until it finds a valid proposal. This ensures a single invalid proposal
// from one peer doesn't block valid proposals from other peers.
func (blockProp *Reactor) applyCachedProposalIfAvailable() {
	blockProp.pmtx.Lock()
	currentHeight := blockProp.height
	currentRound := blockProp.round
	blockProp.pmtx.Unlock()

	// Check if we already have a proposal for this height/round (normal case)
	_, _, has := blockProp.GetProposal(currentHeight, currentRound)
	if has {
		return // Already have proposal, no need to check cache
	}

	// Iterate through all peers looking for a valid cached proposal
	peers := blockProp.getPeers()
	for _, peer := range peers {
		if peer == nil {
			continue
		}

		cb := peer.GetUnverifiedProposal(currentHeight)
		if cb == nil {
			continue // This peer has no cached proposal for this height
		}

		// Skip proposals for different rounds - they'll be tried when we advance
		if cb.Proposal.Round != currentRound {
			continue
		}

		// Try to validate this proposal
		if err := blockProp.validateCompactBlock(cb); err != nil {
			blockProp.Logger.Debug("cached proposal failed validation",
				"height", currentHeight, "round", currentRound, "peer", peer.peer.ID(), "err", err)
			continue // Try next peer's cached proposal
		}

		// Found a valid proposal - apply it
		blockProp.Logger.Info("applying cached proposal from catchup",
			"height", currentHeight, "round", cb.Proposal.Round, "peer", peer.peer.ID())

		if blockProp.handleCachedCompactBlock(cb) {
			blockProp.grantPushToCachedSenders(peers, cb)
			// Clean up the cache entry for this peer only if we successfully applied it.
			peer.DeleteUnverifiedProposal(currentHeight)
			return
		}
	}
}

// grantPushToCachedSenders lets every peer whose own cached compact block is
// valid and matches the applied one push its parts. Cached entries are
// unverified, so a matching block ID alone is not enough.
func (blockProp *Reactor) grantPushToCachedSenders(peers []*PeerState, applied *proptypes.CompactBlock) {
	height, round := applied.Proposal.Height, applied.Proposal.Round
	for _, peer := range peers {
		if peer == nil {
			continue
		}

		cached := peer.GetUnverifiedProposal(height)
		if cached == nil {
			continue
		}
		if cached.Proposal.Round != round || !cached.Proposal.BlockID.Equals(applied.Proposal.BlockID) {
			continue
		}
		if cached != applied {
			if err := blockProp.validateCompactBlock(cached); err != nil {
				continue
			}
			// the signature does not cover the part hashes from app version
			// 12, so check them against the signed roots as well.
			if _, err := cached.Proofs(); err != nil {
				continue
			}
		}

		peer.GrantPushAllowance(applied)
	}
}

// handleCachedCompactBlock processes a verified cached compact block.
// Similar to handleCompactBlock but skips validation (already verified) and triggers immediate catchup.
// Returns true if the cached block was applied.
func (blockProp *Reactor) handleCachedCompactBlock(cb *proptypes.CompactBlock) bool {
	blockProp.Logger.Info("applying cached compact block", "height", cb.Proposal.Height, "round", cb.Proposal.Round)

	// generate (and cache) the proofs from the partset hashes in the compact block
	_, err := cb.Proofs()
	if err != nil {
		blockProp.Logger.Error("cached compact block has invalid proofs", "err", err.Error())
		return false
	}

	// Add to the proposal cache before forwarding to consensus so a proposal
	// that conflicts with an existing entry for the same height and round is
	// rejected instead of being forwarded or mixed with the existing block.
	added := blockProp.AddProposal(cb)
	if !added {
		blockProp.Logger.Debug("cached proposal already exists", "height", cb.Proposal.Height, "round", cb.Proposal.Round)
	}

	var entry *proposalData
	conflict := false
	forward := false
	blockProp.pmtx.Lock()
	if props, ok := blockProp.proposals[cb.Proposal.Height]; ok {
		if prop := props[cb.Proposal.Round]; prop != nil {
			if sameProposalIdentity(prop, cb) {
				// catchup keeps it in unfinishedHeights: parts are fetched and delayed precommit is skipped.
				prop.catchup = true
				entry = prop
				// forward the proposal to consensus only if it has not been
				// forwarded already.
				forward = !prop.forwarded
				prop.forwarded = true
			} else {
				conflict = true
			}
		}
	}
	blockProp.pmtx.Unlock()
	if conflict {
		blockProp.Logger.Error("cached compact block conflicts with existing proposal, rejecting",
			"height", cb.Proposal.Height, "round", cb.Proposal.Round,
			"block_id", cb.Proposal.BlockID.String())
		return false
	}
	if entry == nil {
		return false
	}

	// This runs on the consensus receive routine (via SetConsensusState) while
	// consensus holds its locks, and the consumer of proposalChan and partChan
	// feeds that same routine. Never block here: hand the proposal and any
	// parts recovered from the mempool to consensus from a separate goroutine.
	go blockProp.deliverCachedCompactBlock(cb, entry, forward)
	return true
}

// deliverCachedCompactBlock forwards a cached compact block's proposal to
// consensus (if forward is true), recovers its parts from the mempool, and
// requests the remaining parts. It may block on proposalChan and partChan, so
// it must not run on the consensus receive routine.
func (blockProp *Reactor) deliverCachedCompactBlock(cb *proptypes.CompactBlock, entry *proposalData, forward bool) {
	if forward {
		select {
		case <-blockProp.ctx.Done():
			return
		case blockProp.proposalChan <- ProposalAndSrc{
			Proposal: cb.Proposal,
			From:     blockProp.self, // From self since it's from cache
		}:
		}
	}

	// Recover any parts from mempool
	blockProp.recoverPartsFromMempool(cb)

	// Immediately trigger part requests (like AddCommitment)
	blockProp.retry(entry)
}

// sameProposalIdentity reports whether an existing proposal entry refers to the
// same block as the incoming compact block. It compares part set headers, and
// block hashes when the entry holds a full proposal.
func sameProposalIdentity(existing *proposalData, cb *proptypes.CompactBlock) bool {
	existingPSH := existing.block.Original().Header()
	if !existingPSH.Equals(cb.Proposal.BlockID.PartSetHeader) {
		return false
	}
	// entries created by AddCommitment only carry a part set header; entries
	// holding a full proposal must also match on block hash.
	if !existing.compactBlock.Proposal.BlockID.IsZero() {
		return existing.compactBlock.Proposal.BlockID.Equals(cb.Proposal.BlockID)
	}
	return true
}
