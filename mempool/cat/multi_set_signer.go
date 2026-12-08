package cat

import (
	"slices"

	"github.com/cometbft/cometbft/types"
)

// multiSetSigner is a signer whose txs are in more than one set: its own set
// and the sets of the senders whose txs it cosigned. It holds what a reap has
// taken so far of those txs.
//
// A tx is in the set of its sender only. A tx with several signers therefore
// ties the sequence of each cosigner to a set that is not the cosigner's own,
// and the order of the sets says nothing about the order of those sequences.
// The app drops a tx from the proposal if an earlier tx of one of its signers
// is not ahead of it. So a reap takes a tx only after every tx in the pool
// that one of its signers signed with a lower sequence.
type multiSetSigner struct {
	// unreapedSequences holds the sequence the signer signed each of its txs
	// with that is not reaped yet, in ascending order. The sequence of a tx
	// stays in it until the tx is reaped, so it is not empty while the reap
	// looks at a tx of the signer.
	unreapedSequences []uint64
	// reapedBlobTx is true once one of its BlobTxs is reaped. The reap loop
	// has its own flag for the BlobTxs of a set, which is all that a signer
	// with a single set needs.
	reapedBlobTx bool
}

// findMultiSetSigners returns every signer that cosigned a tx in the pool, by
// address. multiSignerTxs are the txs in the pool that have cosigners, and
// setsBySigner is the set of each sender. It returns none if no tx has
// cosigners.
func findMultiSetSigners(multiSignerTxs map[types.TxKey]*wrappedTx, setsBySigner map[string]*txSet) map[string]*multiSetSigner {
	multiSetSigners := make(map[string]*multiSetSigner)
	for _, wtx := range multiSignerTxs {
		for _, cosigner := range wtx.cosigners {
			address := string(cosigner.Address)
			if multiSetSigners[address] == nil {
				multiSetSigners[address] = &multiSetSigner{}
			}
			signer := multiSetSigners[address]
			signer.unreapedSequences = append(signer.unreapedSequences, cosigner.Sequence)
		}
	}
	for address, signer := range multiSetSigners {
		// The signer can also be the sender of txs, which are in its own set.
		if ownSet, hasOwnSet := setsBySigner[address]; hasOwnSet {
			for _, wtx := range ownSet.txs {
				signer.unreapedSequences = append(signer.unreapedSequences, wtx.sequence)
			}
		}
		slices.Sort(signer.unreapedSequences)
	}
	return multiSetSigners
}

// breaksSequenceOrder reports whether the app would drop wtx if it were reaped
// now: one of its signers has an earlier tx that is not reaped, or wtx is not
// a BlobTx and a BlobTx of one of its signers is reaped. A block runs every
// BlobTx after all other txs, so that BlobTx would run after wtx.
func breaksSequenceOrder(wtx *wrappedTx, multiSetSigners map[string]*multiSetSigner) bool {
	for txSigner := range wtx.signers() {
		signer, hasSeveralSets := multiSetSigners[string(txSigner.Address)]
		if !hasSeveralSets {
			// This signer cosigned nothing, so it is the sender of wtx and
			// all its txs are in the set of wtx, which is reaped in sequence
			// order.
			continue
		}
		hasEarlierTx := signer.unreapedSequences[0] < txSigner.Sequence
		followsBlobTx := signer.reapedBlobTx && !wtx.isBlobTx
		if hasEarlierTx || followsBlobTx {
			return true
		}
	}
	return false
}

// markReaped records that wtx is reaped. It did not break the sequence order,
// so for each of its signers its sequence is the lowest that was not reaped.
func markReaped(wtx *wrappedTx, multiSetSigners map[string]*multiSetSigner) {
	for txSigner := range wtx.signers() {
		signer, hasSeveralSets := multiSetSigners[string(txSigner.Address)]
		if !hasSeveralSets {
			continue
		}
		signer.unreapedSequences = signer.unreapedSequences[1:]
		signer.reapedBlobTx = signer.reapedBlobTx || wtx.isBlobTx
	}
}
