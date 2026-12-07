package privval

import (
	"bytes"
	"encoding/binary"
	"math"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/crypto/mldsa65"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/protoio"
	p2pconn "github.com/cometbft/cometbft/p2p/conn"
	pvproto "github.com/cometbft/cometbft/proto/tendermint/privval"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func maxMLDSAVote() *cmtproto.Vote {
	return &cmtproto.Vote{
		Type:   cmtproto.PrecommitType,
		Height: math.MaxInt64,
		Round:  math.MaxInt32,
		BlockID: cmtproto.BlockID{
			Hash: bytes.Repeat([]byte{1}, 32),
			PartSetHeader: cmtproto.PartSetHeader{
				Total: types.MaxBlockPartsCount,
				Hash:  bytes.Repeat([]byte{2}, 32),
			},
		},
		Timestamp:          time.Unix(-62135596800, 999999999).UTC(),
		ValidatorAddress:   make([]byte, 20),
		ValidatorIndex:     math.MaxInt32,
		Signature:          make([]byte, types.MaxSignatureSize),
		Extension:          make([]byte, types.MaxVoteExtensionSize),
		ExtensionSignature: make([]byte, types.MaxSignatureSize),
	}
}

// Exercise the actual endpoint reader, including its length-prefix guard, without
// requiring an OS listener. Run in both directions: the same reader serves both.
func TestMLDSASignerWireBudgets(t *testing.T) {
	vote := maxMLDSAVote()
	proposal := &cmtproto.Proposal{
		Type:      cmtproto.ProposalType,
		Height:    vote.Height,
		Round:     vote.Round,
		PolRound:  -1,
		BlockID:   vote.BlockID,
		Timestamp: vote.Timestamp,
		Signature: vote.Signature,
	}

	key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
	require.NoError(t, err)

	pv := types.NewMockPVWithParams(key, false, false)
	pubResp, err := DefaultValidationRequestHandler(pv, mustWrapMsg(&pvproto.PubKeyRequest{ChainId: "pq"}), "pq")
	require.NoError(t, err)

	messages := map[string]pvproto.Message{
		"pubkey":                 pubResp,
		"vote-request-retry":     mustWrapMsg(&pvproto.SignVoteRequest{Vote: vote, ChainId: strings.Repeat("c", types.MaxChainIDLen)}),
		"vote-response":          mustWrapMsg(&pvproto.SignedVoteResponse{Vote: *vote}),
		"proposal-request-retry": mustWrapMsg(&pvproto.SignProposalRequest{Proposal: proposal, ChainId: strings.Repeat("c", types.MaxChainIDLen)}),
		"proposal-response":      mustWrapMsg(&pvproto.SignedProposalResponse{Proposal: *proposal}),
		"raw-response":           mustWrapMsg(&pvproto.SignedRawBytesResponse{Signature: vote.Signature}),
	}

	// The raw RPC has no payload-specific limit. Fill its envelope to the byte cap.
	raw := &pvproto.SignRawBytesRequest{
		ChainId:  strings.Repeat("c", types.MaxChainIDLen),
		UniqueId: "compactBlock",
		RawBytes: make([]byte, maxRemoteSignerMsgSize),
	}
	wrapped := mustWrapMsg(raw)
	raw.RawBytes = raw.RawBytes[:len(raw.RawBytes)-(wrapped.Size()-maxRemoteSignerMsgSize)]
	wrapped = mustWrapMsg(raw)
	messages["raw-request-at-cap"] = wrapped
	require.Equal(t, maxRemoteSignerMsgSize, wrapped.Size())

	for name, msg := range messages {
		t.Run(name, func(t *testing.T) {
			encoded, err := protoio.MarshalDelimited(&msg)
			require.NoError(t, err)
			require.LessOrEqual(t, msg.Size(), maxRemoteSignerMsgSize)

			for i := 0; i < 2; i++ {
				a, b := net.Pipe()
				endpoint := NewSignerDialerEndpoint(log.NewNopLogger(), nil)
				endpoint.SetConnection(a)

				done := make(chan error, 1)
				go func() {
					_, e := b.Write(encoded)
					done <- e
					_ = b.Close()
				}()

				got, err := endpoint.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, msg, got)

				require.NoError(t, <-done)
				require.NoError(t, endpoint.Close())
			}

			t.Logf("body=%d delimited=%d cap=%d", msg.Size(), len(encoded), maxRemoteSignerMsgSize)
		})
	}

	t.Run("oversize-prefix", func(t *testing.T) {
		a, b := net.Pipe()
		defer b.Close()

		endpoint := NewSignerDialerEndpoint(log.NewNopLogger(), nil)
		endpoint.SetConnection(a)
		defer endpoint.Close()

		prefix := binary.AppendUvarint(nil, uint64(maxRemoteSignerMsgSize+1))
		done := make(chan error, 1)
		go func() { _, e := b.Write(prefix); done <- e }()

		_, err := endpoint.ReadMessage()
		require.Error(t, err)
		require.NoError(t, <-done)
	})
}

// Use the full signer services over an in-memory stream as well as TCP/Unix.
// This does not substitute for the OS socket cases when those cannot run.
func TestMLDSASignerStream(t *testing.T)  { testMLDSASigner(t, false) }
func TestMLDSASignerSockets(t *testing.T) { testMLDSASigner(t, true) }

func testMLDSASigner(t *testing.T, sockets bool) {
	t.Helper()

	setups := []dialerTestCase{{addr: "memory"}}
	if sockets {
		setups = getDialerTestCases(t)
	}

	for _, setup := range setups {
		t.Run(setup.addr, func(t *testing.T) {
			key, err := mldsa65.GenPrivKeyFromSeed(make([]byte, 32))
			require.NoError(t, err)

			dir := t.TempDir()
			kp, sp := filepath.Join(dir, "key.json"), filepath.Join(dir, "state.json")
			pv := NewFilePV(key, kp, sp)
			pv.Save()

			const chain = "pq-transport"

			vote := maxMLDSAVote()
			vote.Height = 2
			vote.Round = 1
			vote.Signature = nil
			vote.ExtensionSignature = nil
			vote.ValidatorAddress = key.PubKey().Address()

			proposal := &cmtproto.Proposal{
				Type:      cmtproto.ProposalType,
				Height:    2,
				Round:     1,
				PolRound:  -1,
				BlockID:   vote.BlockID,
				Timestamp: vote.Timestamp,
			}

			var firstSig, firstExt, rawSig []byte

			for epoch := 0; epoch < 2; epoch++ {
				pv = LoadFilePV(kp, sp)

				var sl *SignerListenerEndpoint
				var sd *SignerDialerEndpoint
				if sockets {
					// A maximum-size vote does not make the 100ms round trip
					// getMockEndpoints allows on a loaded machine.
					const timeout = 3 * time.Second
					sl = newSignerListenerEndpoint(log.TestingLogger(), setup.addr, timeout)
					sd = NewSignerDialerEndpoint(
						log.TestingLogger(),
						setup.dialer,
						SignerDialerEndpointTimeoutReadWrite(timeout),
						SignerDialerEndpointConnRetries(1e6),
					)

					open := make(chan struct{})
					startListenerEndpointAsync(t, sl, open)
					require.NoError(t, sd.Start())
					<-open
				} else {
					listener := bufconn.Listen(64 * 1024)
					sl = NewSignerListenerEndpoint(log.NewNopLogger(), listener)
					sd = NewSignerDialerEndpoint(
						log.NewNopLogger(),
						func() (net.Conn, error) { return listener.Dial() },
						SignerDialerEndpointRetryWaitInterval(time.Millisecond),
					)
				}

				client, err := NewSignerClient(sl, chain)
				require.NoError(t, err)

				server := NewSignerServer(sd, chain, pv)
				require.NoError(t, server.Start())
				t.Cleanup(func() {
					if server.IsRunning() {
						_ = server.Stop()
					}
					if sl.IsRunning() {
						_ = sl.Stop()
					}
				})

				pub, err := client.GetPubKey()
				require.NoError(t, err)
				require.Equal(t, key.PubKey(), pub)

				if epoch == 0 {
					require.NoError(t, client.SignProposal(chain, proposal))
					require.NoError(t, client.SignProposal(chain, proposal))
					require.True(t, pub.VerifySignature(types.ProposalSignBytes(chain, proposal), proposal.Signature))

					conflict := *proposal
					conflict.BlockID.Hash = bytes.Repeat([]byte{9}, 32)
					require.Error(t, client.SignProposal(chain, &conflict))
				} else {
					require.Error(t, client.SignProposal(chain, proposal))
				}

				require.NoError(t, client.SignVote(chain, vote))
				require.True(t, pub.VerifySignature(types.VoteSignBytes(chain, vote), vote.Signature))
				require.True(t, pub.VerifySignature(types.VoteExtensionSignBytes(chain, vote), vote.ExtensionSignature))

				if epoch == 0 {
					firstSig = bytes.Clone(vote.Signature)
					firstExt = bytes.Clone(vote.ExtensionSignature)
				}

				require.Equal(t, firstSig, vote.Signature)
				require.Equal(t, firstExt, vote.ExtensionSignature)

				client.endpoint.DropConnection()
				require.Eventually(t, func() bool {
					_, e := client.GetPubKey()
					return e == nil
				}, 30*time.Second, 10*time.Millisecond)

				require.NoError(t, client.SignVote(chain, vote))
				require.Equal(t, firstSig, vote.Signature)

				for _, conflict := range []string{"block", "height", "round", "step"} {
					bad := *vote
					switch conflict {
					case "block":
						bad.BlockID.Hash = bytes.Repeat([]byte{9}, 32)
					case "height":
						bad.Height--
					case "round":
						bad.Round--
					case "step":
						bad.Type = cmtproto.PrevoteType
						bad.Extension = nil
						bad.ExtensionSignature = nil
					}

					require.Error(t, client.SignVote(chain, &bad), conflict)
				}

				// Raw signing is domain separated, but intentionally has no H/R/S protection.
				payload := make([]byte, 200000)
				sig, err := client.SignRawBytes(chain, "compactBlock", payload)
				require.NoError(t, err)
				if epoch == 0 {
					rawSig = sig
				}
				require.Equal(t, rawSig, sig)

				signBytes, err := types.RawBytesMessageSignBytes(chain, "compactBlock", payload)
				require.NoError(t, err)
				require.True(t, pub.VerifySignature(signBytes, sig))

				for _, domain := range [][2]string{{"wrong-chain", "compactBlock"}, {chain, "compactBlockDigest"}} {
					bad, err := types.RawBytesMessageSignBytes(domain[0], domain[1], payload)
					require.NoError(t, err)
					require.False(t, pub.VerifySignature(bad, sig))
				}

				_, err = client.SignRawBytes("wrong-chain", "compactBlock", payload)
				require.Error(t, err)

				_, err = DefaultValidationRequestHandler(pv, mustWrapMsg(&pvproto.SignRawBytesRequest{ChainId: "wrong-chain"}), chain)
				require.Error(t, err)

				require.NoError(t, server.Stop())
				require.NoError(t, sl.Stop())
			}
		})
	}
}

func TestMLDSASignerSecretConnection(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	require.NoError(t, a.SetDeadline(time.Now().Add(10*time.Second)))
	require.NoError(t, b.SetDeadline(time.Now().Add(10*time.Second)))

	type result struct {
		conn net.Conn
		err  error
	}

	ready := make(chan result, 1)
	go func() {
		conn, err := p2pconn.MakeSecretConnection(b, ed25519.GenPrivKey())
		ready <- result{conn, err}
	}()

	left, err := p2pconn.MakeSecretConnection(a, ed25519.GenPrivKey())
	require.NoError(t, err)

	right := <-ready
	require.NoError(t, right.err)

	reader := NewSignerDialerEndpoint(log.NewNopLogger(), nil)
	reader.SetConnection(left)

	writer := NewSignerDialerEndpoint(log.NewNopLogger(), nil)
	writer.SetConnection(right.conn)

	message := mustWrapMsg(&pvproto.SignedVoteResponse{Vote: *maxMLDSAVote()})
	done := make(chan error, 1)
	go func() { done <- writer.WriteMessage(message) }()

	got, err := reader.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.Equal(t, message, got)
}
