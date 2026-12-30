package propagation

import (
	"fmt"
	"math/rand/v2"
	"os"
	"runtime/pprof"
	"sync"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/store"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	cfg "github.com/cometbft/cometbft/config"
	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/log"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/mempool/cat"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

func TestPropose(t *testing.T) {
	reactors, leakedSwitches := testBlockPropReactors(3, cfg.DefaultP2PConfig())
	stopSwitchesOnCleanup(t, leakedSwitches)
	reactor1 := reactors[0]
	reactor2 := reactors[1]
	reactor3 := reactors[2]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	prop, partSet, _, metaData := createTestProposal(t, sm, pv, 1, 0, 100, 1000)

	err := reactor1.ProposeBlock(prop, partSet, metaData)
	require.NoError(t, err)

	time.Sleep(200 * time.Millisecond)

	// check that the proposal was saved in reactor 1
	_, _, has := reactor1.GetProposal(prop.Height, prop.Round)
	require.True(t, has)

	// Check that the proposal was received by the other reactors
	_, _, has = reactor2.GetProposal(prop.Height, prop.Round)
	require.True(t, has)
	_, _, has = reactor3.GetProposal(prop.Height, prop.Round)
	require.True(t, has)

	// Check if the other reactors received the haves
	haves, has := reactor2.getPeer(reactor1.self).GetHaves(prop.Height, prop.Round)
	assert.True(t, has)
	// the parts == total because we only have 2 peers
	assert.Equal(t, haves.Size(), int(partSet.Total()*2))
	for i, index := range haves.GetTrueIndices() {
		switch i {
		case 0:
			assert.Equal(t, index, 0)
		case 1:
			assert.Equal(t, index, int(partSet.Total()-1))
		default:
			assert.GreaterOrEqual(t, index, int(partSet.Total()))
		}
	}

	haves, has = reactor3.getPeer(reactor1.self).GetHaves(prop.Height, prop.Round)
	assert.True(t, has)
	// the parts == total because we only have 2 peers
	assert.Equal(t, haves.Size(), int(partSet.Total()*2))
	for i, index := range haves.GetTrueIndices() {
		switch i {
		case 0:
			assert.Equal(t, index, 0)
		case 1:
			assert.Equal(t, index, int(partSet.Total()-1))
		default:
			assert.GreaterOrEqual(t, index, int(partSet.Total()))
		}
	}

	time.Sleep(500 * time.Millisecond)

	for _, r := range reactors {
		_, parts, _, has := r.getAllState(prop.Height, prop.Round, false)
		require.True(t, has)
		assert.True(t, parts.IsComplete())
	}
}

func TestPropose_OnlySendParityChunks(t *testing.T) {
	reactors, leakedSwitches := testBlockPropReactors(2, cfg.DefaultP2PConfig())
	stopSwitchesOnCleanup(t, leakedSwitches)
	reactor1 := reactors[0]
	reactor2 := reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	// 128 mb block
	prop, partSet, _, metaData := createTestProposal(t, sm, pv, 1, 0, 30, 4_000_000)

	err := reactor1.ProposeBlock(prop, partSet, metaData)
	require.NoError(t, err)

	// A 128MB block can take well over 200ms to propagate under -race on a
	// loaded CI runner; poll for each stage instead of a fixed sleep.
	require.Eventually(t, func() bool {
		_, _, has := reactor1.GetProposal(prop.Height, prop.Round)
		return has
	}, 5*time.Second, 20*time.Millisecond, "reactor1 never saved the proposal")

	require.Eventually(t, func() bool {
		_, _, has := reactor2.GetProposal(prop.Height, prop.Round)
		return has
	}, 5*time.Second, 20*time.Millisecond, "reactor2 never received the proposal")

	// Check whether all the received haves are for parity parts
	var haves *bits.BitArray
	require.Eventually(t, func() bool {
		var has bool
		haves, has = reactor2.getPeer(reactor1.self).GetHaves(prop.Height, prop.Round)
		return has
	}, 5*time.Second, 20*time.Millisecond, "reactor2 never recorded haves for reactor1")
	assert.Equal(t, haves.Size(), int(partSet.Total()*2))
	for i, index := range haves.GetTrueIndices() {
		switch i {
		case 0:
			assert.Equal(t, index, 0)
		case 1:
			assert.Equal(t, index, int(partSet.Total()-1))
		default:
			assert.GreaterOrEqual(t, index, int(partSet.Total()))
		}
	}
}

func createTestProposal(
	t testing.TB,
	sm state.State,
	pv types.PrivValidator,
	height int64,
	round int32,
	txCount, txSize int,
) (*types.Proposal, *types.PartSet, *types.Block, []proptypes.TxMetaData) {
	txs := make([]types.Tx, txCount)
	for i := 0; i < txCount; i++ {
		txs[i] = randomBytes(txSize)
	}
	return createTestProposalFromTxs(t, sm, pv, height, round, txs)
}

func createTestProposalFromTxs(
	t testing.TB,
	sm state.State,
	pv types.PrivValidator,
	height int64,
	round int32,
	txs []types.Tx,
) (*types.Proposal, *types.PartSet, *types.Block, []proptypes.TxMetaData) {
	data := types.Data{
		Txs: txs,
	}
	commit := state.MakeTestCommit(t, sm, pv, time.Now())
	block, partSet, err := sm.MakeBlock(height, data, commit, []types.Evidence{}, cmtrand.Bytes(20))
	require.NoError(t, err)
	metaData := make([]proptypes.TxMetaData, len(partSet.TxPos))
	for i, pos := range partSet.TxPos {
		metaData[i] = proptypes.TxMetaData{
			Start: pos.Start,
			End:   pos.End,
			Hash:  block.Txs[i].Hash(),
		}
	}
	id := types.BlockID{Hash: block.Hash(), PartSetHeader: partSet.Header()}
	prop := types.NewProposal(block.Height, round, -1, id)
	protoProp := prop.ToProto()
	err = mockPrivVal.SignProposal(TestChainID, protoProp)
	require.NoError(t, err)
	prop.Signature = protoProp.Signature
	return prop, partSet, block, metaData
}

// TestRecoverPartsLocally provides a set of transactions to the mempool
// and attempts to build the block parts from them.
func TestRecoverPartsLocally(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	numberOfTxs := 10
	txsMap := make(map[types.TxKey]*types.CachedTx)
	txs := make([]*types.CachedTx, numberOfTxs)
	for i := 0; i < numberOfTxs; i++ {
		tx := &types.CachedTx{Tx: cmtrand.Bytes(int(types.BlockPartSizeBytes / 3))}
		txKey, err := types.TxKeyFromBytes(tx.Hash())
		require.NoError(t, err)
		txsMap[txKey] = tx
		txs[i] = tx
	}

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	blockPropR := NewReactor(
		"",
		Config{
			Store: blockStore,
			Mempool: &mockMempool{
				txs: txsMap,
			},
			Privval:       mockPrivVal,
			ChainID:       sm.ChainID,
			BlockMaxBytes: sm.ConsensusParams.Block.MaxBytes,
		},
	)
	blockPropR.currentProposer = mockPubKey

	data := types.Data{Txs: types.TxsFromCachedTxs(txs)}

	commit := state.MakeTestCommit(t, sm, pv, time.Now())
	block, partSet, err := sm.MakeBlock(1, data, commit, []types.Evidence{}, cmtrand.Bytes(20))
	require.NoError(t, err)
	id := types.BlockID{Hash: block.Hash(), PartSetHeader: partSet.Header()}
	prop := types.NewProposal(block.Height, 0, -1, id)
	protoProp := prop.ToProto()
	err = mockPrivVal.SignProposal("test-chain", protoProp)
	require.NoError(t, err)
	prop.Signature = protoProp.Signature

	metaData := make([]proptypes.TxMetaData, len(partSet.TxPos))
	for i, pos := range partSet.TxPos {
		metaData[i] = proptypes.TxMetaData{
			Start: pos.Start,
			End:   pos.End,
			Hash:  block.Txs[i].Hash(),
		}
	}

	err = blockPropR.ProposeBlock(prop, partSet, metaData)
	require.NoError(t, err)

	_, actualParts, _ := blockPropR.GetProposal(prop.Height, prop.Round)

	// we should be able to recover all the parts after where the transactions
	// are encoded
	startingPartIndex := metaData[0].Start/types.BlockPartSizeBytes + 1

	for i := startingPartIndex; i < partSet.Total()-1; i++ {
		apart := actualParts.GetPart(int(i))
		require.NotNil(t, apart)
		assert.Equal(t, partSet.GetPart(int(i)).Bytes, apart.Bytes)
	}
}

// TestRecoverPartsFromLiveMempool recovers parts from a CAT pool that is
// concurrently adding and removing txs. Run it with -race. Only txs in the
// second half of the block are removed, so parts in the first half stay
// recoverable however the removals interleave with recovery.
func TestRecoverPartsFromLiveMempool(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	appConn, err := proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication()).NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, appConn.Start())
	t.Cleanup(func() { require.NoError(t, appConn.Stop()) })
	pool := cat.NewTxPool(log.NewNopLogger(), cfg.TestMempoolConfig(), appConn, 1)

	txs := make([]types.Tx, 200)
	for i := range txs {
		txs[i] = []byte(fmt.Sprintf("k%d=%s", i, cmtrand.Str(20_000)))
		require.NoError(t, pool.CheckTx(txs[i], nil, mempool.TxInfo{}))
	}
	prop, ps, _, metaData := createTestProposalFromTxs(t, sm, pv, 1, 0, txs)
	cb, _ := createCompactBlock(t, prop, ps, metaData)

	reactor := NewReactor("", Config{
		Store:         store.NewBlockStore(dbm.NewMemDB()),
		Mempool:       pool,
		Privval:       mockPrivVal,
		ChainID:       sm.ChainID,
		BlockMaxBytes: sm.ConsensusParams.Block.MaxBytes,
	})
	require.NoError(t, reactor.Start())
	t.Cleanup(func() { require.NoError(t, reactor.Stop()) })
	reactor.currentProposer = mockPubKey
	data := &proposalData{compactBlock: cb}
	reactor.proposals = map[int64]map[int32]*proposalData{1: {0: data}}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			_ = pool.CheckTx([]byte(fmt.Sprintf("new%d=%s", i, cmtrand.Str(1000))), nil, mempool.TxInfo{})
			if j := len(txs)/2 + i; i%2 == 1 && j < len(txs) {
				_ = pool.RemoveTxByKey(txs[j].Key())
			}
		}
	})
	// stop the writer before the reactor and app stop, even if an assertion
	// below fails
	t.Cleanup(func() {
		close(done)
		wg.Wait()
	})

	for range 5 {
		data.block = proptypes.NewCombinedSetFromCompactBlock(cb)
		reactor.recoverPartsFromMempool(cb)
		original := data.block.Original()
		require.NotZero(t, original.Count(), "parts in the first half must be recovered")
		for _, i := range original.BitArray().GetTrueIndices() {
			require.Equal(t, ps.GetPart(i).Bytes, original.GetPart(i).Bytes)
		}
		for len(reactor.partChan) > 0 {
			<-reactor.partChan
		}
	}
}

var _ Mempool = &mockMempool{}

type mockMempool struct {
	txs map[types.TxKey]*types.CachedTx
}

func (m *mockMempool) AddTx(tx types.Tx) {
	cachTx := &types.CachedTx{Tx: tx}
	m.txs[tx.Key()] = cachTx
}

func (m *mockMempool) GetTxByKey(key types.TxKey) (*types.CachedTx, bool) {
	val, found := m.txs[key]
	return val, found
}

func BenchmarkMempoolRecovery(b *testing.B) {
	nTxss := []int{128, 1024, 8192}
	missingPercent := []int{50, 75, 95}

	for _, nTxs := range nTxss {
		b.Run(fmt.Sprintf("Txs=%d", nTxs), func(b *testing.B) {
			for _, missingPercent := range missingPercent {
				b.Run(fmt.Sprintf("MissingParts%%=%d", missingPercent), func(b *testing.B) {
					cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(b)
					defer cleanup(b)

					mempool := &mockMempool{txs: make(map[types.TxKey]*types.CachedTx)}
					prop, ps, block, metaData := createTestProposal(b, sm, pv, 0, 0, nTxs, types.MaxBlockSizeBytes/nTxs)
					cb, _ := createCompactBlock(b, prop, ps, metaData)
					cps := proptypes.NewCombinedPartSetFromOriginal(ps, false)

					parity, _, err := types.Encode(ps, types.BlockPartSizeBytes)
					require.NoError(b, err)
					cps.SetProposalData(ps, parity)

					for _, tx := range block.Txs {
						mempool.AddTx(tx)
					}

					nParts := int(cps.Total())
					missingParts := nParts * missingPercent / 100
					indices := rand.Perm(nParts)[:missingParts]
					for _, i := range indices {
						cps.BitArray().SetIndex(i, false)
					}

					blockStore := store.NewBlockStore(dbm.NewMemDB())
					reactor := NewReactor(
						"",
						Config{
							Store:         blockStore,
							Mempool:       mempool,
							Privval:       mockPrivVal,
							ChainID:       sm.ChainID,
							BlockMaxBytes: sm.ConsensusParams.Block.MaxBytes,
						},
					)
					require.NoError(b, reactor.Start())
					reactor.currentProposer = mockPubKey
					reactor.proposals = make(map[int64]map[int32]*proposalData)
					reactor.proposals[0] = make(map[int32]*proposalData)
					reactor.proposals[0][0] = &proposalData{
						compactBlock: cb,
						block:        cps,
						maxRequests:  nil,
						catchup:      false,
					}

					f, err := os.Create(fmt.Sprintf("mempool-recovery-%d-%d.pprof", nTxs, missingPercent))
					require.NoError(b, err)
					defer f.Close()
					err = pprof.StartCPUProfile(f)
					require.NoError(b, err)
					defer pprof.StopCPUProfile()

					b.ReportAllocs()
					b.ResetTimer()

					for i := 0; i < b.N; i++ {
						reactor.recoverPartsFromMempool(cb)
					}
					require.NoError(b, reactor.Stop())
				})
			}
		})
	}
}

func randomBytes(n int) []byte {
	bytes := make([]byte, n)

	// Handle full 8-byte chunks
	i := 0
	for ; i <= n-8; i += 8 {
		val := rand.Uint64()
		bytes[i] = byte(val)
		bytes[i+1] = byte(val >> 8)
		bytes[i+2] = byte(val >> 16)
		bytes[i+3] = byte(val >> 24)
		bytes[i+4] = byte(val >> 32)
		bytes[i+5] = byte(val >> 40)
		bytes[i+6] = byte(val >> 48)
		bytes[i+7] = byte(val >> 56)
	}

	// Handle remainder
	if i < n {
		val := rand.Uint64()
		for j := 0; i+j < n; j++ {
			bytes[i+j] = byte(val >> (j * 8))
		}
	}

	return bytes
}

// TestValidateCompactBlockUsesRoundProposer ensures compact blocks are only
// accepted when signed by the proposer installed for the current round: one
// signed by another validator (e.g. the round-0 proposer claiming a later
// round) is rejected and never applied from the unverified cache.
func TestValidateCompactBlockUsesRoundProposer(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(2, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]
	n2 := reactors[1]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	round0Val := types.NewMockPV()
	round2Val := types.NewMockPV()

	// n2 is at height 1 waiting on round 2, whose proposer is round2Val.
	n2.SetConsensusState(1, 2, round2Val.PrivKey.PubKey())

	forged := signedCompactBlock(t, sm, pv, round0Val, 1, 2)
	genuine := signedCompactBlock(t, sm, pv, round2Val, 1, 2)

	require.Error(t, n2.validateCompactBlock(forged))
	require.NoError(t, n2.validateCompactBlock(genuine))

	// The forged compact block is cached, not applied, when received from a peer.
	n2.handleCompactBlock(forged, n1.self, false)
	_, _, has := n2.GetProposal(1, 2)
	require.False(t, has, "forged compact block must not be applied")

	// Re-installing the same round context must not apply it from the cache either.
	n2.SetConsensusState(1, 2, round2Val.PrivKey.PubKey())
	_, _, has = n2.GetProposal(1, 2)
	require.False(t, has, "forged compact block must not be applied from the unverified cache")

	// The genuine compact block is accepted.
	n2.handleCompactBlock(genuine, n1.self, false)
	_, _, has = n2.GetProposal(1, 2)
	require.True(t, has, "genuine compact block from the round-2 proposer must be applied")
}

// TestValidateCompactBlockUsesUpdatedBlockMaxBytes ensures the parts-count
// check follows Block.MaxBytes updates without restarting the reactor.
func TestValidateCompactBlockUsesUpdatedBlockMaxBytes(t *testing.T) {
	reactors, leakedSwitches := createTestReactors(1, defaultTestP2PConf(), false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	r := reactors[0]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	signer := types.NewMockPV()
	r.SetConsensusState(1, 0, signer.PrivKey.PubKey())
	cb := signedCompactBlock(t, sm, pv, signer, 1, 0)

	// A limit of one part is below the compact block's size.
	r.SetBlockMaxBytes(int64(types.BlockPartSizeBytes))
	require.ErrorContains(t, r.validateCompactBlock(cb), "too many parts")

	// Raise the limit as a governance param change would, while validating
	// concurrently to surface data races.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = r.validateCompactBlock(cb)
		}
	}()
	r.SetBlockMaxBytes(int64(types.MaxBlockSizeBytes))
	<-done
	require.NoError(t, r.validateCompactBlock(cb))
}

// TestProcessValidatedCompactBlockForwardsOnce ensures duplicates of a
// compact block are not forwarded to consensus again.
func TestProcessValidatedCompactBlockForwardsOnce(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	reactors, leakedSwitches := createTestReactors(1, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	n1.SetConsensusState(2, 0, mockPubKey)
	for len(n1.GetProposalChan()) > 0 {
		<-n1.GetProposalChan()
	}

	cb, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	for i := 0; i < 10; i++ {
		n1.processValidatedCompactBlock(cb, "peer", false)
	}

	require.Len(t, n1.GetProposalChan(), 1, "compact block should be forwarded to consensus exactly once")
	prop := <-n1.GetProposalChan()
	require.True(t, cb.Proposal.BlockID.Equals(prop.Proposal.BlockID))
}

// TestProcessValidatedCompactBlockForwardsOnceAfterCommitment ensures a
// compact block matching an entry created by AddCommitment is forwarded to
// consensus once, and its duplicates are not.
func TestProcessValidatedCompactBlockForwardsOnceAfterCommitment(t *testing.T) {
	p2pCfg := defaultTestP2PConf()
	reactors, leakedSwitches := createTestReactors(1, p2pCfg, false, "")
	stopSwitchesOnCleanup(t, leakedSwitches)
	n1 := reactors[0]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() {
		cleanup(t)
	})

	n1.SetConsensusState(2, 0, mockPubKey)
	cb, _, _, _ := testCompactBlock(t, sm, pv, 2, 0)
	psh := cb.Proposal.BlockID.PartSetHeader
	n1.AddCommitment(2, 0, &psh)
	for len(n1.GetProposalChan()) > 0 {
		<-n1.GetProposalChan()
	}

	for i := 0; i < 10; i++ {
		n1.processValidatedCompactBlock(cb, "peer", false)
	}

	require.Len(t, n1.GetProposalChan(), 1, "compact block should be forwarded to consensus exactly once")
	prop := <-n1.GetProposalChan()
	require.True(t, cb.Proposal.BlockID.Equals(prop.Proposal.BlockID))
}

// TestForwardCompactBlockBeforeRecovery checks that a stalled mempool recovery
// does not delay forwarding, and that recovery still completes afterwards.
func TestForwardCompactBlockBeforeRecovery(t *testing.T) {
	reactors, leakedSwitches := testBlockPropReactors(3, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, leakedSwitches)
	// n2 sends the compact block to n1, which should forward it to n3.
	n1, n2, n3 := reactors[0], reactors[1], reactors[2]

	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, ps, block, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, _, _ := compactBlockFor(t, prop, ps, metaData)

	// n1 has the block's txs, but its recovery is stuck until released.
	release := make(chan struct{})
	n1.mempool = &blockingMempool{mockMempool: mempoolWith(block.Txs), release: release}

	handled := make(chan struct{})
	go func() {
		defer close(handled)
		n1.handleCompactBlock(cb, n2.self, false)
	}()

	// n3 gets the compact block while n1 is still stuck.
	require.Eventually(t, hasProposalFn(n3), 5*time.Second, 10*time.Millisecond)

	// once released, n1 still recovers parts from its mempool.
	close(release)
	<-handled
	_, parts, _ := n1.GetProposal(1, 0)
	require.NotZero(t, parts.Count())
}

// TestForwardCompactBlockFromManyPeers delivers the same compact block to a
// node from every peer at once and checks it is forwarded and handed to
// consensus once, whatever local recovery does.
func TestForwardCompactBlockFromManyPeers(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	tests := []struct {
		name string
		// mempool builds n1's mempool from the block's txs.
		mempool   func(txs types.Txs) Mempool
		recovered bool
	}{
		{
			name:      "mempool hit",
			mempool:   func(txs types.Txs) Mempool { return mempoolWith(txs) },
			recovered: true,
		},
		{
			name:    "mempool miss",
			mempool: func(types.Txs) Mempool { return mempoolWith(nil) },
		},
		{
			name:    "corrupt mempool",
			mempool: corruptMempool,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reactors, leakedSwitches := testBlockPropReactors(5, defaultTestP2PConf())
			stopSwitchesOnCleanup(t, leakedSwitches)
			n1, peers := reactors[0], reactors[1:]

			prop, ps, block, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
			cb, _, _ := compactBlockFor(t, prop, ps, metaData)
			n1.mempool = tt.mempool(block.Txs)

			// every peer delivers the same compact block at the same time.
			var wg sync.WaitGroup
			for _, p := range peers {
				wg.Go(func() { n1.handleCompactBlock(cb, p.self, false) })
			}
			wg.Wait()

			// consensus sees the proposal exactly once.
			require.Len(t, n1.proposalChan, 1)

			// every peer ends up with the compact block.
			for _, p := range peers {
				require.Eventually(t, hasProposalFn(p), 5*time.Second, 10*time.Millisecond)
			}

			_, parts, _ := n1.GetProposal(1, 0)
			require.Equal(t, tt.recovered, parts.Count() > 0)
		})
	}
}

// TestHandleCompactBlockForwarding checks that only a valid, unseen compact
// block is forwarded to peers.
func TestHandleCompactBlockForwarding(t *testing.T) {
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })

	tests := []struct {
		name string
		// setup makes the compact block unacceptable to n1.
		setup     func(n1 *Reactor, cb *proptypes.CompactBlock)
		forwarded bool
	}{
		{
			name:      "valid",
			setup:     func(*Reactor, *proptypes.CompactBlock) {},
			forwarded: true,
		},
		{
			name:  "invalid signature",
			setup: func(_ *Reactor, cb *proptypes.CompactBlock) { cb.Proposal.Signature = cmtrand.Bytes(64) },
		},
		{
			name:  "stale height",
			setup: func(n1 *Reactor, _ *proptypes.CompactBlock) { n1.Prune(2) },
		},
		{
			name:  "duplicate",
			setup: func(n1 *Reactor, cb *proptypes.CompactBlock) { require.True(t, n1.AddProposal(cb)) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reactors, leakedSwitches := testBlockPropReactors(3, defaultTestP2PConf())
			stopSwitchesOnCleanup(t, leakedSwitches)
			// n2 sends the compact block to n1, which forwards it to n3 only if valid.
			n1, n2, n3 := reactors[0], reactors[1], reactors[2]
			// the peers connect in the background; n3 must know n1 before anything is sent.
			require.Eventually(t, func() bool { return n3.getPeer(n1.self) != nil }, 5*time.Second, 10*time.Millisecond)

			cb, _, _, _ := testCompactBlock(t, sm, pv, 1, 0)
			tt.setup(n1, cb)
			n1.handleCompactBlock(cb, n2.self, false)

			received := receivedCompactBlockFn(n3, n1)
			if tt.forwarded {
				require.Eventually(t, received, 5*time.Second, 10*time.Millisecond)
			} else {
				require.Never(t, received, 500*time.Millisecond, 10*time.Millisecond)
			}
		})
	}
}

// receivedCompactBlockFn reports whether dst has received the compact block
// for height 1, round 0 from src. dst caches compact blocks it rejects, so this
// also catches a forwarded block that fails its validation. A removed src has
// no cache left, so it counts as not received.
func receivedCompactBlockFn(dst, src *Reactor) func() bool {
	return func() bool {
		if hasProposalFn(dst)() {
			return true
		}
		p := dst.getPeer(src.self)
		return p != nil && p.GetUnverifiedProposal(1) != nil
	}
}

// TestReceivedCompactBlockFnRemovedPeer checks that receivedCompactBlockFn does
// not panic after dst removes src. require.Never can run the condition once
// more after it returns, while cleanup stops the switches.
func TestReceivedCompactBlockFnRemovedPeer(t *testing.T) {
	reactors, leakedSwitches := testBlockPropReactors(2, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, leakedSwitches)
	dst, src := reactors[0], reactors[1]
	dst.RemovePeer(dst.getPeer(src.self).peer, nil)

	require.False(t, receivedCompactBlockFn(dst, src)())
}

// hasProposalFn reports whether r has stored the proposal for height 1, round 0.
func hasProposalFn(r *Reactor) func() bool {
	return func() bool {
		_, _, has := r.GetProposal(1, 0)
		return has
	}
}

// mempoolWith returns a mempool holding txs.
func mempoolWith(txs types.Txs) *mockMempool {
	pool := &mockMempool{txs: make(map[types.TxKey]*types.CachedTx)}
	for _, tx := range txs {
		pool.AddTx(tx)
	}
	return pool
}

// corruptMempool returns a mempool holding random bytes under each tx's key.
func corruptMempool(txs types.Txs) Mempool {
	pool := mempoolWith(nil)
	for _, tx := range txs {
		pool.txs[tx.Key()] = &types.CachedTx{Tx: cmtrand.Bytes(len(tx))}
	}
	return pool
}

// blockingMempool blocks every lookup until release is closed.
type blockingMempool struct {
	*mockMempool
	release chan struct{}
}

func (m *blockingMempool) GetTxByKey(key types.TxKey) (*types.CachedTx, bool) {
	<-m.release
	return m.mockMempool.GetTxByKey(key)
}
