package cat

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/mempool"
	cmttypes "github.com/cometbft/cometbft/types"
)

// These tests check a rule for every tx T that ReapMaxBytesMaxGas returns:
//
//  1. Every pool tx that a signer of T signed with a lower sequence is ahead
//     of T.
//  2. No tx of its signers that is in a higher execution group is ahead of
//     it.

// signature is one signer of a tx and the sequence it signed with.
type signature struct {
	address  string
	sequence uint64
}

// signaturesOf returns the sender and the cosigners of a tx.
func signaturesOf(wtx *wrappedTx) []signature {
	var signatures []signature
	if len(wtx.sender) > 0 {
		signatures = append(signatures, signature{address: string(wtx.sender), sequence: wtx.sequence})
	}
	for _, cosigner := range wtx.cosigners {
		signatures = append(signatures, signature{address: string(cosigner.Address), sequence: cosigner.Sequence})
	}
	return signatures
}

// signedTx is a tx in the pool and the sequence one signer signed it with.
type signedTx struct {
	wtx      *wrappedTx
	sequence uint64
}

// reapRuleViolation describes the first break of parts 1 and 2 of the rule in
// reaped, or returns an empty string.
func reapRuleViolation(poolTxs []*wrappedTx, reaped []*cmttypes.CachedTx) string {
	inPool := make(map[cmttypes.TxKey]*wrappedTx, len(poolTxs))
	txsBySigner := make(map[string][]signedTx)
	for _, wtx := range poolTxs {
		inPool[wtx.key()] = wtx
		for _, sig := range signaturesOf(wtx) {
			txsBySigner[sig.address] = append(txsBySigner[sig.address], signedTx{wtx: wtx, sequence: sig.sequence})
		}
	}

	position := make(map[cmttypes.TxKey]int, len(reaped))
	for i, tx := range reaped {
		if _, isInPool := inPool[tx.Key()]; !isInPool {
			return fmt.Sprintf("reaped %q, which is not in the pool", tx.Tx)
		}
		if _, isDuplicate := position[tx.Key()]; isDuplicate {
			return fmt.Sprintf("reaped %q twice", tx.Tx)
		}
		position[tx.Key()] = i
	}

	for i, tx := range reaped {
		wtx := inPool[tx.Key()]
		for _, sig := range signaturesOf(wtx) {
			for _, other := range txsBySigner[sig.address] {
				if other.wtx == wtx {
					continue
				}
				otherPosition, otherReaped := position[other.wtx.key()]
				if other.sequence < sig.sequence && (!otherReaped || otherPosition > i) {
					return fmt.Sprintf("%q is reaped but %q, which %s signed with a lower sequence, is not ahead of it",
						tx.Tx, other.wtx.tx.Tx, sig.address)
				}
				if other.wtx.executionGroup > wtx.executionGroup && otherReaped && otherPosition < i {
					return fmt.Sprintf("%q is reaped after %q of its signer %s, which is in a higher execution group",
						tx.Tx, other.wtx.tx.Tx, sig.address)
				}
			}
		}
	}
	return ""
}

// reapChecked reaps without a size limit, requires parts 1 and 2 of the rule,
// and returns the names of the reaped txs.
func reapChecked(t *testing.T, txmp *TxPool, names map[cmttypes.TxKey]string) []string {
	t.Helper()
	reaped := txmp.ReapMaxBytesMaxGas(-1, -1)
	require.Empty(t, reapRuleViolation(txmp.store.getOrderedTxs(), reaped))
	out := make([]string, 0, len(reaped))
	for _, tx := range reaped {
		out = append(out, names[tx.Key()])
	}
	return out
}

// cosignedBy returns the cosigners of a tx with one cosigner.
func cosignedBy(signer string, sequence uint64) []abci.TxSigner {
	return []abci.TxSigner{{Address: []byte(signer), Sequence: sequence}}
}

func TestReapOrderWithCosigners(t *testing.T) {
	gas := func(sdkGas uint64) abci.TxUsage { return abci.TxUsage{SdkGas: sdkGas} }
	bobAndCarol := []abci.TxSigner{
		{Address: []byte("bob"), Sequence: 2},
		{Address: []byte("carol"), Sequence: 2},
	}

	testCases := []struct {
		name string
		// txs are listed by decreasing priority, which is the order the reap
		// reaches their sets in.
		txs       []reapTestTx
		maxSdkGas uint64 // 0 means no limit
		want      []string
	}{
		// Txs that have to wait.
		{
			// Reaped first, bob-2 would use up the sdk gas limit.
			name: "own tx waits for the cosigned tx it follows",
			txs: []reapTestTx{
				{name: "bob-2", signer: "bob", sequence: 2, priority: 30, usage: gas(100)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 20, usage: gas(1)},
				{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, usage: gas(1), cosigners: cosignedBy("bob", 1)},
			},
			maxSdkGas: 100,
			want:      []string{"carol-1", "alice-bob-1"},
		},
		{
			name: "cosigned tx waits for the own tx of its cosigner",
			txs: []reapTestTx{
				{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 30, usage: gas(100), cosigners: cosignedBy("bob", 2)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 20, usage: gas(1)},
				{name: "bob-1", signer: "bob", sequence: 1, priority: 10, usage: gas(1)},
			},
			maxSdkGas: 100,
			want:      []string{"carol-1", "bob-1"},
		},
		{
			name: "cosigned tx waits for an own tx of its cosigner that does not fit",
			txs: []reapTestTx{
				{name: "dave-1", signer: "dave", sequence: 1, priority: 40, usage: gas(1)},
				{name: "bob-1", signer: "bob", sequence: 1, priority: 30, usage: gas(100)},
				{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 10, usage: gas(1), cosigners: cosignedBy("bob", 2)},
			},
			maxSdkGas: 100,
			want:      []string{"dave-1"},
		},
		{
			name: "later tx of the sender waits with the tx that waits",
			txs: []reapTestTx{
				{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 2)},
				{name: "alice-2", signer: "alice", sequence: 2, priority: 30},
				{name: "bob-1", signer: "bob", sequence: 1, priority: 10},
			},
			want: []string{"bob-1"},
		},
		{
			name: "chain of cosigned txs whose first tx comes last",
			txs: []reapTestTx{
				{name: "carol-bob-2", signer: "carol", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 2)},
				{name: "bob-3", signer: "bob", sequence: 3, priority: 20},
				{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 1)},
			},
			want: []string{"alice-bob-1"},
		},
		{
			name: "tx waits while one of its cosigners has an earlier tx",
			txs: []reapTestTx{
				{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
				{name: "alice-bob-carol", signer: "alice", sequence: 1, priority: 20, cosigners: bobAndCarol},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
			},
			want: []string{"bob-1", "carol-1"},
		},
		{
			// A block runs the BlobTx after bob-sdk-2, whose sequence would
			// then be too high.
			name: "sdk tx waits for the block after a cosigned BlobTx",
			txs: []reapTestTx{
				{name: "alice-bob-blob-1", signer: "alice", sequence: 1, priority: 30, executionGroup: blobGroup, cosigners: cosignedBy("bob", 1)},
				{name: "bob-sdk-2", signer: "bob", sequence: 2, priority: 20, usage: gas(100)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10, usage: gas(1)},
			},
			maxSdkGas: 100,
			want:      []string{"alice-bob-blob-1", "carol-1"},
		},
		{
			// The app runs BlobTxs before PayForFibre txs, which is bob's
			// sequence order here.
			name: "cosigned PayForFibre tx that follows a BlobTx of its cosigner",
			txs: []reapTestTx{
				{name: "bob-blob-1", signer: "bob", sequence: 1, priority: 30, executionGroup: blobGroup},
				{name: "alice-bob-pff-2", signer: "alice", sequence: 1, priority: 20, executionGroup: pffGroup, cosigners: cosignedBy("bob", 2)},
			},
			want: []string{"bob-blob-1", "alice-bob-pff-2"},
		},
		{
			name: "cosigned BlobTx waits for the block after a PayForFibre tx of its cosigner",
			txs: []reapTestTx{
				{name: "bob-pff-1", signer: "bob", sequence: 1, priority: 30, executionGroup: pffGroup},
				{name: "alice-bob-blob-2", signer: "alice", sequence: 1, priority: 20, executionGroup: blobGroup, cosigners: cosignedBy("bob", 2)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
			},
			want: []string{"bob-pff-1", "carol-1"},
		},
		{
			name: "cosigned sdk tx waits for the block after a BlobTx of its cosigner",
			txs: []reapTestTx{
				{name: "bob-blob-1", signer: "bob", sequence: 1, priority: 30, executionGroup: blobGroup},
				{name: "alice-bob-sdk-2", signer: "alice", sequence: 1, priority: 20, usage: gas(100), cosigners: cosignedBy("bob", 2)},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 10, usage: gas(1)},
			},
			maxSdkGas: 100,
			want:      []string{"bob-blob-1", "carol-1"},
		},

		// Txs that must not be held back.
		{
			name: "own txs after the cosigned tx they follow",
			txs: []reapTestTx{
				{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
				{name: "bob-2", signer: "bob", sequence: 2, priority: 10},
				{name: "bob-3", signer: "bob", sequence: 3, priority: 10},
			},
			want: []string{"alice-bob-1", "bob-2", "bob-3"},
		},
		{
			name: "cosigned tx after the own tx of its cosigner",
			txs: []reapTestTx{
				{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
				{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 2)},
			},
			want: []string{"bob-1", "alice-bob-2"},
		},
		{
			name: "chain of cosigned txs in order",
			txs: []reapTestTx{
				{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
				{name: "carol-bob-2", signer: "carol", sequence: 1, priority: 20, cosigners: cosignedBy("bob", 2)},
				{name: "bob-3", signer: "bob", sequence: 3, priority: 10},
			},
			want: []string{"alice-bob-1", "carol-bob-2", "bob-3"},
		},
		{
			// bob pays the fee of each of alice's txs.
			name: "txs of the same two signers in one set",
			txs: []reapTestTx{
				{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 5)},
				{name: "alice-bob-2", signer: "alice", sequence: 2, priority: 10, cosigners: cosignedBy("bob", 6)},
				{name: "alice-bob-3", signer: "alice", sequence: 3, priority: 10, cosigners: cosignedBy("bob", 7)},
			},
			want: []string{"alice-bob-1", "alice-bob-2", "alice-bob-3"},
		},
		{
			name: "tx after the earlier txs of all its cosigners",
			txs: []reapTestTx{
				{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
				{name: "carol-1", signer: "carol", sequence: 1, priority: 25},
				{name: "alice-bob-carol", signer: "alice", sequence: 1, priority: 20, cosigners: bobAndCarol},
			},
			want: []string{"bob-1", "carol-1", "alice-bob-carol"},
		},
		{
			// A block runs sdk txs before BlobTxs, which is bob's sequence
			// order here.
			name: "BlobTxs that follow a cosigned sdk tx",
			txs: []reapTestTx{
				{name: "alice-bob-sdk-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
				{name: "bob-blob-2", signer: "bob", sequence: 2, priority: 20, executionGroup: blobGroup},
				{name: "carol-bob-blob-3", signer: "carol", sequence: 1, priority: 10, executionGroup: blobGroup, cosigners: cosignedBy("bob", 3)},
			},
			want: []string{"alice-bob-sdk-1", "bob-blob-2", "carol-bob-blob-3"},
		},
		{
			name: "cosigner that is the sender",
			txs: []reapTestTx{
				{name: "alice-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("alice", 1)},
				{name: "alice-2", signer: "alice", sequence: 2, priority: 10},
			},
			want: []string{"alice-1", "alice-2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			txmp, names := newReapTestPool(t, tc.txs)
			txmp.SetBlockLimits(abci.BlockLimits{MaxSdkGas: tc.maxSdkGas})
			require.ElementsMatch(t, tc.want, reapChecked(t, txmp, names))
		})
	}
}

func TestReapStopsWaitingOnceCosignedTxIsGone(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-2", signer: "bob", sequence: 2, priority: 30},
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 1)},
	}
	cosignedKey := cmttypes.Tx("alice-bob-1").Key()
	// addBobAgain puts bob-2 back after every tx was dropped from the store.
	addBobAgain := func(t *testing.T, txmp *TxPool) {
		t.Helper()
		bob := newWrappedTx(cmttypes.Tx("bob-2").ToCachedTx(), 1, 1, 30, []byte("bob"), 2, false)
		require.True(t, txmp.store.set(bob))
	}

	t.Run("remove", func(t *testing.T) {
		txmp, names := newReapTestPool(t, txs)
		require.True(t, txmp.store.remove(cosignedKey))
		require.Equal(t, []string{"bob-2"}, reapChecked(t, txmp, names))
	})

	t.Run("purge expired", func(t *testing.T) {
		txmp, names := newReapTestPool(t, txs)
		// Every tx was added at height 1.
		_, purged := txmp.store.purgeExpiredTxs(2, time.Time{})
		require.Equal(t, 2, purged)
		require.Empty(t, reapChecked(t, txmp, names))
		addBobAgain(t, txmp)
		require.Equal(t, []string{"bob-2"}, reapChecked(t, txmp, names))
	})

	t.Run("reset", func(t *testing.T) {
		txmp, names := newReapTestPool(t, txs)
		txmp.store.reset()
		require.Empty(t, reapChecked(t, txmp, names))
		addBobAgain(t, txmp)
		require.Equal(t, []string{"bob-2"}, reapChecked(t, txmp, names))
	})
}

func TestPoolStoresCosignersFromCheckTx(t *testing.T) {
	txmp := setup(t, 0)

	cosignedTx := cmttypes.Tx(testCosignedSenderPrefix + "=key=1")
	require.NoError(t, txmp.CheckTx(cosignedTx, nil, mempool.TxInfo{}))
	wtx := txmp.store.get(cosignedTx.Key())
	require.NotNil(t, wtx)
	require.Equal(t, []abci.TxSigner{testTxCosigner}, wtx.cosigners)

	plainTx := newDefaultTx("plain")
	require.NoError(t, txmp.CheckTx(plainTx, nil, mempool.TxInfo{}))
	wtx = txmp.store.get(plainTx.Key())
	require.NotNil(t, wtx)
	require.Empty(t, wtx.cosigners)
}
