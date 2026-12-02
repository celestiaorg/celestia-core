package cat

import (
	"bytes"
	"sort"

	cmttypes "github.com/cometbft/cometbft/types"
)

// reapOrder tracks, during one reap, the txs of every signer that cosigned a
// tx in the pool.
//
// A tx is in the set of its sender only. A tx with cosigners therefore ties the
// sequence of each cosigner to a set that is not the cosigner's own, and the
// order of the sets says nothing about the order of those sequences. The app
// drops a tx from the proposal if an earlier tx of one of its signers is not
// ahead of it. So a reap takes a tx only after every tx in the pool that one of
// its signers signed with a lower sequence.
//
// A reapOrder is built for one reap and used while the store is read-locked.
type reapOrder struct {
	// signers holds the signers that cosigned a tx in the pool. A signer that
	// only ever is the sender of its txs is not in it: the order of its own
	// set is all it needs.
	signers map[string]*signerOrder
	// setsBySigner is the store's lookup from a sender to its set.
	setsBySigner map[string]*txSet
}

// signerOrder is what a reap has taken so far of the txs of one signer.
type signerOrder struct {
	// cosigned are the txs in the pool that this signer cosigned, ordered by
	// the sequence this signer signed them with.
	cosigned []cosignedTx
	// cosignedReaped is how many of cosigned are reaped, counted from the
	// front.
	cosignedReaped int
	// ownReaped is how many txs of this signer's own set are reaped, counted
	// from the front.
	ownReaped int
	// reapedBlobTx is true once a BlobTx that this signer signed is reaped.
	reapedBlobTx bool
}

// cosignedTx is a tx and the sequence one of its cosigners signed it with.
type cosignedTx struct {
	sequence uint64
	wtx      *wrappedTx
}

// newReapOrder returns the order for a reap of a pool with the given txs that
// have cosigners. It returns nil if there are none.
func newReapOrder(multiSignerTxs map[cmttypes.TxKey]*wrappedTx, setsBySigner map[string]*txSet) *reapOrder {
	if len(multiSignerTxs) == 0 {
		return nil
	}

	signers := make(map[string]*signerOrder)
	for _, wtx := range multiSignerTxs {
		for _, cosigner := range wtx.cosigners {
			isSender := bytes.Equal(cosigner.Address, wtx.sender)
			if len(cosigner.Address) == 0 || isSender {
				continue
			}
			signerKey := string(cosigner.Address)
			signer, exists := signers[signerKey]
			if !exists {
				signer = &signerOrder{}
				signers[signerKey] = signer
			}
			signer.cosigned = append(signer.cosigned, cosignedTx{sequence: cosigner.Sequence, wtx: wtx})
		}
	}

	for _, signer := range signers {
		cosigned := signer.cosigned
		sort.Slice(cosigned, func(i, j int) bool {
			if cosigned[i].sequence != cosigned[j].sequence {
				return cosigned[i].sequence < cosigned[j].sequence
			}
			// Two txs with the same sequence cannot both be valid. Order them
			// by tx key so that the reap does not depend on map order.
			keyI, keyJ := cosigned[i].wtx.key(), cosigned[j].wtx.key()
			return bytes.Compare(keyI[:], keyJ[:]) < 0
		})
	}

	return &reapOrder{signers: signers, setsBySigner: setsBySigner}
}

// mustWait reports whether wtx cannot be reaped yet: a tx in the pool that one
// of its signers signed with a lower sequence is not reaped, or wtx is not a
// BlobTx and a BlobTx that one of its signers signed is reaped. A block runs
// every BlobTx after all other txs, so that BlobTx would run after wtx.
//
// The caller walks the set of the sender in sequence order and stops at the
// first tx it does not reap, so mustWait does not check the sender's own set.
func (o *reapOrder) mustWait(wtx *wrappedTx) bool {
	sender, senderCosigns := o.signers[string(wtx.sender)]
	if senderCosigns {
		if sender.hasUnreapedCosignedBelow(wtx.sequence) {
			return true
		}
		if sender.reapedBlobTx && !wtx.isBlobTx {
			return true
		}
	}

	for _, cosigner := range wtx.cosigners {
		signer, exists := o.signers[string(cosigner.Address)]
		if !exists {
			continue
		}
		if signer.hasUnreapedCosignedBelow(cosigner.Sequence) {
			return true
		}
		if signer.reapedBlobTx && !wtx.isBlobTx {
			return true
		}
		if o.hasUnreapedOwnBelow(cosigner.Address, signer, cosigner.Sequence) {
			return true
		}
	}
	return false
}

// markReaped records that wtx is reaped. The caller must call it for every tx
// it reaps, in the order it reaps them.
func (o *reapOrder) markReaped(wtx *wrappedTx) {
	sender, senderCosigns := o.signers[string(wtx.sender)]
	if senderCosigns {
		sender.ownReaped++
		if wtx.isBlobTx {
			sender.reapedBlobTx = true
		}
	}

	for _, cosigner := range wtx.cosigners {
		signer, exists := o.signers[string(cosigner.Address)]
		if !exists {
			continue
		}
		signer.markCosignedReaped(wtx)
		if wtx.isBlobTx {
			signer.reapedBlobTx = true
		}
	}
}

// hasUnreapedOwnBelow reports whether the signer's own set holds a tx with a
// sequence below the given one that is not reaped.
func (o *reapOrder) hasUnreapedOwnBelow(address []byte, signer *signerOrder, sequence uint64) bool {
	set, exists := o.setsBySigner[string(address)]
	if !exists {
		return false
	}
	// The set is ordered by sequence and reaped from the front.
	below := sort.Search(len(set.txs), func(i int) bool {
		return set.txs[i].sequence >= sequence
	})
	return below > signer.ownReaped
}

// hasUnreapedCosignedBelow reports whether the signer cosigned a tx with a
// sequence below the given one that is not reaped.
func (s *signerOrder) hasUnreapedCosignedBelow(sequence uint64) bool {
	if s.cosignedReaped >= len(s.cosigned) {
		return false
	}
	// cosigned is ordered by sequence and reaped from the front, so the first
	// one that is not reaped has the lowest sequence of those that are not.
	return s.cosigned[s.cosignedReaped].sequence < sequence
}

// markCosignedReaped records that wtx, which the signer cosigned, is reaped.
func (s *signerOrder) markCosignedReaped(wtx *wrappedTx) {
	for i := s.cosignedReaped; i < len(s.cosigned); i++ {
		if s.cosigned[i].wtx != wtx {
			continue
		}
		// wtx is the first one that is not reaped unless another has the same
		// sequence. Move it there so that the reaped ones stay at the front.
		s.cosigned[i], s.cosigned[s.cosignedReaped] = s.cosigned[s.cosignedReaped], s.cosigned[i]
		s.cosignedReaped++
		return
	}
}
