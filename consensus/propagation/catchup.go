package propagation

import (
	"bytes"
	"math/rand"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p"
	protoprop "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/types"
)

// retryWants ensure that all data for all unpruned compact blocks is requested.
func (blockProp *Reactor) retryWants() {
	if !blockProp.started.Load() {
		return
	}
	data := blockProp.unfinishedHeights()
	peers := blockProp.getPeers()
	for _, prop := range data {
		height, round := prop.compactBlock.Proposal.Height, prop.compactBlock.Proposal.Round

		if prop.block.IsComplete() {
			continue
		}
		// only re-request original parts that are missing, not parity parts.
		missing := prop.block.MissingOriginal()
		if missing.IsEmpty() {
			blockProp.Logger.Error("no missing parts yet block is incomplete", "height", height, "round", round)
			continue
		}

		schema.WriteRetries(blockProp.traceClient, height, round, missing.String())

		// make requests from different peers
		peers = shuffle(peers)

		for _, peer := range peers {
			if peer.consensusPeerState.GetHeight() < height-1 {
				blockProp.Logger.Debug("retryWants: skipping peer")
				continue
			}
			mc := missing.Copy()

			// A peer may drop a request, for example when its send queue is
			// full or its stored parts budget is used up. Let old requests
			// expire so that they can be sent to this peer again.
			peer.ExpireRequests(height, round, blockProp.requestTimeout)
			// requests expire after requestTimeout, so a peer that parked the want or sent
			// another block's parts is asked again.
			reqs, has := peer.GetRequests(height, round)
			if has {
				mc = mc.Sub(reqs)
			}

			if mc.IsEmpty() {
				continue
			}

			missingPartsCount := countRemainingParts(int(prop.block.Total()), len(prop.block.BitArray().GetTrueIndices()))
			if missingPartsCount == 0 {
				continue
			}
			e := p2p.Envelope{
				ChannelID: WantChannel,
				Message: &protoprop.WantParts{
					Parts:             *mc.ToProto(),
					Height:            height,
					Round:             round,
					Prove:             true,
					MissingPartsCount: missingPartsCount,
				},
			}

			if !peer.RequestParts(height, round, mc, e) {
				blockProp.Logger.Error("failed to send want part", "peer", peer.peer.ID(), "height", height, "round", round)
				continue
			}

			schema.WriteCatchupRequest(blockProp.traceClient, height, round, mc.String(), string(peer.peer.ID()))

			// subtract the parts we just requested. The count includes this
			// peer's request, hence > rather than >=.
			for _, partIndex := range mc.GetTrueIndices() {
				reqLimit := ReqLimit(int(prop.block.Total()))
				reqsCount := blockProp.countRequests(height, round, partIndex)
				if len(reqsCount) > reqLimit {
					missing.SetIndex(partIndex, false)
				}
			}
		}
	}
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
	entry := &proposalData{
		compactBlock: &proptypes.CompactBlock{Proposal: types.Proposal{Height: height, Round: round}},
		block:        proptypes.NewCombinedPartSetFromOriginal(parts, true),
		maxRequests:  bits.NewBitArray(int(psh.Total * 2)),
	}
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
		entry.compactBlock, entry.catchup, entry.forwarded = prop.compactBlock, prop.catchup, prop.forwarded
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
			if existing := blockProp.proposals[height][round]; !existing.catchup && !existing.block.IsComplete() {
				existing.catchup = true
				go blockProp.retryWants()
			}
			return
		}
		blockProp.Logger.Error("replacing existing proposal with new one", "height", height, "round", round, "psh", psh, "existingPSH", existingPSH)
		// the replaced entry's per-peer part state is bound to a different
		// identity: wipe it so stale have, want, and request bits are never
		// applied to the committed part set. Stale request bits in particular
		// would stop retryWants from re-requesting the committed block's
		// parts.
		for _, peer := range blockProp.getPeers() {
			peer.DeleteRound(height, round)
		}
	}

	// built only now: an entry that already holds this part set needs none.
	combinedSet := proptypes.NewCombinedPartSetFromOriginal(types.NewPartSetFromHeader(*psh, types.BlockPartSizeBytes), true)
	blockProp.proposals[height][round] = &proposalData{
		compactBlock: &proptypes.CompactBlock{
			Proposal: types.Proposal{
				Height: height,
				Round:  round,
			},
		},
		catchup:     true,
		block:       combinedSet,
		maxRequests: bits.NewBitArray(int(psh.Total * 2)), // this assumes that the parity parts are the same size
	}

	// increment the local copies of the height and round
	blockProp.height = height
	blockProp.round = 0
	blockProp.ticker.Reset(RetryTime)
	go blockProp.retryWants()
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

	propFound := false
	conflict := false
	forward := false
	blockProp.pmtx.Lock()
	if props, ok := blockProp.proposals[cb.Proposal.Height]; ok {
		if prop := props[cb.Proposal.Round]; prop != nil {
			if sameProposalIdentity(prop, cb) {
				// catchup keeps it in unfinishedHeights: parts are fetched and delayed precommit is skipped.
				prop.catchup = true
				propFound = true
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
	if !propFound {
		return false
	}

	// This runs on the consensus receive routine (via SetConsensusState) while
	// consensus holds its locks, and the consumer of proposalChan and partChan
	// feeds that same routine. Never block here: hand the proposal and any
	// parts recovered from the mempool to consensus from a separate goroutine.
	blockProp.ticker.Reset(RetryTime)
	go blockProp.deliverCachedCompactBlock(cb, forward)
	return true
}

// deliverCachedCompactBlock forwards a cached compact block's proposal to
// consensus (if forward is true), recovers its parts from the mempool, and
// requests the remaining parts. It may block on proposalChan and partChan, so
// it must not run on the consensus receive routine.
func (blockProp *Reactor) deliverCachedCompactBlock(cb *proptypes.CompactBlock, forward bool) {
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
	blockProp.retryWants()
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
