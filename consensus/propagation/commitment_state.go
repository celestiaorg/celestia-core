package propagation

import (
	"sync/atomic"
	"time"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
)

type proposalData struct {
	compactBlock *proptypes.CompactBlock
	block        *proptypes.CombinedPartSet
	maxRequests  *bits.BitArray
	catchup      bool
	// forwarded is set once this entry's proposal has been handed to
	// consensus, so each proposal is forwarded at most once.
	forwarded bool
	// windowAt is when the scan last measured the entry's progress and windowCount its part
	// count then, and judged whether it judged a window yet; the scan reads and writes them
	// under claimMtx. firstWant is when a want was first sent, in Unix nanoseconds, or zero.
	windowAt    time.Time
	windowCount uint32
	judged      bool
	firstWant   atomic.Int64
	// created is when the entry was added; behind marks a tip entry the claim pass also
	// fetches because peers report the network moved past it.
	created time.Time
	behind  bool
	// handedOff marks a tip entry the claim pass took over because it was idle, not behind,
	// at handedAt, and widen is how many more peers it fans out to for each window without
	// progress since.
	handedOff bool
	handedAt  time.Time
	widen     int
	// committed marks the entry MarkCommitted named as the height's committed block.
	committed bool
	// from is the peer that sent the entry's compact block, if any.
	from p2p.ID
}

// newProposalData returns an entry for cb whose parts are tracked in block.
func newProposalData(cb *proptypes.CompactBlock, block *proptypes.CombinedPartSet) *proposalData {
	now := time.Now()
	return &proposalData{
		compactBlock: cb,
		block:        block,
		maxRequests:  bits.NewBitArray(int(block.Total())),
		windowAt:     now,
		windowCount:  block.Count(),
		created:      now,
	}
}

type ProposalCache struct {
	store     *store.BlockStore
	pmtx      *sync.Mutex
	proposals map[int64]map[int32]*proposalData

	// height the height we're trying to get consensus on.
	// the last committed height is height-1.
	height int64
	round  int32

	// currentProposalPartsCount is the maximum number of concurrent requests allowed for the current proposal.
	currentProposalPartsCount atomic.Int64
}

func NewProposalCache(bs *store.BlockStore) *ProposalCache {
	mtx := sync.Mutex{}
	pc := &ProposalCache{
		pmtx:      &mtx,
		proposals: make(map[int64]map[int32]*proposalData),
		store:     bs,
	}

	// if there is a block saved in the store, set the current height and round.
	if bs.Height() != 0 {
		pc.height = bs.Height()
	}
	return pc
}

// getCurrentProposalPartsCount returns the current proposal number of parts.
func (p *ProposalCache) getCurrentProposalPartsCount() int64 {
	return p.currentProposalPartsCount.Load()
}

// setCurrentProposalPartsCount sets the current proposal number of parts.
func (p *ProposalCache) setCurrentProposalPartsCount(limit int64) {
	p.currentProposalPartsCount.Store(limit)
}

func (p *ProposalCache) AddProposal(cb *proptypes.CompactBlock) (added bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()

	if !p.relevant(cb.Proposal.Height, cb.Proposal.Round) {
		return false
	}

	if p.proposals[cb.Proposal.Height] == nil {
		p.proposals[cb.Proposal.Height] = make(map[int32]*proposalData)
	}
	if p.proposals[cb.Proposal.Height][cb.Proposal.Round] != nil {
		return false
	}

	p.height = cb.Proposal.Height
	p.round = cb.Proposal.Round

	block := proptypes.NewCombinedSetFromCompactBlock(cb)
	p.proposals[cb.Proposal.Height][cb.Proposal.Round] = newProposalData(cb, block)

	p.setCurrentProposalPartsCount(int64(block.Total()))
	return true
}

// setFrom records peer as the sender of cb's entry unless one is recorded.
func (p *ProposalCache) setFrom(cb *proptypes.CompactBlock, peer p2p.ID) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	if prop := p.proposals[cb.Proposal.Height][cb.Proposal.Round]; prop != nil && prop.from == "" && sameProposalIdentity(prop, cb) {
		prop.from = peer
	}
}

// claimForward reports whether cb's proposal should be forwarded to
// consensus: the entry at cb's height and round must be bound to cb's identity
// and must not have been forwarded already. A true result marks the entry as
// forwarded, so it is returned at most once per entry.
func (p *ProposalCache) claimForward(cb *proptypes.CompactBlock) bool {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	existing := p.proposals[cb.Proposal.Height][cb.Proposal.Round]
	if existing == nil || existing.forwarded || !sameProposalIdentity(existing, cb) {
		return false
	}
	existing.forwarded = true
	return true
}

// conflictsWith reports whether an entry bound to a different proposal
// identity (block hash and part-set header) already occupies the compact
// block's height and round.
func (p *ProposalCache) conflictsWith(cb *proptypes.CompactBlock) bool {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	existing := p.proposals[cb.Proposal.Height][cb.Proposal.Round]
	return existing != nil && !sameProposalIdentity(existing, cb)
}

// GetProposal returns the proposal and block for a given height and round if
// this node has it stored or cached.
func (p *ProposalCache) GetProposal(height int64, round int32) (*types.Proposal, *types.PartSet, bool) {
	cb, parts, _, has := p.getAllState(height, round, true)
	if !has || cb == nil {
		return nil, nil, false
	}
	return &cb.Proposal, parts.Original(), has
}

func (p *ProposalCache) unfinishedHeights() []*proposalData {
	p.pmtx.Lock()

	// We only consider heights strictly higher than the committed height as
	// "in flight". Heights that are already committed are ignored even if they
	// remain cached.
	committedHeight := p.store.Height()
	data, check := make([]*proposalData, 0), make([]*proposalData, 0)
	for height, heightData := range p.proposals {
		if height <= committedHeight {
			continue
		}

		// a committed entry is the only one that matters at its height.
		var prop *proposalData
		for _, pd := range heightData {
			if prop == nil || pd.committed && !prop.committed ||
				pd.committed == prop.committed && pd.compactBlock.Proposal.Round > prop.compactBlock.Proposal.Round {
				prop = pd
			}
		}
		if prop == nil {
			continue
		}

		// Treat catchup proposals as "unfinished" even if all parts are present.
		// This lets the consensus layer know it should skip delayed precommit when
		// replaying cached proposals to catch up. A tip fetched as catch-up is not one.
		if prop.catchup && !prop.behind && !prop.handedOff {
			data = append(data, prop)
		} else {
			check = append(check, prop)
		}
		if prop.committed {
			continue
		}
		// a commit can be for an older round than the newest proposal we hold.
		for _, pd := range heightData {
			if pd != prop && pd.catchup {
				check = append(check, pd)
			}
		}
	}
	p.pmtx.Unlock()
	// a decode holds the part set's lock, so completeness is checked without pmtx.
	for _, prop := range check {
		if !prop.block.IsComplete() {
			data = append(data, prop)
		}
	}
	return data
}

// relevant determines if a height or round is currently actionable. For
// example, passing the height that was already committed is not actionable.
// Passing a round that has already been surpassed is not actionable.
func (p *ProposalCache) relevant(height int64, round int32) bool {
	if height < p.height {
		return false
	}

	if round < p.round {
		return false
	}

	return true
}

// fetching reports whether the scan still fetches the entry at height and round, as
// unfinishedHeights selects it: its height is not stored, and it is the height's committed
// entry, or none is committed and it is a catch-up entry or the height's latest round.
func (p *ProposalCache) fetching(height int64, round int32) bool {
	if height <= p.store.Height() {
		return false
	}
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	prop := p.proposals[height][round]
	if prop == nil || prop.committed {
		return prop != nil
	}
	latest := true
	for r, pd := range p.proposals[height] {
		if pd.committed {
			return false
		}
		latest = latest && r <= round
	}
	return latest || prop.catchup
}

// safeRelevant determines if a have message is relevant in a thread safe way.
func (p *ProposalCache) safeRelevant(height int64, round int32) bool {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	return p.relevant(height, round)
}

// isCatchup reports whether the entry at height and round is a catch-up entry.
func (p *ProposalCache) isCatchup(height int64, round int32) bool {
	_, catchup, _ := p.entryAt(height, round)
	return catchup
}

// entryAt returns the entry at height and round, or nil, and whether it is a catch-up
// entry and a handed-off tip.
func (p *ProposalCache) entryAt(height int64, round int32) (prop *proposalData, catchup, handedOff bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	prop = p.proposals[height][round]
	if prop != nil {
		catchup, handedOff = prop.catchup, prop.handedOff
	}
	return prop, catchup, handedOff
}

// getAllState returns the cached or stored proposal, parts and max requests at height and round.
func (p *ProposalCache) getAllState(height int64, round int32, catchup bool) (*proptypes.CompactBlock, *proptypes.CombinedPartSet, *bits.BitArray, bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()

	if !catchup && !p.relevant(height, round) {
		return nil, nil, nil, false
	}

	cachedProp, _ := p.cachedLocked(height, round)

	var hasStored *types.BlockMeta
	if height < p.height || (catchup && height <= p.store.Height()) {
		hasStored = p.store.LoadBlockMeta(height)
	}

	switch {
	// at a committed height only the committed block is useful: a cached entry for
	// another block must not shadow the store.
	case cachedProp != nil && (hasStored == nil || cachedProp.block.Original().Header().Equals(hasStored.BlockID.PartSetHeader)):
		return cachedProp.compactBlock, cachedProp.block, cachedProp.maxRequests, true
	case hasStored != nil:
		parts, _, err := p.store.LoadPartSet(height)
		if err != nil {
			return nil, nil, nil, false
		}
		cparts := proptypes.NewCombinedPartSetFromOriginal(parts, false)
		return nil, cparts, cparts.BitArray(), true
	default:
		return nil, nil, nil, false
	}
}

// getCachedState returns the cached compact block and part set for a height and
// round. Unlike getAllState, it never reads the block store. committed reports whether
// the height is committed: below the working height, or, for catchup, in the store.
func (p *ProposalCache) getCachedState(height int64, round int32, catchup bool) (cb *proptypes.CompactBlock, parts *proptypes.CombinedPartSet, has bool, committed bool) {
	cb, parts, _, has, committed = p.getCachedStateAndRound(height, round, catchup)
	return cb, parts, has, committed
}

// getCachedStateAndRound is getCachedState that also returns the round the
// entry is cached at.
func (p *ProposalCache) getCachedStateAndRound(height int64, round int32, catchup bool) (cb *proptypes.CompactBlock, parts *proptypes.CombinedPartSet, cachedRound int32, has bool, committed bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()

	committed = height < p.height || (catchup && height <= p.store.Height())
	if !catchup && !p.relevant(height, round) {
		return nil, nil, 0, false, committed
	}
	cachedProp, cachedRound := p.cachedLocked(height, round)
	if cachedProp == nil {
		return nil, nil, 0, false, committed
	}
	return cachedProp.compactBlock, cachedProp.block, cachedRound, true, committed
}

// cachedLocked returns the cached proposal for a height the round it
// is cached at, or nil. A round below -1 selects the latest cached
// round. The caller must hold pmtx.
func (p *ProposalCache) cachedLocked(height int64, round int32) (*proposalData, int32) {
	cachedProps := p.proposals[height]
	if len(cachedProps) == 0 {
		return nil, 0
	}
	if round < -1 {
		var latestRound int32
		for r := range cachedProps {
			if r > latestRound {
				latestRound = r
			}
		}
		round = latestRound
	}
	return cachedProps[round], round
}

// GetCurrentProposal returns the current proposal and block for the current
// height and round.
func (p *ProposalCache) GetCurrentProposal() (*types.Proposal, *proptypes.CombinedPartSet, bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	if p.proposals[p.height] == nil {
		return nil, nil, false
	}
	proposalData, has := p.proposals[p.height][p.round]
	if !has {
		return nil, nil, false
	}
	return &proposalData.compactBlock.Proposal, proposalData.block, true
}

// GetCurrentCompactBlock returns the current compact block for the current
// height and round.
func (p *ProposalCache) GetCurrentCompactBlock() (*proptypes.CompactBlock, *proptypes.CombinedPartSet, bool) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	if p.proposals[p.height] == nil {
		return nil, nil, false
	}
	proposalData, has := p.proposals[p.height][p.round]
	if !has {
		return nil, nil, false
	}
	return proposalData.compactBlock, proposalData.block, true
}

func (p *ProposalCache) DeleteHeight(height int64) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	delete(p.proposals, height)
}

func (p *ProposalCache) DeleteRound(height int64, round int32) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	if p.proposals[height] != nil {
		delete(p.proposals[height], round)
	}
}

// prune deletes all cached compact blocks for heights less than the provided
// height and round.
//
// todo: also prune rounds. this requires prune in the consensus reactor after
// moving rounds.
func (p *ProposalCache) prune(pruneHeight int64) {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	for height := range p.proposals {
		if height < pruneHeight {
			delete(p.proposals, height)
		}
	}
}

// hasCachedRound reports whether a proposal is cached at exactly the given
// height and round.
func (p *ProposalCache) hasCachedRound(height int64, round int32) bool {
	p.pmtx.Lock()
	defer p.pmtx.Unlock()
	_, has := p.proposals[height][round]
	return has
}
