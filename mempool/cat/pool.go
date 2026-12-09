package cat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	squaretx "github.com/celestiaorg/go-square/v4/tx"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/types"
)

// enforce compile-time satisfaction of the Mempool interface
var (
	_ mempool.Mempool           = (*TxPool)(nil)
	_ mempool.PendingSequencer  = (*TxPool)(nil)
	_ mempool.BlockLimitsSetter = (*TxPool)(nil)
)

var (
	ErrTxInMempool = errors.New("tx already exists in mempool")
)

// TxPoolOption sets an optional parameter on the TxPool.
type TxPoolOption func(*TxPool)

// TxPool implemements the Mempool interface and allows the application to
// set priority values on transactions in the CheckTx response. When selecting
// transactions to include in a block, higher-priority transactions are chosen
// first.  When evicting transactions from the mempool for size constraints,
// lower-priority transactions are evicted first. Transactions themselves are
// unordered (A map is used). They can be broadcast in an order different from
// the order to which transactions are entered. There is no guarantee when CheckTx
// passes that a transaction has been successfully broadcast to any of its peers.
//
// A TTL can be set to remove transactions after a period of time or a number
// of heights.
//
// A cache of rejectedTxs can be set in the mempool config. Transactions that
// are rejected because of `CheckTx` or other validity checks will be instantly
// rejected if they are seen again. Committed transactions are also added to
// this cache. This serves somewhat as replay protection but applications should
// implement something more comprehensive
type TxPool struct {
	// Immutable fields
	logger       log.Logger
	config       *config.MempoolConfig
	proxyAppConn proxy.AppConnMempool
	metrics      *mempool.Metrics
	traceClient  trace.Tracer

	// these values are modified once per height
	mtx                  sync.Mutex
	notifiedTxsAvailable bool
	txsAvailable         chan struct{} // one value sent per height when mempool is not empty
	preCheckFn           mempool.PreCheckFunc
	postCheckFn          mempool.PostCheckFunc
	height               atomic.Int64 // the latest height passed to Update; written under mtx, read lock-free
	lastPurgeTime        time.Time    // the last time we attempted to purge transactions via the TTL

	// blockLimits are the app's per-block limits, applied when reaping. Nil
	// until the app reports them, which means no limits.
	blockLimits atomic.Pointer[abci.BlockLimits]

	// Thread-safe cache of rejected transactions for quick look-up
	rejectedTxCache *mempool.RejectedTxCache
	// Thread-safe cache of evicted transactions for quick look-up
	evictedTxCache *mempool.LRUTxCache
	// Thread-safe tracker of txs peers have seen but we haven't. Also queues
	// future-sequence SeenTx so the reactor can fill gaps in order.
	seenTracker *SeenTracker

	// Store of wrapped transactions
	store *store

	// broadcastCh is an unbuffered channel of new transactions that need to
	// be broadcasted to peers. Only populated if `broadcast` in the config is enabled
	broadcastCh      chan *wrappedTx
	broadcastMtx     sync.Mutex
	txsToBeBroadcast []types.TxKey

	// heightSignal notifies listeners whenever the mempool height advances.
	heightSignal chan struct{}
}

// NewTxPool constructs a new, empty content addressable txpool at the specified
// initial height and using the given config and options.
func NewTxPool(
	logger log.Logger,
	cfg *config.MempoolConfig,
	proxyAppConn proxy.AppConnMempool,
	height int64,
	options ...TxPoolOption,
) *TxPool {
	txmp := &TxPool{
		logger:           logger,
		config:           cfg,
		proxyAppConn:     proxyAppConn,
		metrics:          mempool.NopMetrics(),
		traceClient:      trace.NoOpTracer(),
		rejectedTxCache:  mempool.NewRejectedTxCache(cfg.CacheSize),
		evictedTxCache:   mempool.NewLRUTxCache(cfg.CacheSize / 5),
		seenTracker:      NewSeenTracker(),
		preCheckFn:       func(_ *types.CachedTx) error { return nil },
		postCheckFn:      func(_ *types.CachedTx, _ *abci.ResponseCheckTx) error { return nil },
		store:            newStore(),
		broadcastCh:      make(chan *wrappedTx),
		txsToBeBroadcast: make([]types.TxKey, 0),
		heightSignal:     make(chan struct{}, 1),
	}
	txmp.height.Store(height)

	for _, opt := range options {
		opt(txmp)
	}

	return txmp
}

// WithPreCheck sets a filter for the mempool to reject a transaction if f(tx)
// returns an error. This is executed before CheckTx. It only applies to the
// first created block. After that, Update() overwrites the existing value.
func WithPreCheck(f mempool.PreCheckFunc) TxPoolOption {
	return func(txmp *TxPool) { txmp.preCheckFn = f }
}

// WithPostCheck sets a filter for the mempool to reject a transaction if
// f(tx, resp) returns an error. This is executed after CheckTx. It only applies
// to the first created block. After that, Update overwrites the existing value.
func WithPostCheck(f mempool.PostCheckFunc) TxPoolOption {
	return func(txmp *TxPool) { txmp.postCheckFn = f }
}

// WithMetrics sets the mempool's metrics collector.
func WithMetrics(metrics *mempool.Metrics) TxPoolOption {
	return func(txmp *TxPool) { txmp.metrics = metrics }
}

// WithTracer sets the mempool's trace client.
func WithTracer(tracer trace.Tracer) TxPoolOption {
	return func(txmp *TxPool) { txmp.traceClient = tracer }
}

// Lock locks the mempool, no new transactions can be processed
func (txmp *TxPool) Lock() {
	txmp.mtx.Lock()
}

// Unlock unlocks the mempool
func (txmp *TxPool) Unlock() {
	txmp.mtx.Unlock()
}

// Size returns the number of valid transactions in the mempool. It is
// thread-safe.
func (txmp *TxPool) Size() int { return txmp.store.size() }

// SizeBytes returns the total sum in bytes of all the valid transactions in the
// mempool. It is thread-safe.
func (txmp *TxPool) SizeBytes() int64 { return txmp.store.totalBytes() }

// FlushAppConn executes FlushSync on the mempool's proxyAppConn.
//
// The caller must hold an exclusive mempool lock (by calling txmp.Lock) before
// calling FlushAppConn.
func (txmp *TxPool) FlushAppConn() error {
	return txmp.proxyAppConn.Flush(context.Background())
}

// EnableTxsAvailable enables the mempool to trigger events when transactions
// are available on a block by block basis.
func (txmp *TxPool) EnableTxsAvailable() {
	txmp.txsAvailable = make(chan struct{}, 1)
}

// TxsAvailable returns a channel which fires once for every height, and only
// when transactions are available in the mempool. It is thread-safe.
func (txmp *TxPool) TxsAvailable() <-chan struct{} { return txmp.txsAvailable }

// Height returns the latest height that the mempool is at
func (txmp *TxPool) Height() int64 {
	return txmp.height.Load()
}

// SetBlockLimits sets the app's per-block limits that ReapMaxBytesMaxGas
// applies. It is thread-safe.
func (txmp *TxPool) SetBlockLimits(limits abci.BlockLimits) {
	txmp.blockLimits.Store(&limits)
}

// BlockLimits returns the app's per-block limits that ReapMaxBytesMaxGas
// applies. It is thread-safe.
func (txmp *TxPool) BlockLimits() abci.BlockLimits {
	limits := txmp.blockLimits.Load()
	if limits == nil {
		return abci.BlockLimits{}
	}
	return *limits
}

// HeightSignal returns a channel that fires whenever the mempool height advances.
func (txmp *TxPool) HeightSignal() <-chan struct{} {
	return txmp.heightSignal
}

// Has returns true if the transaction is currently in the mempool
func (txmp *TxPool) Has(txKey types.TxKey) bool {
	return txmp.store.has(txKey)
}

// Get retrieves a transaction based on the key.
// Deprecated: use GetTxByKey instead.
func (txmp *TxPool) Get(txKey types.TxKey) (*types.CachedTx, bool) {
	return txmp.GetTxByKey(txKey)
}

// GetTxByKey retrieves a transaction based on the key. It returns a bool
// indicating whether transaction was found in the cache.
func (txmp *TxPool) GetTxByKey(txKey types.TxKey) (*types.CachedTx, bool) {
	wtx := txmp.store.get(txKey)
	if wtx != nil {
		return wtx.tx, true
	}
	return &types.CachedTx{}, false
}

// HighestPendingSequence returns the highest sequence the pool holds for the
// signer, or false if it holds none. It takes only the store's read lock, never
// txmp.mtx, so it cannot block on Commit or recheck.
func (txmp *TxPool) HighestPendingSequence(signer []byte) (uint64, bool) {
	return txmp.store.highestSequence(signer)
}

// WasRecentlyEvicted returns a bool indicating whether the transaction with
// the specified key was recently evicted and is currently within the cache.
func (txmp *TxPool) WasRecentlyEvicted(txKey types.TxKey) bool {
	return txmp.evictedTxCache.Has(txKey)
}

// WasRecentlyRejected returns a bool indicating if the transaction was recently rejected and is
// currently within the cache. It also returns the rejection code and log.
func (txmp *TxPool) WasRecentlyRejected(txKey types.TxKey) (bool, uint32, string) {
	code, log, exists := txmp.rejectedTxCache.Get(txKey)
	if !exists {
		return false, 0, ""
	}
	return true, code, log
}

// CheckTx adds the given transaction to the mempool if it fits and passes the
// application's ABCI CheckTx method. This should be viewed as the entry method for new transactions
// into the network. In practice this happens via an RPC endpoint
func (txmp *TxPool) CheckTx(tx types.Tx, cb func(*abci.ResponseCheckTx), txInfo mempool.TxInfo) error {
	// Reject transactions in excess of the configured maximum transaction size.
	if len(tx) > txmp.config.MaxTxBytes {
		return mempool.ErrTxTooLarge{Max: txmp.config.MaxTxBytes, Actual: len(tx)}
	}

	// This is a new transaction that we haven't seen before. Verify it against the app and attempt
	// to add it to the transaction pool.
	cachedTx := tx.ToCachedTx()
	rsp, err := txmp.TryAddNewTx(cachedTx, cachedTx.Key(), txInfo)
	if err != nil {
		return err
	}
	defer func() {
		// call the callback if it is set
		if cb != nil {
			cb(rsp)
		}
	}()

	// push to the broadcast queue that a new transaction is ready
	txmp.markToBeBroadcast(cachedTx.Key())
	return nil
}

// next is used by the reactor to get the next transaction to broadcast
// to all other peers.
func (txmp *TxPool) next() <-chan *wrappedTx {
	txmp.broadcastMtx.Lock()
	defer txmp.broadcastMtx.Unlock()
	for len(txmp.txsToBeBroadcast) != 0 {
		ch := make(chan *wrappedTx, 1)
		key := txmp.txsToBeBroadcast[0]
		txmp.txsToBeBroadcast = txmp.txsToBeBroadcast[1:]
		wtx := txmp.store.get(key)
		if wtx == nil {
			continue
		}
		ch <- wtx
		return ch
	}

	return txmp.broadcastCh
}

// markToBeBroadcast marks a transaction to be broadcasted to peers.
// This should never block so we use a map to create an unbounded queue
// of transactions that need to be gossiped.
func (txmp *TxPool) markToBeBroadcast(key types.TxKey) {
	if !txmp.config.Broadcast {
		return
	}

	wtx := txmp.store.get(key)
	if wtx == nil {
		return
	}

	select {
	case txmp.broadcastCh <- wtx:
	default:
		txmp.broadcastMtx.Lock()
		defer txmp.broadcastMtx.Unlock()
		txmp.txsToBeBroadcast = append(txmp.txsToBeBroadcast, key)
	}
}

// TryAddNewTx attempts to add a tx that has not already been seen before. It first marks it as seen
// to avoid races with the same tx. It then call `CheckTx` so that the application can validate it.
// If it passes `CheckTx`, the new transaction is added to the mempool as long as it has
// sufficient priority and space else if evicted it will return an error
func (txmp *TxPool) TryAddNewTx(tx *types.CachedTx, key types.TxKey, txInfo mempool.TxInfo) (*abci.ResponseCheckTx, error) {
	return txmp.tryAddNewTx(tx, key, txInfo, true)
}

// tryAddNewTx is TryAddNewTx. If cacheRejection is false, a tx the application
// rejects is not added to the rejected tx cache, because it may be valid later.
func (txmp *TxPool) tryAddNewTx(tx *types.CachedTx, key types.TxKey, txInfo mempool.TxInfo, cacheRejection bool) (*abci.ResponseCheckTx, error) {
	// First check the cache to see if we can conclude early. We may have already seen and processed
	// the transaction if:
	// - We are connected to nodes running v0 or v1 which simply flood the network
	// - If a client submits a transaction to multiple nodes (via RPC)
	// - We send multiple requests and the first peer eventually responds after the second peer has already provided the tx
	if txmp.Has(key) {
		txmp.metrics.AlreadySeenTxs.Add(1)
		// The peer has sent us a transaction that we have already seen
		return nil, ErrTxInMempool
	}

	// reserve the key
	if !txmp.store.reserve(key) {
		txmp.logger.Trace("mempool already attempting to verify and add transaction", "txKey", fmt.Sprintf("%X", key))
		txmp.PeerHasTx(txInfo.SenderID, key)
		return nil, ErrTxInMempool
	}
	defer txmp.store.release(key)

	// If a precheck hook is defined, call it before invoking the application.
	if err := txmp.preCheck(tx); err != nil {
		txmp.rejectedTxCache.Push(key, 0, err.Error())
		txmp.metrics.FailedTxs.Add(1)
		schema.WriteMempoolTxStatus(
			txmp.traceClient,
			key[:],
			schema.TxRejected,
			err,
			nil,
			0,
		)
		return nil, err
	}

	// Early exit if the proxy connection has an error.
	if err := txmp.proxyAppConn.Error(); err != nil {
		return nil, err
	}

	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()

	// Invoke an ABCI CheckTx for this transaction.
	rsp, err := txmp.proxyAppConn.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: tx.Tx})
	if err != nil {
		return rsp, err
	}
	if rsp.Code != abci.CodeTypeOK {
		if cacheRejection {
			txmp.rejectedTxCache.Push(key, rsp.Code, rsp.Log)
		}
		txmp.metrics.FailedTxs.Add(1)
		schema.WriteMempoolTxStatus(
			txmp.traceClient,
			key[:],
			schema.TxRejected,
			fmt.Errorf("code %d: %s", rsp.Code, rsp.Log),
			rsp.Address,
			rsp.Sequence,
		)
		return rsp, nil
	}

	// Create wrapped tx
	wtx := newWrappedTx(
		tx, txmp.height.Load(), rsp.GasWanted, rsp.Priority, rsp.Address, rsp.Sequence, txInfo.FromBroadcast,
	)
	wtx.usage = rsp.Usage
	wtx.isBlobTx = isBlobTx(tx.Tx)
	wtx.cosigners = rsp.Cosigners

	// Perform the post check
	err = txmp.postCheck(wtx.tx, rsp)
	if err != nil {
		txmp.rejectedTxCache.Push(key, 0, err.Error())
		txmp.metrics.FailedTxs.Add(1)
		schema.WriteMempoolTxStatus(
			txmp.traceClient,
			key[:],
			schema.TxRejected,
			err,
			wtx.sender,
			wtx.sequence,
		)
		return rsp, fmt.Errorf("rejected bad transaction after post check: %w", err)
	}

	// Now we consider the transaction to be valid. Once a transaction is valid, it
	// can only become invalid if recheckTx is enabled and RecheckTx returns a non zero code
	if err := txmp.addNewTransaction(wtx); err != nil {
		return nil, err
	}
	return rsp, nil
}

// RemoveTxByKey removes the transaction with the specified key from the
// mempool. It adds it to the rejectedTxCache so it will not be added again
func (txmp *TxPool) RemoveTxByKey(txKey types.TxKey) error {
	txmp.removeTxByKey(txKey)
	txmp.metrics.EvictedTxs.Add(1)
	return nil
}

func (txmp *TxPool) removeTxByKey(txKey types.TxKey) {
	txmp.rejectedTxCache.Push(txKey, 0, "")
	_ = txmp.store.remove(txKey)
	txmp.seenTracker.RemoveKey(txKey)
}

// Flush purges the contents of the mempool and the cache, leaving both empty.
// The current height is not modified by this operation.
func (txmp *TxPool) Flush() {
	// Remove all the transactions in the list explicitly, so that the sizes
	// and indexes get updated properly.
	size := txmp.Size()
	txmp.store.reset()
	txmp.seenTracker.Reset()
	txmp.rejectedTxCache.Reset()
	txmp.evictedTxCache.Reset()
	txmp.metrics.EvictedTxs.Add(float64(size))
	txmp.broadcastMtx.Lock()
	defer txmp.broadcastMtx.Unlock()
	txmp.txsToBeBroadcast = make([]types.TxKey, 0)
}

// PeerHasTx marks that a peer has seen the tx. Use PeerHasTxWithSeq instead
// when signer/sequence is available (i.e. from a SeenTx) so the tracker can
// queue it for gap-fill.
func (txmp *TxPool) PeerHasTx(peer uint16, txKey types.TxKey) {
	txmp.logger.Trace("peer has tx", "peer", peer, "txKey", fmt.Sprintf("%X", txKey))
	txmp.seenTracker.AddPeer(txKey, peer)
}

// ReapMaxBytesMaxGas returns a slice of valid transactions that fit within the
// size and gas constraints and within the app's per-block limits (see
// SetBlockLimits). The results are ordered by decreasing priority,
// with ties broken by increasing order of arrival. Transactions are also
// grouped together by signer in order of sequence to preserve sequence ordering within a signer.
//
// # Reaping transactions does not remove them from the mempool
//
// If maxBytes < 0, no limit is set on the total size in bytes.
// If maxGas < 0, no limit is set on the total gas cost.
//
// A transaction that does not fit is passed over without counting towards
// any total, so it does not take the place of a transaction that fits.
//
// A signer's transactions are reaped only up to the first one that is not a
// BlobTx and follows a BlobTx of that signer. A block runs every BlobTx after
// all other transactions, so that transaction could not be in the same block.
//
// A transaction is reaped only after the earlier transactions of all its
// signers. One that the reap reaches too early is passed over with the later
// transactions of its sender and is not tried again in this reap. Two
// transactions that each need the other first are never reaped.
//
// If the mempool is empty or has no transactions fitting within the given
// constraints, the result will also be empty.
func (txmp *TxPool) ReapMaxBytesMaxGas(maxBytes, maxGas int64) []*types.CachedTx {
	var totalGas, totalBytes int64
	usage := newReapUsage(txmp.BlockLimits())

	var keep []*types.CachedTx
	txmp.store.processOrderedTxSets(func(txSets []*txSet) {
		multiSetSigners := findMultiSetSigners(txmp.store.multiSignerTxs, txmp.store.setsBySigner)
		// With no multi-signer txs, each signer's txs are in one set.
		hasMultiSetSigners := len(multiSetSigners) > 0
		for _, txSet := range txSets {
			// Take the longest sequence-ordered prefix of each set that still fits.
			reapedBlobTx := false
			for _, wtx := range txSet.txs {
				if hasMultiSetSigners && breaksSequenceOrder(wtx, multiSetSigners) {
					break
				}
				// A block runs every BlobTx after all other txs. A tx that
				// is not a BlobTx and follows a BlobTx of the same signer
				// would therefore run before it, with a sequence that is
				// too high, so the app would drop it from the proposal.
				// Stop here so that it does not use up the limits. It is
				// reaped at a later height, once the BlobTx is committed.
				followsBlobTx := reapedBlobTx && !wtx.isBlobTx
				if followsBlobTx {
					break
				}
				if maxBytes >= 0 && totalBytes+wtx.size() > maxBytes ||
					maxGas >= 0 && totalGas+wtx.gasWanted > maxGas {
					break
				}
				if usage.limited && !usage.add(&wtx.usage) {
					break
				}
				totalBytes += wtx.size()
				totalGas += wtx.gasWanted
				keep = append(keep, wtx.tx)
				if wtx.isBlobTx {
					reapedBlobTx = true
				}
				if hasMultiSetSigners {
					markReaped(wtx, multiSetSigners)
				}
			}
		}
	})
	return keep
}

// isBlobTx reports whether tx is a BlobTx.
func isBlobTx(tx types.Tx) bool {
	_, isBlob, err := squaretx.UnmarshalBlobTxNoCopy(tx)
	return isBlob && err == nil
}

// ReapMaxTxs returns up to max transactions from the mempool. The results are
// ordered by decreasing priority with ties broken by increasing order of
// arrival. Transactions are also ordered to preserve sequence numbers within a signer.
// Reaping transactions does not remove them from the mempool.
//
// If max < 0, all transactions in the mempool are reaped.
//
// The result may have fewer than max elements (possibly zero) if the mempool
// does not have that many transactions available.
func (txmp *TxPool) ReapMaxTxs(max int) []*types.CachedTx {
	var keep []*types.CachedTx

	txmp.store.processOrderedTxSets(func(txSets []*txSet) {
		for _, txSet := range txSets {
			for _, tx := range txSet.rawTxs() {
				if max >= 0 && len(keep) >= max {
					return
				}
				keep = append(keep, tx)
			}
		}
	})
	return keep
}

// Update removes all the given transactions from the mempool and the cache,
// and updates the current block height. The blockTxs and deliverTxResponses
// must have the same length with each response corresponding to the tx at the
// same offset.
//
// If the configuration enables recheck, Update sends each remaining
// transaction after removing blockTxs to the ABCI CheckTx method.  Any
// transactions marked as invalid during recheck are also removed.
//
// The caller must hold an exclusive mempool lock (by calling txmp.Lock) before
// calling Update.
func (txmp *TxPool) Update(
	blockHeight int64,
	blockTxs []*types.CachedTx,
	deliverTxResponses []*abci.ExecTxResult,
	newPreFn mempool.PreCheckFunc,
	newPostFn mempool.PostCheckFunc,
) error {
	// Safety check: Transactions and responses must match in number.
	if len(blockTxs) != len(deliverTxResponses) {
		panic(fmt.Sprintf("mempool: got %d transactions but %d DeliverTx responses",
			len(blockTxs), len(deliverTxResponses)))
	}
	txmp.logger.Debug("updating mempool", "height", blockHeight, "txs", len(blockTxs))

	txmp.height.Store(blockHeight)
	txmp.notifiedTxsAvailable = false

	if newPreFn != nil {
		txmp.preCheckFn = newPreFn
	}
	if newPostFn != nil {
		txmp.postCheckFn = newPostFn
	}
	txmp.lastPurgeTime = time.Now()

	txmp.metrics.SuccessfulTxs.Add(float64(len(blockTxs)))
	for _, tx := range blockTxs {
		// Regardless of success, remove the transaction from the mempool.
		txKey := tx.Key()
		wtx := txmp.store.get(txKey)
		txmp.removeTxByKey(txKey)
		// Record user-submitted tx latency = block receive time - tx receive time
		if wtx != nil && wtx.fromBroadcast {
			txmp.metrics.UserTxLatency.Observe(time.Since(wtx.timestamp).Seconds())
		}
		// Write trace for confirmed transaction if we have the wrapped tx info
		if wtx != nil {
			schema.WriteMempoolTxStatus(
				txmp.traceClient,
				txKey[:],
				schema.TxConfirmed,
				nil,
				wtx.sender,
				wtx.sequence,
			)
		}
	}

	// Purge expired transactions based on TTL. This is the only place where
	// TTL purging should happen to maintain checkTxState consistency.
	txmp.purgeExpiredTxs(blockHeight)

	// If there any uncommitted transactions left in the mempool, we either
	// initiate re-CheckTx per remaining transaction or notify that remaining
	// transactions are left.
	size := txmp.Size()
	txmp.metrics.Size.Set(float64(size))
	txmp.metrics.SizeBytes.Set(float64(txmp.SizeBytes()))
	if size > 0 {
		if txmp.config.Recheck {
			txmp.recheckTransactions()
		} else {
			txmp.notifyTxsAvailable()
		}
	}

	select {
	case txmp.heightSignal <- struct{}{}:
	default:
	}

	return nil
}

// addNewTransaction handles the ABCI CheckTx response for the first time a
// transaction is added to the mempool.  A recheck after a block is committed
// goes to handleRecheckResult.
//
// If either the application rejected the transaction or a post-check hook is
// defined and rejects the transaction, it is discarded.
//
// Otherwise, if the mempool is full, check for lower-priority transactions
// that can be evicted to make room for the new one. If no such transactions
// exist, this transaction is logged and dropped; otherwise the selected
// transactions are evicted.
//
// Finally, the new transaction is added and size stats updated.
func (txmp *TxPool) addNewTransaction(wtx *wrappedTx) error {
	// At this point the application has ruled the transaction valid, but the
	// mempool might be full. If so, find the lowest-priority items with lower
	// priority than the application assigned to this new one, and evict as many
	// of them as necessary to make room for tx. If no such items exist, we
	// discard tx.
	if !txmp.canAddTx(wtx.size()) {
		// Set-level eviction: aggregate by signer and compare against the new set's aggregated priority
		newAggPriority := txmp.store.aggregatedPriorityAfterAdd(wtx)
		// Never evict the incoming signer's own txs: that would leave a
		// sequence gap the new tx could not fill.
		victimSets, victimBytes := txmp.store.getTxSetsBelowPriority(newAggPriority, string(wtx.sender))

		// With cosigners, a signer's txs are spread over several sets.
		// See evict_order.go.
		var cosignedTxs map[string][]*wrappedTx
		hasCosigners := len(wtx.cosigners) > 0 || txmp.store.hasMultiSignerTxs()
		if hasCosigners {
			cosignedTxs = txmp.store.cosignedTxsBySigner()
			// Never evict from a set that holds a tx the new tx needs
			// first: that would leave the new tx with a sequence gap.
			neededFirst := txmp.store.earlierTxs(wtx, cosignedTxs)
			victimSets, victimBytes = withoutSetsHolding(victimSets, neededFirst)
		}

		victimTxs := 0
		for _, set := range victimSets {
			victimTxs += len(set.txs)
		}
		// The pool must end up with at most config.Size txs including the new one.
		neededTxs := txmp.Size() - txmp.config.Size + 1

		// Only the bytes the pool is short of need to be freed by eviction.
		neededBytes := wtx.size() - txmp.availableBytes()

		// If there are no suitable eviction candidates, or they can't free enough bytes or tx slots, drop the new one.
		if len(victimSets) == 0 || victimBytes < neededBytes || victimTxs < neededTxs {
			txmp.metrics.EvictedTxs.Add(1)
			txKey := wtx.key()
			txmp.evictedTxCache.Push(txKey)
			err := fmt.Errorf("rejected valid incoming transaction; mempool is full (%X). Size: (%d:%d)",
				txKey.String(), txmp.Size(), txmp.SizeBytes())
			schema.WriteMempoolTxStatus(
				txmp.traceClient,
				txKey[:],
				schema.TxEvicted,
				err,
				wtx.sender,
				wtx.sequence,
			)
			return err
		}

		txmp.logger.Debug(
			"evicting lower-priority tx sets",
			"new_tx", fmt.Sprintf("%X", wtx.key()),
			"new_set_priority", newAggPriority,
		)

		// Sort lowest aggregated-priority sets first; ties: newer sets first to preserve FIFO within set groups
		sort.Slice(victimSets, func(i, j int) bool {
			is := victimSets[i]
			js := victimSets[j]
			if is.aggregatedPriority == js.aggregatedPriority {
				return is.firstTimestamp.After(js.firstTimestamp)
			}
			return is.aggregatedPriority < js.aggregatedPriority
		})

		// Evict as many sets as needed to make room for the incoming tx, both
		// in bytes and in tx count
		availableBytes := txmp.availableBytes()
		needsRoom := func() bool {
			return availableBytes < wtx.size() || txmp.Size() >= txmp.config.Size
		}
		for _, set := range victimSets {
			// Iterate in reverse order removing the higher sequence numbers first
			setTxs := set.txs
			if hasCosigners {
				// Evicting the later txs below can take txs out of this set.
				setTxs = slices.Clone(set.txs)
			}
			for i := len(setTxs) - 1; i >= 0 && needsRoom(); i-- {
				tx := setTxs[i]
				if !txmp.store.has(tx.key()) {
					// Evicted as a later tx of another evicted tx.
					continue
				}
				txmp.evictTx(tx)
				availableBytes += tx.size()
				if !hasCosigners {
					continue
				}
				// The later txs of its signers in other sets cannot run
				// without it, so they go too.
				for _, laterTx := range txmp.store.laterTxs(tx, cosignedTxs) {
					txmp.evictTx(laterTx)
					availableBytes += laterTx.size()
				}
			}
			if !needsRoom() {
				break
			}
		}
	}

	txmp.store.set(wtx)

	txmp.metrics.TxSizeBytes.Observe(float64(wtx.size()))
	txmp.metrics.Size.Set(float64(txmp.Size()))
	txmp.metrics.SizeBytes.Set(float64(txmp.SizeBytes()))
	txmp.logger.Trace(
		"inserted new valid transaction",
		"priority", wtx.priority,
		"tx", fmt.Sprintf("%X", wtx.key()),
		"height", wtx.height,
		"num_txs", txmp.Size(),
	)
	txmp.notifyTxsAvailable()
	return nil
}

func (txmp *TxPool) evictTx(wtx *wrappedTx) {
	txKey := wtx.key()
	txmp.store.remove(txKey)
	txmp.evictedTxCache.Push(txKey)
	txmp.metrics.EvictedTxs.Add(1)
	txmp.logger.Debug(
		"evicted valid existing transaction; mempool full",
		"old_tx", fmt.Sprintf("%X", txKey),
		"old_priority", wtx.priority,
	)
	schema.WriteMempoolTxStatus(
		txmp.traceClient,
		txKey[:],
		schema.TxEvicted,
		nil,
		wtx.sender,
		wtx.sequence,
	)
}

// handleRecheckResult handles the responses from ABCI CheckTx calls issued
// during the recheck phase of a block Update.  It removes any transactions
// invalidated by the application.
//
// This method is NOT executed for the initial CheckTx on a new transaction;
// that case is handled by addNewTransaction instead.
func (txmp *TxPool) handleRecheckResult(wtx *wrappedTx, checkTxRes *abci.ResponseCheckTx) {
	txmp.metrics.RecheckTimes.Add(1)

	// If a postcheck hook is defined, call it before checking the result.
	err := txmp.postCheck(wtx.tx, checkTxRes)

	if checkTxRes.Code == abci.CodeTypeOK && err == nil {
		// Note that we do not update the transaction with any of the values returned in
		// recheck tx
		txKey := wtx.key()
		schema.WriteMempoolRecheck(
			txmp.traceClient,
			txKey[:],
			wtx.sender,
			wtx.sequence,
			true,
			nil,
		)
		return // N.B. Size of mempool did not change
	}

	recheckErr := err
	if recheckErr == nil && checkTxRes.Code != abci.CodeTypeOK {
		recheckErr = fmt.Errorf("code %d: %s", checkTxRes.Code, checkTxRes.Log)
	}

	txmp.logger.Debug(
		"existing transaction no longer valid; failed re-CheckTx callback",
		"priority", wtx.priority,
		"tx", fmt.Sprintf("%X", wtx.key()),
		"err", err,
		"code", checkTxRes.Code,
	)
	txKey := wtx.key()
	txmp.store.remove(txKey)
	txmp.metrics.FailedTxs.Add(1)
	txmp.rejectedTxCache.Push(wtx.tx.Key(), checkTxRes.Code, checkTxRes.Log)
	txmp.metrics.Size.Set(float64(txmp.Size()))
	txmp.metrics.SizeBytes.Set(float64(txmp.SizeBytes()))

	schema.WriteMempoolRecheck(
		txmp.traceClient,
		txKey[:],
		wtx.sender,
		wtx.sequence,
		false,
		recheckErr,
	)
}

// recheckTransactions initiates re-CheckTx ABCI calls for all the transactions
// currently in the mempool. It reports the number of recheck calls that were
// successfully initiated.
//
// Precondition: The mempool is not empty.
// The caller must hold txmp.mtx exclusively.
func (txmp *TxPool) recheckTransactions() {
	if txmp.Size() == 0 {
		panic("mempool: cannot run recheck on an empty mempool")
	}
	txmp.logger.Trace(
		"executing re-CheckTx for all remaining transactions",
		"num_txs", txmp.Size(),
		"height", txmp.height.Load(),
	)
	start := time.Now()

	// Get all transactions currently in the mempool requiring recheck.
	// This avoids holding the store lock during the CheckTx calls which could
	// cause a deadlock when handleRecheckResult tries to modify the store.
	wtxs := txmp.store.getOrderedTxs()

	// Issue CheckTx calls for each remaining transaction, and when all the
	// rechecks are complete signal watchers that transactions may be available.
	for _, wtx := range wtxs {
		// The response for this CheckTx is handled by the default recheckTxCallback.
		rsp, err := txmp.proxyAppConn.CheckTx(context.Background(), &abci.RequestCheckTx{
			Tx:   wtx.tx.Tx,
			Type: abci.CheckTxType_Recheck,
		})
		if err != nil {
			txmp.logger.Error("failed to execute CheckTx during recheck",
				"err", err, "key", fmt.Sprintf("%x", wtx.key()))
		} else {
			txmp.handleRecheckResult(wtx, rsp)
		}
	}
	_ = txmp.proxyAppConn.Flush(context.Background())
	elapsed := time.Since(start)
	txmp.metrics.RecheckDurationSeconds.Observe(elapsed.Seconds())
	txmp.logger.Info("rechecked mempool", "height", txmp.height.Load(), "txs", len(wtxs),
		"duration_ms", elapsed.Milliseconds())

	// When recheck is complete, trigger a notification for more transactions.
	txmp.notifyTxsAvailable()
}

// availableBytes returns the number of bytes available in the mempool.
func (txmp *TxPool) availableBytes() int64 {
	return txmp.config.MaxTxsBytes - txmp.SizeBytes()
}

// canAddTx returns an error if we cannot insert the provided *wrappedTx into
// the mempool due to mempool configured constraints. Otherwise, nil is
// returned and the transaction can be inserted into the mempool.
func (txmp *TxPool) canAddTx(size int64) bool {
	numTxs := txmp.Size()
	txBytes := txmp.SizeBytes()

	if numTxs >= txmp.config.Size || size+txBytes > txmp.config.MaxTxsBytes {
		return false
	}

	return true
}

// purgeExpiredTxs removes all transactions from the mempool that have exceeded
// their respective height or time-based limits as of the given blockHeight.
// Transactions removed by this operation are not removed from the rejectedTxCache.
func (txmp *TxPool) purgeExpiredTxs(blockHeight int64) {
	if txmp.config.TTLNumBlocks == 0 && txmp.config.TTLDuration == 0 {
		return // nothing to do
	}

	expirationHeight := blockHeight - txmp.config.TTLNumBlocks
	if txmp.config.TTLNumBlocks == 0 {
		expirationHeight = 0
	}

	now := time.Now()
	expirationTime := time.Time{}
	if txmp.config.TTLDuration > 0 {
		expirationTime = now.Add(-txmp.config.TTLDuration)
	}

	purgedTxs, numExpired := txmp.store.purgeExpiredTxs(expirationHeight, expirationTime)
	// Add the purged transactions to the evicted cache
	for _, tx := range purgedTxs {
		txKey := tx.key()
		txmp.evictedTxCache.Push(txKey)
		schema.WriteMempoolTxStatus(
			txmp.traceClient,
			txKey[:],
			schema.TxExpired,
			nil,
			tx.sender,
			tx.sequence,
		)
	}
	txmp.metrics.ExpiredTxs.Add(float64(numExpired))

	txmp.seenTracker.PruneExpired()
}

func (txmp *TxPool) notifyTxsAvailable() {
	if txmp.Size() == 0 {
		return // nothing to do
	}

	if txmp.txsAvailable != nil && !txmp.notifiedTxsAvailable {
		// channel cap is 1, so this will send once
		txmp.notifiedTxsAvailable = true

		select {
		case txmp.txsAvailable <- struct{}{}:
		default:
		}
	}
}

func (txmp *TxPool) preCheck(tx *types.CachedTx) error {
	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()
	if txmp.preCheckFn != nil {
		return txmp.preCheckFn(tx)
	}
	return nil
}

func (txmp *TxPool) postCheck(tx *types.CachedTx, res *abci.ResponseCheckTx) error {
	if txmp.postCheckFn != nil {
		return txmp.postCheckFn(tx, res)
	}
	return nil
}
