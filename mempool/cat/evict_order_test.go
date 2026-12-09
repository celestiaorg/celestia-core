package cat

import (
	"testing"

	"github.com/stretchr/testify/require"

	cmttypes "github.com/cometbft/cometbft/types"
)

// addEvictTestTx adds a tx to the pool the way a passed CheckTx does.
func addEvictTestTx(txmp *TxPool, tx reapTestTx) error {
	wtx := newWrappedTx(cmttypes.Tx(tx.name).ToCachedTx(), 1, 1, tx.priority, []byte(tx.signer), tx.sequence, false)
	wtx.cosigners = tx.cosigners
	return txmp.addNewTransaction(wtx)
}

func poolTxNames(txmp *TxPool) []string {
	poolTxs := txmp.store.getOrderedTxs()
	names := make([]string, 0, len(poolTxs))
	for _, wtx := range poolTxs {
		names = append(names, string(wtx.tx.Tx))
	}
	return names
}

func TestEvictionLeavesNoSequenceGapForCosigners(t *testing.T) {
	testCases := []struct {
		name string
		// poolTxs fill the pool.
		poolTxs []reapTestTx
		// newTx arrives when the pool is full.
		newTx        reapTestTx
		wantRejected bool
		wantPool     []string
	}{
		{
			name: "cosigned tx goes with the earlier own tx of its cosigner",
			poolTxs: []reapTestTx{
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
				{name: "alice-carol-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("carol", 2)},
			},
			newTx:    reapTestTx{name: "dave-1", signer: "dave", sequence: 1, priority: 20},
			wantPool: []string{"dave-1"},
		},
		{
			name: "own tx goes with the earlier cosigned tx of its sender",
			poolTxs: []reapTestTx{
				{name: "alice-carol-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("carol", 1)},
				{name: "carol-2", signer: "carol", sequence: 2, priority: 30},
			},
			newTx:    reapTestTx{name: "dave-1", signer: "dave", sequence: 1, priority: 20},
			wantPool: []string{"dave-1"},
		},
		{
			name: "later txs go across a chain of signers",
			poolTxs: []reapTestTx{
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
				{name: "alice-carol-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("carol", 2)},
				{name: "alice-2", signer: "alice", sequence: 2, priority: 30},
				{name: "bob-alice-3", signer: "bob", sequence: 1, priority: 40, cosigners: cosignedBy("alice", 3)},
				{name: "erin-1", signer: "erin", sequence: 1, priority: 50},
			},
			newTx:    reapTestTx{name: "dave-1", signer: "dave", sequence: 1, priority: 20},
			wantPool: []string{"erin-1", "dave-1"},
		},
		{
			name: "earlier txs of the signers stay",
			poolTxs: []reapTestTx{
				{name: "alice-carol-2", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("carol", 2)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 30},
			},
			newTx:    reapTestTx{name: "dave-1", signer: "dave", sequence: 1, priority: 20},
			wantPool: []string{"carol-1", "dave-1"},
		},
		{
			name: "new tx does not evict the earlier tx of its cosigner",
			poolTxs: []reapTestTx{
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
				{name: "erin-1", signer: "erin", sequence: 1, priority: 50},
			},
			newTx:        reapTestTx{name: "alice-carol-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("carol", 2)},
			wantRejected: true,
			wantPool:     []string{"erin-1", "carol-1"},
		},
		{
			name: "new tx does not evict a tx it needs through another signer",
			poolTxs: []reapTestTx{
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
				{name: "bob-carol-2", signer: "bob", sequence: 1, priority: 50, cosigners: cosignedBy("carol", 2)},
			},
			newTx:        reapTestTx{name: "bob-2", signer: "bob", sequence: 2, priority: 50},
			wantRejected: true,
			wantPool:     []string{"bob-carol-2", "carol-1"},
		},
		{
			name: "txs without cosigners are evicted as before",
			poolTxs: []reapTestTx{
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
				{name: "alice-1", signer: "alice", sequence: 1, priority: 30},
			},
			newTx:    reapTestTx{name: "dave-1", signer: "dave", sequence: 1, priority: 20},
			wantPool: []string{"alice-1", "dave-1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			txmp := setup(t, 1000)
			txmp.config.Size = len(tc.poolTxs)
			for _, tx := range tc.poolTxs {
				require.NoError(t, addEvictTestTx(txmp, tx))
			}

			err := addEvictTestTx(txmp, tc.newTx)
			if tc.wantRejected {
				require.ErrorContains(t, err, "mempool is full")
			} else {
				require.NoError(t, err)
			}
			require.ElementsMatch(t, tc.wantPool, poolTxNames(txmp))

			// Every tx that is gone was evicted, and a reap keeps the
			// sequence order of what is left.
			for _, tx := range tc.poolTxs {
				key := cmttypes.Tx(tx.name).Key()
				require.NotEqual(t, txmp.Has(key), txmp.WasRecentlyEvicted(key), tx.name)
			}
			require.Empty(t, reapRuleViolation(txmp.store.getOrderedTxs(), txmp.ReapMaxBytesMaxGas(-1, -1)))
		})
	}
}
