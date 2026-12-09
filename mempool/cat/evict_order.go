package cat

import (
	"github.com/cometbft/cometbft/types"
)

// A tx can only run after the earlier txs of all its signers. Evicting a tx
// therefore leaves the later txs of its signers with a sequence gap: the app
// drops them from a proposal, but a reap still counts them towards the block.
// A signer's txs are in its own set and in the sets of the senders it
// cosigned for, so that gap can be in a set other than the evicted tx's.
//
// The functions in this file follow the signers of a tx across sets. They
// only matter while the store has a tx with cosigners.

// cosignedTxsBySigner returns the txs each cosigner cosigned, by address.
func (s *store) cosignedTxsBySigner() map[string][]*wrappedTx {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	cosignedTxs := make(map[string][]*wrappedTx)
	for _, wtx := range s.multiSignerTxs {
		for _, cosigner := range wtx.cosigners {
			address := string(cosigner.Address)
			cosignedTxs[address] = append(cosignedTxs[address], wtx)
		}
	}
	return cosignedTxs
}

// laterTxs returns every tx in the store that cannot run without wtx: the txs
// its signers signed with a later sequence, and in turn the later txs of the
// signers of each of those.
func (s *store) laterTxs(wtx *wrappedTx, cosignedTxs map[string][]*wrappedTx) []*wrappedTx {
	isLater := func(sequence, than uint64) bool { return sequence > than }
	return s.txsLinkedBySigners(wtx, cosignedTxs, isLater)
}

// earlierTxs returns every tx in the store that wtx cannot run without: the
// txs its signers signed with an earlier sequence, and in turn the earlier txs
// of the signers of each of those.
func (s *store) earlierTxs(wtx *wrappedTx, cosignedTxs map[string][]*wrappedTx) []*wrappedTx {
	isEarlier := func(sequence, than uint64) bool { return sequence < than }
	return s.txsLinkedBySigners(wtx, cosignedTxs, isEarlier)
}

// txsLinkedBySigners returns the txs in the store that are linked to start by
// a chain of shared signers. Two txs are linked if a signer signed both and
// isLinked holds for the sequence it signed the second with and the sequence
// it signed the first with. start is not returned and need not be in the
// store.
func (s *store) txsLinkedBySigners(
	start *wrappedTx,
	cosignedTxs map[string][]*wrappedTx,
	isLinked func(sequence, than uint64) bool,
) []*wrappedTx {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	var linked []*wrappedTx
	visited := map[types.TxKey]struct{}{start.key(): {}}
	pending := []*wrappedTx{start}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		for signer := range current.signers() {
			address := string(signer.Address)
			if address == "" {
				continue
			}
			// The signer's txs are the ones in its own set and the ones
			// it cosigned.
			var signedTxs []*wrappedTx
			if ownSet, hasOwnSet := s.setsBySigner[address]; hasOwnSet {
				signedTxs = append(signedTxs, ownSet.txs...)
			}
			signedTxs = append(signedTxs, cosignedTxs[address]...)

			for _, other := range signedTxs {
				if _, wasVisited := visited[other.key()]; wasVisited {
					continue
				}
				// cosignedTxs can hold txs that are evicted by now.
				if _, inStore := s.txs[other.key()]; !inStore {
					continue
				}
				otherSequence, signedIt := sequenceSignedWith(other, address)
				if !signedIt || !isLinked(otherSequence, signer.Sequence) {
					continue
				}
				visited[other.key()] = struct{}{}
				linked = append(linked, other)
				pending = append(pending, other)
			}
		}
	}
	return linked
}

// sequenceSignedWith returns the sequence that address signed wtx with.
func sequenceSignedWith(wtx *wrappedTx, address string) (uint64, bool) {
	for signer := range wtx.signers() {
		if string(signer.Address) == address {
			return signer.Sequence, true
		}
	}
	return 0, false
}

// withoutSetsHolding returns the sets that hold none of the given txs, and
// their total size in bytes.
func withoutSetsHolding(sets []*txSet, txs []*wrappedTx) ([]*txSet, int64) {
	excludedSets := make(map[string]struct{}, len(txs))
	for _, wtx := range txs {
		excludedSets[string(wtx.sender)] = struct{}{}
	}

	kept := make([]*txSet, 0, len(sets))
	keptBytes := int64(0)
	for _, set := range sets {
		if _, isExcluded := excludedSets[set.signerKey]; isExcluded {
			continue
		}
		kept = append(kept, set)
		keptBytes += set.bytes
	}
	return kept, keptBytes
}
