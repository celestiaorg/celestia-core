package propagation

import (
	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/types"
)

// Propagator provides the necessary propagation mechanism for the
// consensus reactor and state.
type Propagator interface {
	GetProposal(height int64, round int32) (*types.Proposal, *types.PartSet, bool)
	ProposeBlock(proposal *types.Proposal, parts *types.PartSet, txs []proptypes.TxMetaData) error
	AddCommitment(height int64, round int32, psh *types.PartSetHeader)
	// MarkCommitted marks the entry at height and round, if it holds the part set psh, as the
	// height's committed block. Unlike AddCommitment, it is called only for a commit.
	MarkCommitted(height int64, round int32, psh *types.PartSetHeader)
	// AddBlock hands over a complete block consensus holds for (height, round).
	AddBlock(height int64, round int32, parts *types.PartSet)
	// AddProposedBlock is AddBlock for our own proposal: it never replaces another block.
	AddProposedBlock(height int64, round int32, parts *types.PartSet)
	Prune(committedHeight int64)
	// SetConsensusState installs the height, round, and proposer atomically so
	// compact blocks are never verified against the proposer of a different
	// round.
	SetConsensusState(height int64, round int32, proposer crypto.PubKey)
	// SetBlockMaxBytes installs the Block.MaxBytes consensus param that
	// applies to the height consensus is entering.
	SetBlockMaxBytes(maxBytes int64)
	// SetAppVersion installs the app version that applies to the height
	// consensus is entering.
	SetAppVersion(appVersion uint64)
	StartProcessing()
	GetPartChan() <-chan types.PartInfo
	GetProposalChan() <-chan ProposalAndSrc
	// IsCatchingUp returns true if the node is catching up on block data
	// (has unfinished heights that need to be downloaded).
	IsCatchingUp() bool
}

type ProposalAndSrc struct {
	Proposal types.Proposal
	From     p2p.ID
}

// PeerStateEditor defines methods for editing peer state from the propagation layer.
// This interface allows the propagation reactor to update peer state without causing
// import cycles with the consensus reactor.
type PeerStateEditor interface {
	// SetHasProposal sets the given proposal as known for the peer.
	SetHasProposal(proposal *types.Proposal)

	// SetHasProposalBlockPart sets the given block part index as known for the peer.
	SetHasProposalBlockPart(height int64, round int32, index int)

	// GetHeight get the peer's height
	GetHeight() int64
}

type noOpPSE struct{}

func (noOpPSE) SetHasProposal(_ *types.Proposal)                {}
func (noOpPSE) SetHasProposalBlockPart(_ int64, _ int32, _ int) {}
func (noOpPSE) GetHeight() int64                                { return 1 }

// NoOpPropagator is a no-operation implementation of the Propagator interface.
// It provides empty implementations of all methods, effectively disabling
// the propagation functionality when used in place of the actual propagation reactor.
type NoOpPropagator struct{}

// NewNoOpPropagator creates a new no-operation Propagator.
func NewNoOpPropagator() *NoOpPropagator {
	return &NoOpPropagator{}
}

var _ Propagator = &NoOpPropagator{}

func (nop *NoOpPropagator) GetProposal(_ int64, _ int32) (*types.Proposal, *types.PartSet, bool) {
	return nil, nil, false
}

func (nop *NoOpPropagator) ProposeBlock(_ *types.Proposal, _ *types.PartSet, _ []proptypes.TxMetaData) error {
	return nil
}

func (nop *NoOpPropagator) AddCommitment(_ int64, _ int32, _ *types.PartSetHeader) {
}

func (nop *NoOpPropagator) MarkCommitted(_ int64, _ int32, _ *types.PartSetHeader) {
}

func (nop *NoOpPropagator) AddBlock(_ int64, _ int32, _ *types.PartSet) {
}

func (nop *NoOpPropagator) AddProposedBlock(_ int64, _ int32, _ *types.PartSet) {
}

func (nop *NoOpPropagator) Prune(_ int64) {
}

func (nop *NoOpPropagator) SetConsensusState(_ int64, _ int32, _ crypto.PubKey) {
}

func (nop *NoOpPropagator) SetBlockMaxBytes(_ int64) {
}

func (nop *NoOpPropagator) SetAppVersion(_ uint64) {
}

func (nop *NoOpPropagator) StartProcessing() {
}

func (nop *NoOpPropagator) GetPartChan() <-chan types.PartInfo {
	return nil
}

func (nop *NoOpPropagator) GetProposalChan() <-chan ProposalAndSrc {
	return nil
}

func (nop *NoOpPropagator) IsCatchingUp() bool {
	return false
}
