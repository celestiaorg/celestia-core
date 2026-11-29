package blocksync

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/walfsync"
	"github.com/cometbft/cometbft/p2p"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
)

const (
	crashChainLen = 12
	// failPointsPerBlock is the number of fail.Fail calls in applyBlock.
	failPointsPerBlock = 4
)

// TestWALFsyncCrashMatrix kills a block syncing node with db_wal_fsync =
// "auto" at each fail.Fail point of applyBlock, as a non-validator, as a
// validator, and as a validator that joins the set while syncing. On restart
// the crash marker must exist exactly when fsyncs were skipped, and the
// blockstore and state store must be consistent.
func TestWALFsyncCrashMatrix(t *testing.T) {
	if dir := os.Getenv("BLOCKSYNC_CRASH_DIR"); dir != "" {
		crashChild(t, dir, os.Getenv("BLOCKSYNC_CRASH_ROLE"))
		return
	}
	if testing.Short() {
		t.Skip("re-runs block sync in a child process for each fail point")
	}
	if b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id"); len(b) == 0 {
		t.Skip("no boot ID on this platform")
	}
	type crashCase struct {
		role   string
		height int64
		marker bool
	}
	var cases []crashCase
	for _, h := range []int64{2, 7} {
		cases = append(cases, crashCase{"none", h, true}, crashCase{"validator", h, false})
	}
	// The joiner is in the set after block joinHeight+1.
	cases = append(cases, crashCase{"joiner", 2, true}, crashCase{"joiner", joinHeight + 1, true},
		crashCase{"joiner", joinHeight + 2, false}, crashCase{"joiner", 7, false})

	for _, tc := range cases {
		for point := 0; point < failPointsPerBlock; point++ {
			t.Run(fmt.Sprintf("%s/height=%d/point=%d", tc.role, tc.height, point), func(t *testing.T) {
				dir := t.TempDir()
				// The peer applies crashChainLen blocks in the child first.
				idx := failPointsPerBlock*crashChainLen + failPointsPerBlock*int(tc.height-1) + point
				cmd := exec.Command(os.Args[0], "-test.run=^TestWALFsyncCrashMatrix$", "-test.count=1")
				cmd.Env = append(os.Environ(), "BLOCKSYNC_CRASH_DIR="+dir, "BLOCKSYNC_CRASH_ROLE="+tc.role,
					"FAIL_TEST_INDEX="+strconv.Itoa(idx))
				out, err := cmd.CombinedOutput()
				var exitErr *exec.ExitError
				require.True(t, errors.As(err, &exitErr), "child did not crash: %v", err)
				require.Equal(t, 1, exitErr.ExitCode(), "child output tail: %s", tail(out))
				require.Contains(t, string(out), "*** fail-test")

				dbDir := crashConfig(dir).DBDir()
				found, err := walfsync.CheckMarker([]string{dbDir}, false)
				require.NoError(t, err)
				require.Equal(t, tc.marker, found, "crash marker")

				blockDB, err := dbm.NewPebbleDB("blockstore", dbDir)
				require.NoError(t, err)
				defer blockDB.Close()
				stateDB, err := dbm.NewPebbleDB("state", dbDir)
				require.NoError(t, err)
				defer stateDB.Close()
				hb := store.NewBlockStore(blockDB).Height()
				state, err := sm.NewStore(stateDB, sm.StoreOptions{}).Load()
				require.NoError(t, err)
				hs := state.LastBlockHeight
				require.GreaterOrEqual(t, hb, tc.height-1)
				require.True(t, hb == hs || hb == hs+1, "blockstore %d, state %d", hb, hs)
			})
		}
	}
}

func crashConfig(dir string) *cfg.Config {
	c := cfg.TestConfig()
	c.SetRoot(dir)
	c.DBBackend = string(dbm.PebbleDBBackend)
	c.DBPath = "data"
	c.Storage.DBWALFsync = ""
	return c
}

// crashChild block syncs into pebble databases under dir until fail.Fail
// exits the process.
func crashChild(t *testing.T, dir, role string) {
	genDoc, pv, joiner, join := joinGenesis(t)
	joinerPub, err := joiner.GetPubKey()
	require.NoError(t, err)
	if role == "validator" {
		genDoc.Validators = append(genDoc.Validators, types.GenesisValidator{PubKey: joinerPub, Power: 1})
	}
	peer, _ := newJoinReactor(t, genDoc, pv, &joinApp{join: join}, crashChainLen)

	c := crashConfig(dir)
	blockDB, err := cfg.DefaultDBProvider(&cfg.DBContext{ID: "blockstore", Config: c})
	require.NoError(t, err)
	stateDB, err := cfg.DefaultDBProvider(&cfg.DBContext{ID: "state", Config: c})
	require.NoError(t, err)
	ctrl := walfsync.NewController(c.Storage.DBWALFsync, c.DBDir())
	syncing, _ := newJoinReactorWithDBs(t, genDoc, pv, &joinApp{join: join}, 0, blockDB, stateDB, ReactorWALFsync(ctrl))
	if role != "none" {
		syncing.localAddr = joinerPub.Address()
	}
	marker := filepath.Join(c.DBDir(), walfsync.MarkerFile)
	rec := &switchRecorder{marker: marker, probe: newWALProbe(t), ch: make(chan [2]bool, 1)}
	rec.BaseReactor = *p2p.NewBaseReactor("Recorder", rec)
	syncWithPeer(t, syncing, peer, rec)
	fmt.Println("block sync finished without crashing")
	os.Exit(3)
}

func tail(b []byte) string {
	s := string(b)
	if i := strings.LastIndex(s, "\n---"); i >= 0 {
		s = s[i:]
	}
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return s
}
