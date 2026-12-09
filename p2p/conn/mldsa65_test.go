package conn_test

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/libs/log"
	conn "github.com/cometbft/cometbft/p2p/conn"
	cmtcons "github.com/cometbft/cometbft/proto/tendermint/consensus"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
)

func TestMLDSAVotePacketCapacity(t *testing.T) {
	const capacity = 512 * 1024 // Both consensus and propagation reactor byte caps.

	vote := &cmtproto.Vote{
		Type:               cmtproto.PrecommitType,
		Height:             1,
		Extension:          make([]byte, capacity),
		Signature:          make([]byte, types.MaxSignatureSize),
		ExtensionSignature: make([]byte, types.MaxSignatureSize),
	}
	envelope := (&cmtcons.Vote{Vote: vote}).Wrap()
	vote.Extension = vote.Extension[:len(vote.Extension)-(proto.Size(envelope)-capacity)]

	for _, oversize := range []bool{false, true} {
		if oversize {
			vote.Extension = append(vote.Extension, 0)
		}

		raw, err := proto.Marshal(envelope)
		require.NoError(t, err)

		a, b := net.Pipe()
		cfg := conn.DefaultMConnConfig()
		cfg.FlushThrottle = time.Millisecond
		cfg.SendRate = 1 << 30
		cfg.RecvRate = 1 << 30
		desc := []*conn.ChannelDescriptor{{
			ID:                  1,
			Priority:            1,
			RecvBufferCapacity:  1024,
			RecvMessageCapacity: capacity,
		}}

		received := make(chan []byte, 1)
		failed := make(chan interface{}, 1)
		receiver := conn.NewMConnectionWithConfig(
			a,
			desc,
			func(_ byte, raw []byte) { received <- bytes.Clone(raw) },
			func(e interface{}) { failed <- e },
			cfg,
		)
		sender := conn.NewMConnectionWithConfig(b, desc, func(byte, []byte) {}, func(interface{}) {}, cfg)

		receiver.SetLogger(log.NewNopLogger())
		sender.SetLogger(log.NewNopLogger())

		require.NoError(t, receiver.Start())
		require.NoError(t, sender.Start())
		t.Cleanup(func() {
			_ = sender.Stop()
			_ = receiver.Stop()
		})

		require.True(t, sender.Send(1, raw))
		select {
		case got := <-received:
			require.False(t, oversize)
			require.Equal(t, raw, got)
			require.Len(t, raw, capacity)
		case <-failed:
			require.True(t, oversize)
			require.Len(t, raw, capacity+1)
		case <-time.After(5 * time.Second):
			t.Fatal("message neither received nor rejected")
		}

		_ = sender.Stop()
		_ = receiver.Stop()
	}
}
