package state_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	abcimocks "github.com/cometbft/cometbft/abci/types/mocks"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/libs/log"
	mpmocks "github.com/cometbft/cometbft/mempool/mocks"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/state/mocks"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAValidatorPersistence(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	params := types.DefaultConsensusParams()
	params.Validator.PubKeyTypes = append(params.Validator.PubKeyTypes, mldsa65.KeyType)

	state, err := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID:         "pq-store",
		ConsensusParams: params,
		Validators:      []types.GenesisValidator{{PubKey: key.PubKey(), Power: 10}},
	})
	require.NoError(t, err)

	db := dbm.NewMemDB()
	defer db.Close()
	stateStore := sm.NewStore(db, sm.StoreOptions{})
	require.NoError(t, stateStore.Save(state))

	stateStore = sm.NewStore(db, sm.StoreOptions{})
	restored, err := stateStore.Load()
	require.NoError(t, err)
	require.Equal(t, state.Validators.Hash(), restored.Validators.Hash())

	for _, height := range []int64{1, 2} {
		vals, err := stateStore.LoadValidators(height)
		require.NoError(t, err)
		require.Equal(t, state.Validators.Hash(), vals.Hash())
		require.Equal(t, key.PubKey().Bytes(), vals.Validators[0].PubKey.Bytes())
	}
}

func TestMLDSACommitReserveBudgets(t *testing.T) {
	for _, maxBytes := range []int64{
		types.ReducedMaxBlockSizeBytes,
		types.DefaultBlockParams().MaxBytes,
		types.DefaultMaxBlockSizeBytes,
	} {
		t.Run(fmt.Sprint(maxBytes), func(t *testing.T) {
			const count = 100
			state, db, privVals := makeState(count, 2) // all Ed25519 still pays the larger reserve
			defer db.Close()

			state.ConsensusParams.Block.MaxBytes = maxBytes
			stateStore := sm.NewStore(db, sm.StoreOptions{})

			noEvidence := types.MaxDataBytesNoEvidence(maxBytes, count)
			oldBudget := maxBytes - types.MaxOverheadForBlock - types.MaxHeaderBytes - (91 + 111*count)
			require.EqualValues(t, 324700, oldBudget-noEvidence)
			require.Positive(t, noEvidence)
			// These block sizes use a four-byte transaction length varint plus its tag.
			tx := types.Tx(make([]byte, noEvidence-5))
			require.Equal(t, noEvidence, types.ComputeProtoSizeForTxs([]types.Tx{tx}))
			require.NoError(t, sm.TxPreCheck(state)(tx.ToCachedTx()))
			require.Error(t, sm.TxPreCheck(state)(types.Tx(make([]byte, len(tx)+1)).ToCachedTx()))

			evidence, err := types.NewMockDuplicateVoteEvidence(1, time.Unix(100, 0).UTC(), chainID)
			require.NoError(t, err)
			evidenceData := types.EvidenceData{Evidence: []types.Evidence{evidence}}
			evidenceBytes := evidenceData.ByteSize()
			budget := types.MaxDataBytes(maxBytes, evidenceBytes, count)
			require.Equal(t, noEvidence-evidenceBytes, budget)

			evpool := &mocks.EvidencePool{}
			evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{evidence}, evidenceBytes)

			mp := &mpmocks.Mempool{}
			mp.On("ReapMaxBytesMaxGas", budget+budget/4, state.ConsensusParams.Block.MaxGas).Return([]*types.CachedTx{})

			app := &abcimocks.Application{}
			response := &abci.ResponsePrepareProposal{Txs: [][]byte{make([]byte, budget-5)}}
			app.On("PrepareProposal", mock.Anything, mock.MatchedBy(func(req *abci.RequestPrepareProposal) bool {
				return req.MaxTxBytes == budget && len(req.Misbehavior) == 1
			})).Return(response, nil)

			proxyApp := proxy.NewAppConns(proxy.NewLocalClientCreator(app), proxy.NopMetrics())
			require.NoError(t, proxyApp.Start())
			defer proxyApp.Stop() //nolint:errcheck // test cleanup

			blockStore := store.NewBlockStore(dbm.NewMemDB())
			defer blockStore.Close()

			exec := sm.NewBlockExecutor(stateStore, log.TestingLogger(), proxyApp.Consensus(), mp, evpool, blockStore)

			commit, _, err := makeValidCommit(1, types.BlockID{}, state.Validators, privVals)
			require.NoError(t, err)
			proposer, _ := state.Validators.GetByIndex(0)
			block, _, err := exec.CreateProposalBlock(context.Background(), 2, state, commit, proposer)
			require.NoError(t, err)

			pb, err := block.ToProto()
			require.NoError(t, err)
			raw, err := pb.Marshal()
			require.NoError(t, err)
			require.LessOrEqual(t, int64(len(raw)), maxBytes)

			require.Equal(t, budget, types.ComputeProtoSizeForTxs(types.Txs{types.Tx(response.Txs[0])}))

			response.Txs[0] = append(response.Txs[0], 0)
			_, _, err = exec.CreateProposalBlock(context.Background(), 2, state, commit, proposer)
			require.Error(t, err)

			app.AssertExpectations(t)
			mp.AssertExpectations(t)

			t.Logf(
				"block=%d commit reserve=%d mempool=%d proposal=%d evidence=%d",
				maxBytes, types.MaxCommitBytes(count), noEvidence, budget, evidenceBytes,
			)
		})
	}
}
