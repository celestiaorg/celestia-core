package consensus

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/consensus/propagation"
	"github.com/cometbft/cometbft/p2p"
)

// A validator stops after it journaled a peer's proposal and its prevote at height H.
// The other three commit H and move on. The restarted validator replays the proposal's
// part set header without the parts, and its propagator starts empty. It must still
// get the committed block from its peers and commit H (issue #3690).
func TestRestartedValidatorCommitsHeightPeersCommitted(t *testing.T) {
	const n = 4
	const target = int64(3)
	ti := abci.TimeoutInfo{
		TimeoutPropose: 3 * time.Second, TimeoutProposeDelta: 500 * time.Millisecond,
		TimeoutPrevote: 500 * time.Millisecond, TimeoutPrevoteDelta: 100 * time.Millisecond,
		TimeoutPrecommit: 500 * time.Millisecond, TimeoutPrecommitDelta: 100 * time.Millisecond,
		TimeoutCommit: 200 * time.Millisecond,
		// The precommit delay holds the victim between its prevote and its precommit.
		DelayedPrecommitTimeout: 2 * time.Second,
	}
	css, restartNode := newRestartFleetFn(t, n, ti)
	logger := css[0].Logger
	addrs := make([][]byte, n)
	for i, cs := range css {
		addrs[i] = cs.privValidatorPubKey.Address()
	}
	reactors, _, eventBuses := startPropagationNet(t, css, nil)
	t.Cleanup(func() { stopConsensusNet(logger, reactors, eventBuses) })

	// Stop a non-proposer of height H while it waits in the precommit delay. It holds
	// the proposal and the block, has prevoted, and has not committed H.
	victim := -1
	var height int64
	require.Eventually(t, func() bool {
		rs := css[0].GetRoundState()
		if rs.Height < target {
			return false
		}
		proposer := rs.Validators.GetProposer().Address
		for i, cs := range css {
			if bytes.Equal(addrs[i], proposer) {
				continue
			}
			vrs := cs.GetRoundState()
			if vrs.Height != rs.Height || vrs.Round != 0 || vrs.ProposalBlock == nil ||
				!cs.StartedPrecommitSleep.Load() || cs.propagator.IsCatchingUp() ||
				time.Until(vrs.StartTime.Add(ti.DelayedPrecommitTimeout)) < 500*time.Millisecond {
				continue
			}
			victim, height = i, vrs.Height
			return true
		}
		return false
	}, 60*time.Second, 2*time.Millisecond)
	require.NoError(t, reactors[victim].Switch.Stop())
	psh := css[victim].GetRoundState().ProposalBlockParts.Header()
	require.Equal(t, height-1, css[victim].blockStore.Height(), "the victim committed H before it stopped")

	// The other validators hold 3/4 of the voting power: they commit H and go on.
	for i, cs := range css {
		if i == victim {
			continue
		}
		require.Eventually(t, func() bool { return cs.blockStore.Height() >= height+1 },
			30*time.Second, 10*time.Millisecond, "validator %d did not commit past height %d", i, height)
	}
	committed := css[(victim+1)%n].blockStore.LoadBlockMeta(height).BlockID

	// Restart the victim on the same stores, WAL and privval, with a fresh propagator.
	// restartNode starts a new event bus, so stop the old one first.
	require.NoError(t, eventBuses[victim].Stop())
	cs := restartNode(victim)
	r := NewReactor(cs, cs.propagator, true, WithGossipDataEnabled(false))
	r.SetLogger(cs.Logger)
	r.SetEventBus(cs.eventBus)
	switches := make([]*p2p.Switch, n)
	for i := range reactors {
		switches[i] = reactors[i].Switch
	}
	switches[victim] = p2p.MakeSwitch(config.P2P, victim, func(_ int, s *p2p.Switch) *p2p.Switch {
		prop := cs.propagator.(*propagation.Reactor)
		prop.SetLogger(cs.Logger.With("module", "propagation"))
		s.AddReactor("CONSENSUS", r)
		s.AddReactor("RECOVERY", prop)
		s.SetLogger(cs.Logger.With("module", "p2p"))
		return s
	})
	require.NoError(t, switches[victim].Start())
	reactors[victim], eventBuses[victim] = r, cs.eventBus
	r.SwitchToConsensus(cs.GetState(), false)

	// Replay restored the proposal's part set header, but not the block.
	rs := cs.GetRoundState()
	require.Equal(t, height, rs.Height)
	require.True(t, rs.ProposalBlockParts.HasHeader(psh), "replay did not restore the proposal's part set header")
	require.Nil(t, rs.ProposalBlock)

	for i := range switches {
		if i != victim {
			p2p.Connect2Switches(switches, victim, i)
		}
	}

	require.Eventually(t, func() bool { return cs.blockStore.Height() >= height },
		30*time.Second, 10*time.Millisecond, "the restarted validator never committed height %d", height)
	require.Equal(t, committed, cs.blockStore.LoadBlockMeta(height).BlockID)
	require.Eventually(t, func() bool { return cs.blockStore.Height() > height },
		30*time.Second, 10*time.Millisecond, "the restarted validator did not continue after height %d", height)
}
