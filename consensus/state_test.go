package consensus

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	abci "github.com/cometbft/cometbft/abci/types"
	abcimocks "github.com/cometbft/cometbft/abci/types/mocks"
	cstypes "github.com/cometbft/cometbft/consensus/types"
	"github.com/cometbft/cometbft/crypto/merkle"
	"github.com/cometbft/cometbft/crypto/tmhash"
	"github.com/cometbft/cometbft/internal/test"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/protoio"
	cmtpubsub "github.com/cometbft/cometbft/libs/pubsub"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	p2pmock "github.com/cometbft/cometbft/p2p/mock"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sm "github.com/cometbft/cometbft/state"
	smmocks "github.com/cometbft/cometbft/state/mocks"
	"github.com/cometbft/cometbft/types"
	cmttime "github.com/cometbft/cometbft/types/time"
)

/*

ProposeSuite
x * TestProposerSelection0 - round robin ordering, round 0
x * TestProposerSelection2 - round robin ordering, round 2++
x * TestEnterProposeNoValidator - timeout into prevote round
x * TestEnterPropose - finish propose without timing out (we have the proposal)
x * TestBadProposal - 2 vals, bad proposal (bad block state hash), should prevote and precommit nil
x * TestOversizedBlock - block with too many txs should be rejected
FullRoundSuite
x * TestFullRound1 - 1 val, full successful round
x * TestFullRoundNil - 1 val, full round of nil
x * TestFullRound2 - 2 vals, both required for full round
LockSuite
x * TestLockNoPOL - 2 vals, 4 rounds. one val locked, precommits nil every round except first.
x * TestLockPOLRelock - 4 vals, one precommits, other 3 polka at next round, so we unlock and precomit the polka
x * TestLockPOLUnlock - 4 vals, one precommits, other 3 polka nil at next round, so we unlock and precomit nil
x * TestLockPOLSafety1 - 4 vals. We shouldn't change lock based on polka at earlier round
x * TestLockPOLSafety2 - 4 vals. After unlocking, we shouldn't relock based on polka at earlier round
  * TestNetworkLock - once +1/3 precommits, network should be locked
  * TestNetworkLockPOL - once +1/3 precommits, the block with more recent polka is committed
SlashingSuite
x * TestSlashingPrevotes - a validator prevoting twice in a round gets slashed
x * TestSlashingPrecommits - a validator precomitting twice in a round gets slashed
CatchupSuite
  * TestCatchup - if we might be behind and we've seen any 2/3 prevotes, round skip to new round, precommit, or prevote
HaltSuite
x * TestHalt1 - if we see +2/3 precommits after timing out into new round, we should still commit

*/

//----------------------------------------------------------------------------------------------------
// ProposeSuite

func TestStateProposerSelection0(t *testing.T) {
	cs1, vss := randState(4)
	height, round := cs1.rs.Height, cs1.rs.Round

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)

	startTestRound(cs1, height, round)

	// Wait for new round so proposer is set.
	ensureNewRound(newRoundCh, height, round)

	// Commit a block and ensure proposer for the next height is correct.
	prop := cs1.GetRoundState().Validators.GetProposer()
	pv, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	address := pv.Address()
	if !bytes.Equal(prop.Address, address) {
		t.Fatalf("expected proposer to be validator %d. Got %X", 0, prop.Address)
	}

	// Wait for complete proposal.
	ensureNewProposal(proposalCh, height, round)

	rs := cs1.GetRoundState()
	signAddVotes(cs1, cmtproto.PrecommitType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), true, vss[1:]...)

	// Wait for new round so next validator is set.
	ensureNewRound(newRoundCh, height+1, 0)

	prop = cs1.GetRoundState().Validators.GetProposer()
	pv1, err := vss[1].GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	if !bytes.Equal(prop.Address, addr) {
		panic(fmt.Sprintf("expected proposer to be validator %d. Got %X", 1, prop.Address))
	}
}

// Now let's do it all again, but starting from round 2 instead of 0
func TestStateProposerSelection2(t *testing.T) {
	cs1, vss := randState(4) // test needs more work for more than 3 validators
	height := cs1.rs.Height
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)

	// this time we jump in at round 2
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)

	var round int32 = 2
	startTestRound(cs1, height, round)

	ensureNewRound(newRoundCh, height, round) // wait for the new round

	// everyone just votes nil. we get a new proposer each round
	for i := int32(0); int(i) < len(vss); i++ {
		prop := cs1.GetRoundState().Validators.GetProposer()
		pvk, err := vss[int(i+round)%len(vss)].GetPubKey()
		require.NoError(t, err)
		addr := pvk.Address()
		correctProposer := addr
		if !bytes.Equal(prop.Address, correctProposer) {
			panic(fmt.Sprintf(
				"expected RoundState.Validators.GetProposer() to be validator %d. Got %X",
				int(i+2)%len(vss),
				prop.Address))
		}

		rs := cs1.GetRoundState()
		signAddVotes(cs1, cmtproto.PrecommitType, nil, rs.ProposalBlockParts.Header(), true, vss[1:]...)
		ensureNewRound(newRoundCh, height, i+round+1) // wait for the new round event each round
		incrementRound(vss[1:]...)
	}
}

// a non-validator should timeout into the prevote round
func TestStateEnterProposeNoPrivValidator(t *testing.T) {
	cs, _ := randState(1)
	cs.SetPrivValidator(nil)
	height, round := cs.rs.Height, cs.rs.Round

	// Listen for propose timeout event
	timeoutCh := subscribe(cs.eventBus, types.EventQueryTimeoutPropose)

	startTestRound(cs, height, round)

	// if we're not a validator, EnterPropose should timeout
	ensureNewTimeout(timeoutCh, height, round, cs.config.TimeoutPropose.Nanoseconds())

	if cs.GetRoundState().Proposal != nil {
		t.Error("Expected to make no proposal, since no privValidator")
	}
}

// a validator should not timeout of the prevote round (TODO: unless the block is really big!)
func TestStateEnterProposeYesPrivValidator(t *testing.T) {
	cs, _ := randState(1)
	height, round := cs.rs.Height, cs.rs.Round

	// Listen for propose timeout event

	timeoutCh := subscribe(cs.eventBus, types.EventQueryTimeoutPropose)
	proposalCh := subscribe(cs.eventBus, types.EventQueryCompleteProposal)

	cs.enterNewRound(height, round)
	cs.startRoutines(3)

	ensureNewProposal(proposalCh, height, round)

	// Check that Proposal, ProposalBlock, ProposalBlockParts are set.
	rs := cs.GetRoundState()
	if rs.Proposal == nil {
		t.Error("rs.Proposal should be set")
	}
	if rs.ProposalBlock == nil {
		t.Error("rs.ProposalBlock should be set")
	}
	if rs.ProposalBlockParts.Total() == 0 {
		t.Error("rs.ProposalBlockParts should be set")
	}

	// if we're a validator, enterPropose should not timeout
	ensureNoNewTimeout(timeoutCh, cs.config.TimeoutPropose.Nanoseconds())
}

// A block assembled from parts carries tx hashes computed locally, not the proposer's.
func TestAddProposalBlockPartFillsCachedHashes(t *testing.T) {
	cs1, _ := randState(1)
	deliverTxsRange(t, cs1, 0, 10)

	block, parts, err := cs1.createProposalBlock(context.Background())
	require.NoError(t, err)
	require.Len(t, block.Txs, 10)
	want := make([][]byte, len(block.Txs))
	for i, tx := range block.Txs {
		want[i] = tx.Hash()
	}
	bogus := make([][]byte, len(block.Txs))
	for i := range bogus {
		bogus[i] = []byte("bogus")
	}
	block.SetCachedHashes(bogus)

	cs1.rs.ProposalBlockParts = types.NewPartSetFromHeader(parts.Header(), types.BlockPartSizeBytes)
	for i := range parts.Total() {
		msg := &BlockPartMessage{Height: cs1.rs.Height, Round: cs1.rs.Round, Part: parts.GetPart(int(i))}
		_, err := cs1.addProposalBlockPart(msg, "peer")
		require.NoError(t, err)
	}

	require.NotNil(t, cs1.rs.ProposalBlock)
	require.Equal(t, want, cs1.rs.ProposalBlock.CachedHashes())
}

// splitIntoParts splits bz into BlockPartSizeBytes chunks.
func splitIntoParts(bz []byte) [][]byte {
	partSize := int(types.BlockPartSizeBytes)
	var chunks [][]byte
	for len(bz) > partSize {
		chunks = append(chunks, bz[:partSize])
		bz = bz[partSize:]
	}
	return append(chunks, bz)
}

// deliverProposalBlockParts sets up cs.rs.ProposalBlockParts for the part set
// built from chunks and adds every part. It returns the part set header.
func deliverProposalBlockParts(t *testing.T, cs *State, chunks [][]byte) types.PartSetHeader {
	t.Helper()
	root, proofs := merkle.ProofsFromByteSlices(chunks)
	header := types.PartSetHeader{Total: uint32(len(chunks)), Hash: root}
	if !cs.rs.ProposalBlockParts.HasHeader(header) {
		cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(header, types.BlockPartSizeBytes)
	}
	for i, c := range chunks {
		part := &types.Part{Index: uint32(i), Bytes: c, Proof: *proofs[i]}
		msg := &BlockPartMessage{Height: cs.rs.Height, Round: cs.rs.Round, Part: part}
		_, err := cs.addProposalBlockPart(msg, "peer")
		require.NoError(t, err)
	}
	require.True(t, cs.rs.ProposalBlockParts.IsComplete())
	return header
}

// nonCanonicalProposalParts returns a proposal block and an encoding of it
// that decodes to the same block but is not its canonical encoding (a
// trailing unknown field).
func nonCanonicalProposalParts(t *testing.T, cs *State) (*types.Block, [][]byte) {
	t.Helper()
	block, _, err := cs.createProposalBlock(context.Background())
	require.NoError(t, err)
	pbb, err := block.ToProto()
	require.NoError(t, err)
	bz, err := proto.Marshal(pbb)
	require.NoError(t, err)
	// field 100, varint, value 1
	return block, splitIntoParts(append(bz, 0xa0, 0x06, 0x01))
}

// canonicalProposalParts returns a proposal block and its canonical encoding.
func canonicalProposalParts(t *testing.T, cs *State) (*types.Block, [][]byte) {
	t.Helper()
	block, parts, err := cs.createProposalBlock(context.Background())
	require.NoError(t, err)
	chunks := make([][]byte, parts.Total())
	for i := range chunks {
		chunks[i] = parts.GetPart(i).Bytes
	}
	return block, chunks
}

// popVote returns the next vote cs signed, or nil if none is queued.
func popVote(t *testing.T, cs *State) *types.Vote {
	t.Helper()
	for {
		select {
		case mi := <-cs.internalMsgQueue:
			if vm, ok := mi.Msg.(*VoteMessage); ok {
				return vm.Vote
			}
		default:
			return nil
		}
	}
}

// addTwoThirds adds +2/3 prevotes (or precommits) for blockID to cs.
func addTwoThirds(t *testing.T, cs *State, vss []*validatorStub, voteType cmtproto.SignedMsgType, blockID types.BlockID) {
	t.Helper()
	extEnabled := cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(cs.rs.Height)
	signExt := extEnabled && voteType == cmtproto.PrecommitType
	for _, vs := range vss {
		vote := signVote(vs, voteType, blockID.Hash, blockID.PartSetHeader, signExt)
		_, err := cs.rs.Votes.AddVote(vote, "peer", extEnabled)
		require.NoError(t, err)
	}
}

// A proposal whose parts are not the canonical encoding of the block is kept
// as the proposal block, so it can be finalized if committed, but flagged so
// it is never voted for. Other nodes (e.g. blocksync) rebuild the
// PartSetHeader by re-encoding the block and could not verify the committed
// BlockID.
func TestAddProposalBlockPartFlagsNonCanonicalEncoding(t *testing.T) {
	partSize := int(types.BlockPartSizeBytes)

	testCases := []struct {
		name string
		// exactParts rebuilds the block so its canonical encoding is an
		// exact multiple of the part size.
		exactParts   bool
		mutate       func(t *testing.T, bz []byte) [][]byte
		nonCanonical bool
	}{
		{
			name:   "canonical",
			mutate: func(_ *testing.T, bz []byte) [][]byte { return splitIntoParts(bz) },
		},
		{
			name: "trailing unknown field",
			mutate: func(_ *testing.T, bz []byte) [][]byte {
				// field 100, varint, value 1
				return splitIntoParts(append(bz, 0xa0, 0x06, 0x01))
			},
			nonCanonical: true,
		},
		{
			name: "non-minimal varint tag",
			mutate: func(t *testing.T, bz []byte) [][]byte {
				// Field 1 (header) tag 0x0a encoded as two bytes.
				require.Equal(t, byte(0x0a), bz[0])
				return splitIntoParts(append([]byte{0x8a, 0x00}, bz[1:]...))
			},
			nonCanonical: true,
		},
		{
			name:       "trailing empty part",
			exactParts: true,
			mutate: func(t *testing.T, bz []byte) [][]byte {
				require.Zero(t, len(bz)%partSize)
				return append(splitIntoParts(bz), []byte{})
			},
			nonCanonical: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs1, vss := randStateAtCanonicalGate(1)
			deliverTxsRange(t, cs1, 0, 5)

			block, honestParts, err := cs1.createProposalBlock(context.Background())
			require.NoError(t, err)
			if tc.exactParts {
				block, honestParts = makeBlockWithPartAlignedEncoding(t, cs1.state, block)
			}

			pbb, err := block.ToProto()
			require.NoError(t, err)
			bz, err := proto.Marshal(pbb)
			require.NoError(t, err)
			chunks := tc.mutate(t, bz)

			header := deliverProposalBlockParts(t, cs1, chunks)
			require.NotNil(t, cs1.rs.ProposalBlock)
			require.Equal(t, block.Hash(), cs1.rs.ProposalBlock.Hash())
			require.Equal(t, tc.nonCanonical, cs1.rs.ProposalBlockNonCanonical)
			if !tc.nonCanonical {
				require.Equal(t, honestParts.Header(), header)
				return
			}
			require.NotEqual(t, honestParts.Header(), header)

			// This is why such a block must not be voted for: the committed
			// BlockID would not be verifiable by a node that re-encodes the
			// block (blocksync).
			signedID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}
			commit, err := test.MakeCommit(signedID, block.Height, 0, cs1.state.Validators,
				[]types.PrivValidator{vss[0].PrivValidator}, cs1.state.ChainID, time.Now())
			require.NoError(t, err)
			reencoded, err := cs1.rs.ProposalBlock.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)
			reencodedID := types.BlockID{Hash: block.Hash(), PartSetHeader: reencoded.Header()}
			require.Error(t, cs1.state.Validators.VerifyCommit(cs1.state.ChainID, reencodedID, block.Height, commit))
		})
	}
}

func TestNonCanonicalProposalBlockPrevotesNil(t *testing.T) {
	for _, nonCanonical := range []bool{false, true} {
		t.Run(fmt.Sprintf("non_canonical=%t", nonCanonical), func(t *testing.T) {
			cs1, _ := randStateAtCanonicalGate(1)
			deliverTxsRange(t, cs1, 0, 5)
			proposalParts := canonicalProposalParts
			if nonCanonical {
				proposalParts = nonCanonicalProposalParts
			}
			block, chunks := proposalParts(t, cs1)
			deliverProposalBlockParts(t, cs1, chunks)
			require.Equal(t, nonCanonical, cs1.rs.ProposalBlockNonCanonical)

			// Voting steps release and re-take the state locks.
			cs1.lockAll()
			cs1.defaultDoPrevote(cs1.rs.Height, cs1.rs.Round)
			cs1.unlockAll()

			vote := popVote(t, cs1)
			require.NotNil(t, vote)
			require.Equal(t, cmtproto.PrevoteType, vote.Type)
			if nonCanonical {
				require.True(t, vote.BlockID.IsZero())
			} else {
				require.Equal(t, block.Hash(), vote.BlockID.Hash)
			}
		})
	}
}

func TestNonCanonicalProposalBlockIsNotLockedOrPrecommitted(t *testing.T) {
	for _, nonCanonical := range []bool{false, true} {
		t.Run(fmt.Sprintf("non_canonical=%t", nonCanonical), func(t *testing.T) {
			// cs1 is vss[0]; the other three validators hold +2/3 of the power.
			cs1, vss := randStateAtCanonicalGate(4)
			cs1.state.Timeouts.DelayedPrecommitTimeout = 0
			deliverTxsRange(t, cs1, 0, 5)
			proposalParts := canonicalProposalParts
			if nonCanonical {
				proposalParts = nonCanonicalProposalParts
			}
			block, chunks := proposalParts(t, cs1)
			header := deliverProposalBlockParts(t, cs1, chunks)
			blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}

			// Older validators prevoted for it.
			addTwoThirds(t, cs1, vss[1:], cmtproto.PrevoteType, blockID)
			// Voting steps release and re-take the state locks.
			cs1.lockAll()
			cs1.enterPrecommit(cs1.rs.Height, cs1.rs.Round)
			cs1.unlockAll()

			vote := popVote(t, cs1)
			require.NotNil(t, vote)
			require.Equal(t, cmtproto.PrecommitType, vote.Type)
			if nonCanonical {
				require.Nil(t, cs1.rs.LockedBlock)
				require.True(t, vote.BlockID.IsZero())
				// The block and its parts are kept in case it is committed.
				require.NotNil(t, cs1.rs.ProposalBlock)
				require.True(t, cs1.rs.ProposalBlockParts.HasHeader(header))
			} else {
				require.Equal(t, block.Hash(), cs1.rs.LockedBlock.Hash())
				require.Equal(t, blockID, vote.BlockID)
			}
		})
	}
}

// When the proposal block is non-canonical but the polka is for our canonical
// ValidBlock, useHeldBlock makes ValidBlock the proposal block. The flag must
// follow it, so the node locks and precommits ValidBlock.
func TestPolkaForValidBlockLocksItOverNonCanonicalProposalBlock(t *testing.T) {
	// cs1 is vss[0]; the other three validators hold +2/3 of the power.
	cs1, vss := randStateAtCanonicalGate(4)
	cs1.state.Timeouts.DelayedPrecommitTimeout = 0
	deliverTxsRange(t, cs1, 0, 5)

	// ValidBlock: a canonical block from an earlier polka.
	validBlock, validParts, err := cs1.createProposalBlock(context.Background())
	require.NoError(t, err)
	cs1.rs.ValidRound = cs1.rs.Round
	cs1.rs.ValidBlock, cs1.rs.ValidBlockParts = validBlock, validParts
	validID := types.BlockID{Hash: validBlock.Hash(), PartSetHeader: validParts.Header()}

	// The current proposal block is non-canonical.
	_, chunks := nonCanonicalProposalParts(t, cs1)
	deliverProposalBlockParts(t, cs1, chunks)
	require.True(t, cs1.rs.ProposalBlockNonCanonical)

	addTwoThirds(t, cs1, vss[1:], cmtproto.PrevoteType, validID)
	// Voting steps release and re-take the state locks.
	cs1.lockAll()
	cs1.enterPrecommit(cs1.rs.Height, cs1.rs.Round)
	cs1.unlockAll()

	vote := popVote(t, cs1)
	require.NotNil(t, vote)
	require.Equal(t, cmtproto.PrecommitType, vote.Type)
	require.Equal(t, validID, vote.BlockID)
	require.True(t, blockMatchesBlockID(cs1.rs.LockedBlock, cs1.rs.LockedBlockParts, validID))
	require.False(t, cs1.rs.ProposalBlockNonCanonical)
}

func TestNonCanonicalProposalBlockIsNotValidBlock(t *testing.T) {
	testCases := []struct {
		name string
		// polka gets +2/3 prevotes for blockID to cs, along whichever path
		// updates ValidBlock.
		polka func(t *testing.T, cs *State, vss []*validatorStub, blockID types.BlockID)
	}{
		{
			name: "polka after complete proposal (addVote)",
			polka: func(t *testing.T, cs *State, vss []*validatorStub, blockID types.BlockID) {
				for _, vs := range vss {
					vote := signVote(vs, cmtproto.PrevoteType, blockID.Hash, blockID.PartSetHeader, false)
					_, err := cs.addVote(vote, "peer")
					require.NoError(t, err)
				}
			},
		},
		{
			name: "complete proposal after polka (handleCompleteProposal)",
			polka: func(t *testing.T, cs *State, vss []*validatorStub, blockID types.BlockID) {
				addTwoThirds(t, cs, vss, cmtproto.PrevoteType, blockID)
				cs.handleCompleteProposal(cs.rs.Height)
			},
		},
	}
	for _, tc := range testCases {
		for _, nonCanonical := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/non_canonical=%t", tc.name, nonCanonical), func(t *testing.T) {
				// cs1 is vss[0]; the other three validators hold +2/3 of the power.
				cs1, vss := randStateAtCanonicalGate(4)
				deliverTxsRange(t, cs1, 0, 5)
				proposalParts := canonicalProposalParts
				if nonCanonical {
					proposalParts = nonCanonicalProposalParts
				}
				block, chunks := proposalParts(t, cs1)
				header := deliverProposalBlockParts(t, cs1, chunks)
				blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}

				tc.polka(t, cs1, vss[1:], blockID)

				if nonCanonical {
					require.Nil(t, cs1.rs.ValidBlock)
					require.Equal(t, int32(-1), cs1.rs.ValidRound)
					// The block is kept in case it is committed.
					require.True(t, blockMatchesBlockID(cs1.rs.ProposalBlock, cs1.rs.ProposalBlockParts, blockID))
				} else {
					require.True(t, blockMatchesBlockID(cs1.rs.ValidBlock, cs1.rs.ValidBlockParts, blockID))
				}
			})
		}
	}
}

// A non-canonical block that already has +2/3 precommits (e.g. from validators
// that do not run this check) must be finalized rather than leave the node
// stuck at the commit step.
func TestNonCanonicalProposalBlockIsFinalizedWhenCommitted(t *testing.T) {
	// cs1 is vss[0]; the other three validators hold +2/3 of the power.
	cs1, vss := randStateAtCanonicalGate(4)
	deliverTxsRange(t, cs1, 0, 5)
	height := cs1.rs.Height
	block, chunks := nonCanonicalProposalParts(t, cs1)
	root, _ := merkle.ProofsFromByteSlices(chunks)
	blockID := types.BlockID{
		Hash:          block.Hash(),
		PartSetHeader: types.PartSetHeader{Total: uint32(len(chunks)), Hash: root},
	}

	// Commit before we have the block, then receive its parts.
	addTwoThirds(t, cs1, vss[1:], cmtproto.PrecommitType, blockID)
	// Committing releases and re-takes the state locks.
	cs1.lockAll()
	cs1.enterCommit(height, cs1.rs.Round)
	require.Equal(t, cstypes.RoundStepCommit, cs1.rs.Step)
	require.Nil(t, cs1.rs.ProposalBlock)
	deliverProposalBlockParts(t, cs1, chunks)
	// No more votes are cast at the commit step, so the check is skipped.
	require.False(t, cs1.rs.ProposalBlockNonCanonical)
	cs1.handleCompleteProposal(height)
	cs1.unlockAll()

	require.Equal(t, height, cs1.state.LastBlockHeight)
	require.Equal(t, blockID, cs1.state.LastBlockID)
	require.Equal(t, block.Hash(), cs1.blockStore.LoadBlock(height).Hash())
}

// End to end on the state machine: a byzantine proposer's non-canonical block
// gets prevotes from every other validator, but an honest node neither locks
// it nor records it as ValidBlock. When the node proposes later, it proposes
// a new block with no POL round, and that block can commit. Before the fix,
// the node locked the non-canonical BlockID and re-proposed the block
// re-encoded under a different PartSetHeader, so locked and unlocked
// validators prevoted different BlockIDs and no polka could form.
func TestStateDoesNotLockNonCanonicalProposalBlock(t *testing.T) {
	cs1, vss := randStateAtCanonicalGate(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height := cs1.rs.Height

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(cs1.eventBus, types.EventQueryNewBlockHeader)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	voteCh := subscribeToVoter(cs1, pv1.Address())

	// Byzantine vs2 encodes a valid block non-canonically.
	deliverTxsRange(t, cs1, 0, 5)
	block, chunks := nonCanonicalProposalParts(t, cs1)
	root, proofs := merkle.ProofsFromByteSlices(chunks)
	header := types.PartSetHeader{Total: uint32(len(chunks)), Hash: root}
	parts := types.NewPartSetFromHeader(header, types.BlockPartSizeBytes)
	for i, c := range chunks {
		_, err := parts.AddPart(&types.Part{Index: uint32(i), Bytes: c, Proof: *proofs[i]})
		require.NoError(t, err)
	}
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}

	// Round 1: vs2 proposes it and the other three validators prevote it.
	// cs1 prevotes nil and, despite the polka, precommits nil without
	// locking it or recording it as ValidBlock.
	round := int32(1)
	incrementRound(vs2, vs3, vs4)
	proposal := types.NewProposal(height, round, -1, blockID)
	p := proposal.ToProto()
	require.NoError(t, vs2.SignProposal(cs1.state.ChainID, p))
	proposal.Signature = p.Signature
	require.NoError(t, cs1.SetProposalAndBlock(proposal, block, parts, "peer"))
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], nil)
	signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, header, false, vs2, vs3, vs4)
	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)
	rs := cs1.GetRoundState()
	require.Nil(t, rs.ValidBlock)
	require.Equal(t, int32(-1), rs.ValidRound)

	// vs3 and vs4 precommit nil; vs2 withholds.
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs3, vs4)

	// Later rounds: until cs1 is the proposer, nobody proposes and everyone
	// votes nil.
	for {
		round++
		incrementRound(vs2, vs3, vs4)
		ensureNewRound(newRoundCh, height, round)
		if cs1.isProposer(pv1.Address()) {
			break
		}
		ensurePrevote(voteCh, height, round)
		validatePrevote(t, cs1, round, vss[0], nil)
		signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs3, vs4)
		ensurePrecommit(voteCh, height, round)
		signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs3, vs4)
	}

	// cs1 proposes a new block with no POL round, and it commits.
	ensureNewProposal(proposalCh, height, round)
	rs = cs1.GetRoundState()
	require.Equal(t, int32(-1), rs.Proposal.POLRound)
	require.NotEqual(t, header, rs.Proposal.BlockID.PartSetHeader)
	newBlockID := rs.Proposal.BlockID
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], newBlockID.Hash)
	signAddVotes(cs1, cmtproto.PrevoteType, newBlockID.Hash, newBlockID.PartSetHeader, false, vs3, vs4)
	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, round, vss[0], newBlockID.Hash, newBlockID.Hash)
	signAddVotes(cs1, cmtproto.PrecommitType, newBlockID.Hash, newBlockID.PartSetHeader, true, vs3, vs4)
	ensureNewBlockHeader(newBlockCh, height, newBlockID.Hash)
}

// randStateAtCanonicalGate returns a state whose app version applies the
// canonical proposal encoding rule.
func randStateAtCanonicalGate(nValidators int) (*State, []*validatorStub) {
	return randStateWithAppVersion(nValidators, kvstore.NewInMemoryApplication(), canonicalProposalEncodingAppVersion)
}

// The rule applies only from canonicalProposalEncodingAppVersion. Below it a
// non-canonical proposal block is not flagged, so the node prevotes it, locks
// on its polka and precommits it, as before the rule.
func TestCanonicalProposalEncodingRuleIsGatedOnAppVersion(t *testing.T) {
	for _, appVersion := range []uint64{
		1,
		canonicalProposalEncodingAppVersion - 1,
		canonicalProposalEncodingAppVersion,
		canonicalProposalEncodingAppVersion + 1,
	} {
		t.Run(fmt.Sprintf("app_version=%d", appVersion), func(t *testing.T) {
			ruleActive := appVersion >= canonicalProposalEncodingAppVersion
			// cs1 is vss[0]; the other three validators hold +2/3 of the power.
			cs1, vss := randStateWithAppVersion(4, kvstore.NewInMemoryApplication(), appVersion)
			cs1.state.Timeouts.DelayedPrecommitTimeout = 0
			require.Equal(t, appVersion, cs1.state.Version.Consensus.App)
			deliverTxsRange(t, cs1, 0, 5)
			block, chunks := nonCanonicalProposalParts(t, cs1)
			header := deliverProposalBlockParts(t, cs1, chunks)
			blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}
			require.Equal(t, ruleActive, cs1.rs.ProposalBlockNonCanonical)

			// Voting steps release and re-take the state locks.
			cs1.lockAll()
			cs1.defaultDoPrevote(cs1.rs.Height, cs1.rs.Round)
			cs1.unlockAll()
			prevote := popVote(t, cs1)
			require.NotNil(t, prevote)
			require.Equal(t, cmtproto.PrevoteType, prevote.Type)

			addTwoThirds(t, cs1, vss[1:], cmtproto.PrevoteType, blockID)
			cs1.lockAll()
			cs1.enterPrecommit(cs1.rs.Height, cs1.rs.Round)
			cs1.unlockAll()
			precommit := popVote(t, cs1)
			require.NotNil(t, precommit)
			require.Equal(t, cmtproto.PrecommitType, precommit.Type)

			if ruleActive {
				require.True(t, prevote.BlockID.IsZero())
				require.True(t, precommit.BlockID.IsZero())
				require.Nil(t, cs1.rs.LockedBlock)
				return
			}
			require.Equal(t, blockID, prevote.BlockID)
			require.Equal(t, blockID, precommit.BlockID)
			require.Equal(t, blockID, cs1.rs.LockedBlockID)
			require.True(t, blockMatchesBlockID(cs1.rs.LockedBlock, cs1.rs.LockedBlockParts, blockID))
		})
	}
}

// Regression test for a mixed validator set: below the activation app
// version, a node on this code votes for a non-canonical proposal block
// exactly like a node without the rule. It prevotes it, locks on the polka,
// records it as ValidBlock, precommits it, and the height commits in that
// round. So this binary cannot split votes with validators that lack the rule.
func TestStateCommitsNonCanonicalProposalBlockBelowGate(t *testing.T) {
	cs1, vss := randStateWithAppVersion(4, kvstore.NewInMemoryApplication(), canonicalProposalEncodingAppVersion-1)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height := cs1.rs.Height

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(cs1.eventBus, types.EventQueryNewBlockHeader)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	voteCh := subscribeToVoter(cs1, pv1.Address())

	// vs2 encodes a valid block non-canonically.
	deliverTxsRange(t, cs1, 0, 5)
	block, chunks := nonCanonicalProposalParts(t, cs1)
	root, proofs := merkle.ProofsFromByteSlices(chunks)
	header := types.PartSetHeader{Total: uint32(len(chunks)), Hash: root}
	parts := types.NewPartSetFromHeader(header, types.BlockPartSizeBytes)
	for i, c := range chunks {
		_, err := parts.AddPart(&types.Part{Index: uint32(i), Bytes: c, Proof: *proofs[i]})
		require.NoError(t, err)
	}
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}

	// Round 1: vs2 proposes it and every validator, cs1 included, votes for it.
	round := int32(1)
	incrementRound(vs2, vs3, vs4)
	proposal := types.NewProposal(height, round, -1, blockID)
	p := proposal.ToProto()
	require.NoError(t, vs2.SignProposal(cs1.state.ChainID, p))
	proposal.Signature = p.Signature
	require.NoError(t, cs1.SetProposalAndBlock(proposal, block, parts, "peer"))
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], blockID.Hash)
	signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, header, false, vs2, vs3, vs4)
	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)
	rs := cs1.GetRoundState()
	require.False(t, rs.ProposalBlockNonCanonical)
	require.Equal(t, blockID, rs.LockedBlockID)
	require.True(t, blockMatchesBlockID(rs.ValidBlock, rs.ValidBlockParts, blockID))
	require.Equal(t, round, rs.ValidRound)

	signAddVotes(cs1, cmtproto.PrecommitType, blockID.Hash, header, true, vs2, vs3, vs4)
	ensureNewBlockHeader(newBlockCh, height, blockID.Hash)
	require.Equal(t, blockID, cs1.blockStore.LoadBlockMeta(height).BlockID)
}

// appVersionBumpApp is a kvstore that returns newAppVersion in the
// ConsensusParamUpdates of FinalizeBlock at bumpHeight.
type appVersionBumpApp struct {
	*kvstore.Application
	bumpHeight    int64
	newAppVersion uint64
}

func (app *appVersionBumpApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	resp, err := app.Application.FinalizeBlock(ctx, req)
	if err != nil || req.Height != app.bumpHeight {
		return resp, err
	}
	resp.ConsensusParamUpdates = &cmtproto.ConsensusParams{Version: &cmtproto.VersionParams{App: app.newAppVersion}}
	return resp, nil
}

// When FinalizeBlock of height H moves the app version to the activation
// version, the rule does not apply at H and applies from H+1, the first height
// whose block is proposed and executed under the new app version.
func TestCanonicalProposalEncodingRuleStartsAfterAppVersionBump(t *testing.T) {
	app := &appVersionBumpApp{
		Application:   kvstore.NewInMemoryApplication(),
		bumpHeight:    1,
		newAppVersion: canonicalProposalEncodingAppVersion,
	}
	// cs1 is vss[0]; the other three validators hold +2/3 of the power.
	cs1, vss := randStateWithAppVersion(4, app, canonicalProposalEncodingAppVersion-1)
	height := cs1.rs.Height
	require.Equal(t, app.bumpHeight, height)

	// Height H: the rule is not active, even for the block that bumps the
	// app version.
	deliverTxsRange(t, cs1, 0, 5)
	block, chunks := nonCanonicalProposalParts(t, cs1)
	header := deliverProposalBlockParts(t, cs1, chunks)
	require.False(t, cs1.rs.ProposalBlockNonCanonical)
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: header}

	// Commit height H.
	addTwoThirds(t, cs1, vss[1:], cmtproto.PrecommitType, blockID)
	// Committing releases and re-takes the state locks.
	cs1.lockAll()
	cs1.enterCommit(height, cs1.rs.Round)
	cs1.unlockAll()
	require.Equal(t, height, cs1.state.LastBlockHeight)
	require.Equal(t, canonicalProposalEncodingAppVersion, cs1.state.Version.Consensus.App)
	require.Equal(t, height+1, cs1.rs.Height)

	// Height H+1: the rule is active.
	incrementHeight(vss[1:]...)
	block, chunks = nonCanonicalProposalParts(t, cs1)
	require.Equal(t, canonicalProposalEncodingAppVersion, block.Version.App)
	deliverProposalBlockParts(t, cs1, chunks)
	require.True(t, cs1.rs.ProposalBlockNonCanonical)
}

// makeBlockWithPartAlignedEncoding rebuilds block with a single tx sized so
// that the block's encoding is an exact multiple of BlockPartSizeBytes.
func makeBlockWithPartAlignedEncoding(t *testing.T, state sm.State, block *types.Block) (*types.Block, *types.PartSet) {
	t.Helper()
	partSize := int(types.BlockPartSizeBytes)
	for txLen := partSize - 1024; txLen < partSize; txLen++ {
		tx := types.Tx(bytes.Repeat([]byte{'a'}, txLen))
		b, parts, err := state.MakeBlock(block.Height, types.MakeData(types.Txs{tx}), block.LastCommit, nil, block.ProposerAddress)
		require.NoError(t, err)
		pbb, err := b.ToProto()
		require.NoError(t, err)
		bz, err := proto.Marshal(pbb)
		require.NoError(t, err)
		if len(bz)%partSize == 0 {
			return b, parts
		}
	}
	t.Fatal("no tx size gives a part-aligned block encoding")
	return nil, nil
}

// TestNilVoteTime checks that a nil vote follows the time of the block only
// while a block with that time can be valid. A vote for a block always does.
func TestNilVoteTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ahead    time.Duration
		locked   bool
		nilAfter bool // the nil vote time is after the block time
	}{
		{name: "proposal block", ahead: 10 * time.Second, nilAfter: true},
		{name: "locked block", ahead: 10 * time.Second, locked: true, nilAfter: true},
		{name: "proposal block just inside the limit", ahead: sm.MaxBlockTimeTolerance - 1, nilAfter: true},
		{name: "proposal block too far ahead", ahead: time.Hour},
		{name: "locked block too far ahead", ahead: time.Hour, locked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, _ := randState(1)
			block, _, err := cs.createProposalBlock(context.Background())
			require.NoError(t, err)
			blockTime := cmttime.Now().Add(tc.ahead)
			block.Time = blockTime
			parts, err := block.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)
			blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
			cs.rs.ProposalBlock = block
			if tc.locked {
				cs.rs.LockedRound, cs.rs.LockedBlockID, cs.rs.LockedBlockTime = 0, blockID, blockTime
			}

			for _, voteType := range []cmtproto.SignedMsgType{cmtproto.PrevoteType, cmtproto.PrecommitType} {
				vote, err := cs.signVote(voteType, nil, types.PartSetHeader{}, nil)
				require.NoError(t, err)
				require.Equal(t, tc.nilAfter, vote.Timestamp.After(blockTime), "nil %v at %v", voteType, vote.Timestamp)

				vote, err = cs.signVote(voteType, blockID.Hash, blockID.PartSetHeader, block)
				require.NoError(t, err)
				require.True(t, vote.Timestamp.After(blockTime), "block %v", voteType)
			}
		})
	}
}

func TestStateBadProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(2)
	height, round := cs1.rs.Height, cs1.rs.Round
	vs2 := vss[1]

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	voteCh := subscribe(cs1.eventBus, types.EventQueryVote)

	propBlock, _, err := cs1.createProposalBlock(ctx) // changeProposer(t, cs1, vs2)
	require.NoError(t, err)

	// make the second validator the proposer by incrementing round
	round++
	incrementRound(vss[1:]...)

	// make the block bad by tampering with statehash
	stateHash := propBlock.AppHash
	if len(stateHash) == 0 {
		stateHash = make([]byte, 32)
	}
	stateHash[0] = (stateHash[0] + 1) % 255
	propBlock.AppHash = stateHash
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}
	proposal := types.NewProposal(vs2.Height, round, -1, blockID)
	p := proposal.ToProto()
	if err := vs2.SignProposal(cs1.state.ChainID, p); err != nil {
		t.Fatal("failed to sign bad proposal", err)
	}

	proposal.Signature = p.Signature

	// set the proposal block
	if err := cs1.SetProposalAndBlock(proposal, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	// start the machine
	startTestRound(cs1, height, round)

	// wait for proposal
	ensureProposal(proposalCh, height, round, blockID)

	// wait for prevote
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], nil)

	// add bad prevote from vs2 and wait for it
	bps, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	signAddVotes(cs1, cmtproto.PrevoteType, propBlock.Hash(), bps.Header(), false, vs2)
	ensurePrevote(voteCh, height, round)

	// wait for precommit
	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	bps2, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(cs1, cmtproto.PrecommitType, propBlock.Hash(), bps2.Header(), true, vs2)
}

func TestStateOversizedBlock(t *testing.T) {
	origTimeout := ensureTimeout
	ensureTimeout = 2 * time.Second
	defer func() { ensureTimeout = origTimeout }()
	// Validating a max-size block under -race on slow CI can push the
	// prevote→precommit transition past the default 2s vote timeout
	// (observed at 2.2–2.3s).
	origVoteTimeout := ensureVoteTimeout
	ensureVoteTimeout = 5 * time.Second
	defer func() { ensureVoteTimeout = origVoteTimeout }()
	const maxBytes = int64(types.BlockPartSizeBytes)

	for _, testCase := range []struct {
		name      string
		oversized bool
	}{
		{
			name:      "max size, correct block",
			oversized: false,
		},
		{
			name:      "off-by-1 max size, incorrect block",
			oversized: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cs1, vss := randState(2)
			cs1.state.ConsensusParams.Block.MaxBytes = maxBytes
			height, round := cs1.rs.Height, cs1.rs.Round
			vs2 := vss[1]

			partSize := types.BlockPartSizeBytes

			propBlock, propBlockParts := findBlockSizeLimit(t, height, maxBytes, cs1, partSize, testCase.oversized)

			timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
			// Only wait for this validator's votes. The peer prevote below is
			// just input that drives the state machine toward our precommit.
			voteCh := subscribeToVoter(cs1, cs1.privValidatorPubKey.Address())

			// make the second validator the proposer by incrementing round
			round++
			incrementRound(vss[1:]...)

			blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}
			proposal := types.NewProposal(height, round, -1, blockID)
			p := proposal.ToProto()
			if err := vs2.SignProposal(cs1.state.ChainID, p); err != nil {
				t.Fatal("failed to sign bad proposal", err)
			}
			proposal.Signature = p.Signature

			totalBytes := 0
			for i := 0; i < int(propBlockParts.Total()); i++ {
				part := propBlockParts.GetPart(i)
				totalBytes += len(part.Bytes)
			}

			maxBlockParts := maxBytes / int64(types.BlockPartSizeBytes)
			if maxBytes > maxBlockParts*int64(types.BlockPartSizeBytes) {
				maxBlockParts++
			}
			numBlockParts := int64(propBlockParts.Total())

			if err := cs1.SetProposalAndBlock(proposal, propBlock, propBlockParts, "some peer"); err != nil {
				t.Fatal(err)
			}

			// start the machine
			startTestRound(cs1, height, round)

			t.Log("Block Sizes;", "Limit", maxBytes, "Current", totalBytes)
			t.Log("Proposal Parts;", "Maximum", maxBlockParts, "Current", numBlockParts)

			validateHash := propBlock.Hash()
			lockedRound := int32(1)
			if testCase.oversized {
				validateHash = nil
				lockedRound = -1
				// if the block is oversized cs1 should log an error with the block part message as it exceeds
				// the consensus params. The block is not added to cs.ProposalBlock so the node timeouts.
				ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())
				// and then should send nil prevote and precommit regardless of whether other validators prevote and
				// precommit on it
			}
			ensurePrevote(voteCh, height, round)
			validatePrevote(t, cs1, round, vss[0], validateHash)

			// Should not accept a Proposal with too many block parts
			if numBlockParts > maxBlockParts {
				require.Nil(t, cs1.rs.Proposal)
			}

			bps, err := propBlock.MakePartSet(partSize)
			require.NoError(t, err)

			signAddVotes(cs1, cmtproto.PrevoteType, propBlock.Hash(), bps.Header(), false, vs2)
			ensurePrecommit(voteCh, height, round)
			validatePrecommit(t, cs1, round, lockedRound, vss[0], validateHash, validateHash)

			bps2, err := propBlock.MakePartSet(partSize)
			require.NoError(t, err)
			signAddVotes(cs1, cmtproto.PrecommitType, propBlock.Hash(), bps2.Header(), true, vs2)
		})
	}
}

//----------------------------------------------------------------------------------------------------
// FullRoundSuite

// propose, prevote, and precommit a block
func TestStateFullRound1(t *testing.T) {
	cs, vss := randState(1)
	height, round := cs.rs.Height, cs.rs.Round
	// Building our own proposal can outlast 40 ms under -race; nothing waits on it.
	cs.state.Timeouts.TimeoutPropose = 500 * time.Millisecond

	// NOTE: buffer capacity of 0 ensures we can validate prevote and last commit
	// before consensus can move to the next height (and cause a race condition)
	if err := cs.eventBus.Stop(); err != nil {
		t.Error(err)
	}
	eventBus := types.NewEventBusWithBufferCapacity(100)
	eventBus.SetLogger(log.TestingLogger().With("module", "events"))
	cs.SetEventBus(eventBus)
	if err := eventBus.Start(); err != nil {
		t.Error(err)
	}

	voteCh := subscribeUnBuffered(cs.eventBus, types.EventQueryVote)
	propCh := subscribe(cs.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(cs.eventBus, types.EventQueryNewRound)
	// Maybe it would be better to call explicitly startRoutines(4)
	startTestRound(cs, height, round)
	ensureNewRound(newRoundCh, height, round)
	propBlockHash := waitForProposal(t, propCh, height, round)
	ensurePrevoteMatch(t, voteCh, height, round, propBlockHash)

	ensurePrecommit(voteCh, height, round) // wait for precommit

	// we're going to roll right into new height
	ensureNewRound(newRoundCh, height+1, 0)
	validateLastPrecommit(t, cs, height, vss[0], propBlockHash)
}

// nil is proposed, so prevote and precommit nil
func TestStateFullRoundNil(t *testing.T) {
	cs, _ := randState(1)
	height, round := cs.rs.Height, cs.rs.Round

	voteCh := subscribeUnBuffered(cs.eventBus, types.EventQueryVote)

	cs.enterPrevote(height, round)
	cs.startRoutines(4)

	ensurePrevoteMatch(t, voteCh, height, round, nil)   // prevote
	ensurePrecommitMatch(t, voteCh, height, round, nil) // precommit
}

// run through propose, prevote, precommit commit with two validators
// where the first validator has to wait for votes from the second
func TestStateFullRound2(t *testing.T) {
	cs1, vss := randState(2)
	vs2 := vss[1]
	height, round := cs1.rs.Height, cs1.rs.Round

	voteCh := subscribeUnBuffered(cs1.eventBus, types.EventQueryVote)
	newBlockCh := subscribe(cs1.eventBus, types.EventQueryNewBlock)

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)

	ensurePrevote(voteCh, height, round) // prevote

	// we should be stuck in limbo waiting for more prevotes
	rs := cs1.GetRoundState()
	propBlockHash, propPartSetHeader := rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header()

	// prevote arrives from vs2:
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propPartSetHeader, false, vs2)
	ensurePrevote(voteCh, height, round) // prevote

	ensurePrecommit(voteCh, height, round) // precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, 0, 0, vss[0], propBlockHash, propBlockHash)

	// we should be stuck in limbo waiting for more precommits

	// precommit arrives from vs2:
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash, propPartSetHeader, true, vs2)
	ensurePrecommit(voteCh, height, round)

	// wait to finish commit, propose in next height
	ensureNewBlock(newBlockCh, height)
}

//------------------------------------------------------------------------------------------
// LockSuite

// two validators, 4 rounds.
// two vals take turns proposing. val1 locks on first one, precommits nil on everything else
func TestStateLockNoPOL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(2)
	vs2 := vss[1]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	// Buffered: in round 3 cs1 can time out of propose and prevote before the
	// test injects the proposal. With an unbuffered channel that vote event
	// blocks the event bus, so CompleteProposal is never delivered while the
	// test waits for it ahead of the vote.
	voteCh := subscribeBuffered(cs1.eventBus, types.EventQueryVote, 100)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)

	/*
		Round1 (cs1, B) // B B // B B2
	*/

	// start round and wait for prevote
	cs1.enterNewRound(height, round)
	cs1.startRoutines(0)

	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	roundState := cs1.GetRoundState()
	theBlockHash := roundState.ProposalBlock.Hash()
	thePartSetHeader := roundState.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round) // prevote

	// we should now be stuck in limbo forever, waiting for more prevotes
	// prevote arrives from vs2:
	signAddVotes(cs1, cmtproto.PrevoteType, theBlockHash, thePartSetHeader, false, vs2)
	ensurePrevote(voteCh, height, round) // prevote

	ensurePrecommit(voteCh, height, round) // precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], theBlockHash, theBlockHash)

	// we should now be stuck in limbo forever, waiting for more precommits
	// lets add one for a different block
	hash := make([]byte, len(theBlockHash))
	copy(hash, theBlockHash)
	hash[0] = (hash[0] + 1) % 255
	signAddVotes(cs1, cmtproto.PrecommitType, hash, thePartSetHeader, true, vs2)
	ensurePrecommit(voteCh, height, round) // precommit

	// (note we're entering precommit for a second time this round)
	// but with invalid args. then we enterPrecommitWait, and the timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	///

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)
	t.Log("#### ONTO ROUND 1")
	/*
		Round2 (cs1, B) // B B2
	*/

	incrementRound(vs2)

	// now we're on a new round and not the proposer, so wait for timeout
	ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())

	rs := cs1.GetRoundState()

	require.Nil(t, rs.ProposalBlock, "Expected proposal block to be nil")

	// wait to finish prevote
	ensurePrevote(voteCh, height, round)
	// we should have prevoted our locked block
	validatePrevote(t, cs1, round, vss[0], rs.LockedBlock.Hash())

	// add a conflicting prevote from the other validator
	bps, err := rs.LockedBlock.MakePartSet(partSize)
	require.NoError(t, err)

	signAddVotes(cs1, cmtproto.PrevoteType, hash, bps.Header(), false, vs2)
	ensurePrevote(voteCh, height, round)

	// now we're going to enter prevote again, but with invalid args
	// and then prevote wait, which should timeout. then wait for precommit
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Prevote(round).Nanoseconds())

	ensurePrecommit(voteCh, height, round) // precommit
	// the proposed block should still be locked and our precommit added
	// we should precommit nil and be locked on the proposal
	validatePrecommit(t, cs1, round, 0, vss[0], nil, theBlockHash)

	// add conflicting precommit from vs2
	bps2, err := rs.LockedBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(cs1, cmtproto.PrecommitType, hash, bps2.Header(), true, vs2)
	ensurePrecommit(voteCh, height, round)

	// (note we're entering precommit for a second time this round, but with invalid args
	// then we enterPrecommitWait and timeout into NewRound
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // entering new round
	ensureNewRound(newRoundCh, height, round)
	t.Log("#### ONTO ROUND 2")
	/*
		Round3 (vs2, _) // B, B2
	*/

	incrementRound(vs2)

	ensureNewProposal(proposalCh, height, round)
	rs = cs1.GetRoundState()

	// now we're on a new round and are the proposer
	if !bytes.Equal(rs.ProposalBlock.Hash(), rs.LockedBlock.Hash()) {
		panic(fmt.Sprintf(
			"Expected proposal block to be locked block. Got %v, Expected %v",
			rs.ProposalBlock,
			rs.LockedBlock))
	}

	ensurePrevote(voteCh, height, round) // prevote
	validatePrevote(t, cs1, round, vss[0], rs.LockedBlock.Hash())

	bps0, err := rs.ProposalBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(cs1, cmtproto.PrevoteType, hash, bps0.Header(), false, vs2)
	ensurePrevote(voteCh, height, round)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Prevote(round).Nanoseconds())
	ensurePrecommit(voteCh, height, round) // precommit

	validatePrecommit(t, cs1, round, 0, vss[0], nil, theBlockHash) // precommit nil but be locked on proposal

	bps1, err := rs.ProposalBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(
		cs1,
		cmtproto.PrecommitType,
		hash,
		bps1.Header(),
		true,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(voteCh, height, round)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	cs2, _ := randState(2) // needed so generated block is different than locked block
	// before we time out into new round, set next proposal block
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round+1)
	if prop == nil || propBlock == nil {
		t.Fatal("Failed to create proposal block with vs2")
	}

	incrementRound(vs2)

	round++ // entering new round
	ensureNewRound(newRoundCh, height, round)
	t.Log("#### ONTO ROUND 3")
	/*
		Round4 (vs2, C) // B C // B C
	*/

	// now we're on a new round and not the proposer
	// so set the proposal block
	bps3, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	if err := cs1.SetProposalAndBlock(prop, propBlock, bps3, ""); err != nil {
		t.Fatal(err)
	}

	ensureNewProposal(proposalCh, height, round)
	ensurePrevote(voteCh, height, round) // prevote
	// prevote for locked block (not proposal)
	validatePrevote(t, cs1, 3, vss[0], cs1.rs.LockedBlock.Hash())

	// prevote for proposed block
	bps4, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	signAddVotes(cs1, cmtproto.PrevoteType, propBlock.Hash(), bps4.Header(), false, vs2)
	ensurePrevote(voteCh, height, round)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Prevote(round).Nanoseconds())
	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, 0, vss[0], nil, theBlockHash) // precommit nil but locked on proposal

	bps5, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(
		cs1,
		cmtproto.PrecommitType,
		propBlock.Hash(),
		bps5.Header(),
		true,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(voteCh, height, round)
}

// 4 vals in two rounds,
// in round one: v1 precommits, other 3 only prevote so the block isn't committed
// in round two: v1 prevotes the same block that the node is locked on
// the others prevote a new block hence v1 changes lock and precommits the new block with the others
func TestStateLockPOLRelock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(cs1.eventBus, types.EventQueryNewBlockHeader)

	// everything done from perspective of cs1

	/*
		Round1 (cs1, B) // B B B B// B nil B nil

		eg. vs2 and vs4 didn't see the 2/3 prevotes
	*/

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)

	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	theBlockHash := rs.ProposalBlock.Hash()
	theBlockParts := rs.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round) // prevote

	signAddVotes(cs1, cmtproto.PrevoteType, theBlockHash, theBlockParts, false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round) // our precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], theBlockHash, theBlockHash)

	// add precommits from the rest
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	// before we timeout to the new round set the new proposal
	cs2 := newState(cs1.state, vs2, kvstore.NewInMemoryApplication())
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round+1)
	if prop == nil || propBlock == nil {
		t.Fatal("Failed to create proposal block with vs2")
	}
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	propBlockHash := propBlock.Hash()
	require.NotEqual(t, propBlockHash, theBlockHash)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round
	// XXX: this isnt guaranteed to get there before the timeoutPropose ...
	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	ensureNewRound(newRoundCh, height, round)
	t.Log("### ONTO ROUND 1")

	/*
		Round2 (vs2, C) // B C C C // C C C _)

		cs1 changes lock!
	*/

	// now we're on a new round and not the proposer
	// but we should receive the proposal
	ensureNewProposal(proposalCh, height, round)

	// go to prevote, node should prevote for locked block (not the new proposal) - this is relocking
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], theBlockHash)

	// now lets add prevotes from everyone else for the new block
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propBlockParts.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// we should have unlocked and locked on the new block, sending a precommit for this new block
	validatePrecommit(t, cs1, round, round, vss[0], propBlockHash, propBlockHash)

	// more prevote creating a majority on the new block and this is then committed
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash, propBlockParts.Header(), true, vs2, vs3)
	ensureNewBlockHeader(newBlockCh, height, propBlockHash)

	ensureNewRound(newRoundCh, height+1, 0)
}

// 4 vals, one precommits, other 3 polka at next round, so we unlock and precomit the polka
func TestStateLockPOLUnlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	unlockCh := subscribe(cs1.eventBus, types.EventQueryUnlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// everything done from perspective of cs1

	/*
		Round1 (cs1, B) // B B B B // B nil B nil
		eg. didn't see the 2/3 prevotes
	*/

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	theBlockHash := rs.ProposalBlock.Hash()
	theBlockParts := rs.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], theBlockHash)

	signAddVotes(cs1, cmtproto.PrevoteType, theBlockHash, theBlockParts, false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], theBlockHash, theBlockHash)

	// add precommits from the rest
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs4)
	signAddVotes(cs1, cmtproto.PrecommitType, theBlockHash, theBlockParts, true, vs3)

	// before we time out into new round, set next proposal block
	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round+1)
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	// timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())
	rs = cs1.GetRoundState()
	lockedBlockHash := rs.LockedBlock.Hash()

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)
	t.Log("#### ONTO ROUND 1")
	/*
		Round2 (vs2, C) // B nil nil nil // nil nil nil _
		cs1 unlocks!
	*/
	//XXX: this isnt guaranteed to get there before the timeoutPropose ...
	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	ensureNewProposal(proposalCh, height, round)

	// go to prevote, prevote for locked block (not proposal)
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], lockedBlockHash)
	// now lets add prevotes from everyone else for nil (a polka!)
	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs2, vs3, vs4)

	// the polka makes us unlock and precommit nil
	ensureNewUnlock(unlockCh, height, round)
	ensurePrecommit(voteCh, height, round)

	// we should have unlocked and committed nil
	// NOTE: since we don't relock on nil, the lock round is -1
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3)
	ensureNewRound(newRoundCh, height, round+1)
}

// 4 vals, v1 locks on proposed block in the first round but the other validators only prevote
// In the second round, v1 misses the proposal but sees a majority prevote an unknown block so
// v1 should unlock and precommit nil. In the third round another block is proposed, all vals
// prevote and now v1 can lock onto the third block and precommit that
func TestStateLockPOLUnlockOnUnknownBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round
	// Round 2's proposal is built (newState, slow under -race) while its 40 ms
	// propose timeout already runs. Round 1 waits this timeout out in full.
	cs1.state.Timeouts.TimeoutPropose = 500 * time.Millisecond

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	// everything done from perspective of cs1

	/*
		Round0 (cs1, A) // A A A A// A nil nil nil
	*/

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)

	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	firstBlockHash := rs.ProposalBlock.Hash()
	firstBlockParts := rs.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round) // prevote

	signAddVotes(cs1, cmtproto.PrevoteType, firstBlockHash, firstBlockParts, false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round) // our precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], firstBlockHash, firstBlockHash)

	// add precommits from the rest
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	// before we timeout to the new round set the new proposal
	cs2 := newState(cs1.state, vs2, kvstore.NewInMemoryApplication())
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round+1)
	if prop == nil || propBlock == nil {
		t.Fatal("Failed to create proposal block with vs2")
	}
	secondBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	secondBlockHash := propBlock.Hash()
	require.NotEqual(t, secondBlockHash, firstBlockHash)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)
	t.Log("### ONTO ROUND 1")

	/*
		Round1 (vs2, B) // A B B B // nil nil nil nil)
	*/

	// now we're on a new round but v1 misses the proposal

	// go to prevote, node should prevote for locked block (not the new proposal) - this is relocking
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], firstBlockHash)

	// now lets add prevotes from everyone else for the new block
	signAddVotes(cs1, cmtproto.PrevoteType, secondBlockHash, secondBlockParts.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// we should have unlocked and locked on the new block, sending a precommit for this new block
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	if err := cs1.SetProposalAndBlock(prop, propBlock, secondBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	// more prevote creating a majority on the new block and this is then committed
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	// before we timeout to the new round set the new proposal
	cs3 := newState(cs1.state, vs3, kvstore.NewInMemoryApplication())
	prop, propBlock = decideProposal(ctx, t, cs3, vs3, vs3.Height, vs3.Round+1)
	if prop == nil || propBlock == nil {
		t.Fatal("Failed to create proposal block with vs2")
	}
	thirdPropBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	thirdPropBlockHash := propBlock.Hash()
	require.NotEqual(t, secondBlockHash, thirdPropBlockHash)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)
	t.Log("### ONTO ROUND 2")

	/*
		Round2 (vs3, C) // C C C C // C nil nil nil)
	*/

	if err := cs1.SetProposalAndBlock(prop, propBlock, thirdPropBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	ensurePrevote(voteCh, height, round)
	// we are no longer locked to the first block so we should be able to prevote
	validatePrevote(t, cs1, round, vss[0], thirdPropBlockHash)

	signAddVotes(cs1, cmtproto.PrevoteType, thirdPropBlockHash, thirdPropBlockParts.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// we have a majority, now vs1 can change lock to the third block
	validatePrecommit(t, cs1, round, round, vss[0], thirdPropBlockHash, thirdPropBlockHash)
}

// 4 vals
// a polka at round 1 but we miss it
// then a polka at round 2 that we lock on
// then we see the polka from round 1 but shouldn't unlock
func TestStateLockPOLSafety1(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, cs1.rs.Height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlock.Hash())

	// the others sign a polka but we don't see it
	bps, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	prevotes := signVotes(cmtproto.PrevoteType, propBlock.Hash(), bps.Header(), false, vs2, vs3, vs4)

	t.Logf("old prop hash %v", fmt.Sprintf("%X", propBlock.Hash()))

	// we do see them precommit nil
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	// cs1 precommit nil
	ensurePrecommit(voteCh, height, round)
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	t.Log("### ONTO ROUND 1")

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round+1)
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	incrementRound(vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)

	// XXX: this isnt guaranteed to get there before the timeoutPropose ...
	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}
	/*Round2
	// we timeout and prevote our lock
	// a polka happened but we didn't see it!
	*/

	ensureNewProposal(proposalCh, height, round)

	rs = cs1.GetRoundState()

	if rs.LockedBlock != nil {
		panic("we should not be locked!")
	}
	t.Logf("new prop hash %v", fmt.Sprintf("%X", propBlockHash))

	// go to prevote, prevote for proposal block
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash)

	// now we see the others prevote for it, so we should lock on it
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propBlockParts.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// we should have precommitted
	validatePrecommit(t, cs1, round, round, vss[0], propBlockHash, propBlockHash)

	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)

	t.Log("### ONTO ROUND 2")
	/*Round3
	we see the polka from round 1 but we shouldn't unlock!
	*/

	// timeout of propose
	ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())

	// finish prevote
	ensurePrevote(voteCh, height, round)
	// we should prevote what we're locked on
	validatePrevote(t, cs1, round, vss[0], propBlockHash)

	newStepCh := subscribe(cs1.eventBus, types.EventQueryNewRoundStep)

	// before prevotes from the previous round are added
	// add prevotes from the earlier round
	addVotes(cs1, prevotes...)

	t.Log("Done adding prevotes!")

	ensureNoNewRoundStep(newStepCh)
}

// 4 vals.
// polka P0 at R0, P1 at R1, and P2 at R2,
// we lock on P0 at R0, don't see P1, and unlock using P2 at R2
// then we should make sure we don't lock using P1

// What we want:
// dont see P0, lock on P1 at R1, dont unlock using P0 at R2
func TestStateLockPOLSafety2(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	unlockCh := subscribe(cs1.eventBus, types.EventQueryUnlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// the block for R0: gets polkad but we miss it
	// (even though we signed it, shhh)
	_, propBlock0 := decideProposal(ctx, t, cs1, vss[0], height, round)
	propBlockHash0 := propBlock0.Hash()
	propBlockParts0, err := propBlock0.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockID0 := types.BlockID{Hash: propBlockHash0, PartSetHeader: propBlockParts0.Header()}

	// the others sign a polka but we don't see it
	prevotes := signVotes(cmtproto.PrevoteType, propBlockHash0, propBlockParts0.Header(), false, vs2, vs3, vs4)

	// the block for round 1
	prop1, propBlock1 := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round+1)
	propBlockHash1 := propBlock1.Hash()
	propBlockParts1, err := propBlock1.MakePartSet(partSize)
	require.NoError(t, err)

	incrementRound(vs2, vs3, vs4)

	round++ // moving to the next round
	t.Log("### ONTO Round 1")
	// jump in at round 1
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	if err := cs1.SetProposalAndBlock(prop1, propBlock1, propBlockParts1, "some peer"); err != nil {
		t.Fatal(err)
	}
	ensureNewProposal(proposalCh, height, round)

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash1)

	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash1, propBlockParts1.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], propBlockHash1, propBlockHash1)

	// add precommits from the rest
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs4)
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash1, propBlockParts1.Header(), true, vs3)

	incrementRound(vs2, vs3, vs4)

	// timeout of precommit wait to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round
	// in round 2 we see the polkad block from round 0
	newProp := types.NewProposal(height, round, 0, propBlockID0)
	p := newProp.ToProto()
	if err := vs3.SignProposal(cs1.state.ChainID, p); err != nil {
		t.Fatal(err)
	}

	newProp.Signature = p.Signature

	if err := cs1.SetProposalAndBlock(newProp, propBlock0, propBlockParts0, "some peer"); err != nil {
		t.Fatal(err)
	}

	// Add the pol votes
	addVotes(cs1, prevotes...)

	ensureNewRound(newRoundCh, height, round)
	t.Log("### ONTO Round 2")
	/*Round2
	// now we see the polka from round 1, but we shouldnt unlock
	*/
	ensureNewProposal(proposalCh, height, round)

	ensureNoNewUnlock(unlockCh)
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash1)
}

// 4 vals.
// polka P0 at R0 for B0. We lock B0 on P0 at R0. P0 unlocks value at R1.

// What we want:
// P0 proposes B0 at R3.
func TestProposeValidBlock(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	unlockCh := subscribe(cs1.eventBus, types.EventQueryUnlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, cs1.rs.Height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	propBlockHash := propBlock.Hash()

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash)

	// the others sign a polka
	bps, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, bps.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// we should have precommitted
	validatePrecommit(t, cs1, round, round, vss[0], propBlockHash, propBlockHash)

	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)

	t.Log("### ONTO ROUND 2")

	// timeout of propose
	ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash)

	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs2, vs3, vs4)

	ensureNewUnlock(unlockCh, height, round)

	ensurePrecommit(voteCh, height, round)
	// we should have precommitted
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	incrementRound(vs2, vs3, vs4)
	incrementRound(vs2, vs3, vs4)

	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	round += 2 // moving to the next round

	ensureNewRound(newRoundCh, height, round)
	t.Log("### ONTO ROUND 3")

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)

	t.Log("### ONTO ROUND 4")

	ensureNewProposal(proposalCh, height, round)

	rs = cs1.GetRoundState()
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), propBlockHash))
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), rs.ValidBlock.Hash()))
	assert.True(t, rs.Proposal.POLRound == rs.ValidRound)
	assert.True(t, bytes.Equal(rs.Proposal.BlockID.Hash, rs.ValidBlock.Hash()))
}

// What we want:
// P0 miss to lock B but set valid block to B after receiving delayed prevote.
func TestSetValidBlockOnDelayedPrevote(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(cs1.eventBus, types.EventQueryValidBlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, cs1.rs.Height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], propBlockHash)

	// vs2 send prevote for propBlock
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propBlockParts.Header(), false, vs2)

	// vs3 send prevote nil
	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs3)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Prevote(round).Nanoseconds())

	ensurePrecommit(voteCh, height, round)
	// we should have precommitted
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	rs = cs1.GetRoundState()

	assert.True(t, rs.ValidBlock == nil)
	assert.True(t, rs.ValidBlockParts == nil)
	assert.True(t, rs.ValidRound == -1)

	// vs2 send (delayed) prevote for propBlock
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propBlockParts.Header(), false, vs4)

	ensureNewValidBlock(validBlockCh, height, round)

	rs = cs1.GetRoundState()

	assert.True(t, bytes.Equal(rs.ValidBlock.Hash(), propBlockHash))
	assert.True(t, rs.ValidBlockParts.Header().Equals(propBlockParts.Header()))
	assert.True(t, rs.ValidRound == round)
}

// What we want:
// P0 miss to lock B as Proposal Block is missing, but set valid block to B after
// receiving delayed Block Proposal.
func TestSetValidBlockOnDelayedProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(cs1.eventBus, types.EventQueryValidBlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)

	round++ // move to round in which P0 is not proposer
	incrementRound(vs2, vs3, vs4)

	startTestRound(cs1, cs1.rs.Height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], nil)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round+1)
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	// vs2, vs3 and vs4 send prevote for propBlock
	signAddVotes(cs1, cmtproto.PrevoteType, propBlockHash, propBlockParts.Header(), false, vs2, vs3, vs4)
	ensureNewValidBlock(validBlockCh, height, round)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Prevote(round).Nanoseconds())

	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	ensureNewProposal(proposalCh, height, round)

	// EventCompleteProposal fires before handleCompleteProposal updates ValidBlock,
	// so poll until the round state has settled.
	require.Eventually(t, func() bool {
		rs := cs1.GetRoundState()
		return rs.ValidBlock != nil &&
			bytes.Equal(rs.ValidBlock.Hash(), propBlockHash) &&
			rs.ValidBlockParts != nil &&
			rs.ValidBlockParts.Header().Equals(propBlockParts.Header()) &&
			rs.ValidRound == round
	}, ensureTimeout, 10*time.Millisecond)
}

// TestStatePolkaBeforeProposalStepOrder pins the step order when a polka arrives
// before its proposal: Prevote then Precommit, never back to Prevote.
func TestStatePolkaBeforeProposalStepOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round+1 // vs2 proposes round 1
	incrementRound(vs2, vs3, vs4)
	cs1.state.Timeouts.TimeoutPropose = time.Minute

	stepSub, err := cs1.eventBus.Subscribe(ctx, testSubscriber, types.EventQueryNewRoundStep, 10)
	require.NoError(t, err)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	voteCh := subscribeToVoter(cs1, pv1.Address())

	startTestRound(cs1, height, round)
	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	signAddVotes(cs1, cmtproto.PrevoteType, propBlock.Hash(), propBlockParts.Header(), false, vs2, vs3, vs4)
	require.NoError(t, cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"))

	ensurePrevoteMatch(t, voteCh, height, round, propBlock.Hash())
	ensurePrecommitMatch(t, voteCh, height, round, propBlock.Hash())
	var steps []string
	for len(stepSub.Out()) > 0 {
		if rs := (<-stepSub.Out()).Data().(types.EventDataRoundState); rs.Round == round {
			steps = append(steps, rs.Step)
		}
	}
	require.Equal(t, []string{"RoundStepPropose", "RoundStepPrevote", "RoundStepPrecommit"}, steps)
}

func TestProcessProposalAccept(t *testing.T) {
	for _, testCase := range []struct {
		name               string
		accept             bool
		expectedNilPrevote bool
	}{
		{
			name:               "accepted block is prevoted",
			accept:             true,
			expectedNilPrevote: false,
		},
		{
			name:               "rejected block is not prevoted",
			accept:             false,
			expectedNilPrevote: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			m := abcimocks.NewApplication(t)
			status := abci.ResponseProcessProposal_REJECT
			if testCase.accept {
				status = abci.ResponseProcessProposal_ACCEPT
			}
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{Status: status}, nil)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{}, nil).Maybe()
			m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
				LastBlockHeight: 0,
				TimeoutInfo: abci.TimeoutInfo{
					TimeoutPropose:        40 * time.Millisecond,
					TimeoutCommit:         10 * time.Millisecond,
					TimeoutProposeDelta:   1 * time.Millisecond,
					TimeoutPrevote:        10 * time.Millisecond,
					TimeoutPrevoteDelta:   1 * time.Millisecond,
					TimeoutPrecommit:      10 * time.Millisecond,
					TimeoutPrecommitDelta: 1 * time.Millisecond,
				},
			}, nil)
			cs1, _ := randStateWithApp(4, m)
			height, round := cs1.rs.Height, cs1.rs.Round

			proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
			pv1, err := cs1.privValidator.GetPubKey()
			require.NoError(t, err)
			addr := pv1.Address()
			voteCh := subscribeToVoter(cs1, addr)

			startTestRound(cs1, cs1.rs.Height, round)
			ensureNewRound(newRoundCh, height, round)

			ensureNewProposal(proposalCh, height, round)
			rs := cs1.GetRoundState()
			var prevoteHash cmtbytes.HexBytes
			if !testCase.expectedNilPrevote {
				prevoteHash = rs.ProposalBlock.Hash()
			}
			ensurePrevoteMatch(t, voteCh, height, round, prevoteHash)
		})
	}
}

// TestExtendVoteCalledWhenEnabled tests that the vote extension methods are called at the
// correct point in the consensus algorithm when vote extensions are enabled.
func TestExtendVoteCalledWhenEnabled(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		enabled bool
	}{
		{
			name:    "enabled",
			enabled: true,
		},
		{
			name:    "disabled",
			enabled: false,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			m := abcimocks.NewApplication(t)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{}, nil)
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}, nil)
			if testCase.enabled {
				m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
					VoteExtension: []byte("extension"),
				}, nil)
				m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
					Status: abci.ResponseVerifyVoteExtension_ACCEPT,
				}, nil)
			}
			m.On("Commit", mock.Anything, mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()
			m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()
			m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
				LastBlockHeight: 0,
				TimeoutInfo: abci.TimeoutInfo{
					TimeoutPropose:        40 * time.Millisecond,
					TimeoutCommit:         10 * time.Millisecond,
					TimeoutProposeDelta:   1 * time.Millisecond,
					TimeoutPrevote:        10 * time.Millisecond,
					TimeoutPrevoteDelta:   1 * time.Millisecond,
					TimeoutPrecommit:      10 * time.Millisecond,
					TimeoutPrecommitDelta: 1 * time.Millisecond,
				},
			}, nil)
			height := int64(1)
			if !testCase.enabled {
				height = 0
			}
			cs1, vss := randStateWithAppWithHeight(4, m, height)

			height, round := cs1.rs.Height, cs1.rs.Round

			proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
			pv1, err := cs1.privValidator.GetPubKey()
			require.NoError(t, err)
			addr := pv1.Address()
			voteCh := subscribeToVoter(cs1, addr)

			startTestRound(cs1, cs1.rs.Height, round)
			ensureNewRound(newRoundCh, height, round)
			ensureNewProposal(proposalCh, height, round)

			m.AssertNotCalled(t, "ExtendVote", mock.Anything, mock.Anything)

			rs := cs1.GetRoundState()

			blockID := types.BlockID{
				Hash:          rs.ProposalBlock.Hash(),
				PartSetHeader: rs.ProposalBlockParts.Header(),
			}
			signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, blockID.PartSetHeader, false, vss[1:]...)
			ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

			ensurePrecommit(voteCh, height, round)

			if testCase.enabled {
				m.AssertCalled(t, "ExtendVote", context.TODO(), &abci.RequestExtendVote{
					Height:             height,
					Hash:               blockID.Hash,
					Time:               rs.ProposalBlock.Time,
					Txs:                rs.ProposalBlock.Txs.ToSliceOfBytes(),
					ProposedLastCommit: abci.CommitInfo{},
					Misbehavior:        rs.ProposalBlock.Evidence.Evidence.ToABCI(),
					NextValidatorsHash: rs.ProposalBlock.NextValidatorsHash,
					ProposerAddress:    rs.ProposalBlock.ProposerAddress,
				})
			} else {
				m.AssertNotCalled(t, "ExtendVote", mock.Anything, mock.Anything)
			}

			signAddVotes(cs1, cmtproto.PrecommitType, blockID.Hash, blockID.PartSetHeader, testCase.enabled, vss[1:]...)
			ensureNewRound(newRoundCh, height+1, 0)
			m.AssertExpectations(t)

			// Only 3 of the vote extensions are seen, as consensus proceeds as soon as the +2/3 threshold
			// is observed by the consensus engine.
			for _, pv := range vss[1:3] {
				pv, err := pv.GetPubKey()
				require.NoError(t, err)
				addr := pv.Address()
				if testCase.enabled {
					m.AssertCalled(t, "VerifyVoteExtension", context.TODO(), &abci.RequestVerifyVoteExtension{
						Hash:             blockID.Hash,
						ValidatorAddress: addr,
						Height:           height,
						VoteExtension:    []byte("extension"),
					})
				} else {
					m.AssertNotCalled(t, "VerifyVoteExtension", mock.Anything, mock.Anything)
				}
			}
		})
	}
}

// TestVerifyVoteExtensionNotCalledOnAbsentPrecommit tests that the VerifyVoteExtension
// method is not called for a validator's vote that is never delivered.
func TestVerifyVoteExtensionNotCalledOnAbsentPrecommit(t *testing.T) {
	m := abcimocks.NewApplication(t)
	m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{}, nil)
	m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}, nil)
	m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtension: []byte("extension"),
	}, nil)
	m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
		Status: abci.ResponseVerifyVoteExtension_ACCEPT,
	}, nil)
	m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()
	m.On("Commit", mock.Anything, mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()
	m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
		LastBlockHeight: 0,
		TimeoutInfo: abci.TimeoutInfo{
			TimeoutPropose:        40 * time.Millisecond,
			TimeoutCommit:         10 * time.Millisecond,
			TimeoutProposeDelta:   1 * time.Millisecond,
			TimeoutPrevote:        10 * time.Millisecond,
			TimeoutPrevoteDelta:   1 * time.Millisecond,
			TimeoutPrecommit:      10 * time.Millisecond,
			TimeoutPrecommitDelta: 1 * time.Millisecond,
		},
	}, nil)
	cs1, vss := randStateWithApp(4, m)
	height, round := cs1.rs.Height, cs1.rs.Round
	cs1.state.ConsensusParams.ABCI.VoteExtensionsEnableHeight = cs1.rs.Height

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	startTestRound(cs1, cs1.rs.Height, round)
	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()

	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}
	signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, blockID.PartSetHeader, false, vss...)
	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	ensurePrecommit(voteCh, height, round)

	m.AssertCalled(t, "ExtendVote", context.TODO(), &abci.RequestExtendVote{
		Height:             height,
		Hash:               blockID.Hash,
		Time:               rs.ProposalBlock.Time,
		Txs:                rs.ProposalBlock.Txs.ToSliceOfBytes(),
		ProposedLastCommit: abci.CommitInfo{},
		Misbehavior:        rs.ProposalBlock.Evidence.Evidence.ToABCI(),
		NextValidatorsHash: rs.ProposalBlock.NextValidatorsHash,
		ProposerAddress:    rs.ProposalBlock.ProposerAddress,
	})

	signAddVotes(cs1, cmtproto.PrecommitType, blockID.Hash, blockID.PartSetHeader, true, vss[2:]...)
	ensureNewRound(newRoundCh, height+1, 0)
	m.AssertExpectations(t)

	// vss[1] did not issue a precommit for the block, ensure that a vote extension
	// for its address was not sent to the application.
	pv, err := vss[1].GetPubKey()
	require.NoError(t, err)
	addr = pv.Address()

	m.AssertNotCalled(t, "VerifyVoteExtension", context.TODO(), &abci.RequestVerifyVoteExtension{
		Hash:             blockID.Hash,
		ValidatorAddress: addr,
		Height:           height,
		VoteExtension:    []byte("extension"),
	})
}

// TestPrepareProposalReceivesVoteExtensions tests that the PrepareProposal method
// is called with the vote extensions from the previous height. The test functions
// by completing a consensus height with a mock application as the proposer. The
// test then proceeds to fail several rounds of consensus until the mock application
// is the proposer again and ensures that the mock application receives the set of
// vote extensions from the previous consensus instance.
func TestPrepareProposalReceivesVoteExtensions(t *testing.T) {
	// create a list of vote extensions, one for each validator.
	voteExtensions := [][]byte{
		[]byte("extension 0"),
		[]byte("extension 1"),
		[]byte("extension 2"),
		[]byte("extension 3"),
	}

	m := abcimocks.NewApplication(t)
	m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtension: voteExtensions[0],
	}, nil)
	m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}, nil)

	// capture the prepare proposal request.
	rpp := &abci.RequestPrepareProposal{}
	m.On("PrepareProposal", mock.Anything, mock.MatchedBy(func(r *abci.RequestPrepareProposal) bool {
		rpp = r
		return true
	})).Return(&abci.ResponsePrepareProposal{}, nil)

	m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil)
	m.On("Commit", mock.Anything, mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()
	m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{
		TimeoutInfo: abci.TimeoutInfo{
			TimeoutPropose:        40 * time.Millisecond,
			TimeoutCommit:         10 * time.Millisecond,
			TimeoutProposeDelta:   1 * time.Millisecond,
			TimeoutPrevote:        10 * time.Millisecond,
			TimeoutPrevoteDelta:   1 * time.Millisecond,
			TimeoutPrecommit:      10 * time.Millisecond,
			TimeoutPrecommitDelta: 1 * time.Millisecond,
		},
	}, nil)
	m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
		LastBlockHeight: 0,
		TimeoutInfo: abci.TimeoutInfo{
			TimeoutPropose:        40 * time.Millisecond,
			TimeoutCommit:         10 * time.Millisecond,
			TimeoutProposeDelta:   1 * time.Millisecond,
			TimeoutPrevote:        10 * time.Millisecond,
			TimeoutPrevoteDelta:   1 * time.Millisecond,
			TimeoutPrecommit:      10 * time.Millisecond,
			TimeoutPrecommitDelta: 1 * time.Millisecond,
		},
	}, nil)

	cs1, vss := randStateWithApp(4, m)
	// The other 3 "validators" are test doubles that never vote on their
	// own, so cs1 -- the one real running State -- must not free-run
	// proposing/timing-out empty blocks while waiting for test-injected
	// votes; that floods voteCh with unrelated events.
	cs1.config.CreateEmptyBlocks = false
	height, round := cs1.rs.Height, cs1.rs.Round

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)

	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}
	signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, blockID.PartSetHeader, false, vss[1:]...)

	// Drain our own prevote before injecting any precommit. Once the precommits
	// below are queued the node can finish the height and publish its own
	// precommit for it, which then reaches voteCh ahead of the prevote we are
	// waiting for. ensureVote discards every vote whose height/round/type does
	// not match, so that precommit would be consumed and the wait would go on to
	// time out on a prevote that had already been sent.
	ensurePrevote(voteCh, height, round)

	// create a precommit for each validator with the associated vote extension.
	for i, vs := range vss[1:] {
		signAddPrecommitWithExtension(t, cs1, blockID.Hash, blockID.PartSetHeader, voteExtensions[i+1], vs)
	}

	// ensure that the height is committed.
	ensurePrecommitMatch(t, voteCh, height, round, blockID.Hash)
	incrementHeight(vss[1:]...)

	height++
	round = 0
	ensureNewRound(newRoundCh, height, round)
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)
	round = 3

	blockID2 := types.BlockID{}
	signAddVotes(cs1, cmtproto.PrecommitType, blockID2.Hash, blockID2.PartSetHeader, true, vss[1:]...)
	ensureNewRound(newRoundCh, height, round)
	ensureNewProposal(proposalCh, height, round)

	// ensure that the proposer received the list of vote extensions from the
	// previous height.
	require.Len(t, rpp.LocalLastCommit.Votes, len(vss))
	for i := range vss {
		vote := &rpp.LocalLastCommit.Votes[i]
		require.Equal(t, vote.VoteExtension, voteExtensions[i])

		require.NotZero(t, len(vote.ExtensionSignature))
		cve := cmtproto.CanonicalVoteExtension{
			Extension: vote.VoteExtension,
			Height:    height - 1, // the vote extension was signed in the previous height
			Round:     int64(rpp.LocalLastCommit.Round),
			ChainId:   test.DefaultTestChainID,
		}
		extSignBytes, err := protoio.MarshalDelimited(&cve)
		require.NoError(t, err)
		pubKey, err := vss[i].PrivValidator.GetPubKey() //nolint:staticcheck
		require.NoError(t, err)
		require.True(t, pubKey.VerifySignature(extSignBytes, vote.ExtensionSignature))
	}
}

func TestFinalizeBlockCalled(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		voteNil      bool
		expectCalled bool
	}{
		{
			name:         "finalize block called when block committed",
			voteNil:      false,
			expectCalled: true,
		},
		{
			name:         "not called when block not committed",
			voteNil:      true,
			expectCalled: false,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			m := abcimocks.NewApplication(t)
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
				Status: abci.ResponseProcessProposal_ACCEPT,
			}, nil)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{}, nil)
			// We only expect VerifyVoteExtension to be called on non-nil precommits.
			// https://github.com/tendermint/tendermint/issues/8487
			if !testCase.voteNil {
				m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{}, nil)
				m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
					Status: abci.ResponseVerifyVoteExtension_ACCEPT,
				}, nil)
			}
			r := &abci.ResponseFinalizeBlock{AppHash: []byte("the_hash")}
			m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(r, nil).Maybe()
			m.On("Commit", mock.Anything, mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()
			m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
				LastBlockHeight: 0,
				TimeoutInfo: abci.TimeoutInfo{
					TimeoutPropose:        40 * time.Millisecond,
					TimeoutCommit:         10 * time.Millisecond,
					TimeoutProposeDelta:   1 * time.Millisecond,
					TimeoutPrevote:        10 * time.Millisecond,
					TimeoutPrevoteDelta:   1 * time.Millisecond,
					TimeoutPrecommit:      10 * time.Millisecond,
					TimeoutPrecommitDelta: 1 * time.Millisecond,
				},
			}, nil)

			cs1, vss := randStateWithApp(4, m)
			height, round := cs1.rs.Height, cs1.rs.Round

			proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
			pv1, err := cs1.privValidator.GetPubKey()
			require.NoError(t, err)
			addr := pv1.Address()
			voteCh := subscribeToVoter(cs1, addr)

			startTestRound(cs1, cs1.rs.Height, round)
			ensureNewRound(newRoundCh, height, round)
			ensureNewProposal(proposalCh, height, round)
			rs := cs1.GetRoundState()

			blockID := types.BlockID{}
			nextRound := round + 1
			nextHeight := height
			if !testCase.voteNil {
				nextRound = 0
				nextHeight = height + 1
				blockID = types.BlockID{
					Hash:          rs.ProposalBlock.Hash(),
					PartSetHeader: rs.ProposalBlockParts.Header(),
				}
			}

			signAddVotes(cs1, cmtproto.PrevoteType, blockID.Hash, blockID.PartSetHeader, false, vss[1:]...)
			ensurePrevoteMatch(t, voteCh, height, round, rs.ProposalBlock.Hash())

			signAddVotes(cs1, cmtproto.PrecommitType, blockID.Hash, blockID.PartSetHeader, true, vss[1:]...)
			ensurePrecommit(voteCh, height, round)

			ensureNewRound(newRoundCh, nextHeight, nextRound)
			m.AssertExpectations(t)

			if !testCase.expectCalled {
				m.AssertNotCalled(t, "FinalizeBlock", context.TODO(), mock.Anything)
			} else {
				m.AssertCalled(t, "FinalizeBlock", context.TODO(), mock.Anything)
			}
		})
	}
}

// TestVoteExtensionEnableHeight tests that 'ExtensionRequireHeight' correctly
// enforces that vote extensions be present in consensus for heights greater than
// or equal to the configured value.
func TestVoteExtensionEnableHeight(t *testing.T) {
	for _, testCase := range []struct {
		name                  string
		enableHeight          int64
		hasExtension          bool
		expectExtendCalled    bool
		expectVerifyCalled    bool
		expectSuccessfulRound bool
	}{
		{
			name:                  "extension present but not enabled",
			hasExtension:          true,
			enableHeight:          0,
			expectExtendCalled:    false,
			expectVerifyCalled:    false,
			expectSuccessfulRound: false,
		},
		{
			name:                  "extension absent but not required",
			hasExtension:          false,
			enableHeight:          0,
			expectExtendCalled:    false,
			expectVerifyCalled:    false,
			expectSuccessfulRound: true,
		},
		{
			name:                  "extension present and required",
			hasExtension:          true,
			enableHeight:          1,
			expectExtendCalled:    true,
			expectVerifyCalled:    true,
			expectSuccessfulRound: true,
		},
		{
			name:                  "extension absent but required",
			hasExtension:          false,
			enableHeight:          1,
			expectExtendCalled:    true,
			expectVerifyCalled:    false,
			expectSuccessfulRound: false,
		},
		{
			name:                  "extension absent but required in future height",
			hasExtension:          false,
			enableHeight:          2,
			expectExtendCalled:    false,
			expectVerifyCalled:    false,
			expectSuccessfulRound: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			numValidators := 3
			m := abcimocks.NewApplication(t)
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
				Status: abci.ResponseProcessProposal_ACCEPT,
			}, nil)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{}, nil)
			if testCase.expectExtendCalled {
				m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{}, nil)
			}
			if testCase.expectVerifyCalled {
				m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
					Status: abci.ResponseVerifyVoteExtension_ACCEPT,
				}, nil).Times(numValidators - 1)
			}
			m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()
			m.On("Commit", mock.Anything, mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()
			m.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{
				LastBlockHeight: 0,
				TimeoutInfo: abci.TimeoutInfo{
					TimeoutPropose:        40 * time.Millisecond,
					TimeoutCommit:         10 * time.Millisecond,
					TimeoutProposeDelta:   1 * time.Millisecond,
					TimeoutPrevote:        10 * time.Millisecond,
					TimeoutPrevoteDelta:   1 * time.Millisecond,
					TimeoutPrecommit:      10 * time.Millisecond,
					TimeoutPrecommitDelta: 1 * time.Millisecond,
				},
			}, nil)
			cs1, vss := randStateWithAppWithHeight(numValidators, m, testCase.enableHeight)
			cs1.state.ConsensusParams.ABCI.VoteExtensionsEnableHeight = testCase.enableHeight
			height, round := cs1.rs.Height, cs1.rs.Round

			timeoutCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
			proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
			pv1, err := cs1.privValidator.GetPubKey()
			require.NoError(t, err)
			addr := pv1.Address()
			voteCh := subscribeToVoter(cs1, addr)

			startTestRound(cs1, cs1.rs.Height, round)
			ensureNewRound(newRoundCh, height, round)
			ensureNewProposal(proposalCh, height, round)
			rs := cs1.GetRoundState()

			// sign all of the votes
			signAddVotes(cs1, cmtproto.PrevoteType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), false, vss[1:]...)
			ensurePrevoteMatch(t, voteCh, height, round, rs.ProposalBlock.Hash())

			var ext []byte
			if testCase.hasExtension {
				ext = []byte("extension")
			}

			for _, vs := range vss[1:] {
				vote, err := vs.signVote(cmtproto.PrecommitType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), ext, testCase.hasExtension)
				require.NoError(t, err)
				addVotes(cs1, vote)
			}
			if testCase.expectSuccessfulRound {
				ensurePrecommit(voteCh, height, round)
				height++
				ensureNewRound(newRoundCh, height, round)
			} else {
				ensureNoNewTimeout(timeoutCh, cs1.state.Precommit(round).Nanoseconds())
			}

			m.AssertExpectations(t)
		})
	}
}

// TestStateDoesntCrashOnInvalidVote tests that the state does not crash when
// receiving an invalid vote. In particular, one with the incorrect
// ValidatorIndex.
func TestStateDoesntCrashOnInvalidVote(t *testing.T) {
	cs, vss := randState(2)
	height, round := cs.rs.Height, cs.rs.Round
	// create dummy peer
	peer := p2pmock.NewPeer(nil)

	startTestRound(cs, height, round)

	_, propBlock := decideProposal(context.Background(), t, cs, vss[0], height, round)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	assert.NoError(t, err)

	vote := signVote(vss[1], cmtproto.PrecommitType, propBlock.Hash(), propBlockParts.Header(), true)

	// Non-existent validator index
	vote.ValidatorIndex = int32(len(vss))

	voteMessage := &VoteMessage{vote}
	assert.NotPanics(t, func() {
		cs.handleMsg(msgInfo{voteMessage, peer.ID()})
	})

	added, err := cs.AddVote(vote, peer.ID())
	assert.False(t, added)
	assert.NoError(t, err)
	// TODO: uncomment once we punish peer and return an error
	// assert.Equal(t, ErrInvalidVote{Reason: "ValidatorIndex 2 is out of bounds [0, 2)"}, err)
}

// 4 vals, 3 Nil Precommits at P0
// What we want:
// P0 waits for timeoutPrecommit before starting next round
func TestWaitingTimeoutOnNilPolka(*testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)

	// start round
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())
	ensureNewRound(newRoundCh, height, round+1)
}

// 4 vals, 3 Prevotes for nil from the higher round.
// What we want:
// P0 waits for timeoutPropose in the next round before entering prevote
func TestWaitingTimeoutProposeOnNewRound(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensurePrevote(voteCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)

	rs := cs1.GetRoundState()
	assert.True(t, rs.Step == cstypes.RoundStepPropose) // P0 does not prevote before timeoutPropose expires

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Propose(round).Nanoseconds())

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], nil)
}

// 4 vals, 3 Precommits for nil from the higher round.
// What we want:
// P0 jump to higher round, precommit and start precommit wait
func TestRoundSkipOnNilPolkaFromHigherRound(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensurePrevote(voteCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)

	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, -1, vss[0], nil, nil)

	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round
	ensureNewRound(newRoundCh, height, round)
}

// 4 vals, 3 Prevotes for nil in the current round.
// What we want:
// P0 wait for timeoutPropose to expire before sending prevote.
func TestWaitTimeoutProposeOnNilPolkaForTheCurrentRound(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, int32(1)

	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round in which PO is not proposer
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs2, vs3, vs4)

	ensureNewTimeout(timeoutProposeCh, height, round, cs1.state.Propose(round).Nanoseconds())

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], nil)
}

// What we want:
// P0 emit NewValidBlock event upon receiving 2/3+ Precommit for B but hasn't received block B yet
func TestEmitNewValidBlockEventOnCommitWithoutBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, int32(1)

	incrementRound(vs2, vs3, vs4)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(cs1.eventBus, types.EventQueryValidBlock)

	_, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	// start round in which PO is not proposer
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash, propBlockParts.Header(), true, vs2, vs3, vs4)
	ensureNewValidBlock(validBlockCh, height, round)

	rs := cs1.GetRoundState()
	assert.True(t, rs.Step == cstypes.RoundStepCommit)
	assert.True(t, rs.ProposalBlock == nil)
	assert.True(t, rs.ProposalBlockParts.Header().Equals(propBlockParts.Header()))
}

// What we want:
// P0 receives 2/3+ Precommit for B for round 0, while being in round 1. It emits NewValidBlock event.
// After receiving block, it executes block and moves to the next height.
func TestCommitFromPreviousRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, int32(1)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(cs1.eventBus, types.EventQueryValidBlock)
	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	// start round in which PO is not proposer
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock for the previous round
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash, propBlockParts.Header(), true, vs2, vs3, vs4)

	ensureNewValidBlock(validBlockCh, height, round)

	rs := cs1.GetRoundState()
	assert.True(t, rs.Step == cstypes.RoundStepCommit)
	assert.True(t, rs.CommitRound == vs2.Round)
	assert.True(t, rs.ProposalBlock == nil)
	assert.True(t, rs.ProposalBlockParts.Header().Equals(propBlockParts.Header()))

	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}

	ensureNewProposal(proposalCh, height, round)
	ensureNewRound(newRoundCh, height+1, 0)
}

// What we want:
// P0 is in the commit step for round 0 and still waiting for the block. +2/3 prevotes
// or precommits for a later round must not move it out of the commit step, so it still
// commits once the block arrives.
func TestCommitStepIgnoresLaterRoundQuorum(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, int32(1)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(cs1.eventBus, types.EventQueryValidBlock)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	propBlockHash := propBlock.Hash()
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	// +2/3 precommits for round 0 put P0 in the commit step.
	signAddVotes(cs1, cmtproto.PrecommitType, propBlockHash, propBlockParts.Header(), true, vs2, vs3, vs4)
	ensureNewValidBlock(validBlockCh, height, round)
	require.Equal(t, cstypes.RoundStepCommit, cs1.GetRoundState().Step)

	// +2/3 nil prevotes and precommits for round 2.
	incrementRound(vs2, vs3, vs4)
	incrementRound(vs2, vs3, vs4)
	signAddVotes(cs1, cmtproto.PrevoteType, nil, types.PartSetHeader{}, false, vs2, vs3, vs4)
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2, vs3, vs4)

	require.NoError(t, cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"))
	ensureNewRound(newRoundCh, height+1, 0)
}

type fakeTxNotifier struct {
	ch chan struct{}
}

func (n *fakeTxNotifier) TxsAvailable() <-chan struct{} {
	return n.ch
}

func (n *fakeTxNotifier) Notify() {
	n.ch <- struct{}{}
}

// 2 vals precommit votes for a block but node times out waiting for the third. Move to next round
// and third precommit arrives which leads to the commit of that header and the correct
// start of the next round
func TestStartNextHeightCorrectlyAfterTimeout(t *testing.T) {
	config := ResetConfig("consensus_reactor_test")
	config.Consensus.SkipTimeoutCommit = false
	cs1, vss := randState(4)
	cs1.txNotifier = &fakeTxNotifier{ch: make(chan struct{})}

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(cs1.eventBus, types.EventQueryTimeoutPropose)
	precommitTimeoutCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(cs1.eventBus, types.EventQueryNewBlockHeader)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	theBlockHash := rs.ProposalBlock.Hash()
	theBlockParts := rs.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], theBlockHash)

	signAddVotes(cs1, cmtproto.PrevoteType, theBlockHash, theBlockParts, false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], theBlockHash, theBlockHash)

	// add precommits
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2)
	signAddVotes(cs1, cmtproto.PrecommitType, theBlockHash, theBlockParts, true, vs3)

	// wait till timeout occurs
	ensurePrecommitTimeout(precommitTimeoutCh)

	ensureNewRound(newRoundCh, height, round+1)

	// majority is now reached
	signAddVotes(cs1, cmtproto.PrecommitType, theBlockHash, theBlockParts, true, vs4)

	ensureNewBlockHeader(newBlockHeader, height, theBlockHash)

	cs1.txNotifier.(*fakeTxNotifier).Notify()

	ensureNewTimeout(timeoutProposeCh, height+1, round, cs1.state.Propose(round).Nanoseconds())
	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each round")
}

func TestResetTimeoutPrecommitUponNewHeight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := ResetConfig("consensus_reactor_test")
	config.Consensus.SkipTimeoutCommit = false
	cs1, vss := randState(4)

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)

	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(cs1.eventBus, types.EventQueryNewBlockHeader)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	theBlockHash := rs.ProposalBlock.Hash()
	theBlockParts := rs.ProposalBlockParts.Header()

	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], theBlockHash)

	signAddVotes(cs1, cmtproto.PrevoteType, theBlockHash, theBlockParts, false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	validatePrecommit(t, cs1, round, round, vss[0], theBlockHash, theBlockHash)

	// add precommits
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2)
	signAddVotes(cs1, cmtproto.PrecommitType, theBlockHash, theBlockParts, true, vs3)
	signAddVotes(cs1, cmtproto.PrecommitType, theBlockHash, theBlockParts, true, vs4)

	ensureNewBlockHeader(newBlockHeader, height, theBlockHash)

	ensureNewRound(newRoundCh, height+1, 0)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, height+1, 0)
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	if err := cs1.SetProposalAndBlock(prop, propBlock, propBlockParts, "some peer"); err != nil {
		t.Fatal(err)
	}
	ensureNewProposal(proposalCh, height+1, 0)

	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each height")
}

//------------------------------------------------------------------------------------------
// SlashingSuite
// TODO: Slashing

/*
func TestStateSlashingPrevotes(t *testing.T) {
	cs1, vss := randState(2)
	vs2 := vss[1]


	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	voteCh := subscribeToVoter(cs1, cs1.privValidator.GetAddress())

	// start round and wait for propose and prevote
	startTestRound(cs1, cs1.Height, 0)
	<-newRoundCh
	re := <-proposalCh
	<-voteCh // prevote

	rs := re.(types.EventDataRoundState).RoundState.(*cstypes.RoundState)

	// we should now be stuck in limbo forever, waiting for more prevotes
	// add one for a different block should cause us to go into prevote wait
	hash := rs.ProposalBlock.Hash()
	hash[0] = byte(hash[0]+1) % 255
	signAddVotes(cs1, cmtproto.PrevoteType, hash, rs.ProposalBlockParts.Header(), vs2)

	<-timeoutWaitCh

	// NOTE: we have to send the vote for different block first so we don't just go into precommit round right
	// away and ignore more prevotes (and thus fail to slash!)

	// add the conflicting vote
	signAddVotes(cs1, cmtproto.PrevoteType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), vs2)

	// XXX: Check for existence of Dupeout info
}

func TestStateSlashingPrecommits(t *testing.T) {
	cs1, vss := randState(2)
	vs2 := vss[1]


	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	voteCh := subscribeToVoter(cs1, cs1.privValidator.GetAddress())

	// start round and wait for propose and prevote
	startTestRound(cs1, cs1.Height, 0)
	<-newRoundCh
	re := <-proposalCh
	<-voteCh // prevote

	// add prevote from vs2
	signAddVotes(cs1, cmtproto.PrevoteType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), vs2)

	<-voteCh // precommit

	// we should now be stuck in limbo forever, waiting for more prevotes
	// add one for a different block should cause us to go into prevote wait
	hash := rs.ProposalBlock.Hash()
	hash[0] = byte(hash[0]+1) % 255
	signAddVotes(cs1, cmtproto.PrecommitType, hash, rs.ProposalBlockParts.Header(), vs2)

	// NOTE: we have to send the vote for different block first so we don't just go into precommit round right
	// away and ignore more prevotes (and thus fail to slash!)

	// add precommit from vs2
	signAddVotes(cs1, cmtproto.PrecommitType, rs.ProposalBlock.Hash(), rs.ProposalBlockParts.Header(), vs2)

	// XXX: Check for existence of Dupeout info
}
*/

//------------------------------------------------------------------------------------------
// CatchupSuite

//------------------------------------------------------------------------------------------
// HaltSuite

// 4 vals.
// we receive a final precommit after going into next round, but others might have gone to commit already!
func TestStateHalt1(t *testing.T) {
	cs1, vss := randState(4)
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.rs.Height, cs1.rs.Round
	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(cs1.eventBus, types.EventQueryNewBlock)
	pv1, err := cs1.privValidator.GetPubKey()
	require.NoError(t, err)
	addr := pv1.Address()
	voteCh := subscribeToVoter(cs1, addr)

	// start round and wait for propose and prevote
	startTestRound(cs1, height, round)
	ensureNewRound(newRoundCh, height, round)

	ensureNewProposal(proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	ensurePrevote(voteCh, height, round)

	signAddVotes(cs1, cmtproto.PrevoteType, propBlock.Hash(), propBlockParts.Header(), false, vs2, vs3, vs4)

	ensurePrecommit(voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(t, cs1, round, round, vss[0], propBlock.Hash(), propBlock.Hash())

	// add precommits from the rest
	signAddVotes(cs1, cmtproto.PrecommitType, nil, types.PartSetHeader{}, true, vs2) // didnt receive proposal
	signAddVotes(cs1, cmtproto.PrecommitType, propBlock.Hash(), propBlockParts.Header(), true, vs3)
	// we receive this later, but vs3 might receive it earlier and with ours will go to commit!
	precommit4 := signVote(vs4, cmtproto.PrecommitType, propBlock.Hash(), propBlockParts.Header(), true)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(timeoutWaitCh, height, round, cs1.state.Precommit(round).Nanoseconds())

	round++ // moving to the next round

	ensureNewRound(newRoundCh, height, round)
	rs = cs1.GetRoundState()

	t.Log("### ONTO ROUND 1")
	/*Round2
	// we timeout and prevote our lock
	// a polka happened but we didn't see it!
	*/

	// go to prevote, prevote for locked block
	ensurePrevote(voteCh, height, round)
	validatePrevote(t, cs1, round, vss[0], rs.LockedBlock.Hash())

	// now we receive the precommit from the previous round
	addVotes(cs1, precommit4)

	// receiving that precommit should take us straight to commit
	ensureNewBlock(newBlockCh, height)

	ensureNewRound(newRoundCh, height+1, 0)
}

func TestStateOutputsBlockPartsStats(t *testing.T) {
	// create dummy peer
	cs, _ := randState(1)
	peer := p2pmock.NewPeer(nil)

	// 1) new block part
	parts, err := types.NewPartSetFromData(cmtrand.Bytes(100), 10)
	require.NoError(t, err)
	msg := &BlockPartMessage{
		Height: 1,
		Round:  0,
		Part:   parts.GetPart(0),
	}

	cs.rs.ProposalBlockParts = types.NewPartSetFromHeader(parts.Header(), 10)
	cs.handleMsg(msgInfo{msg, peer.ID()})

	statsMessage := <-cs.statsMsgQueue
	require.Equal(t, msg, statsMessage.Msg, "")
	require.Equal(t, peer.ID(), statsMessage.PeerID, "")

	// sending the same part from different peer
	cs.handleMsg(msgInfo{msg, "peer2"})

	// sending the part with the same height, but different round
	msg.Round = 1
	cs.handleMsg(msgInfo{msg, peer.ID()})

	// sending the part from the smaller height
	msg.Height = 0
	cs.handleMsg(msgInfo{msg, peer.ID()})

	// sending the part from the bigger height
	msg.Height = 3
	cs.handleMsg(msgInfo{msg, peer.ID()})

	select {
	case <-cs.statsMsgQueue:
		t.Errorf("should not output stats message after receiving the known block part!")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestStateOutputVoteStats(t *testing.T) {
	cs, vss := randState(2)
	// create dummy peer
	peer := p2pmock.NewPeer(nil)

	randBytes := cmtrand.Bytes(tmhash.Size)

	vote := signVote(vss[1], cmtproto.PrecommitType, randBytes, types.PartSetHeader{}, true)

	voteMessage := &VoteMessage{vote}
	cs.handleMsg(msgInfo{voteMessage, peer.ID()})

	statsMessage := <-cs.statsMsgQueue
	require.Equal(t, voteMessage, statsMessage.Msg, "")
	require.Equal(t, peer.ID(), statsMessage.PeerID, "")

	// sending the same part from different peer
	cs.handleMsg(msgInfo{&VoteMessage{vote}, "peer2"})

	// sending the vote for the bigger height
	incrementHeight(vss[1])
	vote = signVote(vss[1], cmtproto.PrecommitType, randBytes, types.PartSetHeader{}, true)

	cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})

	select {
	case <-cs.statsMsgQueue:
		t.Errorf("should not output stats message after receiving the known vote or vote from bigger height")
	case <-time.After(50 * time.Millisecond):
	}
}

// forgeSignature flips a bit in the vote's signature so it no longer verifies.
func forgeSignature(vote *types.Vote) *types.Vote {
	vote.Signature = bytes.Clone(vote.Signature)
	vote.Signature[0] ^= 0x01
	return vote
}

// requireNoBadPeerReport fails if the state machine reported a peer.
func requireNoBadPeerReport(t *testing.T, cs *State) {
	t.Helper()
	select {
	case pe := <-cs.badPeerQueue:
		t.Fatalf("unexpected bad peer report for %s: %v", pe.peerID, pe.err)
	default:
	}
}

func TestStateReportsPeerForInvalidVoteSignature(t *testing.T) {
	cs, vss := randState(2)
	peer := p2pmock.NewPeer(nil)
	blockHash := cmtrand.Bytes(tmhash.Size)
	header := types.PartSetHeader{Total: 1, Hash: cmtrand.Bytes(tmhash.Size)}

	t.Run("vote from a peer is reported", func(t *testing.T) {
		vote := forgeSignature(signVote(vss[1], cmtproto.PrevoteType, blockHash, header, false))
		cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})

		select {
		case pe := <-cs.badPeerQueue:
			require.Equal(t, peer.ID(), pe.peerID)
			require.ErrorIs(t, pe.err, types.ErrVoteInvalidSignature)
		default:
			t.Fatal("expected the peer to be reported")
		}
	})

	t.Run("precommit with forged core and extension signatures is reported", func(t *testing.T) {
		precommit := forgeSignature(signVote(vss[1], cmtproto.PrecommitType, blockHash, header, true))
		precommit.ExtensionSignature = bytes.Clone(precommit.ExtensionSignature)
		precommit.ExtensionSignature[0] ^= 0x01
		cs.handleMsg(msgInfo{&VoteMessage{precommit}, peer.ID()})

		select {
		case pe := <-cs.badPeerQueue:
			require.Equal(t, peer.ID(), pe.peerID)
			require.ErrorIs(t, pe.err, types.ErrVoteInvalidSignature)
			require.NotErrorIs(t, pe.err, types.ErrVoteInvalidExtensionSignature)
		default:
			t.Fatal("expected the peer to be reported")
		}
	})

	t.Run("our own vote is not reported", func(t *testing.T) {
		vote := forgeSignature(signVote(vss[1], cmtproto.PrevoteType, blockHash, header, false))
		cs.handleMsg(msgInfo{&VoteMessage{vote}, ""})
		requireNoBadPeerReport(t, cs)
	})

	t.Run("vote replayed from the WAL is not reported", func(t *testing.T) {
		vote := forgeSignature(signVote(vss[1], cmtproto.PrevoteType, blockHash, header, false))
		cs.replayMode = true
		defer func() { cs.replayMode = false }()
		cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})
		requireNoBadPeerReport(t, cs)
	})
}

func TestStateDoesNotReportPeerForUnpunishableVotes(t *testing.T) {
	cs, vss := randState(2)
	peer := p2pmock.NewPeer(nil)
	header := types.PartSetHeader{Total: 1, Hash: cmtrand.Bytes(tmhash.Size)}

	// A vote for another round of the current height.
	vss[1].Round = 1
	vote := signVote(vss[1], cmtproto.PrevoteType, cmtrand.Bytes(tmhash.Size), header, false)
	cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})
	requireNoBadPeerReport(t, cs)

	// Conflicting votes from a validator become evidence instead.
	vss[1].Round = 0
	voteA := signVote(vss[1], cmtproto.PrevoteType, cmtrand.Bytes(tmhash.Size), header, false)
	voteB := signVote(vss[1], cmtproto.PrevoteType, cmtrand.Bytes(tmhash.Size), header, false)
	cs.handleMsg(msgInfo{&VoteMessage{voteA}, peer.ID()})
	cs.handleMsg(msgInfo{&VoteMessage{voteB}, peer.ID()})
	requireNoBadPeerReport(t, cs)

	// A peer only gets votes for two catch-up rounds; later rounds are
	// dropped, not punished.
	for round := int32(5); round < 8; round++ {
		vss[1].Round = round
		vote := signVote(vss[1], cmtproto.PrevoteType, cmtrand.Bytes(tmhash.Size), header, false)
		cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})
	}
	requireNoBadPeerReport(t, cs)

	// A bad vote extension signature: blocksync does not verify these, so an
	// honest peer may relay one.
	vss[1].Round = 0
	precommit := signVote(vss[1], cmtproto.PrecommitType, cmtrand.Bytes(tmhash.Size), header, true)
	precommit.ExtensionSignature = bytes.Clone(precommit.ExtensionSignature)
	precommit.ExtensionSignature[0] ^= 0x01
	cs.handleMsg(msgInfo{&VoteMessage{precommit}, peer.ID()})
	requireNoBadPeerReport(t, cs)
}

// Votes that cannot count towards the current height are dropped before their
// signatures are checked, so the peer is not punished even if they are forged.
func TestStateDoesNotReportPeerForLateOrFutureVotes(t *testing.T) {
	cs, vss := randState(2)
	peer := p2pmock.NewPeer(nil)
	header := types.PartSetHeader{Total: 1, Hash: cmtrand.Bytes(tmhash.Size)}

	// A late precommit for height 1, once we have moved on to height 3.
	late := forgeSignature(signVote(vss[1], cmtproto.PrecommitType, cmtrand.Bytes(tmhash.Size), header, false))
	cs.rs.Height = 3
	cs.handleMsg(msgInfo{&VoteMessage{late}, peer.ID()})
	requireNoBadPeerReport(t, cs)

	// A vote for a height we have not reached yet.
	vss[1].Height = 5
	future := forgeSignature(signVote(vss[1], cmtproto.PrevoteType, cmtrand.Bytes(tmhash.Size), header, false))
	cs.handleMsg(msgInfo{&VoteMessage{future}, peer.ID()})
	requireNoBadPeerReport(t, cs)
}

func TestSignSameVoteTwice(t *testing.T) {
	_, vss := randState(2)

	randBytes := cmtrand.Bytes(tmhash.Size)

	vote := signVote(vss[1],
		cmtproto.PrecommitType,
		randBytes,
		types.PartSetHeader{Total: 10, Hash: randBytes},
		true,
	)

	vote2 := signVote(vss[1],
		cmtproto.PrecommitType,
		randBytes,
		types.PartSetHeader{Total: 10, Hash: randBytes},
		true,
	)

	require.Equal(t, vote, vote2)
}

// subscribe subscribes test client to the given query and returns a channel with cap = 1.
func subscribe(eventBus *types.EventBus, q cmtpubsub.Query) <-chan cmtpubsub.Message {
	sub, err := eventBus.Subscribe(context.Background(), testSubscriber, q)
	if err != nil {
		panic(fmt.Sprintf("failed to subscribe %s to %v", testSubscriber, q))
	}
	return sub.Out()
}

// subscribeBuffered subscribes test client to the given query and returns a
// channel with the given capacity.
func subscribeBuffered(eventBus *types.EventBus, q cmtpubsub.Query, capacity int) <-chan cmtpubsub.Message {
	sub, err := eventBus.Subscribe(context.Background(), testSubscriber, q, capacity)
	if err != nil {
		panic(fmt.Sprintf("failed to subscribe %s to %v", testSubscriber, q))
	}
	return sub.Out()
}

// subscribe subscribes test client to the given query and returns a channel with cap = 0.
func subscribeUnBuffered(eventBus *types.EventBus, q cmtpubsub.Query) <-chan cmtpubsub.Message {
	sub, err := eventBus.SubscribeUnbuffered(context.Background(), testSubscriber, q)
	if err != nil {
		panic(fmt.Sprintf("failed to subscribe %s to %v", testSubscriber, q))
	}
	return sub.Out()
}

func waitForProposal(t *testing.T, proposalCh <-chan cmtpubsub.Message, height int64, round int32) []byte {
	t.Helper()
	select {
	case <-time.After(ensureProposalTimeout):
		t.Fatal("timeout expired while waiting for proposal event")
	case msg := <-proposalCh:
		proposalEvent, ok := msg.Data().(types.EventDataCompleteProposal)
		require.True(t, ok, "expected EventDataCompleteProposal, got %T", msg.Data())
		require.Equal(t, height, proposalEvent.Height, "proposal height mismatch")
		require.Equal(t, round, proposalEvent.Round, "proposal round mismatch")
		return proposalEvent.BlockID.Hash
	}
	return nil
}

func signAddPrecommitWithExtension(
	t *testing.T,
	cs *State,
	hash []byte,
	header types.PartSetHeader,
	extension []byte,
	stub *validatorStub,
) {
	v, err := stub.signVote(cmtproto.PrecommitType, hash, header, extension, true)
	require.NoError(t, err, "failed to sign vote")
	addVotes(cs, v)
}

func findBlockSizeLimit(t *testing.T, height, maxBytes int64, cs *State, _ uint32, oversized bool) (*types.Block, *types.PartSet) {
	var offset int64
	if !oversized {
		offset = -2
	}
	softMaxDataBytes := int(types.MaxDataBytes(maxBytes, 0, 0))
	for i := softMaxDataBytes; i < softMaxDataBytes*2; i++ {
		propBlock, propBlockParts, err := cs.state.MakeBlock(
			height,
			types.MakeData([]types.Tx{[]byte("a=" + strings.Repeat("o", i-2))}),
			&types.Commit{},
			nil,
			cs.privValidatorPubKey.Address(),
		)
		require.NoError(t, err)
		if propBlockParts.ByteSize() > maxBytes+offset {
			s := "real max"
			if oversized {
				s = "off-by-1"
			}
			t.Log("Detected "+s+" data size for block;", "size", i, "softMaxDataBytes", softMaxDataBytes)
			return propBlock, propBlockParts
		}
	}
	require.Fail(t, "We shouldn't hit the end of the loop")
	return nil, nil
}

// newStateForDoubleSignTest builds the minimal State needed by checkDoubleSigningRisk.
func newStateForDoubleSignTest(t *testing.T, doubleSignCheckHeight int64) (*State, *smmocks.BlockStore) {
	t.Helper()

	consConfig := *config.Consensus
	consConfig.DoubleSignCheckHeight = doubleSignCheckHeight

	mockBS := &smmocks.BlockStore{}

	cs := &State{
		config:     &consConfig,
		blockStore: mockBS,
	}
	// Set the logger directly on the embedded BaseService: timeoutTicker and the
	// rest of the wiring are not needed by checkDoubleSigningRisk.
	cs.Logger = log.TestingLogger()

	pv := types.NewMockPV()
	pubKey, err := pv.GetPubKey()
	require.NoError(t, err)

	cs.privValidator = pv
	cs.privValidatorPubKey = pubKey

	return cs, mockBS
}

// makeCommitWithValidator builds a commit with a single commit signature.
func makeCommitWithValidator(height int64, validatorAddr types.Address) *types.Commit {
	return &types.Commit{
		Height: height,
		Signatures: []types.CommitSig{
			{
				BlockIDFlag:      types.BlockIDFlagCommit,
				ValidatorAddress: validatorAddr,
				Timestamp:        time.Now(),
			},
		},
	}
}

// TestCheckDoubleSigningRisk checks that double_sign_check_height = N inspects
// exactly the N blocks preceding height.
func TestCheckDoubleSigningRisk(t *testing.T) {
	type seenCommit struct {
		height     int64
		signedByUs bool
	}

	testCases := []struct {
		name                  string
		doubleSignCheckHeight int64
		height                int64
		seenCommits           []seenCommit
		wantErr               error
		wantNoLoadSeenCommit  bool
	}{
		{
			// Regression: a value of 1 used to perform zero checks, silently
			// behaving like 0 (disabled).
			name:                  "one checks the single preceding block",
			doubleSignCheckHeight: 1,
			height:                10,
			seenCommits:           []seenCommit{{height: 9, signedByUs: true}},
			wantErr:               ErrSignatureFoundInPastBlocks,
		},
		{
			name:                  "two checks both preceding blocks",
			doubleSignCheckHeight: 2,
			height:                10,
			seenCommits:           []seenCommit{{height: 9}, {height: 8, signedByUs: true}},
			wantErr:               ErrSignatureFoundInPastBlocks,
		},
		{
			name:                  "no signature from us is not a risk",
			doubleSignCheckHeight: 2,
			height:                10,
			seenCommits:           []seenCommit{{height: 9}, {height: 8}},
		},
		{
			name:                  "zero disables the check",
			doubleSignCheckHeight: 0,
			height:                10,
			wantNoLoadSeenCommit:  true,
		},
		{
			name:                  "check height beyond chain height does not look below the genesis block",
			doubleSignCheckHeight: 10,
			height:                1,
			wantNoLoadSeenCommit:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs, mockBS := newStateForDoubleSignTest(t, tc.doubleSignCheckHeight)
			ourAddr := cs.privValidatorPubKey.Address()
			otherAddr := append(types.Address(nil), ourAddr...)
			require.NotEmpty(t, otherAddr)
			otherAddr[len(otherAddr)-1] ^= 0x01

			for _, sc := range tc.seenCommits {
				addr := otherAddr
				if sc.signedByUs {
					addr = ourAddr
				}
				mockBS.On("LoadSeenCommit", sc.height).Return(makeCommitWithValidator(sc.height, addr))
			}

			var err error
			require.NotPanics(t, func() {
				err = cs.checkDoubleSigningRisk(tc.height)
			})

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			if tc.wantNoLoadSeenCommit {
				mockBS.AssertNotCalled(t, "LoadSeenCommit", mock.Anything)
				return
			}
			mockBS.AssertExpectations(t)
		})
	}
}

// TestHandleMsgReleasesLockBeforeStatsMsgQueueSend ensures a saturated
// statsMsgQueue cannot stall the consensus state machine: handleMsg must not
// hold the round state lock while sending.
func TestHandleMsgReleasesLockBeforeStatsMsgQueueSend(t *testing.T) {
	cs, vss := randState(2)
	peer := p2pmock.NewPeer(nil)

	randBytes := cmtrand.Bytes(tmhash.Size)
	vote := signVote(vss[1], cmtproto.PrecommitType, randBytes, types.PartSetHeader{}, true)

	// An unbuffered channel with no consumer simulates a saturated queue.
	cs.statsMsgQueue = make(chan msgInfo)

	go cs.handleMsg(msgInfo{&VoteMessage{vote}, peer.ID()})
	time.Sleep(20 * time.Millisecond)

	rsResult := make(chan *cstypes.RoundState, 1)
	go func() { rsResult <- cs.GetRoundState() }()

	select {
	case <-rsResult:
	case <-time.After(2 * time.Second):
		t.Fatal("GetRoundState timed out: round state lock held during statsMsgQueue send")
	}

	<-cs.statsMsgQueue
}

// countingWAL is a WAL spy that records which messages triggered Write vs WriteSync.
type countingWAL struct {
	nilWAL
	writes     []WALMessage
	writeSyncs []WALMessage
}

func (w *countingWAL) Write(msg WALMessage) error {
	w.writes = append(w.writes, msg)
	return nil
}

func (w *countingWAL) WriteSync(msg WALMessage) error {
	w.writeSyncs = append(w.writeSyncs, msg)
	return nil
}

// TestWALSelectiveFsync checks WAL dispatch for internal message types.
func TestWALSelectiveFsync(t *testing.T) {
	cwal := &countingWAL{}
	cs := &State{wal: cwal}

	messages := []msgInfo{
		{Msg: &VoteMessage{Vote: &types.Vote{}}},
		{Msg: &ProposalMessage{Proposal: &types.Proposal{}}},
		{Msg: &BlockPartMessage{Height: 1, Round: 0, Part: &types.Part{Index: 0}}},
	}

	for _, mi := range messages {
		require.NotPanics(t, func() {
			cs.writeInternalMsgToWAL(mi)
		})
	}

	// VoteMessage and ProposalMessage should have used WriteSync
	require.Len(t, cwal.writeSyncs, 2)
	assert.IsType(t, &VoteMessage{}, cwal.writeSyncs[0].(msgInfo).Msg)
	assert.IsType(t, &ProposalMessage{}, cwal.writeSyncs[1].(msgInfo).Msg)

	// BlockPartMessage should have used Write (no fsync)
	require.Len(t, cwal.writes, 1)
	assert.IsType(t, &BlockPartMessage{}, cwal.writes[0].(msgInfo).Msg)
}

func TestWALSelectiveFsyncUnexpectedTypePanics(t *testing.T) {
	cs := &State{wal: &countingWAL{}}
	unknown := msgInfo{Msg: &HasVoteMessage{}}

	require.Panics(t, func() {
		cs.writeInternalMsgToWAL(unknown)
	})
}

// TestStatePrecommitBeforeInitialHeightIgnored checks that a precommit for the
// height before InitialHeight is ignored, since there is no LastCommit to add
// it to.
func TestStatePrecommitBeforeInitialHeightIgnored(t *testing.T) {
	genDoc, privVals := randGenesisDoc(1, false, 10, test.ConsensusParams())
	genDoc.InitialHeight = 10
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)

	cs := newState(state, privVals[0], kvstore.NewInMemoryApplication())
	require.Equal(t, int64(10), cs.rs.Height)
	require.Equal(t, cstypes.RoundStepNewHeight, cs.rs.Step)
	require.Nil(t, cs.rs.LastCommit)

	// The vote does not need to come from a validator.
	vs := newValidatorStub(types.NewMockPV(), 0)
	vs.Height = genDoc.InitialHeight - 1
	vote := signVote(vs, cmtproto.PrecommitType, nil, types.PartSetHeader{}, false)

	require.NotPanics(t, func() {
		added, err := cs.tryAddVote(vote, "peer")
		require.NoError(t, err)
		require.False(t, added)
	})
	require.Nil(t, cs.rs.LastCommit)
}
