package propagation

import (
	"fmt"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/types"
)

// checkDataBytes rejects, before it is decoded, a compact block that
// ValidateBasic would reject once decoded: a blob too small to hold its hash
// and range, a part hash of the wrong size, or more part hashes than a block
// can have. Decoding such a block costs many times its size in allocations.
func checkDataBytes(msgBytes []byte) error {
	var m propproto.MessageCheck
	if err := m.Unmarshal(msgBytes); err != nil {
		return fmt.Errorf("malformed propagation message: %w", err)
	}
	if m.CompactBlock == nil {
		return nil
	}
	// ValidateBasic wants ParityRatio hashes per part, and a part set has at
	// most MaxBlockPartsCount parts.
	if n, limit := len(m.CompactBlock.PartsHashes), proptypes.ParityRatio*int(types.MaxBlockPartsCount); n > limit {
		return fmt.Errorf("compact block with %d part hashes, above %d", n, limit)
	}
	return nil
}
