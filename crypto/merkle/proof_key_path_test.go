package merkle

import (
	// it is ok to use math/rand here: we do not need a cryptographically secure random
	// number generator here and we can run the tests a bit faster
	crand "crypto/rand"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeyPath(t *testing.T) {
	var path KeyPath
	keys := make([][]byte, 10)
	alphanum := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

	for d := 0; d < 1e4; d++ {
		path = nil

		for i := range keys {
			enc := keyEncoding(rand.Intn(int(KeyEncodingMax)))
			keys[i] = make([]byte, rand.Uint32()%20)
			switch enc {
			case KeyEncodingURL:
				for j := range keys[i] {
					keys[i][j] = alphanum[rand.Intn(len(alphanum))]
				}
			case KeyEncodingHex:
				_, _ = crand.Read(keys[i])
			default:
				panic("Unexpected encoding")
			}
			path = path.AppendKey(keys[i], enc)
		}

		res, err := KeyPathToKeys(path.String())
		require.Nil(t, err)
		require.Equal(t, len(keys), len(res))

		for i, key := range keys {
			require.Equal(t, key, res[i])
		}
	}
}

// TestKeyPathURLKeyWithHexMarkerPrefix is a regression test ensuring that a
// URL-encoded key whose bytes begin with "x:" round-trips correctly and is not
// misinterpreted as a hex-encoded key by KeyPathToKeys. The existing
// TestKeyPath above only exercises alphanumeric URL keys, which never collide
// with the "x:" hex-encoding marker.
func TestKeyPathURLKeyWithHexMarkerPrefix(t *testing.T) {
	keys := [][]byte{
		[]byte("x:"),
		[]byte("x:ff"),
		[]byte("x:0102"),
		[]byte("x:/abc"),
		{'x', ':', 0x00, 0xff},
	}
	for _, key := range keys {
		path := KeyPath{}.AppendKey(key, KeyEncodingURL).String()
		got, err := KeyPathToKeys(path)
		require.NoError(t, err, "String()=%q", path)
		require.Len(t, got, 1)
		require.Equal(t, key, got[0], "URL key %q did not round-trip (String()=%q)", string(key), path)
	}
}
