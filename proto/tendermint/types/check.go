package types

import "fmt"

// minEvidenceBytes is a lower bound on any Evidence that ValidateBasic
// accepts. The smallest is duplicate vote evidence: two votes, each with a
// type, a height, a 20-byte validator address and a signature, and one of
// them with a complete block ID, since the votes must differ. Each field
// counts its tag and length, each message its own.
const minEvidenceBytes = 2 + 2*(2+2+2+(2+20)+(2+1)) + (2 + (2 + 32) + (2 + (2 + 2) + (2 + 32)))

// minValidatorBytes is a lower bound on any Validator that ValidatorFromProto
// accepts: it needs a public key, and the smallest (ed25519) is 32 bytes,
// inside a PublicKey message inside the pub_key field.
const minValidatorBytes = 2 + (2 + 32)

// EvidenceCheck is a zero-size stand-in for an Evidence used by the
// EvidenceListCheck stub. Its Unmarshal rejects an item too small to be valid,
// or a light client attack holding a validator too small to be valid, and
// keeps nothing.
type EvidenceCheck struct{}

func (*EvidenceCheck) Unmarshal(b []byte) error {
	if len(b) < minEvidenceBytes {
		return fmt.Errorf("evidence of %d bytes, below %d", len(b), minEvidenceBytes)
	}
	var item EvidenceItemCheck
	return item.Unmarshal(b)
}

func (EvidenceCheck) Marshal() ([]byte, error)                 { return nil, nil }
func (EvidenceCheck) MarshalTo([]byte) (int, error)            { return 0, nil }
func (EvidenceCheck) MarshalToSizedBuffer([]byte) (int, error) { return 0, nil }
func (EvidenceCheck) Size() int                                { return 0 }

// ValidatorCheck is a zero-size stand-in for a Validator used by the
// EvidenceItemCheck stub.
type ValidatorCheck struct{}

func (*ValidatorCheck) Unmarshal(b []byte) error {
	if len(b) < minValidatorBytes {
		return fmt.Errorf("validator of %d bytes, below %d", len(b), minValidatorBytes)
	}
	return nil
}

func (ValidatorCheck) Marshal() ([]byte, error)                 { return nil, nil }
func (ValidatorCheck) MarshalTo([]byte) (int, error)            { return 0, nil }
func (ValidatorCheck) MarshalToSizedBuffer([]byte) (int, error) { return 0, nil }
func (ValidatorCheck) Size() int                                { return 0 }
