package types

import (
	"math"
	"sync"
	"sync/atomic"

	"github.com/cometbft/cometbft/crypto/merkle"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/types"
)

// CombinedPartSet wraps two PartSet instances: one for original block data and one for parity data.
type CombinedPartSet struct {
	mtx      *sync.Mutex
	totalMap *bits.BitArray
	original *types.PartSet // holds the original parts (indexes: 0 to original.Total()-1)
	parity   *types.PartSet // holds parity parts (logical indexes start at original.Total())
	lastLen  uint32
	catchup  bool

	IsDecoding atomic.Bool
}

// NewCombinedSetFromCompactBlock creates a new CombinedPartSet from a
// CompactBlock using the PartSetHeader in the proposal and the BpHash from the
// CompactBlock.
func NewCombinedSetFromCompactBlock(cb *CompactBlock) *CombinedPartSet {
	original := types.NewPartSetFromHeader(cb.Proposal.BlockID.PartSetHeader, types.BlockPartSizeBytes)
	parity := types.NewPartSetFromHeader(types.PartSetHeader{
		Total: original.Total(),
		Hash:  cb.BpHash,
	}, types.BlockPartSizeBytes)
	total := bits.NewBitArray(int(original.Total() * 2))

	return &CombinedPartSet{
		original: original,
		parity:   parity,
		lastLen:  cb.LastLen,
		totalMap: total,
		mtx:      &sync.Mutex{},
	}
}

func NewCombinedPartSetFromOriginal(original *types.PartSet, catchup bool) *CombinedPartSet {
	ps := &CombinedPartSet{
		mtx:      &sync.Mutex{},
		original: original,
		parity:   &types.PartSet{},
		catchup:  catchup,
		totalMap: bits.NewBitArray(int(original.Total() * 2)),
	}
	for _, ind := range original.BitArray().GetTrueIndices() {
		ps.totalMap.SetIndex(ind, true)
	}
	return ps
}

func (cps *CombinedPartSet) SetProposalData(original, parity *types.PartSet) {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	cps.original = original
	cps.parity = parity
	cps.totalMap = bits.NewBitArray(int(original.Total() + parity.Total()))
	cps.totalMap.Fill()
}

func (cps *CombinedPartSet) Original() *types.PartSet {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	return cps.original
}

func (cps *CombinedPartSet) Parity() *types.PartSet {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	return cps.parity
}

func (cps *CombinedPartSet) BitArray() *bits.BitArray {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	return cps.totalMap
}

// OringinalBitArray returns a BitArray that only missing parts if they are in the original
// part set.
func (cps *CombinedPartSet) MissingOriginal() *bits.BitArray {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	out := bits.NewBitArray(int(cps.original.Total() * 2))
	missOrig := cps.original.BitArray().Not()
	for _, ind := range missOrig.GetTrueIndices() {
		out.SetIndex(ind, true)
	}
	return out
}

func (cps *CombinedPartSet) Total() uint32 {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	size := cps.totalMap.Size()
	if size < 0 || uint64(size) > uint64(math.MaxUint32) {
		return 0
	}
	return uint32(size)
}

func (cps *CombinedPartSet) IsComplete() bool {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	return cps.original.IsComplete()
}

// CanDecode determines if enough parts have been added to decode the block.
func (cps *CombinedPartSet) CanDecode() bool {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	return (cps.original.Count()+cps.parity.Count()) >= cps.original.Total() &&
		!cps.catchup
}

// FallBackToOriginals drops the parity parts and disables decoding. Call it
// after a failed decode, so the set only counts and accepts original parts.
func (cps *CombinedPartSet) FallBackToOriginals() {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	originalTotal := int(cps.original.Total())
	// a failed decode can still have added rebuilt originals, so count them.
	for index := 0; index < originalTotal; index++ {
		cps.totalMap.SetIndex(index, cps.original.HasPart(index))
	}
	for index := originalTotal; index < cps.totalMap.Size(); index++ {
		cps.totalMap.SetIndex(index, false)
	}
	cps.parity = &types.PartSet{}
	cps.catchup = true
}

// TakesPart reports whether the set can store the part at the given index. A
// set without parity only takes original parts.
func (cps *CombinedPartSet) TakesPart(index uint32) bool {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	isOriginal := index < cps.original.Total()
	return isOriginal || cps.parity.Total() > 0
}

func (cps *CombinedPartSet) Decode() error {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	ops, eps, err := types.Decode(cps.original, cps.parity, int(cps.lastLen))
	if err != nil {
		return err
	}
	cps.totalMap.Fill()
	cps.original = ops
	cps.parity = eps
	return nil
}

// AddPart adds a recovery part to the combined part set. It assumes that the parts being
// added have already been verified.
func (cps *CombinedPartSet) AddPart(part *RecoveryPart, proof merkle.Proof) (bool, error) {
	p := &types.Part{
		Index: part.Index,
		Bytes: part.Data,
		Proof: proof,
	}

	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	if part.Index < cps.original.Total() {
		added, err := cps.original.AddPart(p)
		if added {
			cps.totalMap.SetIndex(int(part.Index), true)
		}
		return added, err
	}

	// a set without parity, like one that fell back to originals, takes no
	// parity parts.
	if cps.parity.Total() == 0 {
		return false, nil
	}

	// Adjust the index to be relative to the parity set.
	encodedIndex := p.Index
	p.Index -= cps.original.Total()
	added, err := cps.parity.AddPart(p)
	if added {
		cps.totalMap.SetIndex(int(encodedIndex), true)
	}
	return added, err
}

// AddOriginalPart adds an original part to the combined partset.
func (cps *CombinedPartSet) AddOriginalPart(part *types.Part) (bool, error) {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	added, err := cps.original.AddPart(part)
	if added {
		cps.totalMap.SetIndex(int(part.Index), true)
	}
	return added, err
}

func (cps *CombinedPartSet) HasPart(index int) bool {
	return cps.totalMap.GetIndex(index)
}

func (cps *CombinedPartSet) GetPart(index uint32) (*types.Part, bool) {
	cps.mtx.Lock()
	defer cps.mtx.Unlock()
	if !cps.totalMap.GetIndex(int(index)) {
		return nil, false
	}

	if index < cps.original.Total() {
		part := cps.original.GetPart(int(index))
		return part, part != nil
	}
	part := cps.parity.GetPart(int(index - cps.original.Total()))
	return part, part != nil
}
