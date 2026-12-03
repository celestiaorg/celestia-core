package types

import "fmt"

// minEvidenceBytes is a lower bound on any Evidence that ValidateBasic
// accepts. The smallest is duplicate vote evidence: two votes, each with a
// type, a height, a 20-byte validator address and a signature, and one of
// them with a complete block ID, since the votes must differ. Each field
// counts its tag and length, each message its own.
const minEvidenceBytes = 2 + 2*(2+2+2+(2+20)+(2+1)) + (2 + (2 + 32) + (2 + (2 + 2) + (2 + 32)))

// EvidenceCheck is a zero-size stand-in for an Evidence used by the
// EvidenceListCheck stub. Its Unmarshal rejects an item too small to be valid
// and keeps nothing.
type EvidenceCheck struct{}

func (*EvidenceCheck) Unmarshal(b []byte) error {
	if len(b) < minEvidenceBytes {
		return fmt.Errorf("evidence of %d bytes, below %d", len(b), minEvidenceBytes)
	}
	return nil
}

func (EvidenceCheck) Marshal() ([]byte, error)                 { return nil, nil }
func (EvidenceCheck) MarshalTo([]byte) (int, error)            { return 0, nil }
func (EvidenceCheck) MarshalToSizedBuffer([]byte) (int, error) { return 0, nil }
func (EvidenceCheck) Size() int                                { return 0 }
