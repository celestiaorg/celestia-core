package walfsync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"
)

func resetForced() { forced.Store(nil); forceAll.Store(false) }

// TestForceSyncFailsSafe checks that a directory without an absolute path
// forces every WAL file to fsync instead of being dropped.
func TestForceSyncFailsSafe(t *testing.T) {
	resetFlag(t)
	t.Cleanup(resetForced)
	begin()
	require.False(t, isForced("/somewhere/000001.log"))
	wd, err := os.Getwd()
	require.NoError(t, err)
	gone := t.TempDir()
	require.NoError(t, os.Chdir(gone))
	t.Cleanup(func() { _ = os.Chdir(wd) })
	require.NoError(t, os.Remove(gone)) // relative paths now have no absolute form
	ForceSync("data")
	require.True(t, isForced("/somewhere/000001.log"))
	require.True(t, isForced("relative/000001.log"))
}

// resetResolved clears the process-wide resolved mode for a test.
func resetResolved(t *testing.T) {
	resolved.Store("")
	t.Cleanup(func() { resolved.Store("") })
}

func TestResolve(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		validator bool
		want      string
	}{
		{"", false, ModeCatchup},
		{"", true, ModeAlways},
		{ModeAuto, false, ModeCatchup},
		{ModeAuto, true, ModeAlways},
		{ModeCatchup, true, ModeCatchup},
		{ModeCatchup, false, ModeCatchup},
		{ModeAlways, false, ModeAlways},
	} {
		require.Equal(t, tc.want, Resolve(tc.mode, tc.validator), "%q validator=%v", tc.mode, tc.validator)
	}
}

// TestControllerLatch checks that an auto Controller stops skipping, fsyncs
// the WAL and removes the marker when it latches, and never skips again.
func TestControllerLatch(t *testing.T) {
	resetFlag(t)
	resetResolved(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, MarkerFile)

	var nilCtrl *Controller
	require.False(t, nilCtrl.Undecided())
	latched, err := nilCtrl.Latch()
	require.NoError(t, err)
	require.False(t, latched)

	explicit := NewController(ModeCatchup, dir)
	require.False(t, explicit.Undecided())
	latched, err = explicit.Latch()
	require.NoError(t, err)
	require.False(t, latched, "an explicit catchup mode is kept")
	require.Empty(t, ResolvedMode())

	for _, mode := range []string{"", ModeAuto} {
		resetResolved(t)
		c := NewController(mode, dir)
		require.True(t, c.Undecided())
		require.NoError(t, c.StartCatchup())
		require.True(t, skipping())
		require.FileExists(t, marker)

		probe := newSyncCounter(t)
		latched, err = c.Latch()
		require.NoError(t, err)
		require.True(t, latched)
		require.False(t, skipping())
		require.NoFileExists(t, marker)
		require.Equal(t, 1, probe.syncsAfterSkip(), "Latch did not fsync the WAL")
		require.False(t, c.Undecided())
		require.Equal(t, ModeAlways, ResolvedMode())

		latched, err = c.Latch()
		require.NoError(t, err)
		require.False(t, latched)
		require.NoError(t, c.StartCatchup())
		require.False(t, skipping(), "a latched Controller skipped again")
		require.NoFileExists(t, marker)
		require.NoError(t, c.FinishCatchup())
	}
}

// TestLatchPowerLoss writes while catching up in auto mode, latches between
// "blocks", writes more and cuts power: nothing acknowledged is lost.
func TestLatchPowerLoss(t *testing.T) {
	const n = 300
	val := make([]byte, 4<<10)
	for _, at := range []int{0, 1, 50, 150, 299} {
		resetFlag(t)
		resetResolved(t)
		mem := vfs.NewStrictMem()
		gate := make(chan struct{})
		db := openTestDB(t, WrapFS(gateFS{mem, gate}), &walStats{})
		c := NewController(ModeAuto, t.TempDir())
		require.NoError(t, c.StartCatchup())
		for i := 0; i < n; i++ {
			if i == at {
				_, err := c.Latch()
				require.NoError(t, err)
			}
			require.NoError(t, db.Set(key(i), val, pebble.Sync))
		}
		db2, err := powerCut(t, mem, gate, db)
		require.NoError(t, err)
		m, err := survivors(db2, n)
		require.NoError(t, db2.Close())
		require.NoError(t, err)
		require.Equal(t, n, m, "latch at %d lost writes", at)
	}
}

// syncCounter is a dirty WAL file of a wrapped FS that counts real fsyncs.
type syncCounter struct{ fs *countingFS }

// newSyncCounter opens a WAL file and makes it dirty with a skipped sync.
func newSyncCounter(t *testing.T) *syncCounter {
	t.Helper()
	cfs := &countingFS{FS: vfs.NewMem()}
	f, err := WrapFS(cfs).Create("probe.log")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	_, err = f.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, f.Sync())
	require.Zero(t, cfs.syncs.Load(), "sync not skipped")
	return &syncCounter{cfs}
}

func (s *syncCounter) syncsAfterSkip() int { return int(s.fs.syncs.Load()) }

// TestLatchIgnoresAppCatchup checks that once the node's Controller latched,
// the node's WAL files fsync even while an application in the same process
// keeps the process-wide catch-up flag up, and that FinishCatchup still runs
// a Barrier.
func TestLatchIgnoresAppCatchup(t *testing.T) {
	resetFlag(t)
	resetResolved(t)
	t.Cleanup(resetForced)
	root := t.TempDir()
	coreDir, appDir := filepath.Join(root, "core"), filepath.Join(root, "app")
	cfs := &countingFS{FS: vfs.NewMem()}
	fs := WrapFS(cfs)
	require.NoError(t, fs.MkdirAll(coreDir, 0o755))
	require.NoError(t, fs.MkdirAll(appDir, 0o755))

	core := NewController(ModeAuto, coreDir)
	app := NewController(ModeCatchup, appDir)
	require.NoError(t, core.StartCatchup())
	require.NoError(t, app.StartCatchup())
	_, err := core.Latch()
	require.NoError(t, err)

	coreWAL, err := fs.Create(filepath.Join(coreDir, "000001.log"))
	require.NoError(t, err)
	defer coreWAL.Close()
	_, err = coreWAL.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, coreWAL.Sync())
	require.EqualValues(t, 1, cfs.syncs.Load(), "a latched node skipped a WAL fsync")

	appWAL, err := fs.Create(filepath.Join(appDir, "000001.log"))
	require.NoError(t, err)
	defer appWAL.Close()
	_, err = appWAL.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, appWAL.Sync())
	require.EqualValues(t, 1, cfs.syncs.Load(), "the application's catch-up was overridden")

	require.NoError(t, core.FinishCatchup())
	require.EqualValues(t, 2, cfs.syncs.Load(), "FinishCatchup of a latched Controller ran no Barrier")
	require.NoError(t, app.FinishCatchup())
}
