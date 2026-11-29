package walfsync

import (
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"
)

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
