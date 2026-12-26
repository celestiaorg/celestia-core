package types

import (
	"errors"
	"fmt"

	"github.com/cometbft/cometbft/crypto/merkle"
	tmbytes "github.com/cometbft/cometbft/libs/bytes"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
)

// RowProof is a Merkle proof that a set of rows exist in a Merkle tree with a
// given data root.
type RowProof struct {
	// RowRoots are the roots of the rows being proven.
	RowRoots []tmbytes.HexBytes `json:"row_roots"`
	// Proofs is a list of Merkle proofs where each proof proves that a row
	// exists in a Merkle tree with a given data root.
	Proofs []*merkle.Proof `json:"proofs"`
	// StartRow the index of the start row.
	// Note: currently, StartRow is not validated as part of the proof verification.
	// If this field is used downstream, Validate(root) should be called along with
	// extra validation depending on how it's used.
	StartRow uint32 `json:"start_row"`
	// EndRow the index of the end row.
	// Note: currently, EndRow is not validated as part of the proof verification.
	// If this field is used downstream, Validate(root) should be called along with
	// extra validation depending on how it's used.
	EndRow uint32 `json:"end_row"`
}

// Validate performs checks on the fields of this RowProof. Returns an error if
// the proof fails validation. If the proof passes validation, this function
// attempts to verify the proof. It returns nil if the proof is valid.
func (rp RowProof) Validate(root []byte) error {
	if len(rp.RowRoots) == 0 {
		return errors.New("row proof must contain at least one row root")
	}
	if rp.EndRow < rp.StartRow {
		return fmt.Errorf("end row %d cannot be less than start row %d", rp.EndRow, rp.StartRow)
	}
	// Use uint64 arithmetic to prevent uint32 overflow when computing the
	// expected number of rows (e.g. StartRow=0, EndRow=MaxUint32).
	expectedRows := uint64(rp.EndRow) - uint64(rp.StartRow) + 1
	if expectedRows != uint64(len(rp.RowRoots)) {
		return fmt.Errorf("the number of rows %d must equal the number of row roots %d", expectedRows, len(rp.RowRoots))
	}
	if len(rp.Proofs) != len(rp.RowRoots) {
		return fmt.Errorf("the number of proofs %d must equal the number of row roots %d", len(rp.Proofs), len(rp.RowRoots))
	}
	for i, proof := range rp.Proofs {
		if proof == nil {
			return fmt.Errorf("nil proof for row %d", uint64(rp.StartRow)+uint64(i))
		}
		if expected := int64(rp.StartRow) + int64(i); proof.Index != expected {
			return fmt.Errorf("proof index %d does not match claimed row %d", proof.Index, expected)
		}
		if proof.Total != rp.Proofs[0].Total {
			return fmt.Errorf("proof total %d does not match the first proof's total %d", proof.Total, rp.Proofs[0].Total)
		}
		// The data root commits to a power-of-two number of roots.
		if proof.Total < 4 || proof.Total&(proof.Total-1) != 0 {
			return fmt.Errorf("proof total %d must be a power of two of at least 4", proof.Total)
		}
		// The data root commits to the row roots followed by the column
		// roots, so a row root must live in the first half of the leaves.
		if proof.Index >= proof.Total/2 {
			return fmt.Errorf("proof index %d is not a row root index (total leaves %d)", proof.Index, proof.Total)
		}
	}
	if !rp.VerifyProof(root) {
		return errors.New("row proof failed to verify")
	}

	return nil
}

// VerifyProof verifies that all the row roots in this RowProof exist in a
// Merkle tree with the given root. Returns true if all proofs are valid.
func (rp RowProof) VerifyProof(root []byte) bool {
	for i, proof := range rp.Proofs {
		err := proof.Verify(root, rp.RowRoots[i])
		if err != nil {
			return false
		}
	}
	return true
}

func RowProofFromProto(p *tmproto.RowProof) RowProof {
	if p == nil {
		return RowProof{}
	}
	rowRoots := make([]tmbytes.HexBytes, len(p.RowRoots))
	rowProofs := make([]*merkle.Proof, len(p.Proofs))
	for i := range p.RowRoots {
		rowRoots[i] = p.RowRoots[i]
	}
	for i := range p.Proofs {
		// Validate rejects an unset proof
		if p.Proofs[i] == nil {
			continue
		}
		rowProofs[i] = &merkle.Proof{
			Total:    p.Proofs[i].Total,
			Index:    p.Proofs[i].Index,
			LeafHash: p.Proofs[i].LeafHash,
			Aunts:    p.Proofs[i].Aunts,
		}
	}

	return RowProof{
		RowRoots: rowRoots,
		Proofs:   rowProofs,
		StartRow: p.StartRow,
		EndRow:   p.EndRow,
	}
}
