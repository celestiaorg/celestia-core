package consensus

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/kit/metrics"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	"github.com/cometbft/cometbft/consensus/propagation"
	"github.com/cometbft/cometbft/crypto"
	cmtpubsub "github.com/cometbft/cometbft/libs/pubsub"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	mempl "github.com/cometbft/cometbft/mempool"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

// propagatorCall is one AddCommitment, AddBlock, AddProposedBlock or SetConsensusState call.
type propagatorCall struct {
	commitment bool
	block      bool
	proposed   bool
	height     int64
	round      int32
	psh        types.PartSetHeader
}

// callRecorder records, in order, the calls that point the propagator at a block or move its round.
type callRecorder struct {
	propagation.Propagator

	mtx   cmtsync.Mutex
	calls []propagatorCall
}

func (r *callRecorder) AddCommitment(height int64, round int32, psh *types.PartSetHeader) {
	r.mtx.Lock()
	r.calls = append(r.calls, propagatorCall{commitment: true, height: height, round: round, psh: *psh})
	r.mtx.Unlock()
	r.Propagator.AddCommitment(height, round, psh)
}

func (r *callRecorder) AddBlock(height int64, round int32, parts *types.PartSet) {
	r.mtx.Lock()
	r.calls = append(r.calls, propagatorCall{block: true, height: height, round: round, psh: parts.Header()})
	r.mtx.Unlock()
	r.Propagator.AddBlock(height, round, parts)
}

func (r *callRecorder) AddProposedBlock(height int64, round int32, parts *types.PartSet) {
	r.mtx.Lock()
	r.calls = append(r.calls, propagatorCall{proposed: true, height: height, round: round, psh: parts.Header()})
	r.mtx.Unlock()
	r.Propagator.AddProposedBlock(height, round, parts)
}

func (r *callRecorder) SetConsensusState(height int64, round int32, proposer crypto.PubKey) {
	r.mtx.Lock()
	r.calls = append(r.calls, propagatorCall{height: height, round: round})
	r.mtx.Unlock()
	r.Propagator.SetConsensusState(height, round, proposer)
}

func (r *callRecorder) snapshot() []propagatorCall {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	return append([]propagatorCall(nil), r.calls...)
}

func TestWALPeerMsg(t *testing.T) {
	prop := &types.Proposal{Height: 2, Round: 1}
	mi := msgInfo{Msg: &ProposalMessage{prop}}
	require.True(t, walPeerMsg(nil, prop, mi))
	require.False(t, walPeerMsg(nil, nil, mi), "rejected")
	require.False(t, walPeerMsg(prop, prop, mi), "already set")
	other := &types.Proposal{Height: 2, Round: 1}
	require.False(t, walPeerMsg(other, other, mi), "another proposal already set")
	require.False(t, walPeerMsg(nil, prop, msgInfo{Msg: &BlockPartMessage{Height: 2, Round: 1}}))
	require.False(t, walPeerMsg(nil, prop, msgInfo{Msg: &VoteMessage{&types.Vote{Height: 2, Round: 1}}}))
}

// A peer cannot make the node write proposals it rejects to the WAL.
func TestWALWritesOnlyAcceptedProposal(t *testing.T) {
	f := newLockFixture(t, true, false)
	cs := f.newState()
	require.NoError(t, cs.Start())
	prop, _ := decideProposal(context.Background(), t, cs, f.vss[f.p0], 1, 0)
	for i := 0; i < 5; i++ {
		bad := *prop
		bad.Signature = append([]byte(nil), prop.Signature...)
		bad.Signature[i] ^= 1
		require.NoError(t, cs.SetProposal(&bad, "peer"))
	}
	require.NoError(t, cs.SetProposal(prop, "peer"))
	require.Eventually(t, func() bool { return cs.GetRoundState().Proposal != nil }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, cs.Stop())
	cs.Wait()

	var written []*types.Proposal
	for _, m := range walMsgs(t, f.config.Consensus.WalFile()) {
		if mi, ok := m.Msg.(msgInfo); ok {
			if pm, ok := mi.Msg.(*ProposalMessage); ok {
				written = append(written, pm.Proposal)
			}
		}
	}
	require.Len(t, written, 1)
	require.Equal(t, prop.Signature, written[0].Signature)
}

// Replaying a lock without its bytes leaves the propagator and the round's proposal alone;
// OnStart refetches the final lock once replay is done.
func TestReplayLockInfoDefersRefetch(t *testing.T) {
	cs, _ := randState(1)
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	psh := types.PartSetHeader{Total: 2, Hash: cmtrand.Bytes(32)}
	li := LockInfo{Height: 1, Round: 0, BlockID: types.BlockID{Hash: cmtrand.Bytes(32), PartSetHeader: psh}}

	require.NoError(t, cs.readReplayMessage(&TimedWALMessage{Msg: li}, nil))
	require.EqualValues(t, 0, cs.GetRoundState().LockedRound)
	require.Nil(t, cs.GetRoundState().ProposalBlockParts)
	require.Empty(t, rec.snapshot())
}

// A node restores its lock by ID and refetches the block once, for the final lock: after
// a relock at round 1 only that round is asked for, after an unlock nothing is.
func TestRestoredLockRefetchedOnce(t *testing.T) {
	for _, relock := range []bool{true, false} {
		t.Run(fmt.Sprintf("relock=%v", relock), func(t *testing.T) {
			f := newLockFixture(t, true, false)
			cs1 := f.newState()
			newRoundCh, voteCh := startRestarted(t, cs1)
			_, block, parts := f.lockOnX(t, cs1)
			xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
			nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
			f.moveToRound1(t, cs1, newRoundCh)
			if relock {
				prop := types.NewProposal(1, 1, 0, xID)
				pp := prop.ToProto()
				require.NoError(t, f.vss[f.p1].SignProposal(cs1.state.ChainID, pp))
				prop.Signature = pp.Signature
				require.NoError(t, cs1.SetProposalAndBlock(prop, block, parts, "peer"))
				signAddVotes(cs1, cmtproto.PrevoteType, xID.Hash, xID.PartSetHeader, false, f.others...)
			} else {
				signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, f.others...)
			}
			nextVote(t, voteCh, 1, 1, cmtproto.PrecommitType)
			rs := cs1.GetRoundState()
			require.Equal(t, relock, rs.IsLocked())
			require.NoError(t, cs1.Stop())
			cs1.Wait()

			cs := f.newState()
			rec := &callRecorder{Propagator: cs.propagator}
			cs.propagator = rec
			startRestarted(t, cs)
			var refetches []propagatorCall
			for _, c := range rec.snapshot() {
				if c.commitment {
					refetches = append(refetches, c)
				}
			}
			rs = cs.GetRoundState()
			if relock {
				require.EqualValues(t, 1, rs.LockedRound)
				require.Nil(t, rs.LockedBlock)
				require.Equal(t, []propagatorCall{{commitment: true, height: 1, round: 1, psh: xID.PartSetHeader}}, refetches)
			} else {
				require.False(t, rs.IsLocked())
				require.Empty(t, refetches)
			}
		})
	}
}

// A validator that prevoted a peer's block restarts with the proposal, so the
// block's parts are accepted again and it precommits the block on the polka.
func TestRestartAfterPrevoteRefetchesProposalBlock(t *testing.T) {
	f := newLockFixture(t, true, false)
	cs1 := f.newState()
	require.NoError(t, cs1.Start())
	voteCh := subscribeToVoter(cs1, cs1.privValidatorPubKey.Address())
	prop, block := decideProposal(context.Background(), t, cs1, f.vss[f.p0], 1, 0)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.NoError(t, cs1.SetProposalAndBlock(prop, block, parts, "peer"))
	nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
	require.NoError(t, cs1.Stop())
	cs1.Wait()

	cs := f.newState()
	_, voteCh = startRestarted(t, cs)
	rs := cs.GetRoundState()
	require.NotNil(t, rs.Proposal, "the peer's proposal was not written to the WAL")
	require.Equal(t, prop.BlockID, rs.Proposal.BlockID)
	require.Nil(t, rs.ProposalBlock)

	addParts(t, cs, parts, 0)
	signAddVotes(cs, cmtproto.PrevoteType, block.Hash(), parts.Header(), false, f.others...)
	v := nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
	require.Equal(t, prop.BlockID, v.BlockID)
}

// A validator that journaled a peer's proposal restarts with the part set
// header but not the bytes, and its propagator starts empty. When the polka or
// the commit for that block arrives, the node must ask the propagator for the
// block: nothing else requests it, and the commit step has no timeout.
func TestRestartedProposalRefetchedOnPolkaAndCommit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		voteType cmtproto.SignedMsgType
	}{
		{"polka", cmtproto.PrevoteType},
		{"commit", cmtproto.PrecommitType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLockFixture(t, true, false)
			cs1 := f.newState()
			require.NoError(t, cs1.Start())
			voteCh := subscribeToVoter(cs1, cs1.privValidatorPubKey.Address())
			prop, block := decideProposal(context.Background(), t, cs1, f.vss[f.p0], 1, 0)
			parts, err := block.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)
			require.NoError(t, cs1.SetProposalAndBlock(prop, block, parts, "peer"))
			nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
			require.NoError(t, cs1.Stop())
			cs1.Wait()

			cs := f.newState()
			rec := &callRecorder{Propagator: cs.propagator}
			cs.propagator = rec
			startRestarted(t, cs)
			rs := cs.GetRoundState()
			require.True(t, rs.ProposalBlockParts.HasHeader(parts.Header()), "replay did not restore the proposal's part set header")
			require.Nil(t, rs.ProposalBlock)
			refetch := propagatorCall{commitment: true, height: 1, round: 0, psh: parts.Header()}
			require.NotContains(t, rec.snapshot(), refetch)

			signAddVotes(cs, tc.voteType, block.Hash(), parts.Header(), false, f.others...)
			require.Eventually(t, func() bool {
				return slices.ContainsFunc(rec.snapshot(), func(c propagatorCall) bool { return reflect.DeepEqual(c, refetch) })
			}, 5*time.Second, 10*time.Millisecond, "the block was never requested from the propagator")

			if tc.voteType == cmtproto.PrecommitType {
				addParts(t, cs, parts, 0)
				require.Eventually(t, func() bool { return cs.GetRoundState().Height == 2 },
					5*time.Second, 10*time.Millisecond, "the committed block was not finalized")
			}
		})
	}
}

// The propagator may hold another block for the round, for example a second
// proposal that a proposer signed. The committed block is still requested, and
// it replaces that entry.
func TestRestartedProposalRefetchedOverAnotherBlock(t *testing.T) {
	f := newLockFixture(t, true, false)
	cs1 := f.newState()
	require.NoError(t, cs1.Start())
	voteCh := subscribeToVoter(cs1, cs1.privValidatorPubKey.Address())
	prop, block := decideProposal(context.Background(), t, cs1, f.vss[f.p0], 1, 0)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.NoError(t, cs1.SetProposalAndBlock(prop, block, parts, "peer"))
	nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
	require.NoError(t, cs1.Stop())
	cs1.Wait()

	cs := f.newState()
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	startRestarted(t, cs)
	other := types.PartSetHeader{Total: 1, Hash: cmtrand.Bytes(32)}
	rec.Propagator.AddCommitment(1, 0, &other) // not recorded
	_, held, has := rec.GetProposal(1, 0)
	require.True(t, has)
	require.True(t, held.HasHeader(other))

	signAddVotes(cs, cmtproto.PrecommitType, block.Hash(), parts.Header(), false, f.others...)
	refetch := propagatorCall{commitment: true, height: 1, round: 0, psh: parts.Header()}
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(rec.snapshot(), func(c propagatorCall) bool { return reflect.DeepEqual(c, refetch) })
	}, 5*time.Second, 10*time.Millisecond, "the committed block was not requested over the other entry")
}

// A commit always registers its part set with the propagator, also when the
// propagator already holds an incomplete entry for it: an entry of an older
// round is fetched only after AddCommitment marks it.
func TestCommitRegistersHeldHeaderWithPropagator(t *testing.T) {
	f := newLockFixture(t, true, false)
	cs1 := f.newState()
	require.NoError(t, cs1.Start())
	voteCh := subscribeToVoter(cs1, cs1.privValidatorPubKey.Address())
	prop, block := decideProposal(context.Background(), t, cs1, f.vss[f.p0], 1, 0)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.NoError(t, cs1.SetProposalAndBlock(prop, block, parts, "peer"))
	nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
	require.NoError(t, cs1.Stop())
	cs1.Wait()

	cs := f.newState()
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	startRestarted(t, cs)
	psh := parts.Header()
	rec.Propagator.AddCommitment(1, 0, &psh) // not recorded
	_, held, has := rec.GetProposal(1, 0)
	require.True(t, has)
	require.True(t, held.HasHeader(psh))
	require.False(t, held.IsComplete())

	signAddVotes(cs, cmtproto.PrecommitType, block.Hash(), psh, false, f.others...)
	commit := propagatorCall{commitment: true, height: 1, round: 0, psh: psh}
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(rec.snapshot(), func(c propagatorCall) bool { return reflect.DeepEqual(c, commit) })
	}, 5*time.Second, 10*time.Millisecond, "the commit was not registered with the propagator")
}

// A node locked by ID refetches the block, fills the lock bytes once the parts
// arrive and, as a later proposer, re-proposes the locked block.
func TestRestartedLockRefetchesAndReproposes(t *testing.T) {
	f := newLockFixture(t, true, false)
	_, block, parts := f.lockAndStop(t)
	xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}

	cs := f.newState()
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	newRoundCh, _ := startRestarted(t, cs)
	calls := rec.snapshot()
	require.Contains(t, calls, propagatorCall{commitment: true, height: 1, round: 0, psh: parts.Header()})
	require.Equal(t, propagatorCall{height: 1, round: 0}, calls[len(calls)-1], "SetConsensusState must follow the refetch")
	require.Nil(t, cs.GetRoundState().LockedBlock)

	addParts(t, cs, parts, 0)
	require.Eventually(t, func() bool {
		rs := cs.GetRoundState()
		return blockMatchesBlockID(rs.LockedBlock, rs.LockedBlockParts, xID)
	}, 5*time.Second, 10*time.Millisecond)
	rs := cs.GetRoundState()
	require.EqualValues(t, 0, rs.ValidRound)
	require.True(t, blockMatchesBlockID(rs.ValidBlock, rs.ValidBlockParts, xID))
	require.Contains(t, rec.snapshot(), propagatorCall{block: true, height: 1, round: 0, psh: parts.Header()})

	p := f.nextOwnProposal(t, cs, newRoundCh)
	require.Equal(t, xID, p.BlockID)
	require.EqualValues(t, 0, p.POLRound)
}

// lockRoundFeeder delivers a round's parts on the part channel, then holds the complete set, as the propagator does.
type lockRoundFeeder struct {
	propagation.Propagator

	partChan chan types.PartInfo
	mtx      cmtsync.Mutex
	round    int32
	parts    *types.PartSet
}

func (f *lockRoundFeeder) GetPartChan() <-chan types.PartInfo { return f.partChan }

func (f *lockRoundFeeder) GetProposal(height int64, round int32) (*types.Proposal, *types.PartSet, bool) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.parts != nil && round == f.round {
		return &types.Proposal{Height: height, Round: round}, f.parts, true
	}
	return f.Propagator.GetProposal(height, round)
}

// deliver holds parts as round's complete set and, if send, passes them on the part channel.
func (f *lockRoundFeeder) deliver(round int32, parts *types.PartSet, send bool) {
	f.mtx.Lock()
	f.round, f.parts = round, parts
	f.mtx.Unlock()
	for i := 0; send && i < int(parts.Total()); i++ {
		f.partChan <- types.PartInfo{Part: parts.GetPart(i), Height: 1, Round: round}
	}
}

// labelCounter counts per label values; With views share the counts.
type labelCounter struct {
	mtx    *cmtsync.Mutex
	counts map[string]float64
	lvs    string
}

func (c *labelCounter) With(lvs ...string) metrics.Counter {
	return &labelCounter{mtx: c.mtx, counts: c.counts, lvs: c.lvs + strings.Join(lvs, "=")}
}

func (c *labelCounter) Add(delta float64) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.counts[c.lvs] += delta
}

func (c *labelCounter) get(lvs ...string) float64 {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return c.counts[strings.Join(lvs, "=")]
}

// A node locked by ID whose lock-round parts arrive only after it left that round (live, during
// replay or with the current round's proposal complete) fills the lock and re-proposes it with its
// lock round as POL. A block the propagator completed without passing parts on is taken when it proposes.
func TestRestartedLockFilledInLaterRound(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		inReplay, send, proposed bool
	}{{"live", false, true, false}, {"in_replay", true, true, false}, {"held_only", false, false, false}, {"round_1_proposal_complete", false, true, true}} {
		inReplay := tc.inReplay
		t.Run(tc.name, func(t *testing.T) {
			f := newLockFixture(t, true, false)
			var block *types.Block
			var parts *types.PartSet
			if inReplay {
				cs1 := f.newState()
				newRoundCh, voteCh := startRestarted(t, cs1)
				_, block, parts = f.lockOnX(t, cs1)
				nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
				// Two nil precommits: round 1 starts on the precommit timeout, which is in the WAL.
				signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, false, f.others[:2]...)
				waitRound(t, newRoundCh, 1, 1)
				incrementRound(f.vss...)
				require.NoError(t, cs1.Stop())
				cs1.Wait()
			} else {
				_, block, parts = f.lockAndStop(t)
			}
			xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}

			cs := f.newState()
			feed := &lockRoundFeeder{Propagator: cs.propagator, partChan: make(chan types.PartInfo, parts.Total())}
			rec := &callRecorder{Propagator: feed}
			cs.propagator = rec
			received := &labelCounter{mtx: &cmtsync.Mutex{}, counts: map[string]float64{}}
			cs.metrics.BlockGossipPartsReceived = received
			newRoundCh, voteCh := startRestarted(t, cs)
			if !inReplay {
				f.moveToRound1(t, cs, newRoundCh)
			}
			if tc.proposed {
				f.proposeFreshY(t, cs)
				nextVote(t, voteCh, 1, 1, cmtproto.PrevoteType)
				require.True(t, cs.GetRoundState().ProposalBlockParts.IsComplete())
			}
			rs := cs.GetRoundState()
			require.EqualValues(t, 1, rs.Round)
			require.EqualValues(t, 0, rs.LockedRound)
			require.Nil(t, rs.LockedBlock)

			feed.deliver(0, parts, tc.send)
			if tc.send {
				require.Eventually(t, func() bool {
					rs := cs.GetRoundState()
					return blockMatchesBlockID(rs.LockedBlock, rs.LockedBlockParts, xID)
				}, 5*time.Second, 10*time.Millisecond)
				require.Zero(t, received.get("matches_current", "false"), "lock-round parts went through addProposalBlockPart")
			}

			p := f.nextOwnProposal(t, cs, newRoundCh)
			require.Equal(t, xID, p.BlockID)
			require.EqualValues(t, 0, p.POLRound)
			rs = cs.GetRoundState()
			require.True(t, blockMatchesBlockID(rs.LockedBlock, rs.LockedBlockParts, xID))
			require.True(t, blockMatchesBlockID(rs.ValidBlock, rs.ValidBlockParts, xID))
			require.Contains(t, rec.snapshot(), propagatorCall{block: true, height: 1, round: 0, psh: parts.Header()})
		})
	}
}

// A lock held by ID takes the propagator's lock-round block only if both its hash and its
// part set header match: the header is what binds the tx bytes, which the hash does not cover.
func TestFillLockFromPropagatorChecksBlockID(t *testing.T) {
	cs, _ := randState(1)
	feed := &lockRoundFeeder{Propagator: cs.propagator}
	cs.propagator = feed
	block, parts := proposalBlock(t, cs)
	twinParts := sameHashOtherTxs(t, block)
	require.NotEqual(t, parts.Header(), twinParts.Header())
	xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
	for _, tc := range []struct {
		name  string
		lock  types.BlockID
		held  *types.PartSet
		fills bool
	}{
		{"matching", xID, parts, true},
		{"wrong hash", types.BlockID{Hash: cmtrand.Bytes(32), PartSetHeader: parts.Header()}, parts, false},
		{"same hash, other tx bytes", xID, twinParts, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs.clearLock()
			cs.rs.LockedRound, cs.rs.LockedBlockID = 0, tc.lock
			feed.deliver(0, tc.held, false)
			cs.fillLockFromPropagator()
			if !tc.fills {
				require.Nil(t, cs.rs.LockedBlock)
				return
			}
			require.True(t, blockMatchesBlockID(cs.rs.LockedBlock, cs.rs.LockedBlockParts, xID))
		})
	}
}

// Filling a lock held by ID leaves a newer valid block of another block alone.
func TestFillLockKeepsNewerValidBlock(t *testing.T) {
	cs, _ := randState(1)
	feed := &lockRoundFeeder{Propagator: cs.propagator}
	cs.propagator = feed
	_, p1, b2, p2 := lockUnderNewerValid(t, cs)
	feed.deliver(1, p1, false)
	cs.fillLockFromPropagator()
	require.Same(t, p1, cs.rs.LockedBlockParts)
	require.EqualValues(t, 3, cs.rs.ValidRound)
	require.Same(t, b2, cs.rs.ValidBlock)
	require.Same(t, p2, cs.rs.ValidBlockParts)
}

// lockUnderNewerValid locks cs by ID on B1 at round 1 and sets B2 as its valid block at round 3.
// It stands in for a replayed WAL: OnStart's shareBlock reads only the height and these rounds.
func lockUnderNewerValid(t *testing.T, cs *State) (b1 *types.Block, p1 *types.PartSet, b2 *types.Block, p2 *types.PartSet) {
	t.Helper()
	b1, p1 = proposalBlock(t, cs)
	b2, p2 = freshBlock(t, cs)
	cs.rs.LockedRound, cs.rs.LockedBlockID = 1, types.BlockID{Hash: b1.Hash(), PartSetHeader: p1.Header()}
	cs.rs.ValidRound, cs.rs.ValidBlock, cs.rs.ValidBlockParts = 3, b2, p2
	return b1, p1, b2, p2
}

// proposalBlock builds a block for cs's height from its mempool.
func proposalBlock(t *testing.T, cs *State) (*types.Block, *types.PartSet) {
	t.Helper()
	cs.mtx.Lock()
	block, parts, err := cs.createProposalBlock(context.Background())
	cs.mtx.Unlock()
	require.NoError(t, err)
	return block, parts
}

// freshBlock adds a mempool tx, so the block differs from earlier ones.
func freshBlock(t *testing.T, cs *State) (*types.Block, *types.PartSet) {
	t.Helper()
	require.NoError(t, assertMempool(cs.txNotifier).CheckTx(kvstore.NewTx("fresh", cmtrand.Str(8)), nil, mempl.TxInfo{}))
	return proposalBlock(t, cs)
}

// sameHashOtherTxs returns the parts of block with a tx appended under the same header, hence the same hash.
func sameHashOtherTxs(t *testing.T, block *types.Block) *types.PartSet {
	t.Helper()
	pb, err := block.ToProto()
	require.NoError(t, err)
	pb.Data.Txs = append(pb.Data.Txs, []byte("forged"))
	pb.Data.Hash = block.DataHash
	twin, err := types.BlockFromProto(pb)
	require.NoError(t, err)
	require.Equal(t, block.Hash(), twin.Hash())
	parts, err := twin.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	return parts
}

// A restarted node hands its locked block X to the propagator for the lock round, and
// adopts and hands it over for round 1 on a polka for X while Y is proposed there.
func TestLockedBlockSharedWithPropagator(t *testing.T) {
	f := newLockFixture(t, true, true)
	xID := f.lockOwnAndStop(t)

	cs := f.newState()
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	newRoundCh, voteCh := startRestarted(t, cs)
	psh := xID.PartSetHeader
	require.Contains(t, rec.snapshot(), propagatorCall{block: true, height: 1, round: 0, psh: psh})

	f.moveToRound1(t, cs, newRoundCh)
	f.proposeFreshY(t, cs)
	nextVote(t, voteCh, 1, 1, cmtproto.PrevoteType)
	signAddVotes(cs, cmtproto.PrevoteType, xID.Hash, psh, false, f.others...)
	nextVote(t, voteCh, 1, 1, cmtproto.PrecommitType)
	calls := rec.snapshot()
	require.Contains(t, calls, propagatorCall{block: true, height: 1, round: 1, psh: psh})
	require.NotContains(t, calls, propagatorCall{commitment: true, height: 1, round: 1, psh: psh})
	rs := cs.GetRoundState()
	require.EqualValues(t, 1, rs.ValidRound)
	require.True(t, blockMatchesBlockID(rs.ValidBlock, rs.ValidBlockParts, xID))
}

// A node restarting locked on one block with a newer valid block hands both to the propagator.
func TestRestartSharesLockedAndValidBlocks(t *testing.T) {
	f := newLockFixture(t, false, false)
	cs := f.newState()
	b1, p1, _, p2 := lockUnderNewerValid(t, cs)
	cs.rs.LockedBlock, cs.rs.LockedBlockParts = b1, p1
	rec := &callRecorder{Propagator: cs.propagator}
	cs.propagator = rec
	startRestarted(t, cs)
	calls := rec.snapshot()
	require.Contains(t, calls, propagatorCall{block: true, height: 1, round: 1, psh: p1.Header()})
	require.Contains(t, calls, propagatorCall{block: true, height: 1, round: 3, psh: p2.Header()})
}

// A polka for the locked block, re-proposed without its parts, completes the
// proposal from the lock, so the node prevotes before the propose timeout.
func TestPolkaOnHeldBlockPrevotesAtOnce(t *testing.T) {
	f := newLockFixture(t, true, false)
	cs := f.newState()
	newRoundCh, voteCh := startRestarted(t, cs)
	_, block, parts := f.lockOnX(t, cs)
	nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
	f.moveToRound1(t, cs, newRoundCh)

	xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
	prop := types.NewProposal(1, 1, 0, xID)
	pp := prop.ToProto()
	require.NoError(t, f.vss[f.p1].SignProposal(cs.state.ChainID, pp))
	prop.Signature = pp.Signature
	require.NoError(t, cs.SetProposal(prop, "peer"))
	require.Eventually(t, func() bool { return cs.GetRoundState().Proposal != nil }, time.Second, 5*time.Millisecond)

	start := time.Now()
	signAddVotes(cs, cmtproto.PrevoteType, xID.Hash, xID.PartSetHeader, false, f.others...)
	require.Equal(t, xID, nextVote(t, voteCh, 1, 1, cmtproto.PrevoteType).BlockID)
	require.Less(t, time.Since(start), cs.state.Timeouts.TimeoutPropose/2)
}

// A polka or commit for the locked block makes it the proposal block, though the valid block differs.
func TestUseHeldBlockTakesLockedBlock(t *testing.T) {
	cs, _ := randState(1)
	b1, p1, _, _ := lockUnderNewerValid(t, cs)
	cs.rs.LockedBlock, cs.rs.LockedBlockParts = b1, p1
	require.True(t, cs.useHeldBlock(4, cs.rs.LockedBlockID))
	require.Same(t, b1, cs.rs.ProposalBlock)
	require.Same(t, p1, cs.rs.ProposalBlockParts)
}

// A node that unlocked keeps X as its valid block; when X gets a polka or a commit in a
// later round whose proposal it never received, it precommits and commits X without refetching.
func TestValidBlockUsedAfterUnlock(t *testing.T) {
	for _, polka := range []bool{true, false} {
		t.Run(fmt.Sprintf("polka=%v", polka), func(t *testing.T) {
			f := newLockFixture(t, true, false)
			cs := f.newState()
			newRoundCh, voteCh := startRestarted(t, cs)
			_, block, parts := f.lockOnX(t, cs)
			xID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
			nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
			f.moveToRound1(t, cs, newRoundCh)
			signAddVotes(cs, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, f.others...)
			require.Eventually(t, func() bool { return !cs.GetRoundState().IsLocked() }, time.Second, 5*time.Millisecond)

			// first later round whose proposer is not us, so X is not proposed to us there
			vals, r := cs.GetRoundState().Validators.Copy(), int32(1)
			for r == 1 || bytes.Equal(vals.GetProposer().Address, cs.privValidatorPubKey.Address()) {
				vals.IncrementProposerPriority(1)
				r++
				incrementRound(f.vss...)
			}
			if polka {
				signAddVotes(cs, cmtproto.PrevoteType, xID.Hash, xID.PartSetHeader, false, f.others...)
			}
			signAddVotes(cs, cmtproto.PrecommitType, xID.Hash, xID.PartSetHeader, false, f.others...)
			require.Eventually(t, func() bool { return cs.GetRoundState().Height == 2 }, 5*time.Second, 10*time.Millisecond)
			if polka {
				require.Equal(t, xID, nextVote(t, voteCh, 1, r, cmtproto.PrecommitType).BlockID)
			}
		})
	}
}

// A round-0 proposer locked on its own block restarts with the bytes from its
// WAL and re-proposes that block, with its lock round as POL, when it proposes again.
func TestRestartedProposerReproposesLock(t *testing.T) {
	f := newLockFixture(t, true, true)
	xID := f.lockOwnAndStop(t)

	cs := f.newState()
	newRoundCh, _ := startRestarted(t, cs)
	rs := cs.GetRoundState()
	require.True(t, blockMatchesBlockID(rs.LockedBlock, rs.LockedBlockParts, xID))
	require.EqualValues(t, 0, rs.ValidRound)

	p := f.nextOwnProposal(t, cs, newRoundCh)
	require.Equal(t, xID, p.BlockID)
	require.EqualValues(t, 0, p.POLRound)
}

// A proposer that relocks its own block at a later round restarts with Valid*
// at the relock round, as before the crash, and uses it as POL when it proposes again.
func TestRestartedProposerKeepsRelockRound(t *testing.T) {
	f := newLockFixture(t, true, true)
	cs1 := f.newState()
	newRoundCh, voteCh := startRestarted(t, cs1)
	v := nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
	signAddVotes(cs1, cmtproto.PrevoteType, v.BlockID.Hash, v.BlockID.PartSetHeader, false, f.others...)
	nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
	// Two nil precommits: round 1 starts on the precommit timeout, which is in the WAL.
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, false, f.others[:2]...)
	waitRound(t, newRoundCh, 1, 1)
	incrementRound(f.vss...)

	rs := cs1.GetRoundState()
	prop := types.NewProposal(1, 1, 0, v.BlockID)
	pp := prop.ToProto()
	require.NoError(t, f.vss[f.p1].SignProposal(cs1.state.ChainID, pp))
	prop.Signature = pp.Signature
	require.NoError(t, cs1.SetProposalAndBlock(prop, rs.LockedBlock, rs.LockedBlockParts, "peer"))
	nextVote(t, voteCh, 1, 1, cmtproto.PrevoteType)
	signAddVotes(cs1, cmtproto.PrevoteType, v.BlockID.Hash, v.BlockID.PartSetHeader, false, f.others...)
	nextVote(t, voteCh, 1, 1, cmtproto.PrecommitType)
	rs = cs1.GetRoundState()
	require.EqualValues(t, 1, rs.LockedRound)
	require.EqualValues(t, 1, rs.ValidRound)
	require.NoError(t, cs1.Stop())
	cs1.Wait()

	cs := f.newState()
	newRoundCh, _ = startRestarted(t, cs)
	rs = cs.GetRoundState()
	require.EqualValues(t, 1, rs.Round)
	require.EqualValues(t, 1, rs.LockedRound)
	require.EqualValues(t, 1, rs.ValidRound)

	p := f.nextOwnProposal(t, cs, newRoundCh)
	require.Equal(t, v.BlockID, p.BlockID)
	require.EqualValues(t, 1, p.POLRound)
}

// lockOwnAndStop has our round 0 proposer lock on its own proposal, then stops it.
func (f *lockFixture) lockOwnAndStop(t *testing.T) types.BlockID {
	t.Helper()
	cs := f.newState()
	voteCh := subscribeToVoter(cs, cs.privValidatorPubKey.Address())
	require.NoError(t, cs.Start())
	v := nextVote(t, voteCh, 1, 0, cmtproto.PrevoteType)
	signAddVotes(cs, cmtproto.PrevoteType, v.BlockID.Hash, v.BlockID.PartSetHeader, false, f.others...)
	nextVote(t, voteCh, 1, 0, cmtproto.PrecommitType)
	require.NoError(t, cs.Stop())
	cs.Wait()
	return v.BlockID
}

// nextOwnProposal skips rounds with nil precommits until our node proposes again
// and returns its proposal; a mempool tx makes a fresh block differ from the lock.
func (f *lockFixture) nextOwnProposal(t *testing.T, cs *State, newRoundCh <-chan cmtpubsub.Message) *types.Proposal {
	t.Helper()
	require.NoError(t, assertMempool(cs.txNotifier).CheckTx(kvstore.NewTx("fresh", "z"), nil, mempl.TxInfo{}))
	vals := f.state.Validators.Copy()
	ours := cs.privValidatorPubKey.Address()
	from := cs.GetRoundState().Round
	r := int32(0)
	for r <= from || !bytes.Equal(vals.GetProposer().Address, ours) {
		vals.IncrementProposerPriority(1)
		r++
	}
	for rr := from; rr < r; rr++ {
		signAddVotes(cs, cmtproto.PrecommitType, nil, types.PartSetHeader{}, false, f.others...)
		waitRound(t, newRoundCh, 1, rr+1)
		incrementRound(f.vss...)
	}
	require.Eventually(t, func() bool {
		p := cs.GetRoundState().Proposal
		return p != nil && p.Round == r
	}, 5*time.Second, 10*time.Millisecond)
	return cs.GetRoundState().Proposal
}

func addParts(t *testing.T, cs *State, parts *types.PartSet, round int32) {
	t.Helper()
	for i := 0; i < int(parts.Total()); i++ {
		require.NoError(t, cs.AddProposalBlockPart(1, round, parts.GetPart(i), "peer"))
	}
}
