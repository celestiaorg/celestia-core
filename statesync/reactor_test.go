package statesync

import (
	"net"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/p2p"
	cmtconn "github.com/cometbft/cometbft/p2p/conn"
	p2pmocks "github.com/cometbft/cometbft/p2p/mocks"
	ssproto "github.com/cometbft/cometbft/proto/tendermint/statesync"
	proxymocks "github.com/cometbft/cometbft/proxy/mocks"
)

func TestReactor_Receive_ChunkRequest(t *testing.T) {
	testcases := map[string]struct {
		request        *ssproto.ChunkRequest
		chunk          []byte
		expectResponse *ssproto.ChunkResponse
	}{
		"chunk is returned": {
			&ssproto.ChunkRequest{Height: 1, Format: 1, Index: 1},
			[]byte{1, 2, 3},
			&ssproto.ChunkResponse{Height: 1, Format: 1, Index: 1, Chunk: []byte{1, 2, 3}},
		},
		"empty chunk is returned, as nil": {
			&ssproto.ChunkRequest{Height: 1, Format: 1, Index: 1},
			[]byte{},
			&ssproto.ChunkResponse{Height: 1, Format: 1, Index: 1, Chunk: nil},
		},
		"nil (missing) chunk is returned as missing": {
			&ssproto.ChunkRequest{Height: 1, Format: 1, Index: 1},
			nil,
			&ssproto.ChunkResponse{Height: 1, Format: 1, Index: 1, Missing: true},
		},
	}

	for name, tc := range testcases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			// Mock ABCI connection to return local snapshots
			conn := &proxymocks.AppConnSnapshot{}
			conn.On("LoadSnapshotChunk", mock.Anything, &abci.RequestLoadSnapshotChunk{
				Height: tc.request.Height,
				Format: tc.request.Format,
				Chunk:  tc.request.Index,
			}).Return(&abci.ResponseLoadSnapshotChunk{Chunk: tc.chunk}, nil)

			// Mock peer to store response, if found
			peer := &p2pmocks.Peer{}
			peer.On("ID").Return(p2p.ID("id"))
			peer.On("Status").Return(cmtconn.ConnectionStatus{})
			var response *ssproto.ChunkResponse
			if tc.expectResponse != nil {
				peer.On("TrySend", mock.MatchedBy(func(i interface{}) bool {
					e, ok := i.(p2p.Envelope)
					return ok && e.ChannelID == ChunkChannel
				})).Run(func(args mock.Arguments) {
					e := args[0].(p2p.Envelope)

					// Marshal to simulate a wire roundtrip.
					bz, err := proto.Marshal(e.Message)
					require.NoError(t, err)
					err = proto.Unmarshal(bz, e.Message)
					require.NoError(t, err)
					response = e.Message.(*ssproto.ChunkResponse)
				}).Return(true)
			}

			// Start a reactor and send a ssproto.ChunkRequest, then wait for and check response
			cfg := config.DefaultStateSyncConfig()
			r := NewReactor(*cfg, conn, nil, NopMetrics())
			err := r.Start()
			require.NoError(t, err)
			t.Cleanup(func() {
				if err := r.Stop(); err != nil {
					t.Error(err)
				}
			})

			r.Receive(p2p.Envelope{
				ChannelID: ChunkChannel,
				Src:       peer,
				Message:   tc.request,
			})
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, tc.expectResponse, response)

			conn.AssertExpectations(t)
			peer.AssertExpectations(t)
		})
	}
}

// TestReactor_Receive_OversizedSnapshotResponse_NilSyncer verifies that
// receiving a SnapshotsResponse with Chunks > MaxSnapshotChunks does not
// nil-dereference r.syncer when no state sync is in progress.
func TestReactor_Receive_OversizedSnapshotResponse_NilSyncer(t *testing.T) {
	cfg := config.DefaultStateSyncConfig()
	conn := &proxymocks.AppConnSnapshot{}

	peer := &p2pmocks.Peer{}
	peer.On("ID").Return(p2p.ID("attacker"))
	peer.On("IsRunning").Return(true)
	peer.On("Stop").Return(nil)
	peer.On("FlushStop").Return()
	peer.On("String").Return("peer-attacker")
	peer.On("RemoteAddr").Return(&net.TCPAddr{IP: net.IP{127, 0, 0, 1}, Port: 26656})
	peer.On("CloseConn").Return(nil)
	peer.On("NodeInfo").Return(p2p.DefaultNodeInfo{})
	peer.On("SetRemovalFailed").Return()
	peer.On("GetRemovalFailed").Return(false)
	peer.On("IsPersistent").Return(false)
	peer.On("IsOutbound").Return(false)
	peer.On("SocketAddr").Return(nil)
	peer.On("HasIPChanged").Return(false)

	r := NewReactor(*cfg, conn, nil, NopMetrics())

	sw := p2p.MakeSwitch(
		config.DefaultP2PConfig(),
		0,
		func(i int, sw *p2p.Switch) *p2p.Switch { return sw },
	)
	r.SetSwitch(sw)

	err := r.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := r.Stop(); err != nil {
			t.Error(err)
		}
	})

	// This should NOT panic even though r.syncer is nil.
	require.NotPanics(t, func() {
		r.Receive(p2p.Envelope{
			ChannelID: SnapshotChannel,
			Src:       peer,
			Message: &ssproto.SnapshotsResponse{
				Height: 1,
				Format: 1,
				Chunks: cfg.MaxSnapshotChunks + 1,
				Hash:   []byte{1},
			},
		})
	})
}

func TestReactor_Receive_SnapshotsRequest(t *testing.T) {
	testcases := map[string]struct {
		snapshots       []*abci.Snapshot
		expectResponses []*ssproto.SnapshotsResponse
	}{
		"no snapshots": {nil, []*ssproto.SnapshotsResponse{}},
		">10 unordered snapshots": {
			[]*abci.Snapshot{
				{Height: 1, Format: 2, Chunks: 7, Hash: []byte{1, 2}, Metadata: []byte{1}},
				{Height: 2, Format: 2, Chunks: 7, Hash: []byte{2, 2}, Metadata: []byte{2}},
				{Height: 3, Format: 2, Chunks: 7, Hash: []byte{3, 2}, Metadata: []byte{3}},
				{Height: 1, Format: 1, Chunks: 7, Hash: []byte{1, 1}, Metadata: []byte{4}},
				{Height: 2, Format: 1, Chunks: 7, Hash: []byte{2, 1}, Metadata: []byte{5}},
				{Height: 3, Format: 1, Chunks: 7, Hash: []byte{3, 1}, Metadata: []byte{6}},
				{Height: 1, Format: 4, Chunks: 7, Hash: []byte{1, 4}, Metadata: []byte{7}},
				{Height: 2, Format: 4, Chunks: 7, Hash: []byte{2, 4}, Metadata: []byte{8}},
				{Height: 3, Format: 4, Chunks: 7, Hash: []byte{3, 4}, Metadata: []byte{9}},
				{Height: 1, Format: 3, Chunks: 7, Hash: []byte{1, 3}, Metadata: []byte{10}},
				{Height: 2, Format: 3, Chunks: 7, Hash: []byte{2, 3}, Metadata: []byte{11}},
				{Height: 3, Format: 3, Chunks: 7, Hash: []byte{3, 3}, Metadata: []byte{12}},
			},
			[]*ssproto.SnapshotsResponse{
				{Height: 3, Format: 4, Chunks: 7, Hash: []byte{3, 4}, Metadata: []byte{9}},
				{Height: 3, Format: 3, Chunks: 7, Hash: []byte{3, 3}, Metadata: []byte{12}},
				{Height: 3, Format: 2, Chunks: 7, Hash: []byte{3, 2}, Metadata: []byte{3}},
				{Height: 3, Format: 1, Chunks: 7, Hash: []byte{3, 1}, Metadata: []byte{6}},
				{Height: 2, Format: 4, Chunks: 7, Hash: []byte{2, 4}, Metadata: []byte{8}},
				{Height: 2, Format: 3, Chunks: 7, Hash: []byte{2, 3}, Metadata: []byte{11}},
				{Height: 2, Format: 2, Chunks: 7, Hash: []byte{2, 2}, Metadata: []byte{2}},
				{Height: 2, Format: 1, Chunks: 7, Hash: []byte{2, 1}, Metadata: []byte{5}},
				{Height: 1, Format: 4, Chunks: 7, Hash: []byte{1, 4}, Metadata: []byte{7}},
				{Height: 1, Format: 3, Chunks: 7, Hash: []byte{1, 3}, Metadata: []byte{10}},
			},
		},
	}

	for name, tc := range testcases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			// Mock ABCI connection to return local snapshots
			conn := &proxymocks.AppConnSnapshot{}
			conn.On("ListSnapshots", mock.Anything, &abci.RequestListSnapshots{}).Return(&abci.ResponseListSnapshots{
				Snapshots: tc.snapshots,
			}, nil)

			// Mock peer to catch responses and store them in a slice
			responses := []*ssproto.SnapshotsResponse{}
			peer := &p2pmocks.Peer{}
			peer.On("Status").Return(cmtconn.ConnectionStatus{})
			if len(tc.expectResponses) > 0 {
				peer.On("ID").Return(p2p.ID("id"))
				peer.On("TrySend", mock.MatchedBy(func(i interface{}) bool {
					e, ok := i.(p2p.Envelope)
					return ok && e.ChannelID == SnapshotChannel
				})).Run(func(args mock.Arguments) {
					e := args[0].(p2p.Envelope)

					// Marshal to simulate a wire roundtrip.
					bz, err := proto.Marshal(e.Message)
					require.NoError(t, err)
					err = proto.Unmarshal(bz, e.Message)
					require.NoError(t, err)
					responses = append(responses, e.Message.(*ssproto.SnapshotsResponse))
				}).Return(true)
			}

			// Start a reactor and send a SnapshotsRequestMessage, then wait for and check responses
			cfg := config.DefaultStateSyncConfig()
			r := NewReactor(*cfg, conn, nil, NopMetrics())
			err := r.Start()
			require.NoError(t, err)
			t.Cleanup(func() {
				if err := r.Stop(); err != nil {
					t.Error(err)
				}
			})

			r.Receive(p2p.Envelope{
				ChannelID: SnapshotChannel,
				Src:       peer,
				Message:   &ssproto.SnapshotsRequest{},
			})
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, tc.expectResponses, responses)

			conn.AssertExpectations(t)
			peer.AssertExpectations(t)
		})
	}
}

// fullQueueStatus reports a connection whose send queue for chID is full.
func fullQueueStatus(chID byte) cmtconn.ConnectionStatus {
	return cmtconn.ConnectionStatus{Channels: []cmtconn.ChannelStatus{
		{ID: chID, SendQueueCapacity: 10, SendQueueSize: 10},
	}}
}

// TestReactor_Receive_SkipsRequestWhenSendQueueFull checks that Receive does
// not ask the app for data when the reply cannot be queued for the peer.
func TestReactor_Receive_SkipsRequestWhenSendQueueFull(t *testing.T) {
	testcases := map[string]struct {
		chID        byte
		msg         proto.Message
		messageType string
	}{
		"chunk request":     {ChunkChannel, &ssproto.ChunkRequest{Height: 1, Format: 1, Index: 1}, "chunk_response"},
		"snapshots request": {SnapshotChannel, &ssproto.SnapshotsRequest{}, "snapshots_response"},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			// The connection has no expectations, so any ABCI call fails the test.
			conn := &proxymocks.AppConnSnapshot{}

			peer := &p2pmocks.Peer{}
			peer.On("ID").Return(p2p.ID("id")).Maybe()
			peer.On("Status").Return(fullQueueStatus(tc.chID))

			notSent := newCountingCounter()
			m := NopMetrics()
			m.RepliesNotSent = notSent
			r := NewReactor(*config.DefaultStateSyncConfig(), conn, nil, m)
			require.NoError(t, r.Start())
			t.Cleanup(func() {
				if err := r.Stop(); err != nil {
					t.Error(err)
				}
			})

			r.Receive(p2p.Envelope{ChannelID: tc.chID, Src: peer, Message: tc.msg})

			conn.AssertExpectations(t)
			peer.AssertExpectations(t)
			peer.AssertNotCalled(t, "TrySend", mock.Anything)
			assert.Equal(t, float64(1), notSent.countFor(tc.messageType, "send_queue_full"))
			assert.Equal(t, float64(0), notSent.countFor(tc.messageType, "try_send_failed"))
		})
	}
}

// TestReactor_Receive_CountsFailedTrySend checks that a reply that TrySend
// cannot queue is counted.
func TestReactor_Receive_CountsFailedTrySend(t *testing.T) {
	testcases := map[string]struct {
		chID        byte
		msg         proto.Message
		messageType string
	}{
		"chunk request":     {ChunkChannel, &ssproto.ChunkRequest{Height: 1, Format: 1, Index: 1}, "chunk_response"},
		"snapshots request": {SnapshotChannel, &ssproto.SnapshotsRequest{}, "snapshots_response"},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			conn := &proxymocks.AppConnSnapshot{}
			conn.On("LoadSnapshotChunk", mock.Anything, mock.Anything).
				Return(&abci.ResponseLoadSnapshotChunk{Chunk: []byte{1}}, nil).Maybe()
			conn.On("ListSnapshots", mock.Anything, mock.Anything).
				Return(&abci.ResponseListSnapshots{Snapshots: []*abci.Snapshot{
					{Height: 2, Format: 1, Chunks: 1, Hash: []byte{2}},
					{Height: 1, Format: 1, Chunks: 1, Hash: []byte{1}},
				}}, nil).Maybe()

			peer := &p2pmocks.Peer{}
			peer.On("ID").Return(p2p.ID("id")).Maybe()
			peer.On("Status").Return(cmtconn.ConnectionStatus{})
			peer.On("TrySend", mock.Anything).Return(false)

			notSent := newCountingCounter()
			m := NopMetrics()
			m.RepliesNotSent = notSent
			r := NewReactor(*config.DefaultStateSyncConfig(), conn, nil, m)
			require.NoError(t, r.Start())
			t.Cleanup(func() {
				if err := r.Stop(); err != nil {
					t.Error(err)
				}
			})

			r.Receive(p2p.Envelope{ChannelID: tc.chID, Src: peer, Message: tc.msg})

			want := float64(1)
			if tc.chID == SnapshotChannel {
				want = 2 // one per snapshot
			}
			assert.Equal(t, want, notSent.countFor(tc.messageType, "try_send_failed"))
			assert.Equal(t, float64(0), notSent.countFor(tc.messageType, "send_queue_full"))
		})
	}
}

func TestReactorRecvCapacityOnlyWhileSyncing(t *testing.T) {
	r := NewReactor(*config.DefaultStateSyncConfig(), &proxymocks.AppConnSnapshot{}, nil, NopMetrics())
	capacity := r.recvCapacityFn(chunkMsgSize)
	require.Equal(t, maxUnrequestedMsgSize, capacity("peer"))
	r.syncing.Store(true)
	require.Equal(t, chunkMsgSize, capacity("peer"))
	r.syncing.Store(false)
	require.Equal(t, maxUnrequestedMsgSize, capacity("peer"))
}
