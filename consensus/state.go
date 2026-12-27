package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cometbft/cometbft/privval"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"

	"github.com/cometbft/cometbft/consensus/propagation"

	"github.com/cosmos/gogoproto/proto"

	cfg "github.com/cometbft/cometbft/config"
	cstypes "github.com/cometbft/cometbft/consensus/types"
	"github.com/cometbft/cometbft/crypto"
	cmtevents "github.com/cometbft/cometbft/libs/events"
	"github.com/cometbft/cometbft/libs/fail"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/libs/log"
	cmtmath "github.com/cometbft/cometbft/libs/math"
	cmtos "github.com/cometbft/cometbft/libs/os"
	"github.com/cometbft/cometbft/libs/service"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p"
	cmtstate "github.com/cometbft/cometbft/proto/tendermint/state"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
	cmttime "github.com/cometbft/cometbft/types/time"
)

// Consensus sentinel errors
var (
	ErrInvalidProposalSignature   = errors.New("error invalid proposal signature")
	ErrInvalidProposalPOLRound    = errors.New("error invalid proposal POL round")
	ErrAddingVote                 = errors.New("error adding vote")
	ErrSignatureFoundInPastBlocks = errors.New("found signature from the same key")
	ErrProposalTooManyParts       = errors.New("proposal block has too many parts")

	errPubKeyIsNotSet             = errors.New("pubkey is not set. Look for \"Can't get private validator pubkey\" errors")
	errInvalidProposalHeightRound = errors.New("invalid proposal height/round")
)

var msgQueueSize = 20_000

// lateDrainBudget bounds the queued peer messages handled before round 0.
const lateDrainBudget = 20 * time.Millisecond

// badPeerQueueSize bounds the queue of peers to disconnect. Reports are
// dropped when it is full, so it only needs to absorb a short burst.
const badPeerQueueSize = 100

// maxReplayedBlockBytes bounds the total size of our own proposal blocks that
// replay keeps for a height, however many rounds the WAL holds.
const maxReplayedBlockBytes = 256 << 20

// peerError reports a peer that sent a message proving it misbehaved, so the
// reactor can disconnect it.
type peerError struct {
	peerID p2p.ID
	err    error
}

// msgs from the reactor which may update the state
type msgInfo struct {
	Msg    Message `json:"msg"`
	PeerID p2p.ID  `json:"peer_key"`
}

// internally generated messages which may update the state
type timeoutInfo struct {
	Duration time.Duration         `json:"duration"`
	Height   int64                 `json:"height"`
	Round    int32                 `json:"round"`
	Step     cstypes.RoundStepType `json:"step"`
}

func (ti *timeoutInfo) String() string {
	return fmt.Sprintf("%v ; %d/%d %v", ti.Duration, ti.Height, ti.Round, ti.Step)
}

// interface to the mempool
type txNotifier interface {
	TxsAvailable() <-chan struct{}
}

// interface to the evidence pool
type evidencePool interface {
	// reports conflicting votes to the evidence pool to be processed into evidence
	ReportConflictingVotes(voteA, voteB *types.Vote)
}

// State handles execution of the consensus algorithm.
// It processes votes and proposals, and upon reaching agreement,
// commits blocks to the chain and executes them against the application.
// The internal state machine receives input from peers, the internal validator, and from a timer.
type State struct {
	service.BaseService

	// config details
	config        *cfg.ConsensusConfig
	privValidator types.PrivValidator // for signing votes

	// store blocks and commits
	blockStore sm.BlockStore

	// create and execute blocks
	blockExec *sm.BlockExecutor

	// notify us if txs are available
	txNotifier txNotifier

	// add evidence to the pool
	// when it's detected
	evpool evidencePool

	// rsMtx protects only access to fields of rs
	rsMtx cmtsync.RWMutex
	rs    cstypes.RoundState

	// stateMtx protects only access to fields of state
	stateMtx cmtsync.RWMutex
	state    sm.State // State until height-1.

	// mtx protects access to internal fields of State (excluding rs and state!)
	mtx cmtsync.Mutex
	// privValidator pubkey, memoized for the duration of one block
	// to avoid extra requests to HSM
	privValidatorPubKey crypto.PubKey

	// state changes may be triggered by: msgs from peers,
	// msgs from ourself, or by timeouts
	peerMsgQueue     chan msgInfo
	internalMsgQueue chan msgInfo
	timeoutTicker    TimeoutTicker

	// information about about added votes and block parts are written on this channel
	// so statistics can be computed by reactor
	statsMsgQueue chan msgInfo

	// peers that sent provably bad messages are written on this channel so the
	// reactor can disconnect them
	badPeerQueue chan peerError

	// we use eventBus to trigger msg broadcasts in the reactor,
	// and to notify external subscribers, eg. through a websocket
	eventBus *types.EventBus

	// a Write-Ahead Log ensures we can recover from any kind of crash
	// and helps us avoid signing conflicting votes
	wal          WAL
	replayMode   bool // so we don't log signing errors during replay
	doWALCatchup bool // determines if we even try to do the catchup

	// replayedBlocks holds the height's own proposal blocks completed during replay, by round.
	// Their total size is bounded by maxReplayedBlockBytes.
	replayedBlocks map[int32]*types.PartSet

	// lockedBlocks copies a stalled height's locked block for a restart (only_internal_wal only).
	lockedBlocks *lockedBlockWriter

	// for tests where we want to limit the number of transitions the state makes
	nSteps int

	// some functions can be overwritten for testing
	decideProposal        func(height int64, round int32)
	doPrevote             func(height int64, round int32)
	setProposal           func(proposal *types.Proposal) error
	lockedBlockDelay      func() time.Duration
	StartedPrecommitSleep atomic.Bool

	// lastSignedVote is our latest vote handed to internalMsgQueue.
	lastSignedVote *types.Vote

	// closed when we finish shutting down
	done chan struct{}

	// afterPanicFn, if non-nil, is called after onExit when receiveRoutine
	// recovers from a panic, to trigger a full node shutdown.
	afterPanicFn func()

	// synchronous pubsub between consensus state and reactor.
	// state only emits EventNewRoundStep and EventVote
	evsw cmtevents.EventSwitch

	propagator           propagation.Propagator
	newHeightOrRoundChan chan struct{}

	// for reporting metrics
	metrics *Metrics

	// offline state sync height indicating to which height the node synced offline
	offlineStateSyncHeight int64

	// traceClient is used to trace the state machine.
	traceClient trace.Tracer

	// gossipDataEnabled controls whether the gossipDataRoutine should run
	gossipDataEnabled atomic.Bool

	// proposalReceivedTime tracks when the proposal was received for the current height/round
	// Used to calculate the duration until full block is received
	proposalReceivedTime time.Time

	// pacingStarted is set once a local commit has started pacing from its legacy start.
	pacingStarted bool
}

// StateOption sets an optional parameter on the State.
type StateOption func(*State)

// NewState returns a new State.
func NewState(
	config *cfg.ConsensusConfig,
	state sm.State,
	blockExec *sm.BlockExecutor,
	blockStore sm.BlockStore,
	propagator propagation.Propagator,
	txNotifier txNotifier,
	evpool evidencePool,
	options ...StateOption,
) *State {
	cs := &State{
		config:               config,
		blockExec:            blockExec,
		blockStore:           blockStore,
		propagator:           propagator,
		txNotifier:           txNotifier,
		peerMsgQueue:         make(chan msgInfo, msgQueueSize),
		internalMsgQueue:     make(chan msgInfo, msgQueueSize),
		timeoutTicker:        NewTimeoutTicker(),
		statsMsgQueue:        make(chan msgInfo, msgQueueSize),
		badPeerQueue:         make(chan peerError, badPeerQueueSize),
		done:                 make(chan struct{}),
		doWALCatchup:         true,
		wal:                  nilWAL{},
		evpool:               evpool,
		evsw:                 cmtevents.NewEventSwitch(),
		metrics:              NopMetrics(),
		traceClient:          trace.NoOpTracer(),
		newHeightOrRoundChan: make(chan struct{}, 1),
	}
	for _, option := range options {
		option(cs)
	}
	// set function defaults (may be overwritten before calling Start)
	cs.decideProposal = cs.defaultDecideProposal
	cs.doPrevote = cs.defaultDoPrevote
	cs.setProposal = cs.defaultSetProposal
	cs.lockedBlockDelay = cs.defaultLockedBlockDelay

	// We have no votes, so reconstruct LastCommit from SeenCommit.
	if state.LastBlockHeight > 0 {
		// In case of out of band performed statesync, the state store
		// will have a state but no extended commit (as no block has been downloaded).
		// If the height at which the vote extensions are enabled is lower
		// than the height at which we statesync, consensus will panic because
		// it will try to reconstruct the extended commit here.
		if cs.offlineStateSyncHeight != 0 {
			cs.reconstructSeenCommit(state)
		} else {
			cs.reconstructLastCommit(state)
		}
	}

	cs.updateToState(state)

	// NOTE: we do not call scheduleRound0 yet, we do that upon Start()

	cs.BaseService = *service.NewBaseService(nil, "State", cs)

	validators := cs.rs.Validators
	if validators != nil {
		proposer := validators.GetProposer()
		if proposer != nil {
			cs.propagator.SetConsensusState(cs.rs.Height, cs.rs.Round, proposer.PubKey)
		}
	}

	return cs
}

// SetLogger implements Service.
func (cs *State) SetLogger(l log.Logger) {
	cs.BaseService.Logger = l //nolint:staticcheck
	cs.timeoutTicker.SetLogger(l)
}

// SetAfterPanicFn sets a callback that is invoked after onExit when
// receiveRoutine recovers from a panic. This is used to trigger a full
// node shutdown so the process doesn't linger as a zombie.
func (cs *State) SetAfterPanicFn(fn func()) {
	cs.afterPanicFn = fn
}

// SetEventBus sets event bus.
func (cs *State) SetEventBus(b *types.EventBus) {
	cs.eventBus = b
	cs.blockExec.SetEventBus(b)
}

// StateMetrics sets the metrics.
func StateMetrics(metrics *Metrics) StateOption {
	return func(cs *State) { cs.metrics = metrics }
}

// SetTraceClient sets the remote event collector.
func SetTraceClient(ec trace.Tracer) StateOption {
	return func(cs *State) { cs.traceClient = ec }
}

// SetGossipDataEnabled specifies whether the legacy block prop is enabled.
func SetGossipDataEnabled(enabled bool) StateOption {
	return func(cs *State) {
		cs.gossipDataEnabled.Store(enabled)
	}
}

// OfflineStateSyncHeight indicates the height at which the node
// statesync offline - before booting sets the metrics.
func OfflineStateSyncHeight(height int64) StateOption {
	return func(cs *State) { cs.offlineStateSyncHeight = height }
}

// String returns a string.
func (cs *State) String() string {
	// better not to access shared variables
	return "ConsensusState"
}

// GetState returns a copy of the chain state.
func (cs *State) GetState() sm.State {
	cs.stateMtx.RLock()
	defer cs.stateMtx.RUnlock()
	return cs.state.Copy()
}

// GetLastHeight returns the last height committed.
// If there were no blocks, returns 0.
func (cs *State) GetLastHeight() int64 {
	cs.rsMtx.RLock()
	defer cs.rsMtx.RUnlock()
	return cs.rs.Height - 1
}

// GetRoundState returns a shallow copy of the internal consensus state.
func (cs *State) GetRoundState() *cstypes.RoundState {
	cs.rsMtx.RLock()
	rs := cs.rs // copy
	cs.rsMtx.RUnlock()
	return &rs
}

// GetRoundStateJSON returns a json of RoundState.
func (cs *State) GetRoundStateJSON() ([]byte, error) {
	cs.rsMtx.RLock()
	defer cs.rsMtx.RUnlock()
	return cmtjson.Marshal(cs.rs)
}

// GetRoundStateSimpleJSON returns a json of RoundStateSimple
func (cs *State) GetRoundStateSimpleJSON() ([]byte, error) {
	cs.rsMtx.RLock()
	defer cs.rsMtx.RUnlock()
	return cmtjson.Marshal(cs.rs.RoundStateSimple())
}

// GetValidators returns a copy of the current validators.
func (cs *State) GetValidators() (int64, []*types.Validator) {
	cs.stateMtx.RLock()
	defer cs.stateMtx.RUnlock()
	return cs.state.LastBlockHeight, cs.state.Validators.Copy().Validators
}

// SetPrivValidator sets the private validator account for signing votes. It
// immediately requests pubkey and caches it.
func (cs *State) SetPrivValidator(priv types.PrivValidator) {
	cs.mtx.Lock()
	defer cs.mtx.Unlock()

	cs.privValidator = priv

	if err := cs.updatePrivValidatorPubKey(); err != nil {
		cs.Logger.Error("failed to get private validator pubkey", "err", err)
	}
}

// SetTimeoutTicker sets the local timer. It may be useful to overwrite for
// testing.
func (cs *State) SetTimeoutTicker(timeoutTicker TimeoutTicker) {
	cs.mtx.Lock()
	cs.timeoutTicker = timeoutTicker
	cs.mtx.Unlock()
}

// LoadCommit loads the commit for a given height.
func (cs *State) LoadCommit(height int64) *types.Commit {

	if height == cs.blockStore.Height() {
		return cs.blockStore.LoadSeenCommit(height)
	}

	return cs.blockStore.LoadBlockCommit(height)
}

// OnStart loads the latest state via the WAL, and starts the timeout and
// receive routines.
func (cs *State) OnStart() error {
	// We may set the WAL in testing before calling Start, so only OpenWAL if its
	// still the nilWAL.
	if _, ok := cs.wal.(nilWAL); ok {
		if err := cs.loadWalFile(); err != nil {
			return err
		}
	}

	cs.metrics.Height.Set(float64(cs.rs.Height))

	if cs.config.OnlyInternalWal {
		cs.lockedBlocks = newLockedBlockWriter(lockedBlockFile(cs.config), cs.Logger)
	}

	// we need the timeoutRoutine for replay so
	// we don't block on the tick chan.
	// NOTE: we will get a build up of garbage go routines
	// firing on the tockChan until the receiveRoutine is started
	// to deal with them (by that point, at most one will be valid)
	if err := cs.timeoutTicker.Start(); err != nil {
		return err
	}

	// We may have lost some votes if the process crashed reload from consensus
	// log to catchup.
	if cs.doWALCatchup {
		repairAttempted := false

	LOOP:
		for {
			err := cs.catchupReplay(cs.rs.Height)
			switch {
			case err == nil:
				break LOOP

			case !IsDataCorruptionError(err):
				cs.Logger.Error("error on catchup replay; proceeding to start state anyway", "err", err)
				break LOOP

			case repairAttempted:
				return err
			}

			cs.Logger.Error("the WAL file is corrupted; attempting repair", "err", err)

			// 1) prep work
			if err := cs.wal.Stop(); err != nil {
				return err
			}

			repairAttempted = true

			// 2) backup original WAL file
			corruptedFile := fmt.Sprintf("%s.CORRUPTED", cs.config.WalFile())
			if err := cmtos.CopyFile(cs.config.WalFile(), corruptedFile); err != nil {
				return err
			}

			cs.Logger.Debug("backed up WAL file", "src", cs.config.WalFile(), "dst", corruptedFile)

			// 3) try to repair (WAL file will be overwritten!)
			if err := repairWalFile(corruptedFile, cs.config.WalFile()); err != nil {
				cs.Logger.Error("the WAL repair failed", "err", err)
				return err
			}

			cs.Logger.Info("successful WAL repair")

			// reload WAL file
			if err := cs.loadWalFile(); err != nil {
				return err
			}
		}
	}

	if err := cs.evsw.Start(); err != nil {
		return err
	}

	// Double Signing Risk Reduction
	if err := cs.checkDoubleSigningRisk(cs.rs.Height); err != nil {
		return err
	}

	// Sync the propagator with the round state before starting the receive
	// routine. The WAL replay above may have resumed at a later round, so the
	// proposer must come from the round-adjusted validator set. Nothing else
	// mutates cs.rs at this point, and once the receive routine starts, all
	// further updates flow through the consensus state machine, so this value
	// cannot be clobbered by a stale snapshot afterwards.
	cs.rsMtx.RLock()
	height, round := cs.rs.Height, cs.rs.Round
	var proposer *types.Validator
	if cs.rs.Validators != nil {
		proposer = cs.rs.Validators.GetProposer()
	}
	cs.rsMtx.RUnlock()
	// A lock restored by ID is refetched once, for its final round; fillLockFromPropagator
	// takes the bytes. AddCommitment resets the propagator's round, so it goes first.
	if cs.rs.IsLocked() && cs.rs.LockedBlock == nil {
		psh := cs.rs.LockedBlockID.PartSetHeader
		cs.propagator.AddCommitment(height, cs.rs.LockedRound, &psh)
	}
	if proposer != nil {
		cs.propagator.SetConsensusState(height, round, proposer.PubKey)
		// Re-seed after SetConsensusState, which may apply a peer's cached compact block to fill, and
		// before shareBlock, whose parts-only entry would keep our compact block from being sent.
		cs.reseedPropagator()
	}
	cs.shareBlock(cs.rs.LockedRound, cs.rs.LockedBlockParts)
	cs.shareBlock(cs.rs.ValidRound, cs.rs.ValidBlockParts)
	cs.shareReplayedBlocks()

	// now start the receiveRoutine
	go cs.receiveRoutine(0)
	go cs.syncData()

	// schedule the first round!
	// use GetRoundState so we don't race the receiveRoutine for access
	cs.scheduleRound0(cs.GetRoundState())

	return nil
}

// keepReplayedBlock keeps our proposal block of round, then drops the blocks of the lowest
// rounds until the rest fit in maxBytes. The highest round is always kept.
func (cs *State) keepReplayedBlock(round int32, parts *types.PartSet, maxBytes int64) {
	if cs.replayedBlocks == nil {
		cs.replayedBlocks = make(map[int32]*types.PartSet)
	}
	cs.replayedBlocks[round] = parts

	var total int64
	for _, kept := range cs.replayedBlocks {
		total += kept.ByteSize()
	}
	for total > maxBytes && len(cs.replayedBlocks) > 1 {
		lowest := round
		for r := range cs.replayedBlocks {
			lowest = min(lowest, r)
		}
		total -= cs.replayedBlocks[lowest].ByteSize()
		delete(cs.replayedBlocks, lowest)
		cs.Logger.Info("dropped a replayed proposal block to bound memory", "height", cs.rs.Height, "round", lowest)
	}
}

// shareReplayedBlocks serves our replayed proposals, which replaying into a later round dropped,
// to peers locked on one. The lock and valid rounds are kept.
func (cs *State) shareReplayedBlocks() {
	for round, parts := range cs.replayedBlocks {
		if round != cs.rs.LockedRound && round != cs.rs.ValidRound {
			cs.propagator.AddProposedBlock(cs.rs.Height, round, parts)
		}
	}
	cs.replayedBlocks = nil
}

// timeoutRoutine: receive requests for timeouts on tickChan and fire timeouts on tockChan
// receiveRoutine: serializes processing of proposoals, block parts, votes; coordinates state transitions
func (cs *State) startRoutines(maxSteps int) {
	err := cs.timeoutTicker.Start()
	if err != nil {
		cs.Logger.Error("failed to start timeout ticker", "err", err)
		return
	}

	go cs.receiveRoutine(maxSteps)
}

// loadWalFile loads WAL data from file. It overwrites cs.wal.
func (cs *State) loadWalFile() error {
	wal, err := cs.OpenWAL(cs.config.WalFile())
	if err != nil {
		cs.Logger.Error("failed to load state WAL", "err", err)
		return err
	}

	cs.wal = wal
	return nil
}

// OnStop implements service.Service.
func (cs *State) OnStop() {
	if err := cs.evsw.Stop(); err != nil {
		cs.Logger.Error("failed trying to stop eventSwitch", "error", err)
	}

	if err := cs.timeoutTicker.Stop(); err != nil {
		cs.Logger.Error("failed trying to stop timeoutTicket", "error", err)
	}
	// WAL is stopped in receiveRoutine.
}

// Wait waits for the the main routine to return.
// NOTE: be sure to Stop() the event switch and drain
// any event channels or this may deadlock
func (cs *State) Wait() {
	<-cs.done
}

// OpenWAL opens a file to log all consensus messages and timeouts for
// deterministic accountability.
func (cs *State) OpenWAL(walFile string) (WAL, error) {
	wal, err := NewWAL(walFile)
	if err != nil {
		cs.Logger.Error("failed to open WAL", "file", walFile, "err", err)
		return nil, err
	}

	wal.SetLogger(cs.Logger.With("wal", walFile))

	if err := wal.Start(); err != nil {
		cs.Logger.Error("failed to start WAL", "err", err)
		return nil, err
	}

	return wal, nil
}

//------------------------------------------------------------
// Public interface for passing messages into the consensus state, possibly causing a state transition.
// If peerID == "", the msg is considered internal.
// Messages are added to the appropriate queue (peer or internal).
// If the queue is full, the function may block.
// TODO: should these return anything or let callers just use events?

// AddVote inputs a vote.
func (cs *State) AddVote(vote *types.Vote, peerID p2p.ID) (added bool, err error) {
	if peerID == "" {
		cs.internalMsgQueue <- msgInfo{&VoteMessage{vote}, ""}
	} else {
		cs.peerMsgQueue <- msgInfo{&VoteMessage{vote}, peerID}
	}

	// TODO: wait for event?!
	return false, nil
}

// SetProposal inputs a proposal.
func (cs *State) SetProposal(proposal *types.Proposal, peerID p2p.ID) error {
	if peerID == "" {
		cs.internalMsgQueue <- msgInfo{&ProposalMessage{proposal}, ""}
	} else {
		cs.peerMsgQueue <- msgInfo{&ProposalMessage{proposal}, peerID}
	}

	// TODO: wait for event?!
	return nil
}

// AddProposalBlockPart inputs a part of the proposal block.
func (cs *State) AddProposalBlockPart(height int64, round int32, part *types.Part, peerID p2p.ID) error {
	if peerID == "" {
		cs.internalMsgQueue <- msgInfo{&BlockPartMessage{height, round, part}, ""}
	} else {
		cs.peerMsgQueue <- msgInfo{&BlockPartMessage{height, round, part}, peerID}
	}

	// TODO: wait for event?!
	return nil
}

// SetProposalAndBlock inputs the proposal and all block parts.
func (cs *State) SetProposalAndBlock(
	proposal *types.Proposal,
	block *types.Block, //nolint:revive
	parts *types.PartSet,
	peerID p2p.ID,
) error {
	// TODO: Since the block parameter is not used, we should instead expose just a SetProposal method.
	if err := cs.SetProposal(proposal, peerID); err != nil {
		return err
	}

	for i := 0; i < int(parts.Total()); i++ {
		part := parts.GetPart(i)
		if err := cs.AddProposalBlockPart(proposal.Height, proposal.Round, part, peerID); err != nil {
			return err
		}
	}

	return nil
}

//------------------------------------------------------------
// internal functions for managing the state

func (cs *State) updateHeight(height int64) {
	cs.metrics.Height.Set(float64(height))
	cs.rs.Height = height
	cs.wakeSyncData()
}

func (cs *State) updateRoundStep(round int32, step cstypes.RoundStepType) {
	if !cs.replayMode {
		if round != cs.rs.Round || round == 0 && step == cstypes.RoundStepNewRound {
			cs.metrics.MarkRound(cs.rs.Round, cs.rs.StartTime)
		}
		if cs.rs.Step != step {
			cs.metrics.MarkStep(cs.rs.Step)
			schema.WriteRoundState(cs.traceClient, cs.rs.Height, round, step.String())
		}
	}
	cs.rs.Round = round
	cs.rs.Step = step
	cs.wakeSyncData()
}

// wakeSyncData asks syncData to hand consensus the parts the propagator already
// holds for the current proposal. It never blocks.
func (cs *State) wakeSyncData() {
	select {
	case cs.newHeightOrRoundChan <- struct{}{}:
	default:
	}
}

// enterNewRound(height, 0) at cs.StartTime.
func (cs *State) scheduleRound0(rs *cstypes.RoundState) {
	// cs.Logger.Info("scheduleRound0", "now", cmttime.Now(), "startTime", cs.StartTime)
	sleepDuration := rs.StartTime.Sub(cmttime.Now())
	cs.scheduleTimeout(sleepDuration, rs.Height, 0, cstypes.RoundStepNewHeight)
}

// dynamicTimeoutCommit is the app's floor on the height interval; 0 keeps the legacy rule.
func (cs *State) dynamicTimeoutCommit() time.Duration {
	return cs.pacing(cs.state.Timeouts).DynamicTimeoutCommit
}

// pacing returns the app's pacing timeouts or, with legacy_pacing set while the app
// paces dynamically, the configured delayed precommit and no floor. State is unchanged.
func (cs *State) pacing(t cmtstate.TimeoutInfo) cmtstate.TimeoutInfo {
	if cs.legacyPacing(t) {
		t.DelayedPrecommitTimeout = cs.config.LegacyPacingDelayedPrecommitTimeout
		t.DynamicTimeoutCommit = 0
	}
	return t
}

// legacyPacing reports whether legacy_pacing replaces t; it never touches an app that
// does not pace dynamically, so the switch cannot change legacy-paced chains.
func (cs *State) legacyPacing(t cmtstate.TimeoutInfo) bool {
	return cs.config.LegacyPacing && t.DynamicTimeoutCommit > 0
}

// afterTimeoutCommit returns t plus the timeout commit. An app value of 0 falls back
// to config; a legacy_pacing value is used as is, so 0 means no wait.
func (cs *State) afterTimeoutCommit(t time.Time, timeouts cmtstate.TimeoutInfo) time.Time {
	if cs.legacyPacing(timeouts) {
		return t.Add(cs.config.LegacyPacingTimeoutCommit)
	}
	return cs.config.CommitWithCustomTimeout(t, timeouts.TimeoutCommit)
}

// skipTimeoutCommit reports whether all precommits may start round 0 early; never
// under a dynamic timeout commit, whose deadline only +2/3 precommits can cut short.
func (cs *State) skipTimeoutCommit() bool {
	return cs.config.SkipTimeoutCommit && cs.dynamicTimeoutCommit() <= 0
}

// Attempt to schedule a timeout (by sending timeoutInfo on the tickChan)
func (cs *State) scheduleTimeout(duration time.Duration, height int64, round int32, step cstypes.RoundStepType) {
	cs.timeoutTicker.ScheduleTimeout(timeoutInfo{duration, height, round, step})
}

// Propose returns the amount of time to wait for a proposal, using application timeouts
// and falling back to config timeouts if application timeouts are zero
func (cs *State) Propose(round int32) time.Duration {
	timeout := cs.state.Timeouts.TimeoutPropose
	delta := cs.state.Timeouts.TimeoutProposeDelta

	// Fallback to config values if state timeouts are zero
	if timeout == 0 {
		timeout = cs.config.TimeoutPropose
	}
	if delta == 0 {
		delta = cs.config.TimeoutProposeDelta
	}

	return time.Duration(
		timeout.Nanoseconds()+delta.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

// Prevote returns the amount of time to wait for straggler votes after receiving any +2/3 prevotes,
// using application timeouts and falling back to config timeouts if application timeouts are zero
func (cs *State) Prevote(round int32) time.Duration {
	timeout := cs.state.Timeouts.TimeoutPrevote
	delta := cs.state.Timeouts.TimeoutPrevoteDelta

	// Fallback to config values if state timeouts are zero
	if timeout == 0 {
		timeout = cs.config.TimeoutPrevote
	}
	if delta == 0 {
		delta = cs.config.TimeoutPrevoteDelta
	}

	return time.Duration(
		timeout.Nanoseconds()+delta.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

// Precommit returns the amount of time to wait for straggler votes after receiving any +2/3 precommits,
// using application timeouts and falling back to config timeouts if application timeouts are zero
func (cs *State) Precommit(round int32) time.Duration {
	timeout := cs.state.Timeouts.TimeoutPrecommit
	delta := cs.state.Timeouts.TimeoutPrecommitDelta

	// Fallback to config values if state timeouts are zero
	if timeout == 0 {
		timeout = cs.config.TimeoutPrecommit
	}
	if delta == 0 {
		delta = cs.config.TimeoutPrecommitDelta
	}

	return time.Duration(
		timeout.Nanoseconds()+delta.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

// send a msg into the receiveRoutine regarding our own proposal, block part, or vote
func (cs *State) sendInternalMessage(mi msgInfo) {
	select {
	case cs.internalMsgQueue <- mi:
	default:
		// NOTE: using the go-routine means our votes can
		// be processed out of order.
		// TODO: use CList here for strict determinism and
		// attempt push to internalMsgQueue in receiveRoutine
		cs.Logger.Debug("internal msg queue is full; using a go-routine")
		go func() { cs.internalMsgQueue <- mi }()
	}
}

// ReconstructSeenCommit reconstructs the seen commit
// This function is meant to be called after statesync
// that was performed offline as to avoid interfering with vote
// extensions.
func (cs *State) reconstructSeenCommit(state sm.State) {
	votes, err := cs.votesFromSeenCommit(state)
	if err != nil {
		panic(fmt.Sprintf("failed to reconstruct last commit; %s", err))
	}
	cs.rs.LastCommit = votes
}

// Reconstruct the LastCommit from either SeenCommit or the ExtendedCommit. SeenCommit
// and ExtendedCommit are saved along with the block. If VoteExtensions are required
// the method will panic on an absent ExtendedCommit or an ExtendedCommit without
// extension data.
func (cs *State) reconstructLastCommit(state sm.State) {
	extensionsEnabled := state.ConsensusParams.ABCI.VoteExtensionsEnabled(state.LastBlockHeight)
	if !extensionsEnabled {
		cs.reconstructSeenCommit(state)
		return
	}
	votes, err := cs.votesFromExtendedCommit(state)
	if err != nil {
		panic(fmt.Sprintf("failed to reconstruct last extended commit; %s", err))
	}
	cs.rs.LastCommit = votes
}

func (cs *State) votesFromExtendedCommit(state sm.State) (*types.VoteSet, error) {
	ec := cs.blockStore.LoadBlockExtendedCommit(state.LastBlockHeight)
	if ec == nil {
		return nil, fmt.Errorf("extended commit for height %v not found", state.LastBlockHeight)
	}
	if ec.Height != state.LastBlockHeight {
		return nil, fmt.Errorf("heights don't match in votesFromExtendedCommit %v!=%v",
			ec.Height, state.LastBlockHeight)
	}
	vs := ec.ToExtendedVoteSet(state.ChainID, state.LastValidators)
	if !vs.HasTwoThirdsMajority() {
		return nil, errors.New("extended commit does not have +2/3 majority")
	}
	return vs, nil
}

func (cs *State) votesFromSeenCommit(state sm.State) (*types.VoteSet, error) {
	commit := cs.blockStore.LoadSeenCommit(state.LastBlockHeight)
	if commit == nil {
		commit = cs.blockStore.LoadBlockCommit(state.LastBlockHeight)
	}
	if commit == nil {
		return nil, fmt.Errorf("commit for height %v not found", state.LastBlockHeight)
	}
	if commit.Height != state.LastBlockHeight {
		return nil, fmt.Errorf("heights don't match in votesFromSeenCommit %v!=%v",
			commit.Height, state.LastBlockHeight)
	}
	vs := commit.ToVoteSet(state.ChainID, state.LastValidators)
	if !vs.HasTwoThirdsMajority() {
		return nil, errors.New("commit does not have +2/3 majority")
	}
	return vs, nil
}

// Updates State and increments height to match that of state.
// The round becomes 0 and cs.rs.Step becomes cstypes.RoundStepNewHeight.
func (cs *State) updateToState(state sm.State) {
	if cs.rs.CommitRound > -1 && 0 < cs.rs.Height && cs.rs.Height != state.LastBlockHeight {
		panic(fmt.Sprintf(
			"updateToState() expected state height of %v but found %v",
			cs.rs.Height, state.LastBlockHeight,
		))
	}

	if !cs.state.IsEmpty() {
		if cs.state.LastBlockHeight > 0 && cs.state.LastBlockHeight+1 != cs.rs.Height {
			// This might happen when someone else is mutating cs.state.
			// Someone forgot to pass in state.Copy() somewhere?!
			panic(fmt.Sprintf(
				"inconsistent cs.state.LastBlockHeight+1 %v vs cs.rs.Height %v",
				cs.state.LastBlockHeight+1, cs.rs.Height,
			))
		}
		if cs.state.LastBlockHeight > 0 && cs.rs.Height == cs.state.InitialHeight {
			panic(fmt.Sprintf(
				"inconsistent cs.state.LastBlockHeight %v, expected 0 for initial height %v",
				cs.state.LastBlockHeight, cs.state.InitialHeight,
			))
		}

		// If state isn't further out than cs.state, just ignore.
		// This happens when SwitchToConsensus() is called in the reactor.
		// We don't want to reset e.g. the Votes, but we still want to
		// signal the new round step, because other services (eg. txNotifier)
		// depend on having an up-to-date peer state!
		if state.LastBlockHeight <= cs.state.LastBlockHeight {
			cs.Logger.Debug(
				"ignoring updateToState()",
				"new_height", state.LastBlockHeight+1,
				"old_height", cs.state.LastBlockHeight+1,
			)
			cs.newStep()
			return
		}
	}

	// Reset fields based on state.
	validators := state.Validators

	switch {
	case state.LastBlockHeight == 0: // Very first commit should be empty.
		cs.rs.LastCommit = (*types.VoteSet)(nil)
	case cs.rs.CommitRound > -1 && cs.rs.Votes != nil: // Otherwise, use cs.rs.Votes
		if !cs.rs.Votes.Precommits(cs.rs.CommitRound).HasTwoThirdsMajority() {
			panic(fmt.Sprintf(
				"wanted to form a commit, but precommits (H/R: %d/%d) didn't have 2/3+: %v",
				state.LastBlockHeight, cs.rs.CommitRound, cs.rs.Votes.Precommits(cs.rs.CommitRound),
			))
		}

		cs.rs.LastCommit = cs.rs.Votes.Precommits(cs.rs.CommitRound)

	case cs.rs.LastCommit == nil:
		// NOTE: when consensus starts, it has no votes. reconstructLastCommit
		// must be called to reconstruct LastCommit from SeenCommit.
		panic(fmt.Sprintf(
			"last commit cannot be empty after initial block (H:%d)",
			state.LastBlockHeight+1,
		))
	}

	// Next desired block height
	height := state.LastBlockHeight + 1
	if height == 1 {
		height = state.InitialHeight
	}

	// RoundState fields
	cs.updateHeight(height)
	cs.updateRoundStep(0, cstypes.RoundStepNewHeight)

	prevStartTime := cs.rs.StartTime
	if cs.rs.CommitTime.IsZero() {
		// "Now" makes it easier to sync up dev nodes.
		// We add timeoutCommit to allow transactions
		// to be gathered for the first block.
		// And alternative solution that relies on clocks:
		// cs.StartTime = state.LastBlockTime.Add(timeoutCommit)
		if state.LastBlockHeight == 0 {
			// Don't use cs.state.Timeouts.TimeoutCommit because that is zero
			cs.rs.StartTime = cs.afterTimeoutCommit(cmttime.Now(), state.Timeouts)
		} else {
			cs.rs.StartTime = cs.afterTimeoutCommit(cmttime.Now(), cs.state.Timeouts)
		}

	} else {
		if state.LastBlockHeight == 0 {
			cs.rs.StartTime = cs.afterTimeoutCommit(cs.rs.CommitTime, state.Timeouts)
		} else {
			cs.rs.StartTime = cs.afterTimeoutCommit(cs.rs.CommitTime, cs.state.Timeouts)
		}
	}
	cs.applyDynamicTimeoutCommit(prevStartTime, state.LastBlockID, cs.pacing(state.Timeouts).DynamicTimeoutCommit)

	cs.rs.Validators = validators
	cs.rs.Proposal = nil
	cs.rs.ProposalBlock = nil
	cs.rs.ProposalBlockParts = nil
	cs.rs.ProposalBlockNonCanonical = false
	cs.proposalReceivedTime = time.Time{}
	cs.replayedBlocks = nil
	cs.clearLock()
	cs.lockedBlocks.reset()
	cs.rs.ValidRound = -1
	cs.rs.ValidBlock = nil
	cs.rs.ValidBlockParts = nil
	if state.ConsensusParams.ABCI.VoteExtensionsEnabled(height) {
		cs.rs.Votes = cstypes.NewExtendedHeightVoteSet(state.ChainID, height, validators)
	} else {
		cs.rs.Votes = cstypes.NewHeightVoteSet(state.ChainID, height, validators)
	}
	cs.rs.CommitRound = -1
	cs.rs.LastValidators = state.LastValidators
	cs.rs.TriggeredTimeoutPrecommit = false

	cs.state = state
	// Block.MaxBytes can change through governance; keep the propagator's
	// compact block size check on the limit for the new height.
	cs.propagator.SetBlockMaxBytes(state.ConsensusParams.Block.MaxBytes)
	// The app version can change through an upgrade; keep the propagator's
	// compact block signature format on the version for the new height.
	cs.propagator.SetAppVersion(state.Version.Consensus.App)

	// Finally, broadcast RoundState
	cs.newStep()
}

// applyDynamicTimeoutCommit makes the next height start at least dynamic after this height's
// start, measured from the committed proposal's time if that is earlier (we started late), but
// never more than dynamic/2 earlier. It never leaves StartTime in the past. 0 is a no-op.
func (cs *State) applyDynamicTimeoutCommit(prevStartTime time.Time, lastBlockID types.BlockID, dynamic time.Duration) {
	if dynamic <= 0 {
		cs.pacingStarted = false
		return
	}
	now := cmttime.Now()
	// After a restart or our first commit there is no previous start to measure from: keep the
	// legacy start, since measuring from the commit would start a whole interval late (#3643).
	bootstrap := cs.rs.CommitTime.IsZero() || !cs.pacingStarted || prevStartTime.After(cs.rs.CommitTime)
	cs.pacingStarted = !cs.rs.CommitTime.IsZero()
	intervalStart, p := prevStartTime, cs.rs.Proposal
	usesProposalTime := p != nil && !cs.replayMode && !p.BlockID.IsZero() &&
		p.BlockID.Equals(lastBlockID) && p.Timestamp.Before(prevStartTime)
	if usesProposalTime {
		// If the committed proposal was stamped before we started, we were late: measure from its
		// time instead, but at most dynamic/2 earlier, which bounds what a backdated stamp can gain.
		intervalStart = p.Timestamp
		if earliestAllowed := prevStartTime.Add(-dynamic / 2); intervalStart.Before(earliestAllowed) {
			intervalStart = earliestAllowed
		}
	}
	if nextStart := intervalStart.Add(dynamic); !bootstrap && nextStart.After(cs.rs.StartTime) {
		cs.rs.StartTime = nextStart
	}
	wait := cs.rs.StartTime.Sub(now)
	if wait <= 0 {
		// After a slow height, start now rather than carry an expired deadline.
		cs.rs.StartTime, wait = now, 0
	}
	switch {
	case cs.replayMode:
	case bootstrap:
		cs.metrics.PacingBypass.With("reason", "bootstrap").Add(1)
	default:
		cs.metrics.PacingFloorWaitSeconds.Observe(wait.Seconds())
		if wait == 0 {
			cs.metrics.PacingBypass.With("reason", "slow").Add(1)
		}
		if usesProposalTime {
			cs.metrics.PacingBypass.With("reason", "proposal").Add(1)
		}
	}
}

func (cs *State) newStep() {
	rs := cs.rs.RoundStateEvent()
	if err := cs.wal.Write(rs); err != nil {
		cs.Logger.Error("failed writing to WAL", "err", err)
	}

	cs.nSteps++

	// newStep is called by updateToState in NewState before the eventBus is set!
	if cs.eventBus != nil {
		if err := cs.eventBus.PublishEventNewRoundStep(rs); err != nil {
			cs.Logger.Error("failed publishing new round step", "err", err)
		}

		cs.evsw.FireEvent(types.EventNewRoundStep, &cs.rs)
	}
}

//-----------------------------------------
// the main go routines

// receiveRoutine handles messages which may cause state transitions.
// it's argument (n) is the number of messages to process before exiting - use 0 to run forever
// It keeps the RoundState and is the only thing that updates it.
// Updates (state transitions) happen on timeouts, complete proposals, and 2/3 majorities.
// State must be locked before any internal state is updated.
func (cs *State) receiveRoutine(maxSteps int) {
	onExit := func(cs *State) {
		// NOTE: the internalMsgQueue may have signed messages from our
		// priv_val that haven't hit the WAL, but its ok because
		// priv_val tracks LastSig

		cs.lockedBlocks.stop()

		// close wal now that we're done writing to it
		if err := cs.wal.Stop(); err != nil {
			cs.Logger.Error("failed trying to stop WAL", "error", err)
		}

		cs.wal.Wait()
		close(cs.done)
	}

	defer func() {
		if r := recover(); r != nil {
			cs.Logger.Error("CONSENSUS FAILURE!!!", "err", r, "stack", string(debug.Stack()))
			// stop gracefully
			//
			// NOTE: We most probably shouldn't be running any further when there is
			// some unexpected panic. Some unknown error happened, and so we don't
			// know if that will result in the validator signing an invalid thing. It
			// might be worthwhile to explore a mechanism for manual resuming via
			// some console or secure RPC system, but for now, halting the chain upon
			// unexpected consensus bugs sounds like the better option.
			onExit(cs)
			if cs.afterPanicFn != nil {
				cs.afterPanicFn()
			}
		}
	}()

	for {
		if maxSteps > 0 {
			if cs.nSteps >= maxSteps {
				cs.Logger.Debug("reached max steps; exiting receive routine")
				cs.nSteps = 0
				return
			}
		}

		// Handle our own messages before peer messages. Otherwise a quorum of peer
		// precommits queued while we signed can commit the block before our own
		// precommit is added, so peers never receive it for their next LastCommit.
		// Check Quit first so a steady stream of own messages cannot block shutdown.
		select {
		case <-cs.Quit():
			onExit(cs)
			return
		default:
		}
		select {
		case mi := <-cs.internalMsgQueue:
			cs.handleInternalMsg(mi)
			continue
		default:
		}

		rs := cs.rs
		var mi msgInfo

		select {
		case <-cs.txNotifier.TxsAvailable():
			cs.handleTxsAvailable()

		case mi = <-cs.peerMsgQueue:
			cs.handlePeerMsg(mi)

		case mi = <-cs.internalMsgQueue:
			cs.handleInternalMsg(mi)

		case ti := <-cs.timeoutTicker.Chan(): // tockChan:
			if ti.Step == cstypes.RoundStepNewHeight && ti.Height == cs.rs.Height &&
				cs.rs.Step == cstypes.RoundStepNewHeight && cs.dynamicTimeoutCommit() > 0 {
				cs.drainLatePrecommits()
				rs = cs.rs
			}
			if err := cs.wal.Write(ti); err != nil {
				cs.Logger.Error("failed writing to WAL", "err", err)
			}

			// if the timeout is relevant to the rs
			// go to the next step
			cs.handleTimeout(ti, rs)

		case <-cs.Quit():
			onExit(cs)
			return
		}
	}
}

// drainLatePrecommits handles queued messages before round 0 so precommits received
// while the last block executed reach LastCommit. Own votes go first; peer messages
// stop once LastCommit is full or after lateDrainBudget, leaving the rest queued.
func (cs *State) drainLatePrecommits() {
	for n := len(cs.internalMsgQueue); n > 0; n-- {
		cs.handleInternalMsg(<-cs.internalMsgQueue)
	}
	start := time.Now()
	for n := len(cs.peerMsgQueue); n > 0 && cs.rs.LastCommit != nil && !cs.rs.LastCommit.HasAll() &&
		time.Since(start) < lateDrainBudget; n-- {
		cs.handlePeerMsg(<-cs.peerMsgQueue)
	}
}

// handleInternalMsg logs a local message to the WAL and handles it.
func (cs *State) handleInternalMsg(mi msgInfo) {
	cs.writeInternalMsgToWAL(mi)

	if _, ok := mi.Msg.(*VoteMessage); ok {
		// we actually want to simulate failing during
		// the previous WriteSync, but this isn't easy to do.
		// Equivalent would be to fail here and manually remove
		// some bytes from the end of the wal.
		fail.Fail() // XXX
	}

	// handles proposals, block parts, votes
	cs.handleMsg(mi)
}

// handlePeerMsg logs a peer message to the WAL and handles it.
func (cs *State) handlePeerMsg(mi msgInfo) {
	before := cs.rs.Proposal
	if !cs.config.OnlyInternalWal {
		if err := cs.wal.Write(mi); err != nil {
			cs.Logger.Error("failed writing to WAL", "err", err)
		}
	}
	// handles proposals, block parts, votes
	// may generate internal events (votes, complete proposals, 2/3 majorities)
	cs.handleMsg(mi)
	if cs.config.OnlyInternalWal && walPeerMsg(before, cs.rs.Proposal, mi) {
		if err := cs.wal.Write(mi); err != nil {
			cs.Logger.Error("failed writing to WAL", "err", err)
		}
	}
}

// walPeerMsg reports whether only_internal_wal still writes a peer message: a
// proposal handleMsg just accepted, so a restarted node can accept its block's parts again.
func walPeerMsg(before, after *types.Proposal, mi msgInfo) bool {
	m, ok := mi.Msg.(*ProposalMessage)
	return ok && before == nil && after == m.Proposal
}

// writeInternalMsgToWAL persists local messages with per-type durability.
func (cs *State) writeInternalMsgToWAL(mi msgInfo) {
	switch mi.Msg.(type) {
	case *VoteMessage, *ProposalMessage:
		// Signed messages must hit disk before processing.
		if err := cs.wal.WriteSync(mi); err != nil {
			panic(fmt.Errorf(
				"failed to write %v msg to consensus WAL; check your file system and restart the node: %w",
				mi, err,
			))
		}
	case *BlockPartMessage:
		// Unsigned block parts use buffered WAL writes.
		if err := cs.wal.Write(mi); err != nil {
			panic(fmt.Errorf(
				"failed to write %v msg to consensus WAL; check your file system and restart the node: %w",
				mi, err,
			))
		}
	default:
		// New internal message types must be handled explicitly.
		panic(fmt.Errorf("unexpected internal message type: %T", mi.Msg))
	}
}

// state transitions on complete-proposal, 2/3-any, 2/3-one
func (cs *State) handleMsg(mi msgInfo) {
	cs.lockAll()
	defer cs.unlockAll()
	var added bool

	msg, peerID := mi.Msg, mi.PeerID

	// NOTE: the message handlers below log their own failures in place, at a
	// level appropriate to the error, so errors are not handled here.
	switch msg := msg.(type) {
	case *ProposalMessage:
		// will not cause transition.
		// once proposal is set, we can receive block parts
		_ = cs.setProposal(msg.Proposal)

	case *BlockPartMessage:
		// a lock-round part of another block than the current proposal only wakes the lock fill.
		if cs.rs.IsLocked() && cs.rs.LockedBlock == nil && msg.Round == cs.rs.LockedRound &&
			msg.Round != cs.rs.Round && !cs.rs.ProposalBlockParts.HasHeader(cs.rs.LockedBlockID.PartSetHeader) {
			cs.fillLockFromPropagator()
			break
		}
		// if the proposal is complete, we'll enterPrevote or tryFinalizeCommit
		added, _ = cs.addProposalBlockPart(msg, peerID)
		cs.fillLockFromPropagator()

		// We unlock here to yield to any routines that need to read the the RoundState.
		// Previously, this code held the lock from the point at which the final block
		// part was received until the block executed against the application.
		// This prevented the reactor from being able to retrieve the most updated
		// version of the RoundState. The reactor needs the updated RoundState to
		// gossip the now completed block.
		//
		// This code can be further improved by either always operating on a copy
		// of RoundState and only locking when switching out State's copy of
		// RoundState with the updated copy or by emitting RoundState events in
		// more places for routines depending on it to listen for.
		cs.unlockAll()

		cs.lockAll()
		if added && cs.rs.ProposalBlockParts.IsComplete() {
			cs.handleCompleteProposal(msg.Height)
		}

	case *VoteMessage:
		// attempt to add the vote and dupeout the validator if its a duplicate signature
		// if the vote gives us a 2/3-any or 2/3-one, we transition.
		// tryAddVote reports a peer that sent a vote with an invalid signature.
		added, _ = cs.tryAddVote(msg.Vote, peerID)

		// NOTE: the vote is broadcast to peers by the reactor listening
		// for vote events

		// TODO: If rs.Height == vote.Height && rs.Round < vote.Round,
		// the peer is sending us CatchupCommit precommits.
		// We could make note of this and help filter in broadcastHasVoteMessage().

	default:
		cs.Logger.Error("unknown msg type", "type", fmt.Sprintf("%T", msg))
		return
	}

	// Release the locks while sending: statsMsgQueue is drained by the reactor,
	// and blocking on a full queue here would stall the state machine.
	if added {
		cs.unlockAll()
		cs.statsMsgQueue <- mi
		cs.lockAll()
	}
}

func (cs *State) handleTimeout(ti timeoutInfo, rs cstypes.RoundState) {
	cs.Logger.Trace("received tock", "timeout", ti.Duration, "height", ti.Height, "round", ti.Round, "step", ti.Step)

	// timeouts must be for current height, round, step
	if ti.Height != rs.Height || ti.Round < rs.Round || (ti.Round == rs.Round && ti.Step < rs.Step) {
		cs.Logger.Trace("ignoring tock because we are ahead", "height", rs.Height, "round", rs.Round, "step", rs.Step)
		return
	}

	// the timeout will now cause a state transition
	cs.lockAll()
	defer cs.unlockAll()

	switch ti.Step {
	case cstypes.RoundStepNewHeight:
		// NewRound event fired from enterNewRound.
		// XXX: should we fire timeout here (for timeout commit)?
		cs.enterNewRound(ti.Height, 0)

	case cstypes.RoundStepNewRound:
		cs.enterPropose(ti.Height, ti.Round)

	case cstypes.RoundStepPropose:
		if err := cs.eventBus.PublishEventTimeoutPropose(cs.rs.RoundStateEvent()); err != nil {
			cs.Logger.Error("failed publishing timeout propose", "err", err)
		}

		cs.enterPrevote(ti.Height, ti.Round)

	case cstypes.RoundStepPrevoteWait:
		if err := cs.eventBus.PublishEventTimeoutWait(cs.rs.RoundStateEvent()); err != nil {
			cs.Logger.Error("failed publishing timeout wait", "err", err)
		}

		cs.enterPrecommit(ti.Height, ti.Round)

	case cstypes.RoundStepPrecommitWait:
		if err := cs.eventBus.PublishEventTimeoutWait(cs.rs.RoundStateEvent()); err != nil {
			cs.Logger.Error("failed publishing timeout wait", "err", err)
		}

		cs.emitPrecommitTimeoutMetrics(ti.Round)
		cs.enterPrecommit(ti.Height, ti.Round)
		cs.enterNewRound(ti.Height, ti.Round+1)

	default:
		panic(fmt.Sprintf("invalid timeout step: %v", ti.Step))
	}
}

func (cs *State) handleTxsAvailable() {
	cs.lockAll()
	defer cs.unlockAll()

	// We only need to do this for round 0.
	if cs.rs.Round != 0 {
		return
	}

	switch cs.rs.Step {
	case cstypes.RoundStepNewHeight: // timeoutCommit phase
		if cs.needProofBlock(cs.rs.Height) {
			// enterPropose will be called by enterNewRound
			return
		}

		// +1ms to ensure RoundStepNewRound timeout always happens after RoundStepNewHeight
		timeoutCommit := cs.rs.StartTime.Sub(cmttime.Now()) + 1*time.Millisecond
		cs.scheduleTimeout(timeoutCommit, cs.rs.Height, 0, cstypes.RoundStepNewRound)

	case cstypes.RoundStepNewRound: // after timeoutCommit
		cs.enterPropose(cs.rs.Height, 0)
	}
}

//-----------------------------------------------------------------------------
// State functions
// Used internally by handleTimeout and handleMsg to make state transitions

// Enter: `timeoutNewHeight` by startTime (commitTime+timeoutCommit, or the
// dynamic timeout commit deadline if later),
//
//	or, if SkipTimeoutCommit==true, after receiving all precommits from (height,round-1)
//
// Enter: `timeoutPrecommits` after any +2/3 precommits from (height,round-1)
// Enter: +2/3 precommits for nil at (height,round-1)
// Enter: +2/3 prevotes any or +2/3 precommits for block or any from (height, round)
// NOTE: cs.StartTime was already set for height.
func (cs *State) enterNewRound(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	wrongHeight := cs.rs.Height != height
	oldRound := round < cs.rs.Round
	roundStarted := cs.rs.Round == round && cs.rs.Step != cstypes.RoundStepNewHeight
	// Once in the commit step the height is decided, so no later round can start.
	heightDecided := cs.rs.Step == cstypes.RoundStepCommit
	if wrongHeight || oldRound || roundStarted || heightDecided {
		logger.Debug(
			"entering new round with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	if now := cmttime.Now(); cs.rs.StartTime.After(now) {
		// Before the deadline only +2/3 precommits reach round 0 (skipTimeoutCommit is off).
		if round == 0 && cs.dynamicTimeoutCommit() > 0 && !cs.replayMode {
			cs.metrics.PacingBypass.With("reason", "quorum").Add(1)
		}
		logger.Trace("need to set a buffer and log message here for sanity", "start_time", cs.rs.StartTime, "now", now)
	}

	prevHeight, prevRound, prevStep := cs.rs.Height, cs.rs.Round, cs.rs.Step

	// If moving to a new round (not round 0), check if previous proposer missed
	// Only count as miss if proposal was never received (Proposal == nil)
	if round > 0 && cs.rs.Validators != nil && cs.rs.Proposal == nil {
		prevProposer := cs.rs.Validators.GetProposer()
		if prevProposer != nil {
			proposerAddr := prevProposer.Address.String()
			schema.WriteMissedProposal(cs.traceClient, height, prevRound, proposerAddr)
			cs.metrics.ProposerMissedProposals.With("proposer_address", proposerAddr).Add(1)
		}
	}

	// increment validators if necessary
	validators := cs.rs.Validators
	if cs.rs.Round < round {
		validators = validators.Copy()
		validators.IncrementProposerPriority(cmtmath.SafeSubInt32(round, cs.rs.Round))
	}

	// Setup new round
	// we don't fire newStep for this step,
	// but we fire an event, so update the round step first
	cs.updateRoundStep(round, cstypes.RoundStepNewRound)
	cs.rs.Validators = validators
	// If round == 0, we've already reset these upon new height, and meanwhile
	// we might have received a proposal for round 0.
	propAddress := validators.GetProposer().PubKey.Address()
	if round != 0 {
		logger.Info("resetting proposal info", "proposer", propAddress)
		cs.rs.Proposal = nil
		cs.rs.ProposalBlock = nil
		cs.rs.ProposalBlockParts = nil
		cs.rs.ProposalBlockNonCanonical = false
		cs.proposalReceivedTime = time.Time{}
	}

	logger.Debug("entering new round",
		"previous", log.NewLazySprintf("%v/%v/%v", prevHeight, prevRound, prevStep),
		"proposer", propAddress,
	)

	cs.rs.Votes.SetRound(cmtmath.SafeAddInt32(round, 1)) // also track next round (round+1) to allow round-skipping
	cs.rs.TriggeredTimeoutPrecommit = false

	if err := cs.eventBus.PublishEventNewRound(cs.rs.NewRoundEvent()); err != nil {
		cs.Logger.Error("failed publishing new round", "err", err)
	}

	if proposer := cs.rs.Validators.GetProposer(); proposer != nil {
		cs.propagator.SetConsensusState(height, round, proposer.PubKey)
	}

	// Wait for txs to be available in the mempool
	// before we enterPropose in round 0. If the last block changed the app hash,
	// we may need an empty "proof" block, and enterPropose immediately.
	// A proposal held until the dynamic deadline is processed without waiting for txs.
	waitForTxs := cs.config.WaitForTxs() && round == 0 && !cs.needProofBlock(height) &&
		(cs.dynamicTimeoutCommit() <= 0 || !cs.isProposalComplete())
	if waitForTxs {
		if cs.config.CreateEmptyBlocksInterval > 0 {
			cs.scheduleTimeout(cs.config.CreateEmptyBlocksInterval, height, round,
				cstypes.RoundStepNewRound)
		}
	} else {
		cs.enterPropose(height, round)
	}
}

// needProofBlock returns true on the first height (so the genesis app hash is signed right away)
// and where the last block (height-1) caused the app hash to change
func (cs *State) needProofBlock(height int64) bool {
	if height == cs.state.InitialHeight {
		return true
	}

	lastBlockMeta := cs.blockStore.LoadBlockMeta(height - 1)
	if lastBlockMeta == nil {
		// See https://github.com/cometbft/cometbft/issues/370
		cs.Logger.Info("short-circuited needProofBlock", "height", height, "InitialHeight", cs.state.InitialHeight)
		return true
	}

	return !bytes.Equal(cs.state.AppHash, lastBlockMeta.Header.AppHash)
}

// Enter (CreateEmptyBlocks): from enterNewRound(height,round)
// Enter (CreateEmptyBlocks, CreateEmptyBlocksInterval > 0 ):
//
//	after enterNewRound(height,round), after timeout of CreateEmptyBlocksInterval
//
// Enter (!CreateEmptyBlocks) : after enterNewRound(height,round), once txs are in the mempool
func (cs *State) enterPropose(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	if cs.rs.Height != height || round < cs.rs.Round || (cs.rs.Round == round && cstypes.RoundStepPropose <= cs.rs.Step) {
		logger.Debug(
			"entering propose step with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	logger.Debug("entering propose step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	defer func() {
		// Done enterPropose:
		cs.updateRoundStep(round, cstypes.RoundStepPropose)
		cs.newStep()

		// If we have the whole proposal + POL, then goto Prevote now.
		// else, we'll enterPrevote when the rest of the proposal is received (in AddProposalBlockPart),
		// or else after timeoutPropose
		if cs.isProposalComplete() {
			cs.enterPrevote(height, cs.rs.Round)
		}
	}()

	// If we don't get the proposal and all block parts quick enough, enterPrevote
	cs.scheduleTimeout(cs.Propose(round), height, round, cstypes.RoundStepPropose)

	// Nothing more to do if we're not a validator
	if cs.privValidator == nil {
		logger.Debug("node is not a validator")
		return
	}

	logger.Debug("node is a validator")

	if cs.privValidatorPubKey == nil {
		// If this node is a validator & proposer in the current round, it will
		// miss the opportunity to create a block.
		logger.Error("propose step; empty priv validator public key", "err", errPubKeyIsNotSet)
		return
	}

	address := cs.privValidatorPubKey.Address()

	// if not a validator, we're done
	if !cs.rs.Validators.HasAddress(address) {
		logger.Trace("node is not a validator", "addr", address, "vals", cs.rs.Validators)
		return
	}

	if cs.isProposer(address) {
		logger.Debug("propose step; our turn to propose", "proposer", address)
		cs.fillLockFromPropagator() // so a restored lock is re-proposed
		cs.decideProposal(height, round)
	} else {
		logger.Debug("propose step; not our turn to propose", "proposer", cs.rs.Validators.GetProposer().Address)
	}
}

func (cs *State) isProposer(address []byte) bool {
	return bytes.Equal(cs.rs.Validators.GetProposer().Address, address)
}

func (cs *State) defaultDecideProposal(height int64, round int32) {
	var block *types.Block
	var blockParts *types.PartSet

	// Decide on block
	if cs.rs.ValidBlock != nil {
		// If there is valid block, choose that.
		block = cs.rs.ValidBlock

		// set the recovery related fields if using an existing block
		block.FillCachedHashes()

		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		if err != nil {
			cs.Logger.Error("unable to generate the partset from existing block", "error", err)
			return
		}
		blockParts = parts

		// Re-propose the exact parts that received the polka. Validators
		// locked on ValidBlock prevote its original BlockID, so a re-encoding
		// with a different PartSetHeader would split prevotes and stall the
		// height. Re-encoding gives the same parts for any canonically encoded
		// block; it differs only when the original proposer encoded the
		// block non-canonically. The stored parts have no tx positions, so
		// the compact block then carries no tx metadata and peers fetch the
		// parts instead of recovering them from their mempool.
		if !parts.HasHeader(cs.rs.ValidBlockParts.Header()) {
			cs.Logger.Info("re-proposing valid block parts that differ from their re-encoding",
				"height", height, "round", round, "valid_round", cs.rs.ValidRound)
			blockParts = cs.rs.ValidBlockParts
		}
	} else {
		// Create a new proposal block from state/txs from the mempool.
		var err error
		block, blockParts, err = cs.createProposalBlock(context.TODO())
		if err != nil {
			cs.Logger.Error("unable to create proposal block", "error", err)
			return
		} else if block == nil {
			panic("Method createProposalBlock should not provide a nil block without errors")
		}
		cs.metrics.ProposalCreateCount.Add(1)
	}

	// Flush the WAL. Otherwise, we may not recompute the same proposal to sign,
	// and the privValidator will refuse to sign anything.
	if err := cs.wal.FlushAndSync(); err != nil {
		cs.Logger.Error("failed flushing WAL to disk")
	}

	// Make proposal
	propBlockID := types.BlockID{Hash: block.Hash(), PartSetHeader: blockParts.Header()}
	proposal := types.NewProposal(height, round, cs.rs.ValidRound, propBlockID)
	p := proposal.ToProto()
	if err := cs.privValidator.SignProposal(cs.state.ChainID, p); err == nil {
		proposal.Signature = p.Signature

		// Verify whether this proposal corresponds to the returned signature.
		// This fixes the edge case where a KMS, in a sentry setup, returns the signature of a different proposal
		if !cs.privValidatorPubKey.VerifySignature(
			types.ProposalSignBytes(cs.state.ChainID, proposal.ToProto()), proposal.Signature,
		) {
			cs.Logger.Debug("propose step; couldn't verify signature. ignore if this is sentry setup as one of the sentries should have the correct proposal", "height", height, "round", round)
			return
		}

		cs.Logger.Debug("verified proposal signature", "proposal", proposal)
		// TxPos is empty when re-proposing stored ValidBlockParts (see above).
		err = cs.propagator.ProposeBlock(proposal, blockParts, txMetaData(block, blockParts))
		if err != nil {
			cs.Logger.Error("propagation reactor failed to propose the block", "err", err)
			if !cs.gossipDataEnabled.Load() {
				return
			}
		}
		// send proposal and block parts on internal msg queue
		cs.sendInternalMessage(msgInfo{&ProposalMessage{proposal}, ""})

		wg := sync.WaitGroup{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < int(blockParts.Total()); i++ {
				part := blockParts.GetPart(i)
				cs.sendInternalMessage(msgInfo{&BlockPartMessage{cs.rs.Height, cs.rs.Round, part}, ""})
			}
		}()
		wg.Wait()

		cs.Logger.Debug("propagated proposal", "height", height, "round", round, "proposal", proposal)
	} else if !cs.replayMode {
		cs.Logger.Error("propose step; failed signing proposal", "height", height, "round", round, "err", err)
	}
}

// txMetaData returns the propagation metadata of block. It is empty when parts
// carry no tx positions, i.e. did not come from block.MakePartSet.
func txMetaData(block *types.Block, parts *types.PartSet) []proptypes.TxMetaData {
	metaData := make([]proptypes.TxMetaData, len(parts.TxPos))
	hashes := block.CachedHashes()
	for i, pos := range parts.TxPos {
		metaData[i] = proptypes.TxMetaData{
			Start: pos.Start,
			End:   pos.End,
			Hash:  hashes[i],
		}
	}
	return metaData
}

// reseedPropagator hands our replayed proposal back to the propagation reactor, which starts
// empty after a restart. Only the round's proposer can: peers verify the compact block against its key.
func (cs *State) reseedPropagator() {
	rs := &cs.rs
	prop, block := rs.Proposal, rs.ProposalBlock
	if prop == nil || block == nil || prop.Height != rs.Height || prop.Round != rs.Round ||
		cs.privValidatorPubKey == nil || !cs.isProposer(cs.privValidatorPubKey.Address()) {
		return
	}
	block.FillCachedHashes()
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	if err == nil && !parts.HasHeader(prop.BlockID.PartSetHeader) &&
		rs.ProposalBlockParts.HasHeader(prop.BlockID.PartSetHeader) && rs.ProposalBlockParts.IsComplete() {
		// A re-proposed ValidBlock keeps the parts that got the polka, which
		// may differ from its re-encoding; use the replayed parts.
		parts = rs.ProposalBlockParts
	}
	if err != nil || !parts.HasHeader(prop.BlockID.PartSetHeader) {
		cs.Logger.Error("cannot rebuild the replayed proposal's part set", "height", prop.Height, "round", prop.Round, "err", err)
		return
	}
	// A peer's copy of our compact block may already be held without its parts; fill it.
	if _, _, has := cs.propagator.GetProposal(prop.Height, prop.Round); has {
		cs.propagator.AddProposedBlock(prop.Height, prop.Round, parts)
		return
	}
	if err := cs.propagator.ProposeBlock(prop, parts, txMetaData(block, parts)); err != nil {
		cs.Logger.Error("failed to re-seed the propagation reactor", "height", prop.Height, "round", prop.Round, "err", err)
	}
}

// Returns true if the proposal block is complete &&
// (if POLRound was proposed, we have +2/3 prevotes from there).
func (cs *State) isProposalComplete() bool {
	if cs.rs.Proposal == nil || cs.rs.ProposalBlock == nil {
		return false
	}
	// we have the proposal. if there's a POLRound,
	// make sure we have the prevotes from it too
	if cs.rs.Proposal.POLRound < 0 {
		return true
	}
	// if this is false the proposer is lying or we haven't received the POL yet
	return cs.rs.Votes.Prevotes(cs.rs.Proposal.POLRound).HasTwoThirdsMajority()
}

// Create the next block to propose and return it. Returns nil block upon error.
//
// We really only need to return the parts, but the block is returned for
// convenience so we can log the proposal block.
//
// NOTE: keep it side-effect free for clarity.
// CONTRACT: cs.privValidator is not nil.
func (cs *State) createProposalBlock(ctx context.Context) (block *types.Block, blockParts *types.PartSet, err error) {
	if cs.privValidator == nil {
		return nil, nil, errors.New("entered createProposalBlock with privValidator being nil")
	}

	// TODO(sergio): wouldn't it be easier if CreateProposalBlock accepted cs.LastCommit directly?
	var lastExtCommit *types.ExtendedCommit
	switch {
	case cs.rs.Height == cs.state.InitialHeight:
		// We're creating a proposal for the first block.
		// The commit is empty, but not nil.
		lastExtCommit = &types.ExtendedCommit{}

	case cs.rs.LastCommit.HasTwoThirdsMajority():
		// Make the commit from LastCommit
		lastExtCommit = cs.rs.LastCommit.MakeExtendedCommit(cs.state.ConsensusParams.ABCI)

	default: // This shouldn't happen.
		return nil, nil, errors.New("propose step; cannot propose anything without commit for the previous block")
	}

	if cs.privValidatorPubKey == nil {
		// If this node is a validator & proposer in the current round, it will
		// miss the opportunity to create a block.
		return nil, nil, fmt.Errorf("propose step; empty priv validator public key, error: %w", errPubKeyIsNotSet)
	}

	proposerAddr := cs.privValidatorPubKey.Address()

	return cs.blockExec.CreateProposalBlock(ctx, cs.rs.Height, cs.state, lastExtCommit, proposerAddr)
}

// Enter: `timeoutPropose` after entering Propose.
// Enter: proposal block and POL is ready.
// Prevote for LockedBlock if we're locked, or ProposalBlock if valid.
// Otherwise vote nil.
func (cs *State) enterPrevote(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	if cs.rs.Height != height || round < cs.rs.Round || (cs.rs.Round == round && cstypes.RoundStepPrevote <= cs.rs.Step) {
		logger.Debug(
			"entering prevote step with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	logger.Debug("entering prevote step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	// Sign and broadcast vote as necessary
	cs.doPrevote(height, round)

	// Not deferred: a deferred update would drop a Precommit step set by handlePrevoteQuorum.
	cs.updateRoundStep(round, cstypes.RoundStepPrevote)
	cs.newStep()

	// Prevotes collected before this step are otherwise only acted on when our own prevote is
	// added, which never happens if the signer refused it. A queued prevote does it once it is
	// in the WAL; acting first could crash in the precommit delay with that prevote unjournaled.
	if !cs.prevoteQueued(height, round) {
		cs.handlePrevoteQuorum(height, round)
	}
}

// prevoteQueued reports whether our prevote for height/round is signed but not yet added.
func (cs *State) prevoteQueued(height int64, round int32) bool {
	v := cs.lastSignedVote
	return v != nil && v.Type == cmtproto.PrevoteType && v.Height == height && v.Round == round &&
		cs.rs.Votes.Prevotes(round).GetByAddress(v.ValidatorAddress) == nil
}

// handlePrevoteQuorum moves on from the prevote step once +2/3 prevotes are in.
func (cs *State) handlePrevoteQuorum(height int64, round int32) {
	prevotes := cs.rs.Votes.Prevotes(round)
	blockID, ok := prevotes.TwoThirdsMajority()
	if ok && (cs.isProposalComplete() || len(blockID.Hash) == 0) {
		cs.enterPrecommit(height, round)
	} else if prevotes.HasTwoThirdsAny() {
		cs.enterPrevoteWait(height, round)
	}
}

func (cs *State) defaultDoPrevote(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	// If a block is locked, prevote that.
	if cs.rs.IsLocked() {
		logger.Debug("prevote step; already locked on a block; prevoting locked block")
		cs.signAddVote(cmtproto.PrevoteType, cs.rs.LockedBlockID.Hash, cs.rs.LockedBlockID.PartSetHeader, nil)
		return
	}

	// If ProposalBlock is nil, prevote nil.
	if cs.rs.ProposalBlock == nil {
		logger.Debug("prevote step: ProposalBlock is nil")
		cs.signAddVote(cmtproto.PrevoteType, nil, types.PartSetHeader{}, nil)
		return
	}

	// If the parts are not the block's canonical encoding, prevote nil.
	if cs.rs.ProposalBlockNonCanonical {
		logger.Error("prevote step: proposal block parts are not the canonical block encoding; prevoting nil")
		cs.signAddVote(cmtproto.PrevoteType, nil, types.PartSetHeader{}, nil)
		return
	}

	// Validate proposal block, from consensus' perspective
	err := cs.blockExec.ValidateBlock(cs.state, cs.rs.ProposalBlock)
	if err != nil {
		// ProposalBlock is invalid, prevote nil.
		logger.Error("prevote step: consensus deems this block invalid; prevoting nil",
			"err", err)
		cs.signAddVote(cmtproto.PrevoteType, nil, types.PartSetHeader{}, nil)
		return
	}

	/*
		Before prevoting on the block received from the proposer for the current round and height,
		we request the Application, via `ProcessProposal` ABCI call, to confirm that the block is
		valid. If the Application does not accept the block, consensus prevotes `nil`.

		WARNING: misuse of block rejection by the Application can seriously compromise
		the liveness properties of consensus.
		Please see `PrepareProosal`-`ProcessProposal` coherence and determinism properties
		in the ABCI++ specification.
	*/

	proposalBlock, initialHeight := cs.rs.ProposalBlock, cs.state.InitialHeight
	schema.WriteABCI(cs.traceClient, schema.ProcessProposalStart, height, round)
	cs.unlockAll()
	isAppValid, err := cs.blockExec.ProcessProposal(proposalBlock, initialHeight)
	if err != nil {
		cs.lockAll()
		panic(fmt.Sprintf(
			"state machine returned an error (%v) when calling ProcessProposal", err,
		))
	}
	cs.lockAll()
	schema.WriteABCI(cs.traceClient, schema.ProcessProposalEnd, height, round)
	cs.metrics.MarkProposalProcessed(isAppValid)

	// Vote nil if the Application rejected the block
	if !isAppValid {
		logger.Error("prevote step: state machine rejected a proposed block; this should not happen:"+
			"the proposer may be misbehaving; prevoting nil", "err", err)
		cs.signAddVote(cmtproto.PrevoteType, nil, types.PartSetHeader{}, nil)

		// save block as a json
		timestamp := time.Now().Format("20060102-150405.000")
		err := types.SaveBlockToFile(
			filepath.Join(cs.config.RootDir, "data", "debug"),
			fmt.Sprintf("%s-%d-%s_faulty_proposal.json",
				cs.state.ChainID,
				cs.rs.ProposalBlock.Height,
				timestamp,
			),
			cs.rs.ProposalBlock,
		)
		if err != nil {
			cs.Logger.Error("failed to save faulty proposal block", "err", err.Error())
		}

		return
	}

	// Prevote cs.rs.ProposalBlock
	// NOTE: the proposal signature is validated when it is received,
	// and the proposal block parts are validated as they are received (against the merkle hash in the proposal)
	logger.Debug("prevote step: ProposalBlock is valid")
	cs.signAddVote(cmtproto.PrevoteType, cs.rs.ProposalBlock.Hash(), cs.rs.ProposalBlockParts.Header(), nil)
}

// Enter: any +2/3 prevotes at next round.
func (cs *State) enterPrevoteWait(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	if cs.rs.Height != height || round < cs.rs.Round || (cs.rs.Round == round && cstypes.RoundStepPrevoteWait <= cs.rs.Step) {
		logger.Debug(
			"entering prevote wait step with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	if !cs.rs.Votes.Prevotes(round).HasTwoThirdsAny() {
		panic(fmt.Sprintf(
			"entering prevote wait step (%v/%v), but prevotes does not have any +2/3 votes",
			height, round,
		))
	}

	logger.Debug("entering prevote wait step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	defer func() {
		// Done enterPrevoteWait:
		cs.updateRoundStep(round, cstypes.RoundStepPrevoteWait)
		cs.newStep()
	}()

	// Wait for some more prevotes; enterPrecommit
	cs.scheduleTimeout(cs.Prevote(round), height, round, cstypes.RoundStepPrevoteWait)
}

// Enter: `timeoutPrevote` after any +2/3 prevotes.
// Enter: `timeoutPrecommit` after any +2/3 precommits.
// Enter: +2/3 precomits for block or nil.
// Lock & precommit the ProposalBlock if we have enough prevotes for it (a POL in this round)
// else, unlock an existing lock and precommit nil if +2/3 of prevotes were nil,
// else, precommit nil otherwise.
func (cs *State) enterPrecommit(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	wrongHeight := cs.rs.Height != height
	oldRound := round < cs.rs.Round
	precommitStarted := cs.rs.Round == round && cstypes.RoundStepPrecommit <= cs.rs.Step
	// The commit step is final for this height.
	heightDecided := cs.rs.Step == cstypes.RoundStepCommit
	if wrongHeight || oldRound || precommitStarted || heightDecided {
		logger.Debug(
			"entering precommit step with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	if cs.StartedPrecommitSleep.CompareAndSwap(false, true) {
		waitTime := cs.precommitDelay()
		logger.Debug("delaying precommit", "delay", waitTime)
		cs.unlockAll()
		t := time.NewTimer(waitTime)
		select {
		case <-cs.Quit():
			cs.lockAll()
			return
		case <-t.C:
		}
		cs.lockAll()
		cs.StartedPrecommitSleep.Store(false)
	} else {
		logger.Debug("already entered precommit delay")
		// if any other routine tries to enter precommit, we just return
		return
	}

	logger.Debug("entering precommit step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	defer func() {
		// Done enterPrecommit:
		cs.updateRoundStep(round, cstypes.RoundStepPrecommit)
		cs.newStep()
	}()

	// check for a polka
	blockID, ok := cs.rs.Votes.Prevotes(round).TwoThirdsMajority()

	// If we don't have a polka, we must precommit nil.
	if !ok {
		if cs.rs.IsLocked() {
			logger.Debug("precommit step; no +2/3 prevotes during enterPrecommit while we are locked; precommitting nil")
		} else {
			logger.Debug("precommit step; no +2/3 prevotes during enterPrecommit; precommitting nil")
		}

		cs.signAddVote(cmtproto.PrecommitType, nil, types.PartSetHeader{}, nil)
		return
	}

	// At this point +2/3 prevoted for a particular block or nil.
	if err := cs.eventBus.PublishEventPolka(cs.rs.RoundStateEvent()); err != nil {
		logger.Error("failed publishing polka", "err", err)
	}

	// the latest POLRound should be this round.
	polRound, _ := cs.rs.Votes.POLInfo()
	if polRound < round {
		panic(fmt.Sprintf("this POLRound should be %v but got %v", round, polRound))
	}

	// Replay can resume below a restored lock's round: an older polka must not move the lock.
	if cs.rs.IsLocked() && round < cs.rs.LockedRound {
		logger.Debug("precommit step; polka below the locked round; precommitting nil", "locked_round", cs.rs.LockedRound)
		cs.signAddVote(cmtproto.PrecommitType, nil, types.PartSetHeader{}, nil)
		return
	}

	// +2/3 prevoted nil. Unlock and precommit nil.
	if len(blockID.Hash) == 0 {
		unlocked := cs.unlock()
		if !unlocked {
			logger.Debug("precommit step; +2/3 prevoted for nil")
		} else {
			logger.Debug("precommit step; +2/3 prevoted for nil; unlocking")

			if err := cs.eventBus.PublishEventUnlock(cs.rs.RoundStateEvent()); err != nil {
				logger.Error("failed publishing event unlock", "err", err)
			}
		}

		cs.signAddVote(cmtproto.PrecommitType, nil, types.PartSetHeader{}, nil)
		if unlocked {
			cs.writeLockInfo()
		}
		return
	}

	// At this point, +2/3 prevoted for a particular block.

	// If we're already locked on that block, precommit it, and update the LockedRound
	if cs.rs.IsLocked() && cs.rs.LockedBlockID.Equals(blockID) {
		logger.Debug("precommit step; +2/3 prevoted locked block; relocking")
		cs.lockOn(round, blockID, cs.rs.LockedBlockTime, cs.rs.LockedBlock, cs.rs.LockedBlockParts)

		if err := cs.eventBus.PublishEventRelock(cs.rs.RoundStateEvent()); err != nil {
			logger.Error("failed publishing event relock", "err", err)
		}

		cs.signAddVote(cmtproto.PrecommitType, blockID.Hash, blockID.PartSetHeader, cs.rs.LockedBlock)
		cs.writeLockInfo()
		return
	}

	// If +2/3 prevoted for proposal block, stage and precommit it, unless its
	// parts are not the canonical encoding. Such a block is never locked or
	// precommitted: it is treated like a polka for a block we do not have.
	if cs.useHeldBlock(round, blockID) && !cs.rs.ProposalBlockNonCanonical {
		logger.Debug("precommit step; +2/3 prevoted proposal block; locking", "hash", blockID.Hash)

		// Validate the block.
		if err := cs.blockExec.ValidateBlock(cs.state, cs.rs.ProposalBlock); err != nil {
			panic(fmt.Sprintf("precommit step; +2/3 prevoted for an invalid block: %v", err))
		}

		cs.lockOn(round, blockID, cs.rs.ProposalBlock.Time, cs.rs.ProposalBlock, cs.rs.ProposalBlockParts)

		if err := cs.eventBus.PublishEventLock(cs.rs.RoundStateEvent()); err != nil {
			logger.Error("failed publishing event lock", "err", err)
		}

		cs.signAddVote(cmtproto.PrecommitType, blockID.Hash, blockID.PartSetHeader, cs.rs.ProposalBlock)
		cs.writeLockInfo()
		return
	}

	// There was a polka in this round for a block (or a part set) we don't have.
	// Fetch that block, unlock, and precommit nil.
	// The +2/3 prevotes for this round is the POL for our unlock.
	logger.Debug("precommit step; +2/3 prevotes for a block we do not have; voting nil", "block_id", blockID)

	unlocked := cs.unlock()

	if !cs.rs.ProposalBlockParts.HasHeader(blockID.PartSetHeader) {
		cs.rs.ProposalBlock = nil
		cs.rs.ProposalBlockNonCanonical = false
		cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(blockID.PartSetHeader, types.BlockPartSizeBytes)
		psh := cs.rs.ProposalBlockParts.Header()
		cs.propagator.AddCommitment(height, round, &psh)
	} else if !cs.useHeldBlock(round, blockID) {
		cs.fetchUnknownBlock(round, blockID.PartSetHeader)
	}

	if err := cs.eventBus.PublishEventUnlock(cs.rs.RoundStateEvent()); err != nil {
		logger.Error("failed publishing event unlock", "err", err)
	}

	cs.signAddVote(cmtproto.PrecommitType, nil, types.PartSetHeader{}, nil)
	if unlocked {
		cs.writeLockInfo()
	}
}

// Enter: any +2/3 precommits for next round.
func (cs *State) enterPrecommitWait(height int64, round int32) {
	logger := cs.Logger.With("height", height, "round", round)

	// the commit step is final for this height, even when the commit was for an earlier round.
	if cs.rs.Height != height || round < cs.rs.Round || cs.rs.Step == cstypes.RoundStepCommit ||
		(cs.rs.Round == round && cs.rs.TriggeredTimeoutPrecommit) {
		logger.Debug(
			"entering precommit wait step with invalid args",
			"triggered_timeout", cs.rs.TriggeredTimeoutPrecommit,
			"current", log.NewLazySprintf("%v/%v", cs.rs.Height, cs.rs.Round),
		)
		return
	}

	if !cs.rs.Votes.Precommits(round).HasTwoThirdsAny() {
		panic(fmt.Sprintf(
			"entering precommit wait step (%v/%v), but precommits does not have any +2/3 votes",
			height, round,
		))
	}

	logger.Debug("entering precommit wait step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	defer func() {
		// Done enterPrecommitWait:
		cs.rs.TriggeredTimeoutPrecommit = true
		cs.updateRoundStep(round, cstypes.RoundStepPrecommitWait)
		cs.newStep()
	}()

	// wait for some more precommits; enterNewRound
	cs.scheduleTimeout(cs.Precommit(round), height, round, cstypes.RoundStepPrecommitWait)
}

// Enter: +2/3 precommits for block
func (cs *State) enterCommit(height int64, commitRound int32) {
	logger := cs.Logger.With("height", height, "commit_round", commitRound)

	if cs.rs.Height != height || cstypes.RoundStepCommit <= cs.rs.Step {
		logger.Debug(
			"entering commit step with invalid args",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	logger.Debug("entering commit step", "current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step))

	defer func() {
		// Done enterCommit:
		// keep cs.rs.Round the same, commitRound points to the right Precommits set.
		cs.updateRoundStep(cs.rs.Round, cstypes.RoundStepCommit)
		cs.rs.CommitRound = commitRound
		cs.rs.CommitTime = cmttime.Now()
		cs.newStep()

		// Maybe finalize immediately.
		cs.tryFinalizeCommit(height)
	}()

	blockID, ok := cs.rs.Votes.Precommits(commitRound).TwoThirdsMajority()
	if !ok {
		panic("RunActionCommit() expects +2/3 precommits")
	}

	// If we don't have the block being committed, set up to get it.
	if !cs.useHeldBlock(commitRound, blockID) {
		// Whatever block we were holding was not built from the part set being
		// committed, so it cannot be the block to finalize even if it happens
		// to hash to blockID.Hash. Drop it before announcing the new round
		// state and wait for the committed parts.
		cs.rs.ProposalBlock = nil
		cs.rs.ProposalBlockNonCanonical = false

		if !cs.rs.ProposalBlockParts.HasHeader(blockID.PartSetHeader) {
			logger.Info(
				"commit is for a block we do not know about; set ProposalBlock=nil",
				"proposal", log.NewLazyBlockHash(cs.rs.ProposalBlock),
				"commit", blockID.Hash,
			)

			// We're getting the wrong block.
			// Set up ProposalBlockParts and keep waiting.
			cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(blockID.PartSetHeader, types.BlockPartSizeBytes)
			psh := blockID.PartSetHeader
			cs.propagator.AddCommitment(height, commitRound, &psh)

			if err := cs.eventBus.PublishEventValidBlock(cs.rs.RoundStateEvent()); err != nil {
				logger.Error("failed publishing valid block", "err", err)
			}

			cs.evsw.FireEvent(types.EventValidBlock, &cs.rs)
		} else {
			// Always register the commit. A replay can restore the header
			// while the propagator holds no entry, and an incomplete entry
			// of an older round is only fetched once AddCommitment marks it
			// for catch-up. For an entry that is complete or already marked,
			// the call changes nothing.
			psh := blockID.PartSetHeader
			cs.propagator.AddCommitment(height, commitRound, &psh)
		}
	}
}

// If we have the block AND +2/3 commits for it, finalize.
func (cs *State) tryFinalizeCommit(height int64) {
	logger := cs.Logger.With("height", height)

	if cs.rs.Height != height {
		panic(fmt.Sprintf("tryFinalizeCommit() cs.rs.Height: %v vs height: %v", cs.rs.Height, height))
	}

	blockID, ok := cs.rs.Votes.Precommits(cs.rs.CommitRound).TwoThirdsMajority()
	if !ok || len(blockID.Hash) == 0 {
		logger.Error("failed attempt to finalize commit; there was no +2/3 majority or +2/3 was for nil")
		return
	}

	if !cs.rs.ProposalBlock.HashesTo(blockID.Hash) {
		// TODO: this happens every time if we're not a validator (ugly logs)
		// TODO: ^^ wait, why does it matter that we're a validator?
		logger.Debug(
			"failed attempt to finalize commit; we do not have the commit block",
			"proposal_block", log.NewLazyBlockHash(cs.rs.ProposalBlock),
			"commit_block", blockID.Hash,
		)
		return
	}

	// Hashing to blockID.Hash is not on its own enough to finalize: the part
	// set we hold must also be the committed one, and it must be complete.
	// finalizeCommit asserts both and panics otherwise, and the block store
	// panics when handed an incomplete part set. Wait instead: as the missing
	// parts arrive, addProposalBlockPart decodes the block and calls back in
	// here via handleCompleteProposal.
	if !cs.rs.ProposalBlockParts.HasHeader(blockID.PartSetHeader) || !cs.rs.ProposalBlockParts.IsComplete() {
		logger.Debug(
			"failed attempt to finalize commit; we do not have the complete commit block parts",
			"proposal_block", log.NewLazyBlockHash(cs.rs.ProposalBlock),
			"commit_block", blockID.Hash,
		)
		return
	}

	cs.finalizeCommit(height)
}

// Increment height and goto cstypes.RoundStepNewHeight
func (cs *State) finalizeCommit(height int64) {
	logger := cs.Logger.With("height", height)

	if cs.rs.Height != height || cs.rs.Step != cstypes.RoundStepCommit {
		logger.Debug(
			"entering finalize commit step",
			"current", log.NewLazySprintf("%v/%v/%v", cs.rs.Height, cs.rs.Round, cs.rs.Step),
		)
		return
	}

	cs.calculatePrevoteMessageDelayMetrics()
	cs.calculatePrecommitMessageDelayMetrics()

	blockID, ok := cs.rs.Votes.Precommits(cs.rs.CommitRound).TwoThirdsMajority()
	block, blockParts := cs.rs.ProposalBlock, cs.rs.ProposalBlockParts

	if !ok {
		panic("cannot finalize commit; commit does not have 2/3 majority")
	}
	if !blockParts.HasHeader(blockID.PartSetHeader) {
		panic("expected ProposalBlockParts header to be commit header")
	}
	if !block.HashesTo(blockID.Hash) {
		panic("cannot finalize commit; proposal block does not hash to commit hash")
	}

	if err := cs.blockExec.ValidateBlock(cs.state, block); err != nil {
		panic(fmt.Errorf("+2/3 committed an invalid block: %w", err))
	}

	logger.Info(
		"finalizing commit of block",
		"hash", log.NewLazyBlockHash(block),
		"root", block.AppHash,
		"num_txs", len(block.Txs),
	)
	logger.Debug("committed block", "block", log.NewLazySprintf("%v", block))

	fail.Fail() // XXX

	// Save to blockStore.
	var seenCommit *types.Commit
	if cs.blockStore.Height() < block.Height {
		// NOTE: the seenCommit is local justification to commit this block,
		// but may differ from the LastCommit included in the next block
		seenExtendedCommit := cs.rs.Votes.Precommits(cs.rs.CommitRound).MakeExtendedCommit(cs.state.ConsensusParams.ABCI)
		seenCommit = seenExtendedCommit.ToCommit()
		cs.unlockAll()
		if cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(block.Height) {
			cs.blockStore.SaveBlockWithExtendedCommit(block, blockParts, seenExtendedCommit)
		} else {
			cs.blockStore.SaveBlock(block, blockParts, seenExtendedCommit.ToCommit())
		}
		cs.lockAll()
	} else {
		// Happens during replay if we already saved the block but didn't commit
		logger.Debug("calling finalizeCommit on already stored block", "height", block.Height)
	}

	fail.Fail() // XXX

	// Write EndHeightMessage{} for this height, implying that the blockstore
	// has saved the block.
	//
	// If we crash before writing this EndHeightMessage{}, we will recover by
	// running ApplyBlock during the ABCI handshake when we restart.  If we
	// didn't save the block to the blockstore before writing
	// EndHeightMessage{}, we'd have to change WAL replay -- currently it
	// complains about replaying for heights where an #ENDHEIGHT entry already
	// exists.
	//
	// Either way, the State should not be resumed until we
	// successfully call ApplyBlock (ie. later here, or in Handshake after
	// restart).
	endMsg := EndHeightMessage{height}
	if err := cs.wal.WriteSync(endMsg); err != nil { // NOTE: fsync
		panic(fmt.Sprintf(
			"failed to write %v msg to consensus WAL due to %v; check your file system and restart the node",
			endMsg, err,
		))
	}

	fail.Fail() // XXX

	// Create a copy of the state for staging and an event cache for txs.
	stateCopy := cs.state.Copy()

	schema.WriteABCI(cs.traceClient, schema.CommitStart, height, 0)

	// Execute and commit the block, update and save the state, and update the mempool.
	// We use apply verified block here because we have verified the block in this function already.
	// NOTE The block.AppHash won't reflect these txs until the next block.
	cs.unlockAll()
	stateCopy, err := cs.blockExec.ApplyVerifiedBlock(
		stateCopy,
		types.BlockID{
			Hash:          block.Hash(),
			PartSetHeader: blockParts.Header(),
		},
		block,
		seenCommit,
	)
	cs.lockAll()
	if err != nil {
		panic(fmt.Sprintf("failed to apply block; error %v", err))
	}

	schema.WriteABCI(cs.traceClient, schema.CommitEnd, height, 0)

	fail.Fail() // XXX

	// must be called before we update state
	cs.recordMetrics(height, block)

	// NewHeightStep!
	cs.updateToState(stateCopy)

	fail.Fail() // XXX

	// Private validator might have changed it's key pair => refetch pubkey.
	if err := cs.updatePrivValidatorPubKey(); err != nil {
		logger.Error("failed to get private validator pubkey", "err", err)
	}

	// prune the propagation reactor. The next height's round state is
	// installed atomically when enterNewRound(height+1, 0) runs.
	cs.propagator.Prune(height)

	// cs.StartTime is already set.
	// Schedule Round0 to start soon.
	cs.scheduleRound0(&cs.rs)

	// By here,
	// * cs.rs.Height has been increment to height+1
	// * cs.rs.Step is now cstypes.RoundStepNewHeight
	// * cs.StartTime is set to when we will start round0.
}

func (cs *State) recordMetrics(height int64, block *types.Block) {
	cs.metrics.Validators.Set(float64(cs.rs.Validators.Size()))
	cs.metrics.ValidatorsPower.Set(float64(cs.rs.Validators.TotalVotingPower()))

	var (
		missingValidators      int
		missingValidatorsPower int64
	)
	// height=0 -> MissingValidators and MissingValidatorsPower are both 0.
	// Remember that the first LastCommit is intentionally empty, so it's not
	// fair to increment missing validators number.
	if height > cs.state.InitialHeight {
		// Sanity check that commit size matches validator set size - only applies
		// after first block.
		var (
			commitSize = block.LastCommit.Size()
			valSetLen  = len(cs.rs.LastValidators.Validators)
			address    types.Address
		)
		if commitSize != valSetLen {
			panic(fmt.Sprintf("commit size (%d) doesn't match valset length (%d) at height %d\n\n%v\n\n%v",
				commitSize, valSetLen, block.Height, block.LastCommit.Signatures, cs.rs.LastValidators.Validators))
		}

		if cs.privValidator != nil {
			if cs.privValidatorPubKey == nil {
				// Metrics won't be updated, but it's not critical.
				cs.Logger.Error(fmt.Sprintf("recordMetrics: %v", errPubKeyIsNotSet))
			} else {
				address = cs.privValidatorPubKey.Address()
			}
		}

		for i, val := range cs.rs.LastValidators.Validators {
			commitSig := block.LastCommit.Signatures[i]
			if commitSig.BlockIDFlag == types.BlockIDFlagAbsent {
				missingValidators++
				missingValidatorsPower += val.VotingPower
			}

			if bytes.Equal(val.Address, address) {
				label := []string{
					"validator_address", val.Address.String(),
				}
				cs.metrics.ValidatorPower.With(label...).Set(float64(val.VotingPower))
				if commitSig.BlockIDFlag == types.BlockIDFlagCommit {
					cs.metrics.ValidatorLastSignedHeight.With(label...).Set(float64(height))
				} else {
					cs.metrics.ValidatorMissedBlocks.With(label...).Add(float64(1))
				}
			}

		}
	}
	cs.metrics.MissingValidators.Set(float64(missingValidators))
	cs.metrics.MissingValidatorsPower.Set(float64(missingValidatorsPower))

	// NOTE: byzantine validators power and count is only for consensus evidence i.e. duplicate vote
	var (
		byzantineValidatorsPower = int64(0)
		byzantineValidatorsCount = int64(0)
	)
	for _, ev := range block.Evidence.Evidence {
		if dve, ok := ev.(*types.DuplicateVoteEvidence); ok {
			if _, val := cs.rs.Validators.GetByAddress(dve.VoteA.ValidatorAddress); val != nil {
				byzantineValidatorsCount++
				byzantineValidatorsPower += val.VotingPower
			}
		}
	}
	cs.metrics.ByzantineValidators.Set(float64(byzantineValidatorsCount))
	cs.metrics.ByzantineValidatorsPower.Set(float64(byzantineValidatorsPower))

	if height > 1 {
		lastBlockMeta := cs.blockStore.LoadBlockMeta(height - 1)
		if lastBlockMeta != nil {
			elapsedTime := block.Time.Sub(lastBlockMeta.Header.Time).Seconds()
			cs.metrics.BlockIntervalSeconds.Observe(elapsedTime)
			cs.metrics.BlockTimeSeconds.Set(elapsedTime)
		}
	}

	blockSize := block.Size()

	// trace some metadata about the block
	schema.WriteBlockSummary(cs.traceClient, block, blockSize)

	cs.metrics.NumTxs.Set(float64(len(block.Data.Txs)))   //nolint:staticcheck
	cs.metrics.TotalTxs.Add(float64(len(block.Data.Txs))) //nolint:staticcheck
	cs.metrics.BlockSizeBytes.Set(float64(block.Size()))
	cs.metrics.ChainSizeBytes.Add(float64(block.Size()))
	cs.metrics.CommittedHeight.Set(float64(block.Height))
}

// KMSSigningDelay is a constant representing a delay used primarily to adjust for KMS signing latencies.
const KMSSigningDelay = 200 * time.Millisecond

// precommitDelay calculates if the process has waited at least a certain number of seconds
// from their start time before they can vote.
// If the pacing DelayedPrecommitTimeout (the app's, or legacy_pacing's) is 0, no precommit wait is done.
// When catching up on block data, returns 0 to speed up block processing.
func (cs *State) precommitDelay() time.Duration {
	delayed := cs.pacing(cs.state.Timeouts).DelayedPrecommitTimeout
	if delayed == 0 {
		// setting 0 as a special case not to reschedule the pre-commit
		return 0
	}
	// When catching up, skip the delayed precommit timeout to speed up block processing.
	if cs.propagator.IsCatchingUp() {
		return 0
	}
	precommitVoteTime := cs.rs.StartTime.Add(delayed)
	waitTime := time.Until(precommitVoteTime)
	if _, ok := cs.privValidator.(*privval.SignerClient); ok {
		waitTime = waitTime - KMSSigningDelay
	}
	return waitTime
}

//-----------------------------------------------------------------------------

func (cs *State) defaultSetProposal(proposal *types.Proposal) error {
	// Already have one
	// TODO: possibly catch double proposals
	if cs.rs.Proposal != nil {
		return nil
	}

	// Does not apply. This is routine on a public network: it happens whenever
	// a proposal arrives for a height/round we have already moved past.
	if proposal.Height != cs.rs.Height || proposal.Round != cs.rs.Round {
		cs.Logger.Debug(
			"ignoring proposal from different height or round",
			"proposal_height", proposal.Height,
			"proposal_round", proposal.Round,
			"height", cs.rs.Height,
			"round", cs.rs.Round,
		)
		return fmt.Errorf("%w: proposal height %v round %v does not match state height %v round %v (if consensus is still reached, please ignore this error as it's a consequence of running two gossip routines at the same time)", errInvalidProposalHeightRound, proposal.Height, proposal.Round, cs.rs.Height, cs.rs.Round)
	}
	// Verify POLRound, which must be -1 or in range [0, proposal.Round).
	if proposal.POLRound < -1 ||
		(proposal.POLRound >= 0 && proposal.POLRound >= proposal.Round) {
		cs.Logger.Info(
			"rejecting proposal with invalid POL round",
			"height", proposal.Height,
			"round", proposal.Round,
			"pol_round", proposal.POLRound,
		)
		return fmt.Errorf("%w: POLRound %v Round %v", ErrInvalidProposalPOLRound, proposal.POLRound, proposal.Round)
	}

	pubKey := cs.rs.Validators.GetProposer().PubKey
	p := proposal.ToProto()
	// Verify signature
	if !pubKey.VerifySignature(
		types.ProposalSignBytes(cs.state.ChainID, p), proposal.Signature,
	) {
		cs.Logger.Info(
			"rejecting proposal with invalid signature",
			"height", proposal.Height,
			"round", proposal.Round,
			"proposer", pubKey.Address(),
		)
		return ErrInvalidProposalSignature
	}

	// Validate the proposed block size, derived from its PartSetHeader
	maxBytes := cs.state.ConsensusParams.Block.MaxBytes
	if maxBytes == -1 {
		maxBytes = int64(types.MaxBlockSizeBytes)
	}
	if int64(proposal.BlockID.PartSetHeader.Total) > (maxBytes-1)/int64(types.BlockPartSizeBytes)+1 {
		cs.Logger.Info(
			"rejecting proposal with too many block parts",
			"height", proposal.Height,
			"round", proposal.Round,
			"total_parts", proposal.BlockID.PartSetHeader.Total,
		)
		return ErrProposalTooManyParts
	}

	proposal.Signature = p.Signature
	cs.rs.Proposal = proposal
	// We don't update cs.rs.ProposalBlockParts if it is already set.
	// This happens if we're already in cstypes.RoundStepCommit or if there is a valid block in the current round.
	// TODO: We can check if Proposal is for a different block as this is a sign of misbehavior!
	if cs.rs.ProposalBlockParts == nil {
		cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(proposal.BlockID.PartSetHeader, types.BlockPartSizeBytes)
		// parts that reached us before the proposal were dropped; take them now.
		cs.wakeSyncData()
	}

	cs.Logger.Info("received proposal", "proposal", proposal, "proposer", pubKey.Address())
	cs.proposalReceivedTime = time.Now()
	return nil
}

// NOTE: block is not necessarily valid.
// Asynchronously triggers either enterPrevote (before we timeout of propose) or tryFinalizeCommit,
// once we have the full block.
func (cs *State) addProposalBlockPart(msg *BlockPartMessage, peerID p2p.ID) (added bool, err error) {
	height, round, part := msg.Height, msg.Round, msg.Part

	// Blocks might be reused, so round mismatch is OK
	if cs.rs.Height != height {
		cs.Logger.Debug("received block part from wrong height", "height", height, "round", round)
		cs.metrics.BlockGossipPartsReceived.With("matches_current", "false").Add(1)
		return false, nil
	}

	// We're not expecting a block part.
	if cs.rs.ProposalBlockParts == nil {
		cs.metrics.BlockGossipPartsReceived.With("matches_current", "false").Add(1)
		// NOTE: this can happen when we've gone to a higher round and
		// then receive parts from the previous round - not necessarily a bad peer.
		cs.Logger.Debug(
			"received a block part when we are not expecting any",
			"height", height,
			"round", round,
			"index", part.Index,
			"peer", peerID,
		)
		return false, nil
	}

	added, err = cs.rs.ProposalBlockParts.AddPart(part)
	if err != nil {
		if errors.Is(err, types.ErrPartSetInvalidProof) || errors.Is(err, types.ErrPartSetUnexpectedIndex) {
			cs.metrics.BlockGossipPartsReceived.With("matches_current", "false").Add(1)
		}
		if round != cs.rs.Round {
			// Blocks might be reused across rounds, so a part that fails to
			// add for a different round is routine.
			cs.Logger.Trace(
				"received block part from wrong round",
				"height", height,
				"cs_round", cs.rs.Round,
				"block_round", round,
			)
		} else {
			cs.Logger.Info(
				"failed to add proposal block part",
				"height", height,
				"round", round,
				"index", part.Index,
				"peer", peerID,
				"err", err,
			)
		}
		return added, err
	}

	cs.metrics.BlockGossipPartsReceived.With("matches_current", "true").Add(1)
	if !added {
		// NOTE: we are disregarding possible duplicates above where heights dont match or we're not expecting block parts yet
		// but between the matches_current = true and false, we have all the info.
		cs.metrics.DuplicateBlockPart.Add(1)
	}

	maxBytes := cs.state.ConsensusParams.Block.MaxBytes
	if maxBytes == -1 {
		maxBytes = int64(types.MaxBlockSizeBytes)
	}
	if cs.rs.ProposalBlockParts.ByteSize() > maxBytes {
		cs.Logger.Info(
			"rejecting block: total size of proposal block parts exceeds maximum block bytes",
			"height", height,
			"round", round,
			"peer", peerID,
			"block_parts_size", cs.rs.ProposalBlockParts.ByteSize(),
			"max_bytes", maxBytes,
		)
		return added, fmt.Errorf("total size of proposal block parts exceeds maximum block bytes (%d > %d)",
			cs.rs.ProposalBlockParts.ByteSize(), maxBytes,
		)
	}
	if added && cs.rs.ProposalBlockParts.IsComplete() {
		if !cs.proposalReceivedTime.IsZero() {
			duration := time.Since(cs.proposalReceivedTime)
			schema.WriteFullBlockReceivingTime(cs.traceClient, msg.Height, msg.Round, duration)
		}
		// Use committed state, never the proposer's claimed header version.
		block, err := decodeBlock(cs.rs.ProposalBlockParts, blockLimits(cs.state))
		if err != nil {
			cs.Logger.Error(
				"failed to decode completed proposal block",
				"height", height,
				"round", round,
				"peer", peerID,
				"err", err,
			)
			return added, err
		}

		// Record whether the parts are the block's canonical encoding. Other
		// nodes (e.g. blocksync) rebuild the PartSetHeader by re-encoding the
		// block, so a committed non-canonical encoding would make the
		// BlockID unverifiable for them. This is a voting rule, not an
		// assembly rule: the block is still kept so it can be finalized if
		// +2/3 precommitted it, but we never vote for it. At the commit step
		// no more votes are cast, so the check is skipped. It is also skipped
		// below canonicalProposalEncodingAppVersion.
		nonCanonical := false
		if cs.rs.Step != cstypes.RoundStepCommit && canonicalProposalEncodingRuleActive(cs.state) {
			nonCanonical = !isCanonicalBlockEncoding(block, cs.rs.ProposalBlockParts.GetBytes(), cs.rs.ProposalBlockParts.Total())
			if nonCanonical {
				cs.Logger.Error(
					"proposal block parts are not the canonical block encoding; will not vote for it",
					"height", height,
					"round", round,
					"peer", peerID,
				)
			}
		}

		cs.rs.ProposalBlock = block
		cs.rs.ProposalBlockNonCanonical = nonCanonical
		// Only our own proposals: the WAL is the one place that holds them after a restart.
		if cs.replayMode && cs.rs.Proposal != nil && cs.rs.Proposal.Round == cs.rs.Round &&
			cs.privValidatorPubKey != nil && cs.isProposer(cs.privValidatorPubKey.Address()) {
			cs.keepReplayedBlock(cs.rs.Proposal.Round, cs.rs.ProposalBlockParts, maxReplayedBlockBytes)
		}

		// NOTE: it's possible to receive complete proposal blocks for future rounds without having the proposal
		cs.Logger.Info("received complete proposal block", "height", cs.rs.ProposalBlock.Height, "hash", cs.rs.ProposalBlock.Hash())

		if err := cs.eventBus.PublishEventCompleteProposal(cs.rs.CompleteProposalEvent()); err != nil {
			cs.Logger.Error("failed publishing event complete proposal", "err", err)
		}
	}
	return added, nil
}

// decodeBlock decodes the block of a complete part set, bounding its cardinality first.
func decodeBlock(parts *types.PartSet, limits cmtproto.BlockLimits) (*types.Block, error) {
	bz := parts.GetBytes()
	if err := cmtproto.CheckBlockCardinality(bz, limits); err != nil {
		return nil, err
	}
	pbb := new(cmtproto.Block)
	if err := proto.Unmarshal(bz, pbb); err != nil {
		return nil, err
	}
	block, err := types.BlockFromProto(pbb)
	if err != nil {
		return nil, err
	}
	block.FillCachedHashes()
	return block, nil
}

func (cs *State) handleCompleteProposal(blockHeight int64) {
	// A lock restored from the WAL gets its bytes back.
	if cs.rs.IsLocked() && cs.rs.LockedBlock == nil &&
		blockMatchesBlockID(cs.rs.ProposalBlock, cs.rs.ProposalBlockParts, cs.rs.LockedBlockID) {
		cs.fillLockBytes(cs.rs.ProposalBlock, cs.rs.ProposalBlockParts)
	}

	// Update Valid* if we can.
	prevotes := cs.rs.Votes.Prevotes(cs.rs.Round)
	blockID, hasTwoThirds := prevotes.TwoThirdsMajority()
	if hasTwoThirds && !blockID.IsZero() && (cs.rs.ValidRound < cs.rs.Round) {
		// A non-canonical block is never recorded as ValidBlock, so we never
		// propose it ourselves.
		if blockMatchesBlockID(cs.rs.ProposalBlock, cs.rs.ProposalBlockParts, blockID) &&
			!cs.rs.ProposalBlockNonCanonical {
			cs.Logger.Debug(
				"updating valid block to new proposal block",
				"valid_round", cs.rs.Round,
				"valid_block_hash", log.NewLazyBlockHash(cs.rs.ProposalBlock),
			)

			cs.rs.ValidRound = cs.rs.Round
			cs.rs.ValidBlock = cs.rs.ProposalBlock
			cs.rs.ValidBlockParts = cs.rs.ProposalBlockParts
		}
		// TODO: In case there is +2/3 majority in Prevotes set for some
		// block and cs.rs.ProposalBlock contains different block, either
		// proposer is faulty or voting power of faulty processes is more
		// than 1/3. We should trigger in the future accountability
		// procedure at this point.
	}

	// With a dynamic timeout commit, a proposal completed during NewHeight is held
	// until round 0 starts. WAL replay still restores votes and locks.
	held := cs.dynamicTimeoutCommit() > 0 && !cs.replayMode && cs.rs.Step == cstypes.RoundStepNewHeight
	if !held && cs.rs.Step <= cstypes.RoundStepPropose && cs.isProposalComplete() {
		// Move onto the next step
		cs.enterPrevote(blockHeight, cs.rs.Round)
	} else if cs.rs.Step == cstypes.RoundStepCommit {
		// If we're waiting on the proposal block...
		cs.tryFinalizeCommit(blockHeight)
	}
}

// blockLimits bounds decoding of the block that state applies next.
func blockLimits(state sm.State) cmtproto.BlockLimits {
	appVersion := state.Version.Consensus.App
	return cmtproto.BlockLimits{
		Txs:           types.MaxBlockTxsForAppVersion(appVersion),
		EvidenceBytes: state.ConsensusParams.Evidence.MaxBytes,
		AllOneofs:     appVersion >= types.BlockTxLimitAppVersion,
	}
}

// Attempt to add the vote. if its a duplicate signature, dupeout the validator
func (cs *State) tryAddVote(vote *types.Vote, peerID p2p.ID) (bool, error) {
	added, err := cs.addVote(vote, peerID)
	// NOTE: some of these errors are swallowed here
	if err != nil {
		// If the vote height is off, we'll just ignore it,
		// But if it's a conflicting sig, add it to the cs.evpool.
		// If it's otherwise invalid, punish peer.
		//nolint: gocritic
		if voteErr, ok := err.(*types.ErrVoteConflictingVotes); ok {
			if cs.privValidatorPubKey == nil {
				cs.Logger.Error(
					"failed to process conflicting vote; private validator public key is not set",
					"height", vote.Height,
					"round", vote.Round,
					"type", vote.Type,
				)
				return false, errPubKeyIsNotSet
			}

			if bytes.Equal(vote.ValidatorAddress, cs.privValidatorPubKey.Address()) {
				cs.Logger.Error(
					"found conflicting vote from ourselves; did you unsafe_reset a validator?",
					"height", vote.Height,
					"round", vote.Round,
					"type", vote.Type,
				)

				return added, err
			}

			// report conflicting votes to the evidence pool
			cs.evpool.ReportConflictingVotes(voteErr.VoteA, voteErr.VoteB)
			// Equivocation is peer/validator misbehavior worth surfacing.
			// (Info because the Logger interface has no Warn level.)
			cs.Logger.Info(
				"found and sent conflicting votes to the evidence pool",
				"vote_a", voteErr.VoteA,
				"vote_b", voteErr.VoteB,
			)

			return added, err
		} else if errors.Is(err, types.ErrVoteNonDeterministicSignature) {
			cs.Logger.Debug("vote has non-deterministic signature", "err", err)
		} else if errors.Is(err, types.ErrInvalidVoteExtension) {
			cs.Logger.Debug("vote has invalid extension")
		} else {
			// Honest peers only relay votes whose signatures they verified, so
			// an invalid signature proves the sending peer is faulty. Late,
			// duplicate, or unwanted-round votes are not punished. Neither are
			// bad extension signatures: blocksync does not verify them, so an
			// honest peer can relay one from its block store.
			if errors.Is(err, types.ErrVoteInvalidSignature) &&
				!errors.Is(err, types.ErrVoteInvalidExtensionSignature) {
				cs.reportBadPeer(peerID, err)
			}
			// Either
			// 1) bad peer OR
			// 2) not a bad peer? this can also err sometimes with "Unexpected step" OR
			// 3) tmkms use with multiple validators connecting to a single tmkms instance
			// 		(https://github.com/tendermint/tendermint/issues/3839).
			// Mostly late/duplicate votes, which are routine on a public
			// network, hence Debug.
			cs.Logger.Debug("failed attempting to add vote", "peer", peerID, "err", err)
			return added, ErrAddingVote
		}
	}

	return added, nil
}

// reportBadPeer asks the reactor to disconnect peerID. Our own messages
// (peerID == "") and messages replayed from the WAL are never reported. It
// never blocks: when the queue is full the report is dropped, and the peer is
// reported again on its next bad message.
func (cs *State) reportBadPeer(peerID p2p.ID, err error) {
	if peerID == "" || cs.replayMode {
		return
	}
	select {
	case cs.badPeerQueue <- peerError{peerID: peerID, err: err}:
	default:
		cs.Logger.Debug("bad peer queue is full; dropping report", "peer", peerID, "err", err)
	}
}

func (cs *State) addVote(vote *types.Vote, peerID p2p.ID) (added bool, err error) {
	cs.Logger.Trace(
		"adding vote",
		"vote_height", vote.Height,
		"vote_type", vote.Type,
		"val_index", vote.ValidatorIndex,
		"cs_height", cs.rs.Height,
		"extLen", len(vote.Extension),
		"extSigLen", len(vote.ExtensionSignature),
	)

	if vote.Height < cs.rs.Height || (vote.Height == cs.rs.Height && vote.Round < cs.rs.Round) {
		cs.metrics.MarkLateVote(vote.Type)
	}

	// A precommit for the previous height?
	// These come in while we wait timeoutCommit
	if vote.Height+1 == cs.rs.Height && vote.Type == cmtproto.PrecommitType {
		if cs.rs.Step != cstypes.RoundStepNewHeight {
			// Late precommit at prior height is ignored
			cs.Logger.Trace("precommit vote came in after commit timeout and has been ignored", "vote", vote)
			return added, err
		}

		// There is no LastCommit at the initial height.
		if cs.rs.LastCommit == nil {
			cs.Logger.Trace("precommit vote for a height before the initial height has been ignored", "vote", vote)
			return added, err
		}

		added, err = cs.rs.LastCommit.AddVote(vote)
		if !added {
			// If the vote wasnt added but there's no error, its a duplicate vote
			if err == nil {
				cs.metrics.DuplicateVote.Add(1)
			}
			return added, err
		}

		cs.Logger.Trace("added vote to last precommits", "last_commit", cs.rs.LastCommit.StringShort())
		if err := cs.eventBus.PublishEventVote(types.EventDataVote{Vote: vote}); err != nil {
			return added, err
		}

		cs.evsw.FireEvent(types.EventVote, vote)

		// if we can skip timeoutCommit and have all the votes now,
		if cs.skipTimeoutCommit() && cs.rs.LastCommit.HasAll() {
			// go straight to new round (skip timeout commit)
			// cs.scheduleTimeout(time.Duration(0), cs.rs.Height, 0, cstypes.RoundStepNewHeight)
			cs.enterNewRound(cs.rs.Height, 0)
		}

		return added, err
	}

	// Height mismatch is ignored.
	// Not necessarily a bad peer, but not favorable behavior.
	if vote.Height != cs.rs.Height {
		cs.Logger.Trace("vote ignored and not added", "vote_height", vote.Height, "cs_height", cs.rs.Height, "peer", peerID)
		return added, err
	}

	// Check to see if the chain is configured to extend votes.
	extEnabled := cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(vote.Height)
	if extEnabled {
		// The chain is configured to extend votes, check that the vote is
		// not for a nil block and verify the extensions signature against the
		// corresponding public key.

		var myAddr []byte
		if cs.privValidatorPubKey != nil {
			myAddr = cs.privValidatorPubKey.Address()
		}
		// Verify VoteExtension if precommit and not nil
		// https://github.com/tendermint/tendermint/issues/8487
		if vote.Type == cmtproto.PrecommitType && !vote.BlockID.IsZero() &&
			!bytes.Equal(vote.ValidatorAddress, myAddr) { // Skip the VerifyVoteExtension call if the vote was issued by this validator.

			// The core fields of the vote message were already validated in the
			// consensus reactor when the vote was received.
			// Here, we verify the signature of the vote extension included in the vote
			// message.
			_, val := cs.state.Validators.GetByIndex(vote.ValidatorIndex)
			if val == nil { // TODO: we should disconnect from this malicious peer
				valsCount := cs.state.Validators.Size()
				cs.Logger.Info("Peer sent us vote with invalid ValidatorIndex",
					"peer", peerID,
					"validator_index", vote.ValidatorIndex,
					"len_validators", valsCount)
				return added, ErrInvalidVote{Reason: fmt.Sprintf("ValidatorIndex %d is out of bounds [0, %d)", vote.ValidatorIndex, valsCount)}
			}
			if err := vote.VerifyExtension(cs.state.ChainID, val.PubKey); err != nil {
				// A bad extension signature alone is not punished (see
				// tryAddVote), so check the core signature as well: a
				// peer must not avoid punishment for a forged vote by
				// also forging its extension.
				if coreErr := vote.Verify(cs.state.ChainID, val.PubKey); coreErr != nil {
					return false, coreErr
				}
				return false, err
			}

			err := cs.blockExec.VerifyVoteExtension(context.TODO(), vote)
			cs.metrics.MarkVoteExtensionReceived(err == nil)
			if err != nil {
				return false, err
			}
		}
	} else {
		// Vote extensions are not enabled on the network.
		// Reject the vote, as it is malformed
		//
		// TODO punish a peer if it sent a vote with an extension when the feature
		// is disabled on the network.
		// https://github.com/tendermint/tendermint/issues/8565
		if len(vote.Extension) > 0 || len(vote.ExtensionSignature) > 0 {
			return false, fmt.Errorf("received vote with vote extension for height %v (extensions disabled) from peer ID %s", vote.Height, peerID)
		}
	}

	height := cs.rs.Height
	added, err = cs.rs.Votes.AddVote(vote, peerID, extEnabled)
	if !added {
		// Either duplicate, or error upon cs.rs.Votes.AddByIndex()

		// If the vote wasnt added but there's no error, its a duplicate vote
		if err == nil {
			cs.metrics.DuplicateVote.Add(1)
		}
		return added, err
	}
	if vote.Round == cs.rs.Round {
		vals := cs.state.Validators
		_, val := vals.GetByIndex(vote.ValidatorIndex)
		cs.metrics.MarkVoteReceived(vote.Type, val.VotingPower, vals.TotalVotingPower())
	}

	if err := cs.eventBus.PublishEventVote(types.EventDataVote{Vote: vote}); err != nil {
		return added, err
	}
	cs.evsw.FireEvent(types.EventVote, vote)

	switch vote.Type {
	case cmtproto.PrevoteType:
		prevotes := cs.rs.Votes.Prevotes(vote.Round)
		cs.Logger.Trace("added vote to prevote", "vote", vote, "prevotes", prevotes.StringShort())

		// If +2/3 prevotes for a block or nil for *any* round:
		if blockID, ok := prevotes.TwoThirdsMajority(); ok {
			// There was a polka!
			// If we're locked but this is a recent polka, unlock.
			// If it matches our ProposalBlock, update the ValidBlock

			// Unlock if `cs.rs.LockedRound < vote.Round <= cs.rs.Round`
			// NOTE: If vote.Round > cs.rs.Round, we'll deal with it when we get to vote.Round
			if cs.rs.IsLocked() &&
				(cs.rs.LockedRound < vote.Round) &&
				(vote.Round <= cs.rs.Round) &&
				!cs.rs.LockedBlockID.Equals(blockID) {

				cs.Logger.Debug("unlocking because of POL", "locked_round", cs.rs.LockedRound, "pol_round", vote.Round)

				cs.unlock()
				cs.writeLockInfo()

				if err := cs.eventBus.PublishEventUnlock(cs.rs.RoundStateEvent()); err != nil {
					return added, err
				}
			}

			// Update Valid* if we can.
			// NOTE: our proposal block may be nil or not what received a polka..
			if len(blockID.Hash) != 0 && (cs.rs.ValidRound < vote.Round) && (vote.Round == cs.rs.Round) {
				held := cs.useHeldBlock(vote.Round, blockID)
				partsMatch := held || cs.rs.ProposalBlockParts.HasHeader(blockID.PartSetHeader)
				if cs.rs.ProposalBlock.HashesTo(blockID.Hash) && partsMatch {
					if cs.rs.ProposalBlockNonCanonical {
						// Keep the block so it can still be finalized if it
						// is committed, but never record it as ValidBlock,
						// so we never propose it ourselves.
						cs.Logger.Info("not updating valid block: proposal block parts are not the canonical block encoding",
							"pol_round", vote.Round)
					} else {
						cs.Logger.Debug("updating valid block because of POL", "valid_round", cs.rs.ValidRound, "pol_round", vote.Round)
						cs.rs.ValidRound = vote.Round
						cs.rs.ValidBlock = cs.rs.ProposalBlock
						cs.rs.ValidBlockParts = cs.rs.ProposalBlockParts
					}
				} else if cs.rs.ProposalBlock != nil {
					cs.Logger.Debug(
						"valid block we do not know about; set ProposalBlock=nil",
						"proposal", log.NewLazyBlockHash(cs.rs.ProposalBlock),
						"proposal_parts", cs.rs.ProposalBlockParts.Header(),
						"block_id", blockID.Hash,
						"block_id_parts", blockID.PartSetHeader,
					)

					// we're getting the wrong block
					cs.rs.ProposalBlock = nil
					cs.rs.ProposalBlockNonCanonical = false
				}

				if !partsMatch {
					// The parts collected so far are not the polka's part set;
					// throw them away and start collecting the polka's parts.
					cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(blockID.PartSetHeader, types.BlockPartSizeBytes)
					psh := blockID.PartSetHeader
					cs.propagator.AddCommitment(height, vote.Round, &psh)
					// parts that reached us before the polka were dropped; take them now.
					cs.wakeSyncData()
				} else if !held {
					cs.fetchUnknownBlock(vote.Round, blockID.PartSetHeader)
				}

				// Announce unconditionally, as before this change: the reactor
				// broadcasts NewValidBlock off this event, and comet relies on
				// the repetition to make progress.
				cs.evsw.FireEvent(types.EventValidBlock, &cs.rs)
				if err := cs.eventBus.PublishEventValidBlock(cs.rs.RoundStateEvent()); err != nil {
					return added, err
				}
			}
		}

		// If +2/3 prevotes for *anything* for future round:
		switch {
		case cs.rs.Round < vote.Round && prevotes.HasTwoThirdsAny():
			// Round-skip if there is any 2/3+ of votes ahead of us
			cs.enterNewRound(height, vote.Round)

		case cs.rs.Round == vote.Round && cstypes.RoundStepPrevote <= cs.rs.Step: // current round
			cs.handlePrevoteQuorum(height, vote.Round)

		case cs.rs.Round == vote.Round && cs.isProposalComplete():
			// The proposal is complete but prevote was never entered: a held block became the
			// proposal block, or the proposal arrived after its parts.
			cs.enterPrevote(height, cs.rs.Round)

		case cs.rs.Proposal != nil && 0 <= cs.rs.Proposal.POLRound && cs.rs.Proposal.POLRound == vote.Round:
			// If the proposal is now complete, enter prevote of cs.rs.Round.
			if cs.isProposalComplete() {
				cs.enterPrevote(height, cs.rs.Round)
			}
		}

	case cmtproto.PrecommitType:
		precommits := cs.rs.Votes.Precommits(vote.Round)
		cs.Logger.Trace("added vote to precommit",
			"height", vote.Height,
			"round", vote.Round,
			"validator", vote.ValidatorAddress.String(),
			"vote_timestamp", vote.Timestamp,
			"data", precommits.LogString())

		blockID, ok := precommits.TwoThirdsMajority()
		if ok {
			// Executed as TwoThirdsMajority could be from a higher round
			cs.enterNewRound(height, vote.Round)
			cs.enterPrecommit(height, vote.Round)

			if len(blockID.Hash) != 0 {
				cs.enterCommit(height, vote.Round)
				if cs.skipTimeoutCommit() && precommits.HasAll() {
					cs.enterNewRound(cs.rs.Height, 0)
				}
			} else {
				cs.enterPrecommitWait(height, vote.Round)
			}
		} else if cs.rs.Round <= vote.Round && precommits.HasTwoThirdsAny() {
			cs.enterNewRound(height, vote.Round)
			cs.enterPrecommitWait(height, vote.Round)
		}

	default:
		panic(fmt.Sprintf("unexpected vote type %v", vote.Type))
	}

	return added, err
}

// CONTRACT: cs.privValidator is not nil.
func (cs *State) signVote(
	msgType cmtproto.SignedMsgType,
	hash []byte,
	header types.PartSetHeader,
	block *types.Block,
) (*types.Vote, error) {
	// Flush the WAL. Otherwise, we may not recompute the same vote to sign,
	// and the privValidator will refuse to sign anything.
	if err := cs.wal.FlushAndSync(); err != nil {
		return nil, err
	}

	if cs.privValidatorPubKey == nil {
		return nil, errPubKeyIsNotSet
	}

	addr := cs.privValidatorPubKey.Address()
	valIdx, _ := cs.rs.Validators.GetByAddress(addr)

	vote := &types.Vote{
		ValidatorAddress: addr,
		ValidatorIndex:   valIdx,
		Height:           cs.rs.Height,
		Round:            cs.rs.Round,
		Timestamp:        cs.voteTime(hash),
		Type:             msgType,
		BlockID:          types.BlockID{Hash: hash, PartSetHeader: header},
	}

	extEnabled := cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(vote.Height)
	if msgType == cmtproto.PrecommitType && !vote.BlockID.IsZero() {
		// if the signedMessage type is for a non-nil precommit, add
		// VoteExtension
		if extEnabled {
			if block == nil {
				// A lock restored from the WAL has no bytes to extend the vote with.
				return nil, errors.New("cannot extend a precommit without the block")
			}
			ext, err := cs.blockExec.ExtendVote(context.TODO(), vote, block, cs.state)
			if err != nil {
				return nil, err
			}
			vote.Extension = ext
		}
	}

	recoverable, err := types.SignAndCheckVote(vote, cs.privValidator, cs.state.ChainID, extEnabled && (msgType == cmtproto.PrecommitType))
	if err != nil && !recoverable {
		panic(fmt.Sprintf("non-recoverable error when signing vote %v: %v", vote, err))
	}

	return vote, err
}

// voteTime returns the time of a vote for the block with the given hash, which
// is empty for a nil vote.
func (cs *State) voteTime(hash []byte) time.Time {
	now := cmttime.Now()
	minVoteTime := now
	// Minimum time increment between blocks
	const timeIota = time.Millisecond
	// TODO: We should remove next line in case we don't vote for v in case cs.rs.ProposalBlock == nil,
	// even if cs.rs.IsLocked(). See https://github.com/cometbft/cometbft/tree/v0.38.x/spec/.
	if cs.rs.IsLocked() {
		// See the BFT time spec
		// https://github.com/cometbft/cometbft/blob/v0.38.x/spec/consensus/bft-time.md
		minVoteTime = cs.rs.LockedBlockTime.Add(timeIota)
	} else if cs.rs.ProposalBlock != nil {
		minVoteTime = cs.rs.ProposalBlock.Time.Add(timeIota)
	}

	if now.After(minVoteTime) {
		return now
	}
	// ValidateBlock rejects a block with a time this far ahead, so only a nil
	// vote can see one. It does not have to follow that time.
	if len(hash) == 0 && minVoteTime.Sub(now) >= sm.MaxBlockTimeTolerance+timeIota {
		return now
	}
	return minVoteTime
}

// sign the vote and publish on internalMsgQueue
// block information is only used to extend votes (precommit only); should be nil in all other cases
func (cs *State) signAddVote(
	msgType cmtproto.SignedMsgType,
	hash []byte,
	header types.PartSetHeader,
	block *types.Block,
) {
	if cs.privValidator == nil { // the node does not have a key
		return
	}

	if cs.privValidatorPubKey == nil {
		// Vote won't be signed, but it's not critical.
		cs.Logger.Error(fmt.Sprintf("signAddVote: %v", errPubKeyIsNotSet))
		return
	}

	// If the node not in the validator set, do nothing.
	if !cs.rs.Validators.HasAddress(cs.privValidatorPubKey.Address()) {
		return
	}

	// TODO: pass pubKey to signVote
	vote, err := cs.signVote(msgType, hash, header, block)
	if err != nil {
		cs.Logger.Error("failed signing vote", "height", cs.rs.Height, "round", cs.rs.Round, "vote", vote, "err", err)
		return
	}
	hasExt := len(vote.ExtensionSignature) > 0
	extEnabled := cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(vote.Height)
	if vote.Type == cmtproto.PrecommitType && !vote.BlockID.IsZero() && hasExt != extEnabled {
		panic(fmt.Errorf("vote extension absence/presence does not match extensions enabled %t!=%t, height %d, type %v",
			hasExt, extEnabled, vote.Height, vote.Type))
	}
	cs.lastSignedVote = vote
	cs.sendInternalMessage(msgInfo{&VoteMessage{vote}, ""})
	cs.Logger.Debug("signed and pushed vote", "height", cs.rs.Height, "round", cs.rs.Round, "vote", vote)
}

// updatePrivValidatorPubKey get's the private validator public key and
// memoizes it. This func returns an error if the private validator is not
// responding or responds with an error.
func (cs *State) updatePrivValidatorPubKey() error {
	if cs.privValidator == nil {
		return nil
	}

	pubKey, err := cs.privValidator.GetPubKey()
	if err != nil {
		return err
	}
	cs.privValidatorPubKey = pubKey
	return nil
}

// look back to check existence of the node's consensus votes before joining consensus
func (cs *State) checkDoubleSigningRisk(height int64) error {
	if cs.privValidator != nil && cs.privValidatorPubKey != nil && cs.config.DoubleSignCheckHeight > 0 && height > 0 {
		valAddr := cs.privValidatorPubKey.Address()
		doubleSignCheckHeight := cs.config.DoubleSignCheckHeight
		if doubleSignCheckHeight >= height {
			doubleSignCheckHeight = height - 1
		}

		for i := int64(1); i <= doubleSignCheckHeight; i++ {
			lastCommit := cs.blockStore.LoadSeenCommit(height - i)
			if lastCommit != nil {
				for sigIdx, s := range lastCommit.Signatures {
					if s.BlockIDFlag == types.BlockIDFlagCommit && bytes.Equal(s.ValidatorAddress, valAddr) {
						cs.Logger.Info("found signature from the same key", "sig", s, "idx", sigIdx, "height", height-i)
						return ErrSignatureFoundInPastBlocks
					}
				}
			}
		}
	}

	return nil
}

// emitPrecommitTimeoutMetrics calculates and emits metrics for votes collected
// during the TimeoutCommit period.
func (cs *State) emitPrecommitTimeoutMetrics(round int32) {
	// Count votes and accumulate voting power from the precommits collected
	// during TimeoutCommit.
	totalVotesCollected := 0
	totalVotingPowerCollected := int64(0)

	for _, vote := range cs.rs.Votes.Precommits(round).List() {
		totalVotesCollected++
		_, val := cs.rs.Validators.GetByAddress(vote.ValidatorAddress)
		if val != nil {
			totalVotingPowerCollected += val.VotingPower
		}
	}

	// Calculate stake percentage of votes collected during TimeoutCommit
	totalPossibleVotingPower := cs.rs.Validators.TotalVotingPower()
	var stakePercentage float64
	if totalPossibleVotingPower > 0 {
		stakePercentage = float64(totalVotingPowerCollected) / float64(totalPossibleVotingPower)
	}

	// Emit metrics showing what was collected during TimeoutCommit
	cs.metrics.PrecommitsCounted.Set(float64(totalVotesCollected))
	cs.metrics.PrecommitsStakingPercentage.Set(stakePercentage)

	cs.Logger.Debug("emitted post-quorum precommit metrics",
		"votes_collected", totalVotesCollected,
		"stake_percentage", stakePercentage)
}

func (cs *State) calculatePrecommitMessageDelayMetrics() {
	if cs.rs.Proposal == nil {
		return
	}

	ps := cs.rs.Votes.Precommits(cs.rs.Round)
	pl := ps.List()

	sort.Slice(pl, func(i, j int) bool {
		return pl[i].Timestamp.Before(pl[j].Timestamp)
	})

	var votingPowerSeen int64
	for _, v := range pl {
		_, val := cs.rs.Validators.GetByAddress(v.ValidatorAddress)
		votingPowerSeen += val.VotingPower
		if votingPowerSeen >= cs.rs.Validators.TotalVotingPower()*2/3+1 {
			cs.metrics.QuorumPrecommitDelay.With("proposer_address", cs.rs.Validators.GetProposer().Address.String()).Set(v.Timestamp.Sub(cs.rs.Proposal.Timestamp).Seconds())
			break
		}
	}
}

func (cs *State) calculatePrevoteMessageDelayMetrics() {
	if cs.rs.Proposal == nil {
		return
	}

	ps := cs.rs.Votes.Prevotes(cs.rs.Round)
	pl := ps.List()

	sort.Slice(pl, func(i, j int) bool {
		return pl[i].Timestamp.Before(pl[j].Timestamp)
	})

	var votingPowerSeen int64
	for _, v := range pl {
		_, val := cs.rs.Validators.GetByAddress(v.ValidatorAddress)
		votingPowerSeen += val.VotingPower
		if votingPowerSeen >= cs.rs.Validators.TotalVotingPower()*2/3+1 {
			cs.metrics.QuorumPrevoteDelay.With("proposer_address", cs.rs.Validators.GetProposer().Address.String()).Set(v.Timestamp.Sub(cs.rs.Proposal.Timestamp).Seconds())
			break
		}
	}
	if ps.HasAll() {
		cs.metrics.FullPrevoteDelay.With("proposer_address", cs.rs.Validators.GetProposer().Address.String()).Set(pl[len(pl)-1].Timestamp.Sub(cs.rs.Proposal.Timestamp).Seconds())
	}
}

//---------------------------------------------------------

func CompareHRS(h1 int64, r1 int32, s1 cstypes.RoundStepType, h2 int64, r2 int32, s2 cstypes.RoundStepType) int {
	if h1 < h2 {
		return -1
	} else if h1 > h2 {
		return 1
	}
	if r1 < r2 {
		return -1
	} else if r1 > r2 {
		return 1
	}
	if s1 < s2 {
		return -1
	} else if s1 > s2 {
		return 1
	}
	return 0
}

// repairWalFile decodes messages from src (until the decoder errors) and
// writes them to dst.
func repairWalFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	var (
		dec = NewWALDecoder(in)
		enc = NewWALEncoder(out)
	)

	// best-case repair (until first error is encountered)
	for {
		msg, err := dec.Decode()
		if err != nil {
			break
		}

		err = enc.Encode(msg)
		if err != nil {
			return fmt.Errorf("failed to encode msg: %w", err)
		}
	}

	return nil
}

// syncData continuously listens for and processes block parts or proposals from the propagation reactor.
// It stops execution when the service is terminated or the channels are closed.
func (cs *State) syncData() {
	partChan := cs.propagator.GetPartChan()
	proposalChan := cs.propagator.GetProposalChan()

	for {
		select {
		case <-cs.Quit():
			return
		case proposalAndFrom, ok := <-proposalChan:
			if !ok {
				return
			}
			cs.peerMsgQueue <- msgInfo{&ProposalMessage{&proposalAndFrom.Proposal}, proposalAndFrom.From}
		case _, ok := <-cs.newHeightOrRoundChan:
			if !ok {
				return
			}
			cs.rsMtx.RLock()
			height, round := cs.rs.Height, cs.rs.Round
			// the propagator may already hold a commit for an earlier round.
			if cs.rs.Step == cstypes.RoundStepCommit {
				round = cs.rs.CommitRound
			}
			currentProposalParts := cs.rs.ProposalBlockParts
			cs.rsMtx.RUnlock()
			if currentProposalParts == nil {
				continue
			}
			_, partset, has := cs.propagator.GetProposal(height, round)
			if !has {
				continue
			}
			for _, indice := range partset.BitArray().GetTrueIndices() {
				if currentProposalParts.IsComplete() {
					break
				}
				if currentProposalParts.HasPart(indice) {
					continue
				}
				part := partset.GetPart(indice)
				// like partChan's parts: peer data, kept out of the WAL under only_internal_wal.
				cs.peerMsgQueue <- msgInfo{&BlockPartMessage{height, round, part}, ""}
			}
		case part, ok := <-partChan:
			if !ok {
				return
			}
			cs.rsMtx.RLock()
			h, r := cs.rs.Height, cs.rs.Round
			// a commit can be for an earlier round, whose parts the commit stub then receives.
			forCommit := cs.rs.Step == cstypes.RoundStepCommit && part.Round == cs.rs.CommitRound
			// a lock restored by ID takes its round's parts whatever the current round.
			forLock := cs.rs.IsLocked() && cs.rs.LockedBlock == nil && part.Round == cs.rs.LockedRound
			currentProposalParts := cs.rs.ProposalBlockParts
			cs.rsMtx.RUnlock()
			if part.Height != h || (part.Round != r && !forCommit && !forLock) {
				continue
			}

			if currentProposalParts != nil && !forLock {
				if currentProposalParts.IsComplete() {
					continue
				}
				if currentProposalParts.HasPart(int(part.Index)) {
					continue
				}
			}

			cs.peerMsgQueue <- msgInfo{&BlockPartMessage{h, part.Round, part.Part}, ""}
		}
	}
}

// canonicalProposalEncodingAppVersion is the first app version at which a
// node does not vote for a proposal block whose parts are not its canonical
// encoding. It is gated so every validator starts to apply the rule at the
// same height.
const canonicalProposalEncodingAppVersion uint64 = 12

// canonicalProposalEncodingRuleActive reports whether the canonical proposal
// encoding rule applies to the block that state applies next. The app version
// comes from committed state, so every node gets the same answer for a height.
func canonicalProposalEncodingRuleActive(state sm.State) bool {
	return state.Version.Consensus.App >= canonicalProposalEncodingAppVersion
}

// isCanonicalBlockEncoding reports whether bz, received as total parts, is
// the canonical encoding of block, i.e. what block.MakePartSet would produce.
// Every part but the last is exactly BlockPartSizeBytes, so a matching part
// count also rules out a trailing empty part. An encoding error is reported
// as non-canonical.
func isCanonicalBlockEncoding(block *types.Block, bz []byte, total uint32) bool {
	pb, err := block.ToProto()
	if err != nil {
		return false
	}
	canonical, err := proto.Marshal(pb)
	if err != nil {
		return false
	}
	partSize := int(types.BlockPartSizeBytes)
	canonicalTotal := (len(canonical) + partSize - 1) / partSize
	return int(total) == canonicalTotal && bytes.Equal(canonical, bz)
}

// blockMatchesBlockID reports whether block hashes to blockID.Hash and parts
// carries blockID.PartSetHeader; a nil block or part set never matches. Both
// halves are checked because a hash alone does not uniquely determine the
// serialized body.
func blockMatchesBlockID(block *types.Block, parts *types.PartSet, blockID types.BlockID) bool {
	return block.HashesTo(blockID.Hash) && parts.HasHeader(blockID.PartSetHeader)
}

// lockOn locks on blockID; the caller persists it with writeLockInfo once the precommit is signed.
func (cs *State) lockOn(round int32, blockID types.BlockID, blockTime time.Time, block *types.Block, parts *types.PartSet) {
	cs.rs.LockedRound = round
	cs.rs.LockedBlockID = blockID
	cs.rs.LockedBlockTime = blockTime
	cs.rs.LockedBlock = block
	cs.rs.LockedBlockParts = parts
	cs.copyLockedBlock()
}

// copyLockedBlock arms the copy of the locked block's parts unless the WAL holds them.
func (cs *State) copyLockedBlock() {
	if cs.lockedBlocks == nil || cs.replayMode || cs.rs.LockedBlockParts == nil {
		return
	}
	// Our own proposal's parts are internal WAL records; only skipped while we propose. A relock
	// under another proposer copies again, which also covers replay rejecting it.
	if cs.rs.Proposal != nil && cs.rs.Proposal.BlockID.Equals(cs.rs.LockedBlockID) &&
		cs.privValidatorPubKey != nil && cs.isProposer(cs.privValidatorPubKey.Address()) {
		return
	}
	li := LockInfo{Height: cs.rs.Height, Round: cs.rs.LockedRound, BlockID: cs.rs.LockedBlockID, BlockTime: cs.rs.LockedBlockTime}
	cs.lockedBlocks.arm(cs.lockedBlockDelay(), li, cs.rs.LockedBlockParts)
}

// defaultLockedBlockDelay is how long a lock stays open before its block is copied: two
// block intervals, which healthy heights stay well under from lock to the next height.
// A height lasts the delayed precommit plus the timeout commit, or the dynamic timeout
// commit floor when that is longer.
func (cs *State) defaultLockedBlockDelay() time.Duration {
	p := cs.pacing(cs.state.Timeouts)
	commit := cs.afterTimeoutCommit(time.Time{}, cs.state.Timeouts).Sub(time.Time{})
	return 2 * max(p.DelayedPrecommitTimeout+commit, p.DynamicTimeoutCommit)
}

// fillLockBytes gives a lock held by ID its bytes; Valid* follows so a proposer re-proposes it.
func (cs *State) fillLockBytes(block *types.Block, parts *types.PartSet) {
	cs.rs.LockedBlock, cs.rs.LockedBlockParts = block, parts
	if cs.rs.ValidRound < cs.rs.LockedRound {
		cs.rs.ValidRound = cs.rs.LockedRound
		cs.rs.ValidBlock, cs.rs.ValidBlockParts = block, parts
	}
	cs.shareBlock(cs.rs.LockedRound, parts)
	cs.copyLockedBlock()
}

// fillLockFromPropagator gives a lock held by ID the block the propagator completed
// for the lock round, which consensus may have left since.
func (cs *State) fillLockFromPropagator() {
	if !cs.rs.IsLocked() || cs.rs.LockedBlock != nil {
		return
	}
	_, parts, ok := cs.propagator.GetProposal(cs.rs.Height, cs.rs.LockedRound)
	if !ok || !parts.IsComplete() || !parts.HasHeader(cs.rs.LockedBlockID.PartSetHeader) {
		return
	}
	block, err := decodeBlock(parts, blockLimits(cs.state))
	if err != nil || !block.HashesTo(cs.rs.LockedBlockID.Hash) {
		cs.Logger.Error("propagator's lock round block does not match the lock", "height", cs.rs.Height, "round", cs.rs.LockedRound, "err", err)
		return
	}
	cs.fillLockBytes(block, parts)
}

// useHeldBlock reports whether the proposal block is blockID's, making a matching locked or
// valid block the proposal block, as if its parts had arrived, and sharing it for round.
func (cs *State) useHeldBlock(round int32, blockID types.BlockID) bool {
	if blockMatchesBlockID(cs.rs.ProposalBlock, cs.rs.ProposalBlockParts, blockID) {
		return true
	}
	for _, b := range []struct {
		block *types.Block
		parts *types.PartSet
	}{{cs.rs.LockedBlock, cs.rs.LockedBlockParts}, {cs.rs.ValidBlock, cs.rs.ValidBlockParts}} {
		if blockMatchesBlockID(b.block, b.parts, blockID) {
			cs.rs.ProposalBlock, cs.rs.ProposalBlockParts = b.block, b.parts
			// Locked and valid blocks are never flagged.
			cs.rs.ProposalBlockNonCanonical = false
			cs.shareBlock(round, b.parts)
			return true
		}
	}
	return false
}

// fetchUnknownBlock asks the propagator for the block with a polka at round
// when ProposalBlockParts has its header but the propagator has no entry for
// it. After a restart, WAL replay restores a peer's proposal without its parts
// while the propagator starts empty, so nothing else requests the block. An
// entry the propagator already holds for this part set is left alone: the
// polka is for the current round, whose entry the propagator fetches itself,
// and marking it for catch-up would skip the precommit delay. An entry for
// another part set is replaced.
func (cs *State) fetchUnknownBlock(round int32, psh types.PartSetHeader) {
	if _, parts, has := cs.propagator.GetProposal(cs.rs.Height, round); has && parts.HasHeader(psh) {
		return
	}
	cs.propagator.AddCommitment(cs.rs.Height, round, &psh)
}

// shareBlock hands a block with a polka or commit at round to the propagator, so peers
// asking for it there are served. Replay defers it to OnStart, once the propagator is set up.
func (cs *State) shareBlock(round int32, parts *types.PartSet) {
	if !cs.replayMode && round >= 0 && parts != nil {
		cs.propagator.AddBlock(cs.rs.Height, round, parts)
	}
}

// unlock releases the lock and reports whether one was held; the caller persists it.
func (cs *State) unlock() bool {
	if !cs.rs.IsLocked() {
		return false
	}
	cs.clearLock()
	// A released lock's copy is never read, but a replayed unlock may precede the lock the file restores.
	if !cs.replayMode {
		cs.lockedBlocks.reset()
	}
	return true
}

func (cs *State) clearLock() {
	cs.rs.LockedRound = -1
	cs.rs.LockedBlockID = types.BlockID{}
	cs.rs.LockedBlockTime = time.Time{}
	cs.rs.LockedBlock = nil
	cs.rs.LockedBlockParts = nil
}

// writeLockInfo writes the current lock to the WAL, buffered. Called after signing, it rides
// the precommit's WriteSync, which runs before the vote is handled or gossiped. Replay
// re-derives locks from the WAL; rewriting them appends stale records that replay reads back.
func (cs *State) writeLockInfo() {
	if cs.replayMode {
		return
	}
	li := LockInfo{Height: cs.rs.Height, Round: cs.rs.LockedRound, BlockID: cs.rs.LockedBlockID, BlockTime: cs.rs.LockedBlockTime}
	if err := cs.wal.Write(li); err != nil {
		panic(fmt.Errorf(
			"failed to write %v msg to consensus WAL; check your file system and restart the node: %w",
			li, err,
		))
	}
}

func (cs *State) lockAll() {
	cs.mtx.Lock()
	cs.stateMtx.Lock()
	cs.rsMtx.Lock()
}

func (cs *State) unlockAll() {
	cs.rsMtx.Unlock()
	cs.stateMtx.Unlock()
	cs.mtx.Unlock()
}
