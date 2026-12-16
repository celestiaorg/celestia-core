package encoding_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/crypto/secp256k1"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	pc "github.com/cometbft/cometbft/proto/tendermint/crypto"
)

func TestPublicKeyWireRoundTrip(t *testing.T) {
	pq, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	for _, tc := range []struct {
		key   crypto.PrivKey
		field byte
		name  string
	}{
		{ed25519.GenPrivKeyFromSecret([]byte("legacy")), 1, ed25519.PubKeyName},
		{secp256k1.GenPrivKeySecp256k1([]byte("legacy")), 2, secp256k1.PubKeyName},
		{pq, 4, mldsa65.PubKeyName},
	} {
		t.Run(tc.key.Type(), func(t *testing.T) {
			pub := tc.key.PubKey()

			pb, err := cryptoenc.PubKeyToProto(pub)
			require.NoError(t, err)
			bz, err := pb.Marshal()
			require.NoError(t, err)

			// Exact oneof field and length prefixes preserve the legacy wire format.
			prefix := []byte{tc.field<<3 | 2, byte(len(pub.Bytes()))}
			if tc.field == 4 {
				prefix = []byte{0x22, 0xa0, 0x0f}
			}

			require.Equal(t, slices.Concat(prefix, pub.Bytes()), bz)

			var decoded pc.PublicKey
			require.NoError(t, decoded.Unmarshal(bz))
			got, err := cryptoenc.PubKeyFromProto(decoded)
			require.NoError(t, err)
			require.True(t, pub.Equals(got))

			raw, err := cmtjson.Marshal(pub)
			require.NoError(t, err)
			require.Contains(t, string(raw), tc.name)

			var jsonKey crypto.PubKey
			require.NoError(t, cmtjson.Unmarshal(raw, &jsonKey))
			require.Equal(t, pub.Bytes(), jsonKey.Bytes())

			raw, err = cmtjson.Marshal(pb)
			require.NoError(t, err)
			require.NoError(t, cmtjson.Unmarshal(raw, &decoded))
			require.True(t, pb.Equal(decoded))
		})
	}
}

func TestRejectMalformedMLDSAProto(t *testing.T) {
	for _, n := range []int{0, mldsa65.PubKeySize - 1, mldsa65.PubKeySize + 1} {
		_, err := cryptoenc.PubKeyFromProto(pc.PublicKey{
			Sum: &pc.PublicKey_Mldsa65{Mldsa65: bytes.Repeat([]byte{1}, n)},
		})
		require.Error(t, err)
	}

	var nilKey *pc.PublicKey_Mldsa65
	_, err := cryptoenc.PubKeyFromProto(pc.PublicKey{Sum: nilKey})
	require.Error(t, err)

	_, err = cryptoenc.PubKeyToProto(mldsa65.PubKey{})
	require.Error(t, err)

	var unknown pc.PublicKey
	require.NoError(t, unknown.Unmarshal([]byte{0x1a, 1, 0})) // field 3 remains unknown
	_, err = cryptoenc.PubKeyFromProto(unknown)
	require.Error(t, err)

	var key crypto.PubKey
	require.Error(t, cmtjson.Unmarshal([]byte(`{"type":"unknown/PubKey","value":"AA=="}`), &key))
}
