package cat

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/mempool"
	cmttypes "github.com/cometbft/cometbft/types"
)

// cosignedBy returns the cosigners of a tx that one other signer signed.
func cosignedBy(signer string, sequence uint64) []abci.TxSigner {
	return []abci.TxSigner{{Address: []byte(signer), Sequence: sequence}}
}

func TestReapOrderIsNilWithoutCosignedTxs(t *testing.T) {
	txmp, _ := newReapTestPool(t, []reapTestTx{
		{name: "alice-1", signer: "alice", sequence: 1, priority: 10},
	})
	txmp.store.processOrderedTxSetsForReap(func(_ []*txSet, order *reapOrder) {
		require.Nil(t, order)
	})
}

func TestReapWaitsForCosignedTxOfSender(t *testing.T) {
	// alice and bob both signed alice-bob-1, which is in alice's set. bob's own
	// tx has the next sequence of bob, so it is only valid after alice-bob-1.
	// bob's set comes first. His tx must not be reaped ahead of alice-bob-1,
	// or it would use up the whole sdk gas limit and keep the others out.
	txs := []reapTestTx{
		{name: "bob-2", signer: "bob", sequence: 2, priority: 30, usage: abci.TxUsage{SdkGas: 100}},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 20, usage: abci.TxUsage{SdkGas: 1}},
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, usage: abci.TxUsage{SdkGas: 1}, cosigners: cosignedBy("bob", 1)},
	}
	txmp, names := newReapTestPool(t, txs)
	txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: 100})

	require.Equal(t, []string{"carol-1", "alice-bob-1"}, reapedNames(txmp, names, -1))
}

func TestReapWaitsForCosignedTxOfSenderWithoutLimits(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-2", signer: "bob", sequence: 2, priority: 30},
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 1)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"alice-bob-1"}, reapedNames(txmp, names, -1))
}

func TestReapTakesTxAfterTheCosignedTxItFollows(t *testing.T) {
	// alice's set comes first, so alice-bob-1 is reaped before bob's tx and
	// both fit in one block.
	txs := []reapTestTx{
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
		{name: "bob-2", signer: "bob", sequence: 2, priority: 10},
		{name: "bob-3", signer: "bob", sequence: 3, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"alice-bob-1", "bob-2", "bob-3"}, reapedNames(txmp, names, -1))
}

func TestReapWaitsForOwnTxOfCosigner(t *testing.T) {
	// bob signed alice-bob-2 with the sequence after the one of his own tx.
	// alice's set comes first, but her tx is only valid after bob-1.
	txs := []reapTestTx{
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 30, usage: abci.TxUsage{SdkGas: 100}, cosigners: cosignedBy("bob", 2)},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 20, usage: abci.TxUsage{SdkGas: 1}},
		{name: "bob-1", signer: "bob", sequence: 1, priority: 10, usage: abci.TxUsage{SdkGas: 1}},
	}
	txmp, names := newReapTestPool(t, txs)
	txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: 100})

	require.Equal(t, []string{"carol-1", "bob-1"}, reapedNames(txmp, names, -1))
}

func TestReapTakesCosignedTxAfterOwnTxOfCosigner(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 2)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"bob-1", "alice-bob-2"}, reapedNames(txmp, names, -1))
}

func TestReapWaitsForOwnTxOfCosignerThatDoesNotFit(t *testing.T) {
	// bob's set comes first, but bob-1 does not fit, so alice-bob-2 has to
	// wait even though bob's set was already visited.
	txs := []reapTestTx{
		{name: "dave-1", signer: "dave", sequence: 1, priority: 40, usage: abci.TxUsage{SdkGas: 1}},
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30, usage: abci.TxUsage{SdkGas: 100}},
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 10, usage: abci.TxUsage{SdkGas: 1}, cosigners: cosignedBy("bob", 2)},
	}
	txmp, names := newReapTestPool(t, txs)
	txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: 100})

	require.Equal(t, []string{"dave-1"}, reapedNames(txmp, names, -1))
}

func TestReapWaitingTxEndsItsSignersTxs(t *testing.T) {
	// alice-bob-2 has to wait for bob-1, whose set comes last. alice's later
	// tx is not reaped either: it would leave a sequence gap.
	txs := []reapTestTx{
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 2)},
		{name: "alice-2", signer: "alice", sequence: 2, priority: 30},
		{name: "bob-1", signer: "bob", sequence: 1, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"bob-1"}, reapedNames(txmp, names, -1))
}

func TestReapOrdersChainOfCosignedTxs(t *testing.T) {
	// bob signed three txs in three sets, with sequences 1, 2 and 3.
	chain := func(alicePriority, carolPriority, bobPriority int64) []reapTestTx {
		return []reapTestTx{
			{name: "alice-bob-1", signer: "alice", sequence: 1, priority: alicePriority, cosigners: cosignedBy("bob", 1)},
			{name: "carol-bob-2", signer: "carol", sequence: 1, priority: carolPriority, cosigners: cosignedBy("bob", 2)},
			{name: "bob-3", signer: "bob", sequence: 3, priority: bobPriority},
		}
	}

	t.Run("sets in the order of the sequences", func(t *testing.T) {
		txmp, names := newReapTestPool(t, chain(30, 20, 10))
		require.Equal(t, []string{"alice-bob-1", "carol-bob-2", "bob-3"}, reapedNames(txmp, names, -1))
	})

	t.Run("first of the chain comes last", func(t *testing.T) {
		txmp, names := newReapTestPool(t, chain(10, 30, 20))
		require.Equal(t, []string{"alice-bob-1"}, reapedNames(txmp, names, -1))
	})

	t.Run("last of the chain comes first", func(t *testing.T) {
		txmp, names := newReapTestPool(t, chain(20, 10, 30))
		require.Equal(t, []string{"alice-bob-1", "carol-bob-2"}, reapedNames(txmp, names, -1))
	})
}

func TestReapTakesTxsOfTheSameTwoSignersInOneSet(t *testing.T) {
	// alice sends and bob pays the fee, several times in a row. Every tx is in
	// alice's set, in the sequence order of both signers.
	txs := []reapTestTx{
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 5)},
		{name: "alice-bob-2", signer: "alice", sequence: 2, priority: 10, cosigners: cosignedBy("bob", 6)},
		{name: "alice-bob-3", signer: "alice", sequence: 3, priority: 10, cosigners: cosignedBy("bob", 7)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"alice-bob-1", "alice-bob-2", "alice-bob-3"}, reapedNames(txmp, names, -1))
}

func TestReapTakesTxWithSeveralCosigners(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
		{name: "alice-bob-carol", signer: "alice", sequence: 1, priority: 20, cosigners: []abci.TxSigner{
			{Address: []byte("bob"), Sequence: 2},
			{Address: []byte("carol"), Sequence: 2},
		}},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
	}

	t.Run("waits while one cosigner has an earlier tx", func(t *testing.T) {
		txmp, names := newReapTestPool(t, txs)
		require.Equal(t, []string{"bob-1", "carol-1"}, reapedNames(txmp, names, -1))
	})

	t.Run("is reaped after the earlier txs of all cosigners", func(t *testing.T) {
		txs := append([]reapTestTx{}, txs...)
		txs[2].priority = 25
		txmp, names := newReapTestPool(t, txs)
		require.Equal(t, []string{"bob-1", "carol-1", "alice-bob-carol"}, reapedNames(txmp, names, -1))
	})
}

func TestReapWaitsForBlockAfterCosignedBlobTx(t *testing.T) {
	// A block runs the BlobTx that alice and bob signed after bob's sdk tx, so
	// the sdk tx would have a sequence that is too high.
	txs := []reapTestTx{
		{name: "alice-bob-blob-1", signer: "alice", sequence: 1, priority: 30, isBlobTx: true, cosigners: cosignedBy("bob", 1)},
		{name: "bob-sdk-2", signer: "bob", sequence: 2, priority: 20, usage: abci.TxUsage{SdkGas: 100}},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 10, usage: abci.TxUsage{SdkGas: 1}},
	}
	txmp, names := newReapTestPool(t, txs)
	txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: 100})

	require.Equal(t, []string{"alice-bob-blob-1", "carol-1"}, reapedNames(txmp, names, -1))
}

func TestReapWaitsForBlockAfterBlobTxOfCosigner(t *testing.T) {
	// A block runs bob's BlobTx after the sdk tx that alice and bob signed.
	txs := []reapTestTx{
		{name: "bob-blob-1", signer: "bob", sequence: 1, priority: 30, isBlobTx: true},
		{name: "alice-bob-sdk-2", signer: "alice", sequence: 1, priority: 20, usage: abci.TxUsage{SdkGas: 100}, cosigners: cosignedBy("bob", 2)},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 10, usage: abci.TxUsage{SdkGas: 1}},
	}
	txmp, names := newReapTestPool(t, txs)
	txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: 100})

	require.Equal(t, []string{"bob-blob-1", "carol-1"}, reapedNames(txmp, names, -1))
}

func TestReapKeepsBlobTxsThatFollowCosignedTxs(t *testing.T) {
	// A block runs sdk txs first and then BlobTxs, which is also the sequence
	// order of bob here.
	txs := []reapTestTx{
		{name: "alice-bob-sdk-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
		{name: "bob-blob-2", signer: "bob", sequence: 2, priority: 20, isBlobTx: true},
		{name: "carol-bob-blob-3", signer: "carol", sequence: 1, priority: 10, isBlobTx: true, cosigners: cosignedBy("bob", 3)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"alice-bob-sdk-1", "bob-blob-2", "carol-bob-blob-3"}, reapedNames(txmp, names, -1))
}

func TestReapIgnoresCosignerThatIsTheSender(t *testing.T) {
	txs := []reapTestTx{
		{name: "alice-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("alice", 1)},
		{name: "alice-2", signer: "alice", sequence: 2, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Equal(t, []string{"alice-1", "alice-2"}, reapedNames(txmp, names, -1))
}

func TestReapStopsWaitingOnceCosignedTxIsRemoved(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-2", signer: "bob", sequence: 2, priority: 30},
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 1)},
	}
	cosignedKey := cmttypes.Tx("alice-bob-1").Key()

	t.Run("remove", func(t *testing.T) {
		txmp, names := newReapTestPool(t, txs)
		require.True(t, txmp.store.remove(cosignedKey))
		require.Empty(t, txmp.store.multiSignerTxs)
		require.Equal(t, []string{"bob-2"}, reapedNames(txmp, names, -1))
	})

	t.Run("purge expired", func(t *testing.T) {
		txmp, _ := newReapTestPool(t, txs)
		// Every tx was added at height 1.
		_, purged := txmp.store.purgeExpiredTxs(2, time.Time{})
		require.Equal(t, 2, purged)
		require.Empty(t, txmp.store.multiSignerTxs)
	})

	t.Run("reset", func(t *testing.T) {
		txmp, _ := newReapTestPool(t, txs)
		txmp.store.reset()
		require.Empty(t, txmp.store.multiSignerTxs)
	})
}

func TestPoolStoresCosignersFromCheckTx(t *testing.T) {
	txmp := setup(t, 0)

	cosignedTx := cmttypes.Tx(testCosignedSenderPrefix + "=key=1")
	require.NoError(t, txmp.CheckTx(cosignedTx, nil, mempool.TxInfo{}))
	wtx := txmp.store.get(cosignedTx.Key())
	require.NotNil(t, wtx)
	require.Equal(t, []abci.TxSigner{testTxCosigner}, wtx.cosigners)
	require.Len(t, txmp.store.multiSignerTxs, 1)

	plainTx := newDefaultTx("plain")
	require.NoError(t, txmp.CheckTx(plainTx, nil, mempool.TxInfo{}))
	wtx = txmp.store.get(plainTx.Key())
	require.NotNil(t, wtx)
	require.Empty(t, wtx.cosigners)
	require.Len(t, txmp.store.multiSignerTxs, 1)
}
