package cat

import (
	"slices"

	"github.com/cometbft/cometbft/types"
)

// multiSetSigner is a signer with txs in more than one set: its own set and
// the sets of the senders it cosigned for. The order of the sets does not keep
// its sequences in order, so a reap tracks them here.
type multiSetSigner struct {
	// unreapedSequences are the sequences of the signer's txs that are not
	// reaped yet, in ascending order.
	unreapedSequences []uint64
	// highestReapedGroup is the highest execution group of the signer's
	// reaped txs.
	highestReapedGroup uint32
}

// findMultiSetSigners returns, by address, every signer that cosigned a tx in
// multiSignerTxs.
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
		// Add the txs the signer sent itself.
		if ownSet, hasOwnSet := setsBySigner[address]; hasOwnSet {
			for _, wtx := range ownSet.txs {
				signer.unreapedSequences = append(signer.unreapedSequences, wtx.sequence)
			}
		}
		slices.Sort(signer.unreapedSequences)
	}
	return multiSetSigners
}

// breaksSequenceOrder reports whether reaping wtx now would put it ahead of an
// earlier tx of one of its signers. That is also the case if a reaped tx of
// one of its signers is in a higher execution group, because the app runs a
// block in ascending order of execution group.
func breaksSequenceOrder(wtx *wrappedTx, multiSetSigners map[string]*multiSetSigner) bool {
	for txSigner := range wtx.signers() {
		signer, hasSeveralSets := multiSetSigners[string(txSigner.Address)]
		if !hasSeveralSets {
			// Only a sender that cosigned nothing gets here. Its txs are
			// all in this set.
			continue
		}
		hasEarlierTx := signer.unreapedSequences[0] < txSigner.Sequence
		runsBeforeReapedTx := wtx.executionGroup < signer.highestReapedGroup
		if hasEarlierTx || runsBeforeReapedTx {
			return true
		}
	}
	return false
}

// markReaped takes wtx off the unreaped sequences of its signers. wtx passed
// breaksSequenceOrder, so its sequence is the first one of each.
func markReaped(wtx *wrappedTx, multiSetSigners map[string]*multiSetSigner) {
	for txSigner := range wtx.signers() {
		signer, hasSeveralSets := multiSetSigners[string(txSigner.Address)]
		if !hasSeveralSets {
			continue
		}
		signer.unreapedSequences = signer.unreapedSequences[1:]
		signer.highestReapedGroup = max(signer.highestReapedGroup, wtx.executionGroup)
	}
}
