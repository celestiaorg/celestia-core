package cat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/celestiaorg/go-square/v4/share"
	squaretx "github.com/celestiaorg/go-square/v4/tx"
	gokitmetrics "github.com/go-kit/kit/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	db "github.com/cometbft/cometbft-db"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/types"
)

// application extends the KV store application by overriding CheckTx to provide
// transaction priority based on the value in the key/value pair.
type application struct {
	*kvstore.Application
}

type testTx struct {
	tx       types.Tx
	priority int64
}

func newTx(i int, peerID uint16, msg []byte, priority int64) []byte {
	return []byte(fmt.Sprintf("sender-%03d-%d=%X=%d", i, peerID, msg, priority))
}

func newDefaultTx(msg string) types.Tx {
	return types.Tx(newTx(0, 0, []byte(msg), 1))
}

func (app *application) CheckTx(ctx context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	var (
		priority int64
		sender   string
	)

	// infer the priority from the raw transaction value (sender=key=value)
	parts := bytes.Split(req.Tx, []byte("="))
	if len(parts) == 3 {
		v, err := strconv.ParseInt(string(parts[2]), 10, 64)
		if err != nil {
			return &abci.ResponseCheckTx{
				Priority:  priority,
				Code:      100,
				GasWanted: 1,
			}, nil
		}

		priority = v
		sender = string(parts[0])
	} else {
		return &abci.ResponseCheckTx{
			Priority:  priority,
			Code:      101,
			GasWanted: 1,
			Log:       "invalid-tx-format",
		}, nil
	}

	var cosigners []abci.TxSigner
	if strings.HasPrefix(sender, testCosignedSenderPrefix) {
		cosigners = []abci.TxSigner{testTxCosigner}
	}

	var executionGroup uint32
	if strings.HasPrefix(sender, testExecutionGroupSenderPrefix) {
		executionGroup = testTxExecutionGroup
	}

	return &abci.ResponseCheckTx{
		Priority:       priority,
		Address:        []byte(sender),
		Code:           abci.CodeTypeOK,
		GasWanted:      1,
		Usage:          testTxUsage,
		Cosigners:      cosigners,
		ExecutionGroup: executionGroup,
	}, nil
}

// testExecutionGroupSenderPrefix marks a sender whose txs the test application
// reports in testTxExecutionGroup.
const testExecutionGroupSenderPrefix = "grouped"

const testTxExecutionGroup uint32 = 2

// testTxUsage is the usage the test application reports for every valid tx.
var testTxUsage = abci.TxUsage{SdkGas: 1, SdkMessages: 1}

// testCosignedSenderPrefix marks a sender whose txs the test application
// reports as cosigned by testTxCosigner.
const testCosignedSenderPrefix = "cosigned"

var testTxCosigner = abci.TxSigner{Address: []byte("cosigner"), Sequence: 7}

func setup(t testing.TB, cacheSize int, options ...TxPoolOption) *TxPool {
	t.Helper()

	app := &application{kvstore.NewApplication(db.NewMemDB())}
	cc := proxy.NewLocalClientCreator(app)

	cfg := config.TestMempoolConfig()
	cfg.CacheSize = cacheSize

	appConnMem, err := cc.NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, appConnMem.Start())

	t.Cleanup(func() {
		os.RemoveAll(cfg.RootDir)
		require.NoError(t, appConnMem.Stop())
	})

	return NewTxPool(log.TestingLogger().With("test", t.Name()), cfg, appConnMem, 1, options...)
}

// mustCheckTx invokes txmp.CheckTx for the given transaction and waits until
// its callback has finished executing. It fails t if CheckTx fails.
func mustCheckTx(t *testing.T, txmp *TxPool, spec string) {
	require.NoError(t, txmp.CheckTx([]byte(spec), nil, mempool.TxInfo{}))
}

func checkTxs(t *testing.T, txmp *TxPool, numTxs int, peerID uint16) []testTx {
	txs := make([]testTx, numTxs)
	txInfo := mempool.TxInfo{SenderID: peerID}

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	current := txmp.Size()
	for i := 0; i < numTxs; i++ {
		prefix := make([]byte, 20)
		_, err := rng.Read(prefix)
		require.NoError(t, err)

		priority := int64(rng.Intn(9999-1000) + 1000)

		txs[i] = testTx{
			tx:       newTx(i, peerID, prefix, priority),
			priority: priority,
		}
		require.NoError(t, txmp.CheckTx(txs[i].tx, nil, txInfo))
		// assert that none of them get silently evicted
		require.Equal(t, current+i+1, txmp.Size())
	}

	return txs
}

func TestTxPool_TxsAvailable(t *testing.T) {
	txmp := setup(t, 0)
	txmp.EnableTxsAvailable()

	ensureNoTxFire := func() {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-txmp.TxsAvailable():
			require.Fail(t, "unexpected transactions event")
		case <-timer.C:
		}
	}

	ensureTxFire := func() {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-txmp.TxsAvailable():
		case <-timer.C:
			require.Fail(t, "expected transactions event")
		}
	}

	// ensure no event as we have not executed any transactions yet
	ensureNoTxFire()

	// Execute CheckTx for some transactions and ensure TxsAvailable only fires
	// once.
	txs := checkTxs(t, txmp, 100, 0)
	ensureTxFire()
	ensureNoTxFire()

	rawTxs := make([]*types.CachedTx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx.ToCachedTx()
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	require.Equal(t, 100, txmp.Size())

	// commit half the transactions and ensure we fire an event
	txmp.Lock()
	require.NoError(t, txmp.Update(1, rawTxs[:50], responses, nil, nil))
	txmp.Unlock()
	ensureTxFire()
	ensureNoTxFire()

	// Execute CheckTx for more transactions and ensure we do not fire another
	// event as we're still on the same height (1).
	_ = checkTxs(t, txmp, 100, 0)
	ensureNoTxFire()
}

func TestTxPool_Size(t *testing.T) {
	txmp := setup(t, 0)
	txs := checkTxs(t, txmp, 100, 0)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())

	rawTxs := make([]*types.CachedTx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx.ToCachedTx()
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(1, rawTxs[:50], responses, nil, nil))
	txmp.Unlock()

	require.Equal(t, len(rawTxs)/2, txmp.Size())
	require.Equal(t, int64(2900), txmp.SizeBytes())
}

// TestTxPool_Recheck tests that recheckTransactions works correctly without deadlocking.
// This test verifies the fix for the issue where the store's read lock was held during
// iteration while callbacks needed a write lock to remove invalid transactions.
func TestTxPool_Recheck(t *testing.T) {
	// Create mempool with recheck enabled
	app := &application{kvstore.NewApplication(db.NewMemDB())}
	cc := proxy.NewLocalClientCreator(app)

	cfg := config.TestMempoolConfig()
	cfg.Recheck = true // Enable recheck to trigger the code path we're testing
	cfg.CacheSize = 10000

	appConnMem, err := cc.NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, appConnMem.Start())
	defer func() { _ = appConnMem.Stop() }()

	txmp := NewTxPool(
		log.TestingLogger().With("test", t.Name()),
		cfg,
		appConnMem,
		0,
	)

	// Add several transactions to the mempool
	txs := checkTxs(t, txmp, 10, 0)
	require.Equal(t, 10, txmp.Size())

	// Create raw transactions for commit
	rawTxs := make([]*types.CachedTx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = &types.CachedTx{Tx: tx.tx}
	}

	// Commit some transactions, leaving others in the mempool
	// This should trigger recheck on the remaining transactions
	responses := make([]*abci.ExecTxResult, 5)
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	err = txmp.Update(1, rawTxs[:5], responses, nil, nil)
	txmp.Unlock()
	require.NoError(t, err)

	// Should have 5 transactions remaining after committing 5
	require.Equal(t, 5, txmp.Size())

	// Verify that we can still use the mempool normally after recheck
	newTxs := checkTxs(t, txmp, 3, 0)
	require.Equal(t, 8, txmp.Size()) // 5 remaining + 3 new = 8
	require.Len(t, newTxs, 3)
}

// histogramRecorder records every observed value.
type histogramRecorder struct{ v []float64 }

func (h *histogramRecorder) With(...string) gokitmetrics.Histogram { return h }
func (h *histogramRecorder) Observe(v float64)                     { h.v = append(h.v, v) }

func TestTxPool_RecheckMetrics(t *testing.T) {
	metrics := mempool.NopMetrics()
	recheckDuration := &histogramRecorder{}
	metrics.RecheckDurationSeconds = recheckDuration
	txmp := setup(t, 0, WithMetrics(metrics))
	txmp.config.Recheck = true

	txs := checkTxs(t, txmp, 10, 0)
	committed := []*types.CachedTx{{Tx: txs[0].tx}, {Tx: txs[1].tx}}
	responses := []*abci.ExecTxResult{{Code: abci.CodeTypeOK}, {Code: abci.CodeTypeOK}}

	txmp.Lock()
	require.NoError(t, txmp.Update(1, committed, responses, nil, nil))
	txmp.Unlock()

	require.Equal(t, 8, txmp.Size())
	require.Len(t, recheckDuration.v, 1)
}

// TestTxPool_RecheckConcurrency tests that recheck works correctly under
// concurrent conditions and doesn't cause deadlocks.
func TestTxPool_RecheckConcurrency(t *testing.T) {
	txmp := setup(t, 0)
	txmp.config.Recheck = true

	// Add initial transactions
	checkTxs(t, txmp, 50, 0)
	require.Equal(t, 50, txmp.Size())

	var wg sync.WaitGroup

	// Worker 1: Commit transactions to trigger recheck
	wg.Add(1)
	go func() {
		defer wg.Done()
		height := int64(1)
		for i := 0; i < 5; i++ {
			time.Sleep(10 * time.Millisecond)
			reapedTxs := txmp.ReapMaxTxs(5)
			if len(reapedTxs) > 0 {
				responses := make([]*abci.ExecTxResult, len(reapedTxs))
				for j := range responses {
					responses[j] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
				}
				txmp.Lock()
				err := txmp.Update(height, reapedTxs, responses, nil, nil)
				txmp.Unlock()
				require.NoError(t, err)
				height++
			}
		}
	}()

	// Worker 2: Add new transactions
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			time.Sleep(5 * time.Millisecond)
			tx := newDefaultTx(fmt.Sprintf("concurrent-tx-%d", i))
			_ = txmp.CheckTx(tx, nil, mempool.TxInfo{}) // Ignore errors for concurrency testing
		}
	}()

	wg.Wait()

	// Verify mempool is still functional
	require.NoError(t, txmp.CheckTx(newDefaultTx("final-test"), nil, mempool.TxInfo{}))
}

func TestTxPool_Eviction(t *testing.T) {
	txmp := setup(t, 1000)
	txmp.config.Size = 5
	txmp.config.MaxTxsBytes = 60
	txExists := func(spec string) bool {
		return txmp.Has(types.Tx(spec).Key())
	}

	// A transaction bigger than the mempool should be rejected even when there
	// are slots available.
	err := txmp.CheckTx(types.Tx("big=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef=1"), nil, mempool.TxInfo{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mempool is full")
	require.Equal(t, 0, txmp.Size())

	// Nearly-fill the mempool with a low-priority transaction, to show that it
	// is evicted even when slots are available for a higher-priority tx.
	const bigTx = "big=0123456789abcdef0123456789abcdef0123456789abcdef01234=2"
	mustCheckTx(t, txmp, bigTx)
	require.Equal(t, 1, txmp.Size()) // bigTx is the only element
	require.True(t, txExists(bigTx))
	require.Equal(t, int64(len(bigTx)), txmp.SizeBytes())

	// The next transaction should evict bigTx, because it is higher priority
	// but does not fit on size.
	mustCheckTx(t, txmp, "key1=0000=25")
	require.True(t, txExists("key1=0000=25"))
	require.False(t, txExists(bigTx))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx(bigTx).Key()))
	require.Equal(t, int64(len("key1=0000=25")), txmp.SizeBytes())

	// Now fill up the rest of the slots with other transactions.
	mustCheckTx(t, txmp, "key2=0001=5")
	mustCheckTx(t, txmp, "key3=0002=10")
	mustCheckTx(t, txmp, "key4=0003=3")
	mustCheckTx(t, txmp, "key5=0004=3")

	// A new transaction with low priority should be discarded.
	err = txmp.CheckTx(types.Tx("key6=0005=1"), nil, mempool.TxInfo{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mempool is full")
	require.False(t, txExists("key6=0005=1"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key6=0005=1").Key()))

	// A new transaction with higher priority should evict key5, which is the
	// newest of the two transactions with lowest priority.
	mustCheckTx(t, txmp, "key7=0006=7")
	require.True(t, txExists("key7=0006=7"))  // new transaction added
	require.False(t, txExists("key5=0004=3")) // newest low-priority tx evicted
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key5=0004=3").Key()))
	require.True(t, txExists("key4=0003=3")) // older low-priority tx retained

	// Another new transaction evicts the other low-priority element.
	mustCheckTx(t, txmp, "key8=0007=20")
	require.True(t, txExists("key8=0007=20"))
	require.False(t, txExists("key4=0003=3"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key4=0003=3").Key()))

	// Now the lowest-priority tx is 5, so that should be the next to go.
	mustCheckTx(t, txmp, "key9=0008=9")
	require.True(t, txExists("key9=0008=9"))
	require.False(t, txExists("key2=0001=5"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key2=0001=5").Key()))

	// Add a transaction that requires eviction of multiple lower-priority
	// entries, in order to fit the size of the element.
	mustCheckTx(t, txmp, "key10=0123456789abcdef=11") // evict 10, 9, 7; keep 25, 20, 11
	require.True(t, txExists("key1=0000=25"))
	require.True(t, txExists("key8=0007=20"))
	require.True(t, txExists("key10=0123456789abcdef=11"))
	require.False(t, txExists("key3=0002=10"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key3=0002=10").Key()))
	require.False(t, txExists("key9=0008=9"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key9=0008=9").Key()))
	require.False(t, txExists("key7=0006=7"))
	require.True(t, txmp.WasRecentlyEvicted(types.Tx("key7=0006=7").Key()))

	// Free up some space so we can add back previously evicted txs
	err = txmp.Update(1, types.CachedTxFromTxs(types.Txs{types.Tx("key10=0123456789abcdef=11")}), []*abci.ExecTxResult{{Code: abci.CodeTypeOK}}, nil, nil)
	require.NoError(t, err)
	require.False(t, txExists("key10=0123456789abcdef=11"))
	mustCheckTx(t, txmp, "key3=0002=10")
	require.True(t, txExists("key3=0002=10"))

	// remove a high priority tx and check if there is
	// space for the previously evicted tx
	require.NoError(t, txmp.RemoveTxByKey(types.Tx("key8=0007=20").Key()))
	require.False(t, txExists("key8=0007=20"))
	require.False(t, txmp.WasRecentlyEvicted(types.Tx("key8=0007=20").Key()))
}

// TestTxPool_CountLimit checks that the pool never holds more than
// config.Size txs when the byte limit still has room.
func TestTxPool_CountLimit(t *testing.T) {
	t.Run("equal priority", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 2
		txmp.config.MaxTxsBytes = 1 << 20
		for i := 0; i < 50; i++ {
			_ = txmp.CheckTx([]byte(fmt.Sprintf("s%03d=k=10", i)), nil, mempool.TxInfo{})
		}
		require.Equal(t, txmp.config.Size, txmp.Size())
	})

	t.Run("increasing priority evicts by count", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 2
		txmp.config.MaxTxsBytes = 1 << 20
		for i := 0; i < 50; i++ {
			mustCheckTx(t, txmp, fmt.Sprintf("s%03d=k=%d", i, 10+i))
			require.LessOrEqual(t, txmp.Size(), txmp.config.Size)
		}
		require.Equal(t, txmp.config.Size, txmp.Size())
		// the two highest-priority txs are kept
		require.True(t, txmp.Has(types.Tx("s049=k=59").Key()))
		require.True(t, txmp.Has(types.Tx("s048=k=58").Key()))
		require.True(t, txmp.WasRecentlyEvicted(types.Tx("s000=k=10").Key()))
	})

	t.Run("count-full pool with byte headroom admits larger higher-priority tx", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 2
		txmp.config.MaxTxsBytes = 1 << 20
		mustCheckTx(t, txmp, "s000=k=10")
		mustCheckTx(t, txmp, "s001=k=11")
		big := fmt.Sprintf("s002=%s=100", strings.Repeat("v", 200))
		mustCheckTx(t, txmp, big)
		require.Equal(t, txmp.config.Size, txmp.Size())
		require.True(t, txmp.Has(types.Tx(big).Key()))
		require.True(t, txmp.WasRecentlyEvicted(types.Tx("s000=k=10").Key()))
	})
}

// TestTxPool_EvictionSkipsIncomingSigner checks that a full pool never makes
// room for a new tx by evicting txs from the new tx's own signer.
func TestTxPool_EvictionSkipsIncomingSigner(t *testing.T) {
	t.Run("count-full rejects instead of evicting own txs", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 2
		txmp.config.MaxTxsBytes = 1 << 20
		mustCheckTx(t, txmp, "A=0=1")
		mustCheckTx(t, txmp, "A=1=1")
		require.Error(t, txmp.CheckTx([]byte("A=2=100"), nil, mempool.TxInfo{}))
		require.Equal(t, 2, txmp.Size())
		require.True(t, txmp.Has(types.Tx("A=0=1").Key()))
		require.True(t, txmp.Has(types.Tx("A=1=1").Key()))
		require.False(t, txmp.Has(types.Tx("A=2=100").Key()))
	})

	t.Run("byte-full rejects instead of evicting own txs", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 100
		mustCheckTx(t, txmp, "A=0=1")
		mustCheckTx(t, txmp, "A=1=1")
		txmp.config.MaxTxsBytes = txmp.SizeBytes()
		require.Error(t, txmp.CheckTx([]byte("A=2=100"), nil, mempool.TxInfo{}))
		require.Equal(t, 2, txmp.Size())
		require.True(t, txmp.Has(types.Tx("A=0=1").Key()))
		require.True(t, txmp.Has(types.Tx("A=1=1").Key()))
		require.False(t, txmp.Has(types.Tx("A=2=100").Key()))
	})

	t.Run("other signers are still evicted", func(t *testing.T) {
		txmp := setup(t, 1000)
		txmp.config.Size = 2
		txmp.config.MaxTxsBytes = 1 << 20
		mustCheckTx(t, txmp, "A=0=1")
		mustCheckTx(t, txmp, "B=0=2")
		mustCheckTx(t, txmp, "A=1=100")
		require.Equal(t, 2, txmp.Size())
		require.True(t, txmp.Has(types.Tx("A=0=1").Key()))
		require.True(t, txmp.Has(types.Tx("A=1=100").Key()))
		require.True(t, txmp.WasRecentlyEvicted(types.Tx("B=0=2").Key()))
	})
}

func TestTxPool_Flush(t *testing.T) {
	txmp := setup(t, 0)
	txs := checkTxs(t, txmp, 100, 0)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())

	rawTxs := make([]*types.CachedTx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx.ToCachedTx()
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(1, rawTxs[:50], responses, nil, nil))
	txmp.Unlock()

	txmp.Flush()
	require.Zero(t, txmp.Size())
	require.Equal(t, int64(0), txmp.SizeBytes())
}

// TestTxPool_FlushWaitsForLock checks that Flush does not empty the pool while
// another caller (e.g. BlockExecutor.Commit running Update) holds the lock.
// Otherwise Update can see a non-empty pool and then panic in
// recheckTransactions after Flush has emptied it.
func TestTxPool_FlushWaitsForLock(t *testing.T) {
	txmp := setup(t, 0)
	checkTxs(t, txmp, 10, 0)
	require.Equal(t, 10, txmp.Size())

	txmp.Lock()
	done := make(chan struct{})
	go func() {
		txmp.Flush()
		close(done)
	}()

	select {
	case <-done:
		txmp.Unlock()
		t.Fatal("Flush emptied the pool while the pool lock was held")
	case <-time.After(200 * time.Millisecond):
	}
	require.Equal(t, 10, txmp.Size())

	txmp.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush did not finish after the pool lock was released")
	}
	require.Zero(t, txmp.Size())
}

func TestTxPool_ReapMaxBytesMaxGas(t *testing.T) {
	txmp := setup(t, 0)
	tTxs := checkTxs(t, txmp, 100, 0) // all txs request 1 gas unit
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())

	txMap := make(map[types.TxKey]testTx)
	priorities := make([]int64, len(tTxs))
	for i, tTx := range tTxs {
		txMap[tTx.tx.Key()] = tTx
		priorities[i] = tTx.priority
	}

	sort.Slice(priorities, func(i, j int) bool {
		// sort by priority, i.e. decreasing order
		return priorities[i] > priorities[j]
	})

	ensurePrioritized := func(reapedTxs types.Txs) {
		reapedPriorities := make([]int64, len(reapedTxs))
		for i, rTx := range reapedTxs {
			reapedPriorities[i] = txMap[rTx.Key()].priority
		}

		require.Equal(t, priorities[:len(reapedPriorities)], reapedPriorities)
	}

	// reap by gas capacity only
	reapedTxs := txmp.ReapMaxBytesMaxGas(-1, 50)
	ensurePrioritized(types.TxsFromCachedTxs(reapedTxs))
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	require.Len(t, reapedTxs, 50)

	// reap by transaction bytes only
	reapedTxs = txmp.ReapMaxBytesMaxGas(1200, -1)
	ensurePrioritized(types.TxsFromCachedTxs(reapedTxs))
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	// each tx is 57 bytes, 20 * 57 = 1140 + overhead for proto encoding
	require.Equal(t, len(reapedTxs), 20)

	// Reap by both transaction bytes and gas, where the size yields 31 reaped
	// transactions and the gas limit reaps 25 transactions.
	reapedTxs = txmp.ReapMaxBytesMaxGas(2000, 25)
	ensurePrioritized(types.TxsFromCachedTxs(reapedTxs))
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	require.Len(t, reapedTxs, 25)
}

// Regression for #3494: a multi-tx signer set crossing the byte budget must not
// pull in the rest of the pool.
func TestTxPool_ReapMaxBytesMaxGasMultiTxSetAtBoundary(t *testing.T) {
	txmp := setup(t, 0)
	var top []types.Tx
	for i := 0; i < 3; i++ {
		tx := types.Tx(fmt.Sprintf("s000=%02d=%03d", i, 999))
		top = append(top, tx)
		require.NoError(t, txmp.CheckTx(tx, nil, mempool.TxInfo{}))
	}
	for i := 1; i <= 50; i++ {
		require.NoError(t, txmp.CheckTx(types.Tx(fmt.Sprintf("s%03d=00=%03d", i, i)), nil, mempool.TxInfo{}))
	}

	reaped := types.TxsFromCachedTxs(txmp.ReapMaxBytesMaxGas(int64(2*len(top[0])), -1))
	require.Equal(t, types.Txs(top[:2]), reaped)
}

func TestTxPool_ReapMaxBytesMaxGasProperties(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	budget := func(total int64) int64 {
		if rng.Intn(4) == 0 {
			return -1
		}
		return rng.Int63n(total + 2)
	}

	for iter := 0; iter < 500; iter++ {
		txmp := &TxPool{store: newStore()}
		var totalBytes, totalGas int64
		numSets := 1 + rng.Intn(30)
		for s := 0; s < numSets; s++ {
			sender := []byte(fmt.Sprintf("signer-%d", s))
			if rng.Intn(3) == 0 {
				sender = nil // each unsigned tx is its own set
			}
			n := 1 + rng.Intn(5)
			for k, seq := range rng.Perm(n) {
				if rng.Intn(4) == 0 {
					seq = rng.Intn(n) // duplicate sequences are ordered by arrival
				}
				tx := types.Tx(fmt.Sprintf("%d-%d-%s", s, k, bytes.Repeat([]byte{'x'}, rng.Intn(50))))
				wtx := newWrappedTx(tx.ToCachedTx(), 1, rng.Int63n(10), rng.Int63n(100), sender, uint64(seq), false)
				require.True(t, txmp.store.set(wtx))
				totalBytes += wtx.size()
				totalGas += wtx.gasWanted
			}
		}
		maxBytes, maxGas := budget(totalBytes), budget(totalGas)
		reaped := txmp.ReapMaxBytesMaxGas(maxBytes, maxGas)

		var reapedBytes, reapedGas int64
		var sets []*txSet
		txmp.store.processOrderedTxSets(func(txSets []*txSet) { sets = append(sets, txSets...) })
		for _, tx := range reaped {
			wtx := txmp.store.get(tx.Key())
			reapedBytes += wtx.size()
			reapedGas += wtx.gasWanted
		}
		if maxBytes >= 0 {
			require.LessOrEqual(t, reapedBytes, maxBytes)
		}
		if maxGas >= 0 {
			require.LessOrEqual(t, reapedGas, maxGas)
		}

		// Reaped txs are, in priority order, a sequence-ordered prefix of each set, and a
		// set is cut short only where its next tx no longer fits.
		i := 0
		for _, set := range sets {
			m := 0
			for m < len(set.txs) && i < len(reaped) && reaped[i].Key() == set.txs[m].key() {
				m++
				i++
			}
			if m < len(set.txs) {
				next := set.txs[m]
				require.True(t, maxBytes >= 0 && reapedBytes+next.size() > maxBytes ||
					maxGas >= 0 && reapedGas+next.gasWanted > maxGas)
			}
		}
		require.Equal(t, len(reaped), i, "reaped txs out of priority or sequence order")
	}
}

func TestTxMempoolTxLargerThanMaxBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	txmp := setup(t, 0)
	bigPrefix := make([]byte, 100)
	_, err := rng.Read(bigPrefix)
	require.NoError(t, err)
	// large high priority tx
	bigTx := []byte(fmt.Sprintf("sender-1-1=%X=2", bigPrefix))
	smallPrefix := make([]byte, 20)
	_, err = rng.Read(smallPrefix)
	require.NoError(t, err)
	// smaller low priority tx with different sender
	smallTx := []byte(fmt.Sprintf("sender-2-1=%X=1", smallPrefix))
	require.NoError(t, txmp.CheckTx(bigTx, nil, mempool.TxInfo{SenderID: 1}))
	require.NoError(t, txmp.CheckTx(smallTx, nil, mempool.TxInfo{SenderID: 1}))

	// reap by max bytes less than the large tx
	cachedReapedTxs := txmp.ReapMaxBytesMaxGas(100, -1)
	reapedTxs := types.TxsFromCachedTxs(cachedReapedTxs)
	require.Len(t, reapedTxs, 1)
	require.Equal(t, types.Tx(smallTx), reapedTxs[0])
}

func TestTxPool_ReapMaxTxs(t *testing.T) {
	txmp := setup(t, 0)
	txs := checkTxs(t, txmp, 100, 0)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())

	txMap := make(map[types.TxKey]int64)
	for _, tx := range txs {
		txMap[tx.tx.Key()] = tx.priority
	}

	ensurePrioritized := func(reapedTxs []*types.CachedTx) {
		for i := 0; i < len(reapedTxs)-1; i++ {
			currPriority := txMap[reapedTxs[i].Key()]
			nextPriority := txMap[reapedTxs[i+1].Key()]
			require.GreaterOrEqual(t, currPriority, nextPriority)
		}
	}

	// reap all transactions
	reapedTxs := txmp.ReapMaxTxs(-1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	require.Len(t, reapedTxs, len(txs))

	// reap a single transaction
	reapedTxs = txmp.ReapMaxTxs(1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	require.Len(t, reapedTxs, 1)

	// reap half of the transactions
	reapedTxs = txmp.ReapMaxTxs(len(txs) / 2)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5800), txmp.SizeBytes())
	require.Len(t, reapedTxs, len(txs)/2)
}

func TestTxPool_CheckTxExceedsMaxSize(t *testing.T) {
	txmp := setup(t, 0)

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	tx := make([]byte, txmp.config.MaxTxBytes+1)
	_, err := rng.Read(tx)
	require.NoError(t, err)

	err = txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: 0})
	require.Equal(t, mempool.ErrTxTooLarge{Max: txmp.config.MaxTxBytes, Actual: len(tx)}, err)

	tx = make([]byte, txmp.config.MaxTxBytes-1)
	_, err = rng.Read(tx)
	require.NoError(t, err)

	err = txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: 0})
	require.NotEqual(t, mempool.ErrTxTooLarge{Max: txmp.config.MaxTxBytes, Actual: len(tx)}, err)
}

func TestTxPool_CheckTxSamePeer(t *testing.T) {
	txmp := setup(t, 100)
	peerID := uint16(1)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	prefix := make([]byte, 20)
	_, err := rng.Read(prefix)
	require.NoError(t, err)

	tx := []byte(fmt.Sprintf("sender-0=%X=%d", prefix, 50))

	require.NoError(t, txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: peerID}))
	require.Error(t, txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: peerID}))
}

// TestTxPool_ConcurrentTxs adds a bunch of txs to the txPool (via checkTx) and
// then reaps transactions from the mempool. At the end it asserts that the
// mempool is empty.
func TestTxPool_ConcurrentTxs(t *testing.T) {
	cacheSize := 10
	txPool := setup(t, cacheSize)
	checkTxDone := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		for i := 0; i < 10; i++ {
			numTxs := 10
			peerID := uint16(0)
			_ = checkTxs(t, txPool, numTxs, peerID)
		}

		wg.Done()
		close(checkTxDone)
	}()

	wg.Add(1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		defer wg.Done()

		height := int64(1)
		for range ticker.C {
			reapedTxs := txPool.ReapMaxTxs(50)
			if len(reapedTxs) > 0 {
				responses := generateResponses(len(reapedTxs))
				err := txPool.Update(height, reapedTxs, responses, nil, nil)
				require.NoError(t, err)
				height++
			} else {
				select {
				case <-checkTxDone:
					// only return once we know we finished the CheckTx loop
					return
				default:
				}
			}
		}
	}()

	wg.Wait()
	assert.Zero(t, txPool.Size())
	assert.Zero(t, txPool.SizeBytes())
}

func generateResponses(numResponses int) (responses []*abci.ExecTxResult) {
	for i := 0; i < numResponses; i++ {
		var response *abci.ExecTxResult
		if i%2 == 0 {
			response = &abci.ExecTxResult{Code: abci.CodeTypeOK}
		} else {
			response = &abci.ExecTxResult{Code: 100}
		}
		responses = append(responses, response)
	}
	return responses
}

func TestTxPool_ExpiredTxs_Timestamp(t *testing.T) {
	txmp := setup(t, 5000)
	txmp.config.TTLDuration = 100 * time.Millisecond

	added1 := checkTxs(t, txmp, 10, 0)
	require.Equal(t, len(added1), txmp.Size())

	// Wait a while, then add a second batch of transactions. The second batch
	// should still be present after the first batch TTLs out, because each
	// transaction expires relative to its own arrival time.
	//
	// The margin between the two batches expiring (the sleep below) must be
	// large enough to absorb scheduling jitter on a loaded CI runner. If it is
	// too small, the require.Eventually loop confirming the first batch expired
	// can run long enough that the second batch expires too, failing the final
	// check. We therefore use generous, well-separated durations rather than
	// sub-millisecond timings.
	time.Sleep(50 * time.Millisecond)
	added2 := checkTxs(t, txmp, 10, 1)

	// use require.Eventually to wait for the TTL to expire
	require.Eventually(t, func() bool {
		// Trigger an update so that pruning will occur.
		txmp.Lock()
		defer txmp.Unlock()
		require.NoError(t, txmp.Update(txmp.height.Load()+1, nil, nil, nil, nil))

		// All the transactions in the original set should have been purged.
		for _, tx := range added1 {
			// Check that it was added to the evictedTxCache
			evicted := txmp.WasRecentlyEvicted(tx.tx.Key())
			if !evicted {
				return false
			}

			if txmp.store.has(tx.tx.Key()) {
				t.Errorf("Transaction %X should have been purged for TTL", tx.tx.Key())
				return false
			}
			if txmp.rejectedTxCache.HasKey(tx.tx.Key()) {
				t.Errorf("Transaction %X should have been removed from the cache", tx.tx.Key())
				return false
			}
		}
		return true
	}, 2*time.Second, 1*time.Millisecond)

	// All the transactions added later should still be around.
	for _, tx := range added2 {
		if !txmp.store.has(tx.tx.Key()) {
			t.Errorf("Transaction %X should still be in the mempool, but is not", tx.tx.Key())
		}
	}
}

func TestTxPool_ExpiredTxs_NumBlocks(t *testing.T) {
	txmp := setup(t, 500)
	txmp.height.Store(100)
	txmp.config.TTLNumBlocks = 10

	tTxs := checkTxs(t, txmp, 100, 0)
	require.Equal(t, len(tTxs), txmp.Size())

	// reap 5 txs at the next height -- no txs should expire
	reapedTxs := txmp.ReapMaxTxs(5)
	responses := make([]*abci.ExecTxResult, len(reapedTxs))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(txmp.height.Load()+1, reapedTxs, responses, nil, nil))
	txmp.Unlock()

	require.Equal(t, 95, txmp.Size())

	// check more txs at height 101
	_ = checkTxs(t, txmp, 50, 1)
	require.Equal(t, 145, txmp.Size())

	// Reap 5 txs at a height that would expire all the transactions from before
	// the previous Update (height 100).
	//
	// NOTE: When we reap txs below, we do not know if we're picking txs from the
	// initial CheckTx calls or from the second round of CheckTx calls. Thus, we
	// cannot guarantee that all 95 txs are remaining that should be expired and
	// removed. However, we do know that that at most 95 txs can be expired and
	// removed.
	reapedTxs = txmp.ReapMaxTxs(5)
	responses = make([]*abci.ExecTxResult, len(reapedTxs))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(txmp.height.Load()+10, reapedTxs, responses, nil, nil))
	txmp.Unlock()

	require.GreaterOrEqual(t, txmp.Size(), 45)
}

// Height must not wait on txmp.mtx, which Update and recheck hold for long.
func TestTxPool_HeightWithoutLock(t *testing.T) {
	txmp := setup(t, 0)
	txmp.Lock()
	got := make(chan int64, 1)
	go func() { got <- txmp.Height() }()
	select {
	case h := <-got:
		require.Equal(t, int64(1), h)
	case <-time.After(2 * time.Second):
		t.Fatal("Height blocked on the pool mutex")
	}
	require.NoError(t, txmp.Update(5, nil, nil, nil, nil))
	txmp.Unlock()
	require.Equal(t, int64(5), txmp.Height())
}

func TestTxPool_CheckTxPostCheckError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "error",
			err:  errors.New("test error"),
		},
		{
			name: "no error",
			err:  nil,
		},
	}
	for _, tc := range cases {
		testCase := tc
		t.Run(testCase.name, func(t *testing.T) {
			postCheckFn := func(_ *types.CachedTx, _ *abci.ResponseCheckTx) error {
				return testCase.err
			}
			txmp := setup(t, 0, WithPostCheck(postCheckFn))
			tx := []byte("sender=0000=1")
			err := txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: 0})
			require.True(t, errors.Is(err, testCase.err))
		})
	}
}

func TestTxPool_RemoveBlobTx(t *testing.T) {
	app := kvstore.NewApplication(db.NewMemDB())
	cc := proxy.NewLocalClientCreator(app)

	cfg := config.TestMempoolConfig()
	cfg.CacheSize = 100

	appConnMem, err := cc.NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, appConnMem.Start())

	t.Cleanup(func() {
		os.RemoveAll(cfg.RootDir)
		require.NoError(t, appConnMem.Stop())
	})

	txmp := NewTxPool(log.TestingLogger(), cfg, appConnMem, 1)

	originalTx := []byte("sender=00001")
	indexWrapper, err := types.MarshalIndexWrapper(originalTx, 100)
	require.NoError(t, err)
	namespaceOne := share.MustNewV0Namespace(bytes.Repeat([]byte{1}, share.NamespaceVersionZeroIDSize))

	// create the blobTx
	b, err := share.NewV0Blob(namespaceOne, []byte{1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	require.NoError(t, err)
	bTx, err := squaretx.MarshalBlobTx(originalTx, b)
	require.NoError(t, err)

	err = txmp.CheckTx(bTx, nil, mempool.TxInfo{})
	require.NoError(t, err)

	err = txmp.Update(1, []*types.CachedTx{indexWrapper.ToCachedTx()}, abciResponses(1, abci.CodeTypeOK), nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, 0, txmp.Size())
	require.EqualValues(t, 0, txmp.SizeBytes())
}

func abciResponses(n int, code uint32) []*abci.ExecTxResult {
	responses := make([]*abci.ExecTxResult, 0, n)
	for i := 0; i < n; i++ {
		responses = append(responses, &abci.ExecTxResult{Code: code})
	}
	return responses
}

func TestTxPool_ConcurrentlyAddingTx(t *testing.T) {
	cacheSize := 500
	txPool := setup(t, cacheSize)
	tx := types.Tx("sender=0000=1")

	numTxs := 10
	errCh := make(chan error, numTxs)
	wg := &sync.WaitGroup{}
	for i := 0; i < numTxs; i++ {
		wg.Add(1)
		go func(sender uint16) {
			defer wg.Done()
			_, err := txPool.TryAddNewTx(tx.ToCachedTx(), tx.Key(), mempool.TxInfo{SenderID: sender})
			errCh <- err
		}(uint16(i + 1))
	}
	go func() {
		wg.Wait()
		close(errCh)
	}()

	errCount := 0
	for err := range errCh {
		if err != nil {
			require.Equal(t, ErrTxInMempool, err)
			errCount++
		}
	}
	// At least one tx should succeed and get added to the mempool without an error.
	require.Less(t, errCount, numTxs)
	// The rest of the txs may fail with ErrTxInMempool but the number of errors isn't exact.
	require.LessOrEqual(t, errCount, numTxs-1)
}

func TestTxPool_BroadcastQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	txmp := setup(t, 1)
	txs := 10

	wg := sync.WaitGroup{}
	wg.Add(1)

	for i := 0; i < txs; i++ {
		tx := newDefaultTx(fmt.Sprintf("%d", i))
		require.NoError(t, txmp.CheckTx(tx, nil, mempool.TxInfo{SenderID: 0}))
	}

	go func() {
		defer wg.Done()
		for i := 0; i < txs; i++ {
			select {
			case <-ctx.Done():
				assert.FailNowf(t, "failed to receive all txs (got %d/%d)", "", i+1, txs)
			case wtx := <-txmp.next():
				require.Equal(t, wtx.tx.Tx, newDefaultTx(fmt.Sprintf("%d", i)))
			}
		}
	}()

	wg.Wait()
}

func TestTxMempool_TestRejectionIndexing(t *testing.T) {
	t.Run("CheckTx rejection", func(t *testing.T) {
		txmp := setup(t, 100)

		// Create a transaction that will be rejected by CheckTx (invalid format)
		rejectedTx := []byte("invalid-tx-format")
		txKey := types.Tx(rejectedTx).Key()

		// The transaction should not be rejected initially
		rejected, code, log := txmp.WasRecentlyRejected(txKey)
		require.False(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "", log)

		// Try to add the transaction - it should be rejected
		err := txmp.CheckTx(rejectedTx, nil, mempool.TxInfo{})
		require.NoError(t, err)
		rejected, code, log = txmp.WasRecentlyRejected(txKey)
		require.True(t, rejected)
		require.Equal(t, uint32(101), code)
		require.Equal(t, "invalid-tx-format", log)
	})

	t.Run("PreCheck rejection", func(t *testing.T) {
		// Setup mempool with a precheck function that rejects transactions containing "reject"
		preCheckFn := func(tx *types.CachedTx) error {
			if bytes.Contains(tx.Tx, []byte("reject")) {
				return errors.New("rejected by precheck")
			}
			return nil
		}
		txmp := setup(t, 100, WithPreCheck(preCheckFn))

		rejectedTx := []byte("reject-me=test=1")
		txKey := types.Tx(rejectedTx).Key()

		// The transaction should not be rejected initially
		rejected, code, log := txmp.WasRecentlyRejected(txKey)
		require.False(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "", log)

		// Try to add the transaction - it should be rejected by precheck
		_, err := txmp.TryAddNewTx(types.Tx(rejectedTx).ToCachedTx(), txKey, mempool.TxInfo{})
		require.Error(t, err) // PreCheck failures return an error
		rejected, code, log = txmp.WasRecentlyRejected(txKey)
		require.True(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "rejected by precheck", log)
	})

	t.Run("PostCheck rejection", func(t *testing.T) {
		// Setup mempool with a postcheck function that rejects transactions with priority < 10
		postCheckFn := func(tx *types.CachedTx, res *abci.ResponseCheckTx) error {
			if res.Priority < 10 {
				return errors.New("priority too low")
			}
			return nil
		}
		txmp := setup(t, 100, WithPostCheck(postCheckFn))
		// Enable keeping invalid txs in cache so rejected txs are tracked
		txmp.config.KeepInvalidTxsInCache = true

		// Create a transaction with low priority (will pass CheckTx but fail PostCheck)
		rejectedTx := []byte("sender-1=test=5") // priority = 5
		txKey := types.Tx(rejectedTx).Key()

		// The transaction should not be rejected initially
		rejected, code, log := txmp.WasRecentlyRejected(txKey)
		require.False(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "", log)

		// Try to add the transaction - it should be rejected by postcheck
		_, err := txmp.TryAddNewTx(types.Tx(rejectedTx).ToCachedTx(), txKey, mempool.TxInfo{})
		require.Error(t, err) // PostCheck failures return an error
		rejected, code, log = txmp.WasRecentlyRejected(txKey)
		require.True(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "priority too low", log)
	})

	t.Run("Valid transaction not rejected", func(t *testing.T) {
		txmp := setup(t, 100)

		// Create a valid transaction
		validTx := []byte("sender-1=test=100")
		txKey := types.Tx(validTx).Key()

		// The transaction should not be rejected initially
		rejected, code, log := txmp.WasRecentlyRejected(txKey)
		require.False(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "", log)

		// Add the valid transaction
		_, err := txmp.TryAddNewTx(types.Tx(validTx).ToCachedTx(), txKey, mempool.TxInfo{})
		require.NoError(t, err)

		// The transaction should still not be marked as rejected
		rejected, code, log = txmp.WasRecentlyRejected(txKey)
		require.False(t, rejected)
		require.Equal(t, uint32(0), code)
		require.Equal(t, "", log)
	})
}
