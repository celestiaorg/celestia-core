package statesync

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/light"
	"github.com/cometbft/cometbft/light/provider"
	mockp "github.com/cometbft/cometbft/light/provider/mock"
	lightdb "github.com/cometbft/cometbft/light/store/db"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAStateProvider(t *testing.T) {
	const chain = "pq-state-sync"

	vals := make([]*types.Validator, 100)
	pvs := make([]types.PrivValidator, 100)
	for i := range vals {
		key, err := mldsa65.GenPrivKeyFromSeed(bytes.Repeat([]byte{byte(i)}, 32))
		require.NoError(t, err)

		vals[i] = types.NewValidator(key.PubKey(), 10)
		pvs[i] = types.NewMockPVWithParams(key, false, false)
	}

	headers, sets := genLightChainWithValidators(
		t, chain, 4, time.Now().UTC().Add(-time.Hour), types.NewValidatorSet(vals), pvs,
	)

	// State sync fetches signed headers and validator sets via the light/RPC
	// provider, not the 512 KiB consensus channel or the snapshot metadata channel.
	for h, header := range headers {
		lb := &types.LightBlock{SignedHeader: header, ValidatorSet: sets[h]}
		pb, err := lb.ToProto()
		require.NoError(t, err)

		wire, err := pb.Marshal()
		require.NoError(t, err)
		require.Greater(t, len(wire), 512*1024)

		var decoded cmtproto.LightBlock
		require.NoError(t, decoded.Unmarshal(wire))

		restored, err := types.LightBlockFromProto(&decoded)
		require.NoError(t, err)
		require.NoError(t, restored.ValidateBasic(chain))
		require.Equal(t, sets[h].Hash(), restored.ValidatorSet.Hash())
		require.NoError(t, restored.ValidatorSet.VerifyCommit(chain, restored.Commit.BlockID, h, restored.Commit))

		response := coretypes.ResultCommit{SignedHeader: *header, CanonicalCommit: true}
		raw, err := cmtjson.Marshal(response)
		require.NoError(t, err)

		var rpc coretypes.ResultCommit
		require.NoError(t, cmtjson.Unmarshal(raw, &rpc))
		require.Equal(t, header.Commit, rpc.Commit)

		headers[h] = restored.SignedHeader
		sets[h] = restored.ValidatorSet

		t.Logf("height=%d light block protobuf=%d commit RPC JSON=%d", h, len(wire), len(raw))
	}

	newProvider := func() *lightClientStateProvider {
		primary, witness := mockp.New(chain, headers, sets), mockp.New(chain, headers, sets)
		lc, err := light.NewClient(
			context.Background(),
			chain,
			light.TrustOptions{Period: 24 * time.Hour, Height: 4, Hash: headers[4].Hash()},
			primary,
			[]provider.Provider{witness},
			lightdb.New(dbm.NewMemDB(), ""),
			light.Logger(log.NewNopLogger()),
		)
		require.NoError(t, err)
		return &lightClientStateProvider{lc: lc}
	}

	sp := newProvider()
	commit, err := sp.Commit(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, headers[1].Commit, commit)

	hash, err := sp.AppHash(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, []byte(headers[2].AppHash), hash)

	// Backwards light verification alone does not check all signatures; the
	// state provider must reject the corrupted commit before bootstrapping.
	headers[1].Commit.Signatures[0].Signature[0] ^= 1
	sp = newProvider()
	_, err = sp.Commit(context.Background(), 1)
	require.Error(t, err)
}
