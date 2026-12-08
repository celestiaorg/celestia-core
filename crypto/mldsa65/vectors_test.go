package mldsa65_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/mldsa65"
)

func TestIndependentVectors(t *testing.T) {
	// NIST ACVP ML-DSA-keyGen-FIPS204, tgId=2/tcId=26, as distributed in
	// CIRCL v1.6.3 sign/mldsa/testdata. Hashes cover the complete packed keys.
	seed, err := hex.DecodeString("70CEFB9AED5B68E018B079DA8284B9D5CAD5499ED9C265FF73588005D85C225C")
	require.NoError(t, err)

	key, err := mldsa65.GenPrivKeyFromSeed(seed)
	require.NoError(t, err)

	publicHash := sha256.Sum256(key.PubKey().Bytes())
	privateHash := sha256.Sum256(key.Bytes())
	require.Equal(t, "646b26b8d09dbc9e865b6a006c693a3127b065e62fab5fbe8b159c416462feb6", hex.EncodeToString(publicHash[:]))
	require.Equal(t, "3894dc56a4553781d68ff0d1b6fcf1b4876085ea602fb6f8738def50ed7d4c75", hex.EncodeToString(privateHash[:]))
	require.Equal(t, "646b26b8d09dbc9e865b6a006c693a3127b065e6", hex.EncodeToString(key.PubKey().Address()))

	// C2SP/Wycheproof mldsa_65_seed_sign_test.json, tcId=1 (github/gendx
	// generator v0.1), distributed in CIRCL v1.6.3 sign/schemes/testdata.
	key, err = mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{0x2a}, 32))
	require.NoError(t, err)

	msg := []byte("Hello world")
	sig, err := key.Sign(msg)
	require.NoError(t, err)

	digest := sha256.Sum256(sig)
	require.Equal(t, "39fbbb0d97a52c79844213b325af823a7f16a174e00a5b3daeb3e6e6d1c89681", hex.EncodeToString(digest[:]))

	again, err := key.Sign(msg)
	require.NoError(t, err)
	require.Equal(t, sig, again)
	require.True(t, key.PubKey().VerifySignature(msg, sig))
}

func TestMalformedAndZeroKeys(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, mldsa65.SeedSize))
	require.NoError(t, err)

	msg := []byte("chain/domain/message")
	sig, err := key.Sign(msg)
	require.NoError(t, err)

	other, err := mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{1}, mldsa65.SeedSize))
	require.NoError(t, err)
	require.False(t, other.PubKey().VerifySignature(msg, sig))

	for _, bad := range [][]byte{nil, sig[:len(sig)-1], append(bytes.Clone(sig), 0)} {
		require.False(t, key.PubKey().VerifySignature(msg, bad))
	}

	for _, n := range []int{0, mldsa65.PubKeySize - 1, mldsa65.PubKeySize + 1} {
		_, err := mldsa65.NewPubKeyFromBytes(make([]byte, n))
		require.ErrorIs(t, err, mldsa65.ErrInvalidPubKeySize)
	}

	for _, n := range []int{0, mldsa65.PrivKeySize - 1, mldsa65.PrivKeySize + 1} {
		_, err := mldsa65.NewPrivKeyFromBytes(make([]byte, n))
		require.ErrorIs(t, err, mldsa65.ErrInvalidPrivKeySize)
	}

	for _, n := range []int{0, mldsa65.SeedSize - 1, mldsa65.SeedSize + 1} {
		_, err := mldsa65.GenPrivKeyFromSeed(make([]byte, n))
		require.Error(t, err)
	}

	var pub mldsa65.PubKey
	var priv mldsa65.PrivKey

	require.Nil(t, pub.Bytes())
	require.Empty(t, pub.Address())
	require.False(t, pub.VerifySignature(msg, sig))

	require.Nil(t, priv.Bytes())
	require.Empty(t, priv.PubKey().Address())

	_, err = priv.Sign(msg)
	require.ErrorIs(t, err, mldsa65.ErrInvalidPrivKeySize)

	for _, raw := range []string{`null`, `""`, `"AA=="`, `{}`, `"!"`} {
		require.Error(t, json.Unmarshal([]byte(raw), &pub))
		require.Error(t, json.Unmarshal([]byte(raw), &priv))
	}
}

func TestConcurrentSignAndVerify(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	pub := key.PubKey()

	for i := range 16 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()

			msg := []byte{byte(i)}
			sig, err := key.Sign(msg)
			require.NoError(t, err)
			require.True(t, pub.VerifySignature(msg, sig))
		})
	}
}
