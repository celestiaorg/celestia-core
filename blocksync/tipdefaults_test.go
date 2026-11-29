package blocksync

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/internal/test"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/walfsync"
	mpmocks "github.com/cometbft/cometbft/mempool/mocks"
	"github.com/cometbft/cometbft/p2p"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
)

// joinHeight is the height whose FinalizeBlock adds the joining validator. It
// is in state.Validators after block joinHeight+1, so block sync latches
// db_wal_fsync = "auto" to always before block joinHeight+2.
const joinHeight = 3

// joinApp adds a validator with power 1 at joinHeight. With probe set, it
// records at each FinalizeBlock whether WAL fsyncs are skipped, whether the
// crash marker exists, the real fsyncs done so far, and whether parallel
// commit verification is on.
type joinApp struct {
	abci.BaseApplication
	join   abci.ValidatorUpdate
	probe  *walProbe
	marker string

	mu   sync.Mutex
	seen map[int64]blockObs
}

type blockObs struct {
	skipping, marker, parallel bool
	syncsBefore                int64
}

func (a *joinApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	resp, err := a.BaseApplication.FinalizeBlock(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.Height == joinHeight {
		resp.ValidatorUpdates = []abci.ValidatorUpdate{a.join}
	}
	if a.probe != nil {
		before := a.probe.syncs.Load()
		_, statErr := os.Stat(a.marker)
		obs := blockObs{skipping: a.probe.skipping(), marker: statErr == nil, parallel: types.ParallelCommitVerifyEnabled(), syncsBefore: before}
		a.mu.Lock()
		a.seen[req.Height] = obs
		a.mu.Unlock()
	}
	return resp, nil
}

// newJoinReactor returns a reactor whose store holds n blocks of a chain
// signed by pv alone, where app may change the validator set.
func newJoinReactor(t *testing.T, genDoc *types.GenesisDoc, pv types.PrivValidator, app abci.Application, n int64, opts ...ReactorOption) (*Reactor, proxy.AppConns) {
	t.Helper()
	return newJoinReactorWithDBs(t, genDoc, pv, app, n, dbm.NewMemDB(), dbm.NewMemDB(), opts...)
}

func newJoinReactorWithDBs(t require.TestingT, genDoc *types.GenesisDoc, pv types.PrivValidator, app abci.Application, n int64,
	blockDB, stateDB dbm.DB, opts ...ReactorOption,
) (*Reactor, proxy.AppConns) {
	proxyApp := proxy.NewAppConns(proxy.NewLocalClientCreator(app), proxy.NopMetrics())
	require.NoError(t, proxyApp.Start())

	blockStore := store.NewBlockStore(blockDB)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{})
	state, err := stateStore.LoadFromDBOrGenesisDoc(genDoc)
	require.NoError(t, err)
	require.NoError(t, stateStore.Save(state))

	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	blockExec := sm.NewBlockExecutor(stateStore, log.TestingLogger(), proxyApp.Consensus(), mp, sm.EmptyEvidencePool{}, blockStore)

	pub, err := pv.GetPubKey()
	require.NoError(t, err)
	lastCommit := &types.Commit{}
	for h := int64(1); h <= n; h++ {
		block, parts, err := state.MakeBlock(h, types.MakeData(nil), lastCommit, nil, state.Validators.Proposer.Address)
		require.NoError(t, err)
		blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
		sigs := make([]types.CommitSig, len(state.Validators.Validators))
		for i, val := range state.Validators.Validators {
			if !bytes.Equal(val.Address, pub.Address()) {
				sigs[i] = types.NewCommitSigAbsent()
				continue
			}
			vote, err := types.MakeVote(pv, genDoc.ChainID, int32(i), h, 0, cmtproto.PrecommitType, blockID, time.Now())
			require.NoError(t, err)
			sigs[i] = vote.CommitSig()
		}
		commit := &types.Commit{Height: h, BlockID: blockID, Signatures: sigs}
		state, err = blockExec.ApplyBlock(state, blockID, block, lastCommit)
		require.NoError(t, err)
		blockStore.SaveBlock(block, parts, commit)
		lastCommit = commit
	}
	// A reactor with blocks only serves them.
	r := NewReactorWithAddr(state.Copy(), blockExec, blockStore, n == 0, nil, NopMetrics(), 0, trace.NoOpTracer(), opts...)
	r.SetLogger(log.TestingLogger())
	return r, proxyApp
}

// joinGenesis returns a genesis with one validator, without vote extensions,
// and the validator update that adds joiner.
func joinGenesis(t require.TestingT) (*types.GenesisDoc, types.PrivValidator, types.PrivValidator, abci.ValidatorUpdate) {
	genDoc, privVals := randGenesisDoc(1, false, 30)
	genDoc.ConsensusParams.ABCI.VoteExtensionsEnableHeight = 0
	joiner := types.NewMockPV()
	pub, err := joiner.GetPubKey()
	require.NoError(t, err)
	return genDoc, privVals[0], joiner, types.TM2PB.NewValidatorUpdate(pub, 1)
}

// syncWithPeer connects the syncing reactor to a peer serving n blocks and
// waits for the switch to consensus, which rec reports.
func syncWithPeer(t *testing.T, syncing, peer *Reactor, rec *switchRecorder) [2]bool {
	t.Helper()
	config = test.ResetTestRoot("blocksync_tipdefaults_test")
	t.Cleanup(func() { os.RemoveAll(config.RootDir) })
	syncing.switchToConsensusMs = 50
	switches := p2p.MakeConnectedSwitches(config.P2P, 2, func(i int, s *p2p.Switch) *p2p.Switch {
		if i == 0 {
			s.AddReactor("BLOCKSYNC", syncing)
			s.AddReactor("CONSENSUS", rec)
		} else {
			s.AddReactor("BLOCKSYNC", peer)
		}
		return s
	}, p2p.Connect2Switches)
	t.Cleanup(func() {
		for _, s := range switches {
			_ = s.Stop()
		}
	})
	select {
	case got := <-rec.ch:
		return got
	case <-time.After(60 * time.Second):
		t.Fatal("block sync did not switch to consensus")
	}
	return [2]bool{}
}

// TestWALFsyncAutoLatchMidSync checks that db_wal_fsync = "auto" switches to
// always, with a barrier, between the block that puts the local validator in
// the set and the next block, and that block sync skips fsyncs before that.
func TestWALFsyncAutoLatchMidSync(t *testing.T) {
	walfsync.SetResolvedMode("")
	t.Cleanup(func() { walfsync.SetResolvedMode("") })
	const n = 12
	genDoc, pv, joiner, join := joinGenesis(t)

	peer, _ := newJoinReactor(t, genDoc, pv, &joinApp{join: join}, n)

	dir := t.TempDir()
	marker := filepath.Join(dir, walfsync.MarkerFile)
	probe := newWALProbe(t)
	app := &joinApp{join: join, probe: probe, marker: marker, seen: map[int64]blockObs{}}
	ctrl := walfsync.NewController(walfsync.ModeAuto, dir)
	syncing, _ := newJoinReactor(t, genDoc, pv, app, 0, ReactorWALFsync(ctrl))
	joinerPub, err := joiner.GetPubKey()
	require.NoError(t, err)
	syncing.localAddr = joinerPub.Address()

	rec := &switchRecorder{marker: marker, probe: probe, ch: make(chan [2]bool, 1)}
	rec.BaseReactor = *p2p.NewBaseReactor("Recorder", rec)
	got := syncWithPeer(t, syncing, peer, rec)
	require.False(t, got[0])
	require.False(t, got[1])

	app.mu.Lock()
	defer app.mu.Unlock()
	latchedBefore := int64(joinHeight + 2)
	require.Contains(t, app.seen, latchedBefore+1, "block sync stopped too early")
	for h := int64(1); h <= int64(len(app.seen)); h++ {
		obs, ok := app.seen[h]
		require.True(t, ok, "block %d not applied", h)
		if h < latchedBefore {
			require.True(t, obs.skipping, "block %d: fsyncs not skipped before the validator joined", h)
			require.True(t, obs.marker, "block %d: no crash marker while skipping", h)
			continue
		}
		require.False(t, obs.skipping, "block %d: fsyncs skipped after the validator joined", h)
		require.False(t, obs.marker, "block %d: crash marker left after the latch", h)
		if h == latchedBefore {
			prev := app.seen[h-1]
			require.Greater(t, obs.syncsBefore, prev.syncsBefore,
				"block %d: the WAL left dirty by block %d was not fsynced before it", h, h-1)
		}
	}
	require.False(t, ctrl.Undecided())
	require.Equal(t, walfsync.ModeAlways, walfsync.ResolvedMode())
}

// TestSpeedupsOffAtSwitch checks that block sync verifies commits in parallel
// while it catches up and turns that off at the switch only for "catchup".
func TestSpeedupsOffAtSwitch(t *testing.T) {
	t.Cleanup(func() { types.SetParallelCommitVerify(true) })
	for _, catchupOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("catchupOnly=%v", catchupOnly), func(t *testing.T) {
			types.SetParallelCommitVerify(true)
			const n = 6
			genDoc, pv, _, join := joinGenesis(t)
			peer, _ := newJoinReactor(t, genDoc, pv, &joinApp{join: join}, n)

			dir := t.TempDir()
			marker := filepath.Join(dir, walfsync.MarkerFile)
			probe := newWALProbe(t)
			app := &joinApp{join: join, probe: probe, marker: marker, seen: map[int64]blockObs{}}
			syncing, _ := newJoinReactor(t, genDoc, pv, app, 0, ReactorCatchupSpeedupsFn(catchupOnly))

			rec := &switchRecorder{marker: marker, probe: probe, ch: make(chan [2]bool, 1)}
			rec.BaseReactor = *p2p.NewBaseReactor("Recorder", rec)
			rec.parallel = new(bool)
			syncWithPeer(t, syncing, peer, rec)

			app.mu.Lock()
			require.NotEmpty(t, app.seen)
			for h, obs := range app.seen {
				require.True(t, obs.parallel, "block %d verified without the speedup", h)
			}
			app.mu.Unlock()
			require.Equal(t, !catchupOnly, *rec.parallel, "parallel commit verify at the switch")
			require.Equal(t, !catchupOnly, types.ParallelCommitVerifyEnabled())
		})
	}
}

// TestBarrierAtSwitchWhenLatched checks that a validator whose db_wal_fsync =
// "auto" latched at start still fsyncs every WAL before it switches to
// consensus, while an application in the process skips fsyncs.
func TestBarrierAtSwitchWhenLatched(t *testing.T) {
	walfsync.SetResolvedMode("")
	t.Cleanup(func() { walfsync.SetResolvedMode("") })
	genDoc, pv, _, join := joinGenesis(t)
	pub, err := pv.GetPubKey()
	require.NoError(t, err)

	appCtrl := walfsync.NewController(walfsync.ModeCatchup, t.TempDir())
	require.NoError(t, appCtrl.StartCatchup())
	t.Cleanup(func() { _ = appCtrl.FinishCatchup() })
	appWAL := newWALProbe(t) // outside the node's directories

	dir := t.TempDir()
	ctrl := walfsync.NewController(walfsync.ModeAuto, dir)
	// The node latched at start (as resolveWALFsync does); the application
	// then leaves an unsynced WAL tail that only the Barrier of
	// FinishCatchup can fsync.
	_, err = ctrl.Latch()
	require.NoError(t, err)
	_, err = appWAL.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, appWAL.Sync())
	before := appWAL.syncs.Load()
	syncing, _ := newJoinReactor(t, genDoc, pv, &joinApp{join: join}, 0, ReactorWALFsync(ctrl))
	syncing.localAddr = pub.Address() // the only validator: switches at once
	synced := make(chan int64, 1)
	rec := &barrierRecorder{probe: appWAL, synced: synced}
	rec.BaseReactor = *p2p.NewBaseReactor("Recorder", rec)

	config = test.ResetTestRoot("blocksync_tipdefaults_test")
	t.Cleanup(func() { os.RemoveAll(config.RootDir) })
	syncing.switchToConsensusMs = 50
	switches := p2p.MakeConnectedSwitches(config.P2P, 1, func(_ int, s *p2p.Switch) *p2p.Switch {
		s.AddReactor("BLOCKSYNC", syncing)
		s.AddReactor("CONSENSUS", rec)
		return s
	}, p2p.Connect2Switches)
	t.Cleanup(func() { _ = switches[0].Stop() })
	select {
	case got := <-synced:
		require.Greater(t, got, before, "no Barrier before the switch")
	case <-time.After(60 * time.Second):
		t.Fatal("block sync did not switch to consensus")
	}
}

// barrierRecorder records the real fsyncs of probe at the switch.
type barrierRecorder struct {
	p2p.BaseReactor
	probe  *walProbe
	synced chan int64
}

func (r *barrierRecorder) SwitchToConsensus(sm.State, bool) { r.synced <- r.probe.syncs.Load() }
