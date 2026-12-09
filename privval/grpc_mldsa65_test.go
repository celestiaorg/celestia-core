package privval_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/privval"
	pvproto "github.com/cometbft/cometbft/proto/tendermint/privval"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAGRPCStream(t *testing.T) { testMLDSAGRPC(t, false) }
func TestMLDSAGRPCSocket(t *testing.T) { testMLDSAGRPC(t, true) }

func testMLDSAGRPC(t *testing.T, socket bool) {
	t.Helper()

	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)
	pv := types.NewMockPVWithParams(key, false, false)

	var listener net.Listener
	options := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	target := "passthrough:///memory"

	if socket {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		target = listener.Addr().String()
	} else {
		memory := bufconn.Listen(64 * 1024)
		listener = memory
		options = append(options, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return memory.DialContext(ctx)
		}))
	}

	server := grpc.NewServer()
	pvproto.RegisterPrivValidatorAPIServer(server, privval.NewPrivValidatorGRPCServer(pv, testChainID, log.NewNopLogger()))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// New client connections exercise reconnects and deterministic raw retries.
	var signature []byte
	for epoch := 0; epoch < 2; epoch++ {
		conn, err := grpc.NewClient(target, options...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		client := pvproto.NewPrivValidatorAPIClient(conn)
		response, err := client.GetPubKey(ctx, &pvproto.PubKeyRequest{ChainId: testChainID})
		require.NoError(t, err)
		require.Nil(t, response.Error)
		require.Equal(t, key.PubKey().Bytes(), response.PubKey.GetMldsa65())

		// gRPC's existing default receive limit is 4 MiB of protobuf, excluding
		// the five-byte gRPC record header. No application-specific raw limit exists.
		request := &pvproto.SignRawBytesRequest{
			ChainId:  testChainID,
			UniqueId: "compactBlock",
			RawBytes: make([]byte, 4*1024*1024),
		}
		request.RawBytes = request.RawBytes[:len(request.RawBytes)-(request.Size()-4*1024*1024)]
		require.Equal(t, 4*1024*1024, request.Size())

		responseSig, err := client.SignRawBytes(ctx, request)
		require.NoError(t, err)
		require.Nil(t, responseSig.Error)

		if epoch == 0 {
			signature = responseSig.Signature
		}
		require.Equal(t, signature, responseSig.Signature)

		bz, err := types.RawBytesMessageSignBytes(testChainID, request.UniqueId, request.RawBytes)
		require.NoError(t, err)
		require.True(t, key.PubKey().VerifySignature(bz, signature))

		request.UniqueId = "compactBlockDigest"
		bz, err = types.RawBytesMessageSignBytes(testChainID, request.UniqueId, request.RawBytes)
		require.NoError(t, err)
		require.False(t, key.PubKey().VerifySignature(bz, signature))

		request.UniqueId = "compactBlock"
		request.RawBytes = append(request.RawBytes, 0)
		_, err = client.SignRawBytes(ctx, request)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))

		bad, err := client.SignRawBytes(ctx, &pvproto.SignRawBytesRequest{
			ChainId:  "wrong-chain",
			UniqueId: "compactBlock",
			RawBytes: []byte("data"),
		})
		require.NoError(t, err)
		require.NotNil(t, bad.Error)
		require.Empty(t, bad.Signature)

		require.NoError(t, conn.Close())
	}
}
