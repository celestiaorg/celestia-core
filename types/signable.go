package types

import (
	"github.com/cometbft/cometbft/crypto/mldsa65"
)

var (
	// MaxSignatureSize is a maximum allowed signature size for the Proposal
	// and Vote.
	// ML-DSA-65 is larger than the supported Ed25519 and secp256k1 signatures.
	MaxSignatureSize = mldsa65.SignatureSize
)

// Signable is an interface for all signable things.
// It typically removes signatures before serializing.
// SignBytes returns the bytes to be signed
// NOTE: chainIDs are part of the SignBytes but not
// necessarily the object themselves.
// NOTE: Expected to panic if there is an error marshaling.
type Signable interface {
	SignBytes(chainID string) []byte
}
