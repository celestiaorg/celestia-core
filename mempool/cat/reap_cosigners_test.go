package cat

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/mempool"
	cmttypes "github.com/cometbft/cometbft/types"
)

// The rule that these tests check, for every result of ReapMaxBytesMaxGas and
// every tx T in it:
//
//  1. Sequence order: for each signer of T (sender or cosigner), every tx in
//     the pool that this signer signed with a lower sequence is in the result
//     ahead of T.
//  2. BlobTx order: if T is not a BlobTx, no BlobTx signed by one of T's
//     signers is ahead of it in the result.
//  3. No change without cosigners: if no tx in the pool has cosigners, the
//     result is what the reap returned before cosigners existed.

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

// reapRuleViolation checks parts 1 and 2 of the rule for a reap of a pool that
// holds poolTxs. It returns a description of the first violation, or an empty
// string if there is none.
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
				if !wtx.isBlobTx && other.wtx.isBlobTx && otherReaped && otherPosition < i {
					return fmt.Sprintf("%q is not a BlobTx but the BlobTx %q of its signer %s is ahead of it",
						tx.Tx, other.wtx.tx.Tx, sig.address)
				}
			}
		}
	}
	return ""
}

// reapChecked reaps without a size limit, requires parts 1 and 2 of the rule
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

// cosignedBy returns the cosigners of a tx that one other signer signed.
func cosignedBy(signer string, sequence uint64) []abci.TxSigner {
	return []abci.TxSigner{{Address: []byte(signer), Sequence: sequence}}
}

// ---------------------------------------------------------------------------
// Tests of the problem. They fail without a solution.
// ---------------------------------------------------------------------------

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

	require.ElementsMatch(t, []string{"carol-1", "alice-bob-1"}, reapChecked(t, txmp, names))
}

func TestReapWaitsForCosignedTxOfSenderWithoutLimits(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-2", signer: "bob", sequence: 2, priority: 30},
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 1)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Contains(t, reapChecked(t, txmp, names), "alice-bob-1")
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

	require.ElementsMatch(t, []string{"carol-1", "bob-1"}, reapChecked(t, txmp, names))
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

	require.ElementsMatch(t, []string{"dave-1"}, reapChecked(t, txmp, names))
}

func TestReapWaitingTxDoesNotLeaveASequenceGap(t *testing.T) {
	// alice-bob-2 is only valid after bob-1, whose set comes last. alice's
	// later tx must not be reaped ahead of alice-bob-2.
	txs := []reapTestTx{
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 2)},
		{name: "alice-2", signer: "alice", sequence: 2, priority: 30},
		{name: "bob-1", signer: "bob", sequence: 1, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.Contains(t, reapChecked(t, txmp, names), "bob-1")
}

func TestReapOrdersChainOfCosignedTxsOutOfOrder(t *testing.T) {
	// bob signed three txs in three sets, with sequences 1, 2 and 3.
	chain := func(alicePriority, carolPriority, bobPriority int64) []reapTestTx {
		return []reapTestTx{
			{name: "alice-bob-1", signer: "alice", sequence: 1, priority: alicePriority, cosigners: cosignedBy("bob", 1)},
			{name: "carol-bob-2", signer: "carol", sequence: 1, priority: carolPriority, cosigners: cosignedBy("bob", 2)},
			{name: "bob-3", signer: "bob", sequence: 3, priority: bobPriority},
		}
	}

	t.Run("first of the chain comes last", func(t *testing.T) {
		txmp, names := newReapTestPool(t, chain(10, 30, 20))
		require.Contains(t, reapChecked(t, txmp, names), "alice-bob-1")
	})

	t.Run("last of the chain comes first", func(t *testing.T) {
		txmp, names := newReapTestPool(t, chain(20, 10, 30))
		require.Contains(t, reapChecked(t, txmp, names), "alice-bob-1")
	})
}

func TestReapWaitsWhileOneOfSeveralCosignersHasAnEarlierTx(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
		{name: "alice-bob-carol", signer: "alice", sequence: 1, priority: 20, cosigners: []abci.TxSigner{
			{Address: []byte("bob"), Sequence: 2},
			{Address: []byte("carol"), Sequence: 2},
		}},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	reaped := reapChecked(t, txmp, names)
	require.Contains(t, reaped, "bob-1")
	require.Contains(t, reaped, "carol-1")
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

	require.ElementsMatch(t, []string{"alice-bob-blob-1", "carol-1"}, reapChecked(t, txmp, names))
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

	require.ElementsMatch(t, []string{"bob-blob-1", "carol-1"}, reapChecked(t, txmp, names))
}

// ---------------------------------------------------------------------------
// Tests that a solution does not hold back txs it could reap. They pass
// without a solution and guard against one that waits too much.
// ---------------------------------------------------------------------------

func TestReapTakesTxAfterTheCosignedTxItFollows(t *testing.T) {
	// alice's set comes first, so alice-bob-1 is reaped before bob's txs and
	// all fit in one block.
	txs := []reapTestTx{
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
		{name: "bob-2", signer: "bob", sequence: 2, priority: 10},
		{name: "bob-3", signer: "bob", sequence: 3, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.ElementsMatch(t, []string{"alice-bob-1", "bob-2", "bob-3"}, reapChecked(t, txmp, names))
}

func TestReapTakesCosignedTxAfterOwnTxOfCosigner(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
		{name: "alice-bob-2", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("bob", 2)},
	}
	txmp, names := newReapTestPool(t, txs)

	require.ElementsMatch(t, []string{"bob-1", "alice-bob-2"}, reapChecked(t, txmp, names))
}

func TestReapTakesChainOfCosignedTxsInOrder(t *testing.T) {
	txs := []reapTestTx{
		{name: "alice-bob-1", signer: "alice", sequence: 1, priority: 30, cosigners: cosignedBy("bob", 1)},
		{name: "carol-bob-2", signer: "carol", sequence: 1, priority: 20, cosigners: cosignedBy("bob", 2)},
		{name: "bob-3", signer: "bob", sequence: 3, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.ElementsMatch(t, []string{"alice-bob-1", "carol-bob-2", "bob-3"}, reapChecked(t, txmp, names))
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

	require.ElementsMatch(t, []string{"alice-bob-1", "alice-bob-2", "alice-bob-3"}, reapChecked(t, txmp, names))
}

func TestReapTakesTxAfterTheEarlierTxsOfSeveralCosigners(t *testing.T) {
	txs := []reapTestTx{
		{name: "bob-1", signer: "bob", sequence: 1, priority: 30},
		{name: "carol-1", signer: "carol", sequence: 1, priority: 25},
		{name: "alice-bob-carol", signer: "alice", sequence: 1, priority: 20, cosigners: []abci.TxSigner{
			{Address: []byte("bob"), Sequence: 2},
			{Address: []byte("carol"), Sequence: 2},
		}},
	}
	txmp, names := newReapTestPool(t, txs)

	require.ElementsMatch(t, []string{"bob-1", "carol-1", "alice-bob-carol"}, reapChecked(t, txmp, names))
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

	require.ElementsMatch(t, []string{"alice-bob-sdk-1", "bob-blob-2", "carol-bob-blob-3"}, reapChecked(t, txmp, names))
}

func TestReapIgnoresCosignerThatIsTheSender(t *testing.T) {
	txs := []reapTestTx{
		{name: "alice-1", signer: "alice", sequence: 1, priority: 10, cosigners: cosignedBy("alice", 1)},
		{name: "alice-2", signer: "alice", sequence: 2, priority: 10},
	}
	txmp, names := newReapTestPool(t, txs)

	require.ElementsMatch(t, []string{"alice-1", "alice-2"}, reapChecked(t, txmp, names))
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

// ---------------------------------------------------------------------------
// Property test: the rule on many random pools.
// ---------------------------------------------------------------------------

// newPoolWithTimestamps is newReapTestPool with timestamps that follow the
// order of txs, so that the order of the sets does not depend on the clock.
func newPoolWithTimestamps(tb testing.TB, txs []reapTestTx) *TxPool {
	tb.Helper()
	txmp := &TxPool{store: newStore()}
	start := time.Unix(1_700_000_000, 0).UTC()
	for i, tx := range txs {
		var signer []byte
		if tx.signer != "" {
			signer = []byte(tx.signer)
		}
		wtx := newWrappedTx(cmttypes.Tx(tx.name).ToCachedTx(), 1, 1, tx.priority, signer, tx.sequence, false)
		wtx.timestamp = start.Add(time.Duration(i) * time.Second)
		wtx.usage = tx.usage
		wtx.isBlobTx = tx.isBlobTx
		wtx.cosigners = tx.cosigners
		require.True(tb, txmp.store.set(wtx))
	}
	return txmp
}

// randomReapCase is a random pool and the limits to reap it with.
type randomReapCase struct {
	txs       []reapTestTx
	maxSdkGas uint64 // 0 means no limit
	maxBytes  int64  // -1 means no limit
}

// newRandomReapCase returns a pool of a few signers whose txs mostly continue
// the sequences of their signers, as valid txs do, with some gaps and repeats.
// How many txs have cosigners varies from none to most of them.
func newRandomReapCase(rng *rand.Rand) randomReapCase {
	signers := []string{"alice", "bob", "carol", "dave", "erin", "frank"}
	signers = signers[:2+rng.Intn(len(signers)-1)]
	nextSequence := make(map[string]uint64)
	for _, signer := range signers {
		nextSequence[signer] = uint64(1 + rng.Intn(3))
	}
	// signWith returns the sequence that signer signs its next tx with.
	signWith := func(signer string) uint64 {
		sequence := nextSequence[signer]
		switch rng.Intn(12) {
		case 0:
			return sequence - 1 // repeats an earlier sequence
		case 1:
			return sequence + 2 // leaves a gap
		}
		nextSequence[signer]++
		return sequence
	}

	cosignedShare := []float64{0, 0.3, 0.7}[rng.Intn(3)]
	count := 1 + rng.Intn(14)
	txs := make([]reapTestTx, 0, count)
	var totalGas uint64
	for i := 0; i < count; i++ {
		tx := reapTestTx{
			name:     fmt.Sprintf("tx-%02d", i),
			priority: int64(1 + rng.Intn(5)),
			usage:    abci.TxUsage{SdkGas: uint64(1 + rng.Intn(10))},
			isBlobTx: rng.Intn(4) == 0,
		}
		totalGas += tx.usage.SdkGas
		hasSender := rng.Intn(20) != 0
		if hasSender {
			order := rng.Perm(len(signers))
			tx.signer = signers[order[0]]
			tx.sequence = signWith(tx.signer)
			if rng.Float64() < cosignedShare {
				cosigners := 1 + rng.Intn(2)
				for _, index := range order[1:min(1+cosigners, len(order))] {
					cosigner := signers[index]
					tx.cosigners = append(tx.cosigners, abci.TxSigner{Address: []byte(cosigner), Sequence: signWith(cosigner)})
				}
			}
		}
		txs = append(txs, tx)
	}
	// The pool gets the txs in any order.
	rng.Shuffle(len(txs), func(i, j int) { txs[i], txs[j] = txs[j], txs[i] })

	reapCase := randomReapCase{txs: txs, maxBytes: -1}
	if rng.Intn(3) != 0 {
		reapCase.maxSdkGas = uint64(5 + rng.Intn(int(totalGas)))
	}
	if rng.Intn(4) == 0 {
		txSize := len(txs[0].name)
		reapCase.maxBytes = int64(txSize * (1 + rng.Intn(count)))
	}
	return reapCase
}

// reapBeforeCosigners returns what the reap returned for the pool before
// cosigners existed: the sets by decreasing priority, and of each set the
// longest prefix that fits and does not put a tx behind a BlobTx of its sender.
func reapBeforeCosigners(poolTxs []*wrappedTx, limits abci.BlockLimits, maxBytes int64) []string {
	type senderSet struct {
		txs            []*wrappedTx
		priority       int64
		firstTimestamp time.Time
	}
	var sets []*senderSet
	setBySender := make(map[string]*senderSet)
	for _, wtx := range poolTxs {
		set, exists := setBySender[string(wtx.sender)]
		if !exists || len(wtx.sender) == 0 {
			set = &senderSet{firstTimestamp: wtx.timestamp}
			sets = append(sets, set)
			setBySender[string(wtx.sender)] = set
		}
		set.txs = append(set.txs, wtx)
		if wtx.timestamp.Before(set.firstTimestamp) {
			set.firstTimestamp = wtx.timestamp
		}
	}
	for _, set := range sets {
		txs := set.txs
		sort.Slice(txs, func(i, j int) bool {
			if txs[i].sequence != txs[j].sequence {
				return txs[i].sequence < txs[j].sequence
			}
			return txs[i].timestamp.Before(txs[j].timestamp)
		})
		var prioritySum int64
		for _, wtx := range txs {
			prioritySum += wtx.priority
		}
		// Every tx of these tests wants one gas, so the gas-weighted priority
		// of a set is the mean.
		set.priority = prioritySum / int64(len(txs))
	}
	sort.Slice(sets, func(i, j int) bool {
		if sets[i].priority != sets[j].priority {
			return sets[i].priority > sets[j].priority
		}
		return sets[i].firstTimestamp.Before(sets[j].firstTimestamp)
	})

	reaped := []string{}
	var totalBytes int64
	usage := newReapUsage(limits)
	for _, set := range sets {
		reapedBlobTx := false
		for _, wtx := range set.txs {
			if reapedBlobTx && !wtx.isBlobTx {
				break
			}
			if maxBytes >= 0 && totalBytes+wtx.size() > maxBytes {
				break
			}
			if usage.limited && !usage.add(&wtx.usage) {
				break
			}
			totalBytes += wtx.size()
			reaped = append(reaped, string(wtx.tx.Tx))
			reapedBlobTx = reapedBlobTx || wtx.isBlobTx
		}
	}
	return reaped
}

// hasNothingToWaitFor reports whether no other tx in the pool is signed by one
// of the signers of wtx with the same or a lower sequence.
func hasNothingToWaitFor(wtx *wrappedTx, poolTxs []*wrappedTx) bool {
	for _, sig := range signaturesOf(wtx) {
		for _, other := range poolTxs {
			if other == wtx {
				continue
			}
			for _, otherSig := range signaturesOf(other) {
				if otherSig.address == sig.address && otherSig.sequence <= sig.sequence {
					return false
				}
			}
		}
	}
	return true
}

func TestReapRuleOnRandomPools(t *testing.T) {
	const cases = 3000
	for seed := int64(0); seed < cases; seed++ {
		reapCase := newRandomReapCase(rand.New(rand.NewSource(seed)))
		txmp := newPoolWithTimestamps(t, reapCase.txs)
		limits := abci.BlockLimits{MaxSdkGas: reapCase.maxSdkGas}
		txmp.SetBlockLimits(limits)
		poolTxs := txmp.store.getOrderedTxs()

		reaped := txmp.ReapMaxBytesMaxGas(reapCase.maxBytes, -1)

		// Parts 1 and 2 of the rule.
		require.Empty(t, reapRuleViolation(poolTxs, reaped), "seed %d", seed)

		// The limits still hold.
		isReaped := make(map[cmttypes.TxKey]bool, len(reaped))
		reapedNames := make([]string, 0, len(reaped))
		var reapedGas uint64
		var reapedBytes int64
		for _, tx := range reaped {
			isReaped[tx.Key()] = true
			reapedNames = append(reapedNames, string(tx.Tx))
			reapedGas += txmp.store.get(tx.Key()).usage.SdkGas
			reapedBytes += int64(len(tx.Tx))
		}
		if reapCase.maxSdkGas > 0 {
			require.LessOrEqual(t, reapedGas, reapCase.maxSdkGas, "seed %d", seed)
		}
		if reapCase.maxBytes >= 0 {
			require.LessOrEqual(t, reapedBytes, reapCase.maxBytes, "seed %d", seed)
		}

		// Part 3 of the rule.
		poolHasCosigners := false
		for _, wtx := range poolTxs {
			poolHasCosigners = poolHasCosigners || len(wtx.cosigners) > 0
		}
		if !poolHasCosigners {
			expected := reapBeforeCosigners(poolTxs, limits, reapCase.maxBytes)
			require.Equal(t, expected, reapedNames, "seed %d", seed)
		}

		// A solution must not hold back a tx that has nothing to wait for.
		noLimits := reapCase.maxSdkGas == 0 && reapCase.maxBytes < 0
		if noLimits {
			for _, wtx := range poolTxs {
				if hasNothingToWaitFor(wtx, poolTxs) {
					require.True(t, isReaped[wtx.key()], "seed %d: %q has nothing to wait for but is not reaped", seed, wtx.tx.Tx)
				}
			}
		}
	}
}
