package propagation

import (
	"fmt"

	"github.com/cometbft/cometbft/crypto/tmhash"
)

// minBlobBytes is the smallest TxMetaData that ValidateBasic accepts: a hash
// of tmhash.Size bytes with its tag and length, and End > 0 (a tag and at
// least one varint byte).
const minBlobBytes = 2 + tmhash.Size + 2

// BlobCheck is a zero-size stand-in for a TxMetaData used by the
// CompactBlockCheck stub. Its Unmarshal rejects an entry too small to be
// valid and keeps nothing.
type BlobCheck struct{}

func (*BlobCheck) Unmarshal(b []byte) error {
	if len(b) < minBlobBytes {
		return fmt.Errorf("compact block blob of %d bytes, below %d", len(b), minBlobBytes)
	}
	return nil
}

func (BlobCheck) Marshal() ([]byte, error)                 { return nil, nil }
func (BlobCheck) MarshalTo([]byte) (int, error)            { return 0, nil }
func (BlobCheck) MarshalToSizedBuffer([]byte) (int, error) { return 0, nil }
func (BlobCheck) Size() int                                { return 0 }

// HashCheck is a zero-size stand-in for a part hash used by the
// CompactBlockCheck stub. ValidateHash allows a hash to be empty or
// tmhash.Size bytes.
type HashCheck struct{}

func (*HashCheck) Unmarshal(b []byte) error {
	if len(b) != 0 && len(b) != tmhash.Size {
		return fmt.Errorf("compact block part hash of %d bytes", len(b))
	}
	return nil
}

func (HashCheck) Marshal() ([]byte, error)                 { return nil, nil }
func (HashCheck) MarshalTo([]byte) (int, error)            { return 0, nil }
func (HashCheck) MarshalToSizedBuffer([]byte) (int, error) { return 0, nil }
func (HashCheck) Size() int                                { return 0 }
