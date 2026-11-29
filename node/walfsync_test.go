package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/internal/test"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/walfsync"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

// TestNodeWALFsyncMarker checks the start-up decision on a crash marker left
// while WAL fsyncs were skipped, and that a node that block synced to the tip
// and stopped leaves no marker.
func TestNodeWALFsyncMarker(t *testing.T) {
	bootID, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	for _, tc := range []struct {
		name    string
		marker  string // "" = none
		accept  bool
		refused bool
		bsDir   bool // separate blockstore_dir
	}{
		{name: "no marker"},
		{name: "same boot", marker: strings.TrimSpace(string(bootID))},
		{name: "same boot with blockstore_dir", marker: strings.TrimSpace(string(bootID)), bsDir: true},
		{name: "other boot", marker: "another-boot", refused: true},
		{name: "other boot accepted", marker: "another-boot", accept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.name, "same boot") && len(bootID) == 0 {
				t.Skip("no boot ID on this platform")
			}
			config := test.ResetTestRoot("node_walfsync_test")
			defer os.RemoveAll(config.RootDir)
			config.DBBackend = "pebbledb"
			if tc.bsDir {
				config.BlockstorePath = "blocks"
			}
			marker := filepath.Join(config.DBDir(), walfsync.MarkerFile)
			if tc.marker != "" {
				require.NoError(t, os.MkdirAll(config.DBDir(), 0o700))
				require.NoError(t, os.WriteFile(marker, []byte(tc.marker+"\n"), 0o600))
			}

			if tc.refused {
				_, err := DefaultNewNode(config, log.TestingLogger())
				require.ErrorIs(t, err, walfsync.ErrUnsyncedCrash)
				require.ErrorContains(t, err, walfsync.AcceptFlag)
				require.FileExists(t, marker)
				return
			}
			if tc.accept {
				require.NoError(t, AcceptUnsyncedDBCrash(config, log.TestingLogger()))
				require.NoFileExists(t, marker)
			}
			n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
				testFreeConfig(t, config)
				n, err := DefaultNewNode(config, log.TestingLogger())
				if err != nil {
					return nil, err
				}
				return n, n.Start()
			})
			require.NoError(t, n.Stop())
			n.Wait()
			require.NoFileExists(t, marker)
			if tc.bsDir {
				require.DirExists(t, filepath.Join(config.BlockstoreDir(), "blockstore.db"))
			}
		})
	}
}

// TestResolveWALFsync checks the start-up decision of db_wal_fsync.
func TestResolveWALFsync(t *testing.T) {
	local := types.NewMockPV()
	other := types.NewMockPV()
	for _, tc := range []struct {
		name      string
		mode      string
		inSet     bool
		laddr     string
		want      string
		undecided bool // the controller may still latch later
	}{
		{name: "auto, not in set", mode: "", want: walfsync.ModeCatchup, undecided: true},
		{name: "auto, in set", mode: walfsync.ModeAuto, inSet: true, want: walfsync.ModeAlways},
		{name: "auto, remote signer", mode: walfsync.ModeAuto, laddr: "tcp://127.0.0.1:0", want: walfsync.ModeAlways},
		{name: "catchup, in set", mode: walfsync.ModeCatchup, inSet: true, want: walfsync.ModeCatchup},
		{name: "always", mode: walfsync.ModeAlways, want: walfsync.ModeAlways},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetResolvedWALFsync(t)
			config := test.ResetTestRoot("node_walfsync_resolve_test")
			defer os.RemoveAll(config.RootDir)
			config.Storage.DBWALFsync = tc.mode
			config.PrivValidatorListenAddr = tc.laddr
			val := other
			if tc.inSet {
				val = local
			}
			state := stateWithValidator(t, val)

			c := walfsync.NewController(tc.mode, config.DBDir())
			require.NoError(t, resolveWALFsync(config, state, local, c, log.TestingLogger()))
			require.Equal(t, tc.want, walfsync.ResolvedMode())
			require.Equal(t, tc.undecided, c.Undecided())
			require.NoError(t, c.StartCatchup())
			defer func() { require.NoError(t, c.FinishCatchup()) }()
			marker := filepath.Join(config.DBDir(), walfsync.MarkerFile)
			if tc.want == walfsync.ModeAlways {
				require.NoFileExists(t, marker, "a validator skipped WAL fsyncs")
			} else {
				require.FileExists(t, marker)
			}
		})
	}
}

// TestResolveDBWALFsync checks the helper application parents call before
// they start a child, and that it follows the node once the node resolved.
func TestResolveDBWALFsync(t *testing.T) {
	config := test.ResetTestRoot("node_walfsync_resolve_db_test")
	defer os.RemoveAll(config.RootDir)
	config.DBBackend = "pebbledb"
	pv := privval.LoadFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
	genesis := DefaultGenesisDocProviderFunc(config)

	for _, tc := range []struct {
		name  string
		mode  string
		laddr string
		pv    types.PrivValidator
		want  string
	}{
		{name: "auto, genesis validator", pv: pv, want: walfsync.ModeAlways},
		{name: "auto, not a validator", pv: types.NewMockPV(), want: walfsync.ModeCatchup},
		{name: "auto, remote signer", laddr: "tcp://127.0.0.1:0", pv: types.NewMockPV(), want: walfsync.ModeAlways},
		{name: "catchup, genesis validator", mode: walfsync.ModeCatchup, pv: pv, want: walfsync.ModeCatchup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetResolvedWALFsync(t)
			config.Storage.DBWALFsync = tc.mode
			config.PrivValidatorListenAddr = tc.laddr
			got, err := ResolveDBWALFsync(config, tc.pv, genesis, cfg.DefaultDBProvider)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	resetResolvedWALFsync(t)
	config.Storage.DBWALFsync = ""
	config.PrivValidatorListenAddr = ""
	walfsync.SetResolvedMode(walfsync.ModeAlways)
	got, err := ResolveDBWALFsync(config, types.NewMockPV(), genesis, cfg.DefaultDBProvider)
	require.NoError(t, err)
	require.Equal(t, walfsync.ModeAlways, got, "did not follow the node's latch")
}

// TestNodeSpeedups checks parallel commit verification at start: a node that
// goes straight to consensus turns it off unless speedups = "always".
func TestNodeSpeedups(t *testing.T) {
	t.Cleanup(func() { types.SetParallelCommitVerify(true) })
	for _, tc := range []struct {
		speedups string
		key      bool
		want     bool
	}{
		{speedups: cfg.SpeedupsCatchup, key: true, want: false},
		{speedups: cfg.SpeedupsAlways, key: true, want: true},
		{speedups: cfg.SpeedupsAlways, key: false, want: false},
		{speedups: cfg.SpeedupsOff, key: true, want: false},
	} {
		t.Run(tc.speedups, func(t *testing.T) {
			resetResolvedWALFsync(t)
			types.SetParallelCommitVerify(true)
			config := test.ResetTestRoot("node_speedups_test")
			defer os.RemoveAll(config.RootDir)
			config.BlockSync.Speedups = tc.speedups
			config.ParallelCommitVerify = tc.key
			n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
				testFreeConfig(t, config)
				n, err := DefaultNewNode(config, log.TestingLogger())
				if err != nil {
					return nil, err
				}
				return n, n.Start()
			})
			require.Equal(t, tc.want, types.ParallelCommitVerifyEnabled())
			require.Equal(t, walfsync.ModeAlways, walfsync.ResolvedMode(), "the only validator resolved to catchup")
			require.NoError(t, n.Stop())
			n.Wait()
		})
	}
}

func resetResolvedWALFsync(t *testing.T) {
	t.Helper()
	walfsync.SetResolvedMode("")
	t.Cleanup(func() { walfsync.SetResolvedMode("") })
}

func stateWithValidator(t *testing.T, pv types.PrivValidator) sm.State {
	t.Helper()
	pub, err := pv.GetPubKey()
	require.NoError(t, err)
	state, err := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID:    "walfsync-test",
		Validators: []types.GenesisValidator{{Address: pub.Address(), PubKey: pub, Power: 10}},
	})
	require.NoError(t, err)
	return state
}

// TestResolveDBWALFsyncFailSafe checks that the helper never answers
// "catchup" when it cannot tell: an empty validator set (a genesis whose
// validators come from InitChain) or no private validator.
func TestResolveDBWALFsyncFailSafe(t *testing.T) {
	resetResolvedWALFsync(t)
	config := test.ResetTestRoot("node_walfsync_failsafe_test")
	defer os.RemoveAll(config.RootDir)
	config.DBBackend = "pebbledb"
	config.Storage.DBWALFsync = ""
	genDoc, err := DefaultGenesisDocProviderFunc(config)()
	require.NoError(t, err)
	genDoc.Validators = nil
	got, err := ResolveDBWALFsync(config, types.NewMockPV(), func() (*types.GenesisDoc, error) { return genDoc, nil }, cfg.DefaultDBProvider)
	require.NoError(t, err)
	require.Equal(t, walfsync.ModeAlways, got, "empty validator set")

	_, _, err = signsBlocks(config, stateWithValidator(t, types.NewMockPV()), nil)
	require.Error(t, err, "no private validator")
}

// TestCurrentDBWALFsync checks the re-check parents call before each child
// start: a key that joins the validator set after start latches to always.
func TestCurrentDBWALFsync(t *testing.T) {
	resetResolvedWALFsync(t)
	config := test.ResetTestRoot("node_walfsync_current_test")
	defer os.RemoveAll(config.RootDir)
	config.DBBackend = "pebbledb"
	config.Storage.DBWALFsync = walfsync.ModeAuto
	pv := types.NewMockPV() // not in the genesis validator set
	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)
	n, err := NewNode(config, pv, nodeKey, proxy.DefaultClientCreator(config.ProxyApp, config.ABCI, config.DBDir()),
		DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider, DefaultMetricsProvider(config.Instrumentation), log.TestingLogger())
	require.NoError(t, err)
	defer n.OnStop()
	require.Equal(t, walfsync.ModeCatchup, walfsync.ResolvedMode())

	got, err := n.CurrentDBWALFsync()
	require.NoError(t, err)
	require.Equal(t, walfsync.ModeCatchup, got)
	require.True(t, n.walFsync.Undecided())

	// The key joins the set while the node is not block syncing.
	state, err := n.stateStore.Load()
	require.NoError(t, err)
	pub, err := pv.GetPubKey()
	require.NoError(t, err)
	vals := state.Validators.Copy()
	require.NoError(t, vals.UpdateWithChangeSet([]*types.Validator{types.NewValidator(pub, 1)}))
	state.Validators = vals
	require.NoError(t, n.stateStore.Save(state))

	got, err = n.CurrentDBWALFsync()
	require.NoError(t, err)
	require.Equal(t, walfsync.ModeAlways, got)
	require.Equal(t, walfsync.ModeAlways, walfsync.ResolvedMode())
	require.False(t, n.walFsync.Undecided())
}
