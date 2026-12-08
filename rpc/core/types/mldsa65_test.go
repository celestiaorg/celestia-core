package coretypes

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto/mldsa65"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAValidatorResponseJSON(t *testing.T) {
	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	result := ResultValidators{
		BlockHeight: 1,
		Validators:  []*types.Validator{types.NewValidator(key.PubKey(), 10)},
		Count:       1,
		Total:       1,
	}

	raw, err := cmtjson.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(raw), mldsa65.PubKeyName)

	var decoded ResultValidators
	require.NoError(t, cmtjson.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Validators, 1)
	require.NoError(t, decoded.Validators[0].ValidateBasic())
	require.Equal(t, key.PubKey().Bytes(), decoded.Validators[0].PubKey.Bytes())
	require.Equal(t, result.BlockHeight, decoded.BlockHeight)
}
