package state_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	cmtrand "github.com/cometbft/cometbft/libs/rand"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

func TestTxFilter(t *testing.T) {
	genDoc := randomGenesisDoc()
	// Keep 2164 bytes for encoded transactions after reserving the header and commit.
	genDoc.ConsensusParams.Block.MaxBytes = 2164 + types.MaxOverheadForBlock + types.MaxHeaderBytes + types.MaxCommitBytes(len(genDoc.Validators))
	genDoc.ConsensusParams.Evidence.MaxBytes = 1500

	// Max size of Txs is much smaller than size of block,
	// since we need to account for commits and evidence.
	testCases := []struct {
		tx    types.Tx
		isErr bool
	}{
		{types.Tx(cmtrand.Bytes(2161)), false},
		{types.Tx(cmtrand.Bytes(2162)), true},
		{types.Tx(cmtrand.Bytes(3000)), true},
	}

	for i, tc := range testCases {
		stateDB, err := dbm.NewDB("state", "memdb", os.TempDir())
		require.NoError(t, err)
		stateStore := sm.NewStore(stateDB, sm.StoreOptions{
			DiscardABCIResponses: false,
		})
		state, err := stateStore.LoadFromDBOrGenesisDoc(genDoc)
		require.NoError(t, err)

		f := sm.TxPreCheck(state)
		if tc.isErr {
			assert.NotNil(t, f(tc.tx.ToCachedTx()), "#%v", i)
		} else {
			assert.Nil(t, f(tc.tx.ToCachedTx()), "#%v", i)
		}
	}
}
