package cat

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log/term"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	db "github.com/cometbft/cometbft-db"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/internal/test"
	p2pmock "github.com/cometbft/cometbft/p2p/mock"

	cfg "github.com/cometbft/cometbft/config"

	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/conn"
	"github.com/cometbft/cometbft/p2p/mocks"
	protomem "github.com/cometbft/cometbft/proto/tendermint/mempool"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/types"
)

type peerState struct {
	height int64
}

func (ps peerState) GetHeight() int64 {
	return ps.height
}

// Send a bunch of txs to the first reactor's mempool and wait for them all to
// be received in the others.
func TestReactorBroadcastTxsMessage(t *testing.T) {
	config := cfg.TestConfig()
	const N = 20
	reactors := makeAndConnectReactors(t, config, N)

	txs := checkTxs(t, reactors[0].mempool, 10, mempool.UnknownPeerID)
	sort.Slice(txs, func(i, j int) bool {
		return txs[i].priority > txs[j].priority // N.B. higher priorities first
	})
	transactions := make(types.Txs, len(txs))
	for idx, tx := range txs {
		transactions[idx] = tx.tx
	}

	waitForTxsOnReactors(t, transactions, reactors)
}

// When two txs share a priority, gossip order across reactors is
// non-deterministic, so waitForTxsOnReactor must verify set membership rather
// than per-index equality. See issue #2945.
func TestWaitForTxsOnReactor_AcceptsArbitraryOrderForTiedPriorities(t *testing.T) {
	reactor, pool := setupReactor(t)
	t.Cleanup(func() { _ = reactor.Stop() })

	const sharedPriority = int64(5)
	txA := types.Tx(newTx(0, mempool.UnknownPeerID, []byte("A"), sharedPriority))
	txB := types.Tx(newTx(1, mempool.UnknownPeerID, []byte("B"), sharedPriority))

	require.NoError(t, pool.CheckTx(txA, nil, mempool.TxInfo{}))
	require.NoError(t, pool.CheckTx(txB, nil, mempool.TxInfo{}))

	// Pass expected in opposite order from insertion to exercise the
	// order-agnostic comparison.
	expected := types.CachedTxFromTxs(types.Txs{txB, txA})
	waitForTxsOnReactor(t, expected, reactor, 0)
}

func TestReactorSendWantTxAfterReceivingSeenTx(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)
	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	tx := newDefaultTx("hello")
	key := tx.Key()
	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)
	msgSeen := &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1}

	msgWant := &protomem.Message{
		Sum: &protomem.Message_WantTx{WantTx: &protomem.WantTx{TxKey: key[:]}},
	}

	peer := genPeer()
	env := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message:   msgWant,
	}
	peer.On("TrySend", env).Return(true)

	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	reactor.Receive(
		p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message:   msgSeen,
			Src:       peer,
		},
	)

	peer.AssertExpectations(t)
}

// TestReactorSeenTxDuringFailedSendIsNotLost verifies that when a WantTx send
// fails, the tx is requested from a peer that sent SeenTx while it was pending.
func TestReactorSeenTxDuringFailedSendIsNotLost(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	tx := newDefaultTx("hello")
	key := tx.Key()
	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	wantEnv := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{WantTx: &protomem.WantTx{TxKey: key[:]}},
		},
	}

	peers := genPeers(2)
	peerB, peerA := peers[0], peers[1]
	for _, peer := range peers {
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)
	}
	peerAID := reactor.ids.GetIDForPeer(peerA.ID())
	require.NotZero(t, peerAID)

	// While peerB's send is in flight, peerA sends SeenTx: the receive
	// path records peerA as a source but skips requesting, since the tx
	// appears to already be requested. peerB's send then fails.
	peerB.On("TrySend", wantEnv).Run(func(mock.Arguments) {
		reactor.Receive(p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
			Src:       peerA,
		})
		peerA.AssertNotCalled(t, "TrySend", mock.Anything)
		require.True(t, pool.seenTracker.Has(key, peerAID))
	}).Return(false).Once()
	peerA.On("TrySend", wantEnv).Return(true).Once()

	// the failed send must fall back to peerA rather than leaving the tx
	// with no active request
	require.False(t, reactor.requestTx(key, peerB))
	require.Equal(t, peerAID, reactor.requests.ForTx(key))
	require.True(t, reactor.requests.Has(peerAID, key))
	peerA.AssertExpectations(t)
	peerB.AssertExpectations(t)
}

// TestReactorFailedSendFallsBackToOtherSeenPeer verifies that after a WantTx
// send fails, its peer is dropped and the tx is requested from another peer.
func TestReactorFailedSendFallsBackToOtherSeenPeer(t *testing.T) {
	reactor, pool := setupReactor(t)

	tx := newDefaultTx("hello")
	key := tx.Key()

	wantEnv := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{WantTx: &protomem.WantTx{TxKey: key[:]}},
		},
	}

	peers := genPeers(2)
	peerB, peerA := peers[0], peers[1]
	for _, peer := range peers {
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)
	}
	peerBID := reactor.ids.GetIDForPeer(peerB.ID())
	peerAID := reactor.ids.GetIDForPeer(peerA.ID())

	// both peers are known sources for the tx
	pool.PeerHasTx(peerBID, key)
	pool.PeerHasTx(peerAID, key)

	peerB.On("TrySend", wantEnv).Return(false).Once()
	peerA.On("TrySend", wantEnv).Return(true).Once()

	require.False(t, reactor.requestTx(key, peerB))

	// the request moved to peerA and peerB is no longer a source
	require.Equal(t, peerAID, reactor.requests.ForTx(key))
	require.True(t, reactor.requests.Has(peerAID, key))
	require.False(t, pool.seenTracker.Has(key, peerBID))
	peerA.AssertExpectations(t)
	peerB.AssertExpectations(t)
}

func TestReactorSendsTxAfterReceivingWantTx(t *testing.T) {
	reactor, pool := setupReactor(t)

	tx := newDefaultTx("hello")
	key := tx.Key()
	txEnvelope := p2p.Envelope{
		Message:   &protomem.Txs{Txs: [][]byte{tx}},
		ChannelID: MempoolDataChannel,
	}

	msgWant := &protomem.WantTx{TxKey: key[:]}

	peer := genPeer()
	peer.On("TrySend", txEnvelope).Return(true)

	// add the transaction to the nodes pool. It's not connected to
	// any peers so it shouldn't broadcast anything yet
	require.NoError(t, pool.CheckTx(tx, nil, mempool.TxInfo{}))

	// Add the peer
	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)
	// The peer sends a want msg for this tx
	reactor.Receive(
		p2p.Envelope{
			ChannelID: MempoolWantsChannel,
			Message:   msgWant,
			Src:       peer,
		},
	)

	// Should send the tx to the peer in response
	peer.AssertExpectations(t)

	// pool should have marked the peer as having seen the tx
	peerID := reactor.ids.GetIDForPeer(peer.ID())
	require.True(t, pool.seenTracker.Has(key, peerID))
}

// TestReactorFailedWantTxReplyDoesNotMarkPeer verifies that when the reply to a
// WantTx can't be queued (the peer's send queue is full), the peer is not
// recorded as having the tx.
func TestReactorFailedWantTxReplyDoesNotMarkPeer(t *testing.T) {
	reactor, pool := setupReactor(t)

	tx := newDefaultTx("hello")
	key := tx.Key()
	txEnvelope := p2p.Envelope{
		Message:   &protomem.Txs{Txs: [][]byte{tx}},
		ChannelID: MempoolDataChannel,
	}

	peer := genPeer()
	peer.On("TrySend", txEnvelope).Return(false).Once()
	peer.On("IsRunning").Return(true)
	peer.On("NodeInfo").Return(p2p.DefaultNodeInfo{Channels: []byte{MempoolDataChannel}})

	require.NoError(t, pool.CheckTx(tx, nil, mempool.TxInfo{}))
	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)
	reactor.Receive(
		p2p.Envelope{
			ChannelID: MempoolWantsChannel,
			Message:   &protomem.WantTx{TxKey: key[:]},
			Src:       peer,
		},
	)

	peer.AssertExpectations(t)
	peerID := reactor.ids.GetIDForPeer(peer.ID())
	require.False(t, pool.seenTracker.Has(key, peerID))
}

func TestReactorReceivesRequestedTx(t *testing.T) {
	reactor, pool := setupReactor(t)

	peer := genPeer()
	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)

	tx := newDefaultTx("hello")
	key := tx.Key()
	requestTxFromPeer(t, reactor, peer, key)

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{tx}},
		Src:       peer,
	})

	require.Eventually(t, func() bool {
		return pool.Has(key)
	}, time.Second, 10*time.Millisecond, "requested tx should be added to the mempool")
}

func TestReactorBroadcastsSeenTxAfterReceivingTx(t *testing.T) {
	reactor, _ := setupReactor(t)

	tx := newDefaultTx("hello")
	key := tx.Key()
	txMsg := &protomem.Txs{Txs: [][]byte{tx}}

	seenMsg := &protomem.Message{
		Sum: &protomem.Message_SeenTx{SeenTx: &protomem.SeenTx{
			TxKey:    key[:],
			Signer:   []byte("sender-000-0"),
			Sequence: 0,
		}},
	}

	peers := genPeers(2)
	// only peer 1 should receive the seen tx message as peer 0 broadcasted
	// the transaction in the first place
	env := p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   seenMsg,
	}
	peers[1].On("TrySend", env).Return(true)

	_, err := reactor.InitPeer(peers[0])
	require.NoError(t, err)
	_, err = reactor.InitPeer(peers[1])
	require.NoError(t, err)
	requestTxFromPeer(t, reactor, peers[0], key)
	reactor.Receive(
		p2p.Envelope{
			ChannelID: mempool.MempoolChannel,
			Message:   txMsg,
			Src:       peers[0],
		},
	)

	peers[0].AssertExpectations(t)
	peers[1].AssertExpectations(t)
}

func TestRemovePeerRequestFromOtherPeer(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)
	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	tx := newDefaultTx("hello")
	key := tx.Key()
	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)
	peers := genPeers(2)
	_, err = reactor.InitPeer(peers[0])
	require.NoError(t, err)
	_, err = reactor.InitPeer(peers[1])
	require.NoError(t, err)

	seenMsg := &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1}

	wantMsg := &protomem.Message{
		Sum: &protomem.Message_WantTx{WantTx: &protomem.WantTx{TxKey: key[:]}},
	}
	env := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message:   wantMsg,
	}
	peers[0].On("TrySend", env).Return(true)
	peers[1].On("TrySend", env).Return(true)

	reactor.Receive(p2p.Envelope{
		Src:       peers[0],
		Message:   seenMsg,
		ChannelID: MempoolDataChannel,
	})
	time.Sleep(100 * time.Millisecond)
	reactor.Receive(p2p.Envelope{
		Src:       peers[1],
		Message:   seenMsg,
		ChannelID: MempoolDataChannel,
	})

	reactor.RemovePeer(peers[0], "test")

	peers[0].AssertExpectations(t)
	peers[1].AssertExpectations(t)

	require.True(t, reactor.mempool.seenTracker.Has(key, 2))
	// we should have automatically sent another request out for peer 2
	require.EqualValues(t, 2, reactor.requests.ForTx(key))
	require.True(t, reactor.requests.Has(2, key))
	require.False(t, reactor.mempool.seenTracker.Has(key, 1))
}

func TestMempoolVectors(t *testing.T) {
	testCases := []struct {
		testName string
		tx       []byte
		expBytes string
	}{
		{"tx 1", []byte{123}, "0a030a017b"},
		{"tx 2", []byte("proto encoding in mempool"), "0a1b0a1970726f746f20656e636f64696e6720696e206d656d706f6f6c"},
	}

	for _, tc := range testCases {
		tc := tc

		msg := protomem.Message{
			Sum: &protomem.Message_Txs{
				Txs: &protomem.Txs{Txs: [][]byte{tc.tx}},
			},
		}
		bz, err := msg.Marshal()
		require.NoError(t, err, tc.testName)

		require.Equal(t, tc.expBytes, hex.EncodeToString(bz), tc.testName)
	}
}

func TestLegacyReactorReceiveBasic(t *testing.T) {
	config := cfg.TestConfig()
	// if there were more than two reactors, the order of transactions could not be
	// asserted in waitForTxsOnReactors (due to transactions gossiping). If we
	// replace Connect2Switches (full mesh) with a func, which connects first
	// reactor to others and nothing else, this test should also pass with >2 reactors.
	const N = 1
	reactors := makeAndConnectReactors(t, config, N)
	var (
		reactor = reactors[0]
		peer    = p2pmock.NewPeer(nil)
	)
	defer func() {
		err := reactor.Stop()
		assert.NoError(t, err)
	}()

	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)
	reactor.AddPeer(peer)

	msg := &protomem.Message{
		Sum: &protomem.Message_Txs{
			Txs: &protomem.Txs{Txs: [][]byte{}},
		},
	}

	assert.NotPanics(t, func() {
		reactor.Receive(
			p2p.Envelope{
				ChannelID: mempool.MempoolChannel,
				Message:   msg,
				Src:       peer,
			},
		)
	})
}

func TestReactorReceiveRejectedTx(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)
	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	tx := newDefaultTx("rejected tx")
	txKey := tx.Key()
	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)
	peer := genPeer()

	// Add transaction to rejection cache to simulate it was previously rejected
	reactor.mempool.rejectedTxCache.Push(txKey, 1, "tx rejected")
	rejected, code, log := reactor.mempool.WasRecentlyRejected(txKey)
	assert.True(t, rejected)
	assert.Equal(t, uint32(1), code)
	assert.Equal(t, "tx rejected", log)

	// Send SeenTx message
	envelope := p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: txKey[:], Signer: signer, Sequence: 1},
		Src:       peer,
	}

	// Expect WantTx to be sent back
	peer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: txKey[:]},
			},
		},
	}).Return(true)

	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	reactor.Receive(envelope)

	peer.AssertExpectations(t)
}

func TestTryRequestQueuedTxRequestsFirstPeerOnly(t *testing.T) {
	reactor, _ := setupReactor(t)

	tx := newDefaultTx("request-first-peer")
	txKey := tx.Key()
	wantEnv := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: txKey[:]},
			},
		},
	}

	peers := genPeers(2)
	for _, peer := range peers {
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)
	}

	firstPeerID := reactor.ids.GetIDForPeer(peers[0].ID())
	secondPeerID := reactor.ids.GetIDForPeer(peers[1].ID())
	require.NotZero(t, firstPeerID)
	require.NotZero(t, secondPeerID)

	entry := &SeenEntry{
		txKey: txKey,
		peers: map[uint16]struct{}{firstPeerID: {}},
		pendingTxInfo: &PendingTxInfo{
			signer:   []byte("signer"),
			sequence: 1,
		},
	}

	peers[0].On("TrySend", wantEnv).Return(true).Once()

	require.True(t, reactor.tryRequestQueuedTx(entry))

	peers[0].AssertExpectations(t)
	peers[1].AssertNotCalled(t, "TrySend", mock.Anything)
}

func TestDefaultGossipDelay(t *testing.T) {
	// Test that DefaultGossipDelay is set to the expected value
	expectedDelay := 60 * time.Second
	assert.Equal(t, expectedDelay, DefaultGossipDelay, "DefaultGossipDelay should be 60 seconds")
}

func TestReactorOptionsVerifyAndComplete(t *testing.T) {
	tests := []struct {
		name     string
		opts     ReactorOptions
		expected ReactorOptions
		wantErr  bool
	}{
		{
			name: "default options should use DefaultGossipDelay",
			opts: ReactorOptions{},
			expected: ReactorOptions{
				MaxTxSize:                cfg.DefaultMempoolConfig().MaxTxBytes,
				MaxGossipDelay:           DefaultGossipDelay,
				MaxPersistentStickyPeers: defaultMaxPersistentStickyPeers,
			},
			wantErr: false,
		},
		{
			name: "custom MaxGossipDelay should be preserved",
			opts: ReactorOptions{
				MaxGossipDelay: 30 * time.Second,
			},
			expected: ReactorOptions{
				MaxTxSize:                cfg.DefaultMempoolConfig().MaxTxBytes,
				MaxGossipDelay:           30 * time.Second,
				MaxPersistentStickyPeers: defaultMaxPersistentStickyPeers,
			},
			wantErr: false,
		},
		{
			name: "negative MaxGossipDelay should return error",
			opts: ReactorOptions{
				MaxGossipDelay: -1 * time.Second,
			},
			wantErr: true,
		},
		{
			name: "negative MaxTxSize should return error",
			opts: ReactorOptions{
				MaxTxSize: -1,
			},
			wantErr: true,
		},
		{
			name: "unset MaxPersistentStickyPeers falls back to default",
			opts: ReactorOptions{},
			expected: ReactorOptions{
				MaxTxSize:                cfg.DefaultMempoolConfig().MaxTxBytes,
				MaxGossipDelay:           DefaultGossipDelay,
				MaxPersistentStickyPeers: defaultMaxPersistentStickyPeers,
			},
			wantErr: false,
		},
		{
			name: "negative MaxPersistentStickyPeers falls back to default",
			opts: ReactorOptions{MaxPersistentStickyPeers: -3},
			expected: ReactorOptions{
				MaxTxSize:                cfg.DefaultMempoolConfig().MaxTxBytes,
				MaxGossipDelay:           DefaultGossipDelay,
				MaxPersistentStickyPeers: defaultMaxPersistentStickyPeers,
			},
			wantErr: false,
		},
		{
			name: "custom MaxPersistentStickyPeers is preserved",
			opts: ReactorOptions{MaxPersistentStickyPeers: 7},
			expected: ReactorOptions{
				MaxTxSize:                cfg.DefaultMempoolConfig().MaxTxBytes,
				MaxGossipDelay:           DefaultGossipDelay,
				MaxPersistentStickyPeers: 7,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.VerifyAndComplete()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expected.MaxTxSize, tt.opts.MaxTxSize)
			assert.Equal(t, tt.expected.MaxGossipDelay, tt.opts.MaxGossipDelay)
			assert.Equal(t, tt.expected.MaxPersistentStickyPeers, tt.opts.MaxPersistentStickyPeers)
		})
	}
}

func setupReactor(t *testing.T) (*Reactor, *TxPool) {
	app := &application{kvstore.NewApplication(db.NewMemDB())}
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)
	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)
	return reactor, pool
}

func makeAndConnectReactors(t *testing.T, config *cfg.Config, n int) []*Reactor {
	reactors := make([]*Reactor, n)
	logger := mempoolLogger()
	for i := 0; i < n; i++ {
		var pool *TxPool
		reactors[i], pool = setupReactor(t)
		reactors[i].SetStickySalt([]byte{byte(i + 1)})
		pool.logger = logger.With("validator", i)
		reactors[i].SetLogger(logger.With("validator", i))
	}

	switches := p2p.MakeConnectedSwitches(config.P2P, n, func(i int, s *p2p.Switch) *p2p.Switch {
		s.AddReactor("MEMPOOL", reactors[i])
		return s
	}, p2p.Connect2Switches)

	t.Cleanup(func() {
		for _, s := range switches {
			if err := s.Stop(); err != nil {
				assert.NoError(t, err)
			}
		}
	})

	for _, r := range reactors {
		for _, peer := range r.Switch.Peers().List() {
			peer.Set(types.PeerStateKey, peerState{1})
		}
	}
	return reactors
}

// mempoolLogger is a TestingLogger which uses a different
// color for each validator ("validator" key must exist).
func mempoolLogger() log.Logger {
	return log.TestingLoggerWithColorFn(func(keyvals ...interface{}) term.FgBgColor {
		for i := 0; i < len(keyvals)-1; i += 2 {
			if keyvals[i] == "validator" {
				return term.FgBgColor{Fg: term.Color(uint8(keyvals[i+1].(int) + 1))}
			}
		}
		return term.FgBgColor{}
	})
}

func newMempoolWithApp(cc proxy.ClientCreator) (*TxPool, func()) {
	conf := test.ResetTestRoot("mempool_test")

	mp, cu := newMempoolWithAppAndConfig(cc, conf)
	return mp, cu
}

func newMempoolWithAppAndConfig(cc proxy.ClientCreator, conf *cfg.Config) (*TxPool, func()) {
	appConnMem, _ := cc.NewABCIClient()
	appConnMem.SetLogger(log.TestingLogger().With("module", "abci-client", "connection", "mempool"))
	err := appConnMem.Start()
	if err != nil {
		panic(err)
	}

	mp := NewTxPool(log.TestingLogger(), conf.Mempool, appConnMem, 1)

	return mp, func() { os.RemoveAll(conf.RootDir) }
}

func waitForTxsOnReactors(t *testing.T, txs types.Txs, reactors []*Reactor) {
	// wait for the txs in all mempools
	wg := new(sync.WaitGroup)
	for i, reactor := range reactors {
		wg.Add(1)
		go func(r *Reactor, reactorIndex int) {
			defer wg.Done()
			waitForTxsOnReactor(t, types.CachedTxFromTxs(txs), r, reactorIndex)
		}(reactor, i)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	timer := time.After(120 * time.Second)
	select {
	case <-timer:
		t.Fatal("Timed out waiting for txs")
	case <-done:
	}
}

func waitForTxsOnReactor(t *testing.T, txs []*types.CachedTx, reactor *Reactor, reactorIndex int) {
	mempool := reactor.mempool
	for mempool.Size() < len(txs) {
		time.Sleep(time.Millisecond * 100)
	}

	reapedTxs := mempool.ReapMaxTxs(len(txs))
	require.Equal(t, len(txs), len(reapedTxs),
		"reactor %d: expected %d txs, got %d", reactorIndex, len(txs), len(reapedTxs))
	// Compare as a set: across reactors, txs with equal priority can be reaped
	// in different orders depending on gossip arrival, so per-index equality is
	// non-deterministic. See issue #2945.
	for _, tx := range txs {
		_ = tx.Hash() // to set the hash field in the cached tx
		require.Contains(t, reapedTxs, tx,
			"reactor %d: missing expected tx %x", reactorIndex, tx)
	}
}

func genPeers(n int) []*mocks.Peer {
	peers := make([]*mocks.Peer, n)
	for i := 0; i < n; i++ {
		peers[i] = genPeer()
	}
	return peers

}

func genPeer() *mocks.Peer {
	peer := &mocks.Peer{}
	nodeKey := p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
	peer.On("ID").Return(nodeKey.ID())
	peer.On("Get", types.PeerStateKey).Return(nil).Maybe()
	peer.On("IsPersistent").Return(false).Maybe()
	return peer
}

// TestReactorDropsUnrequestedTx covers the pull-only guard: a tx that was
// never requested must not be processed or buffered, but the sender is still
// recorded as having it (it proved possession by delivering the bytes).
func TestReactorDropsUnrequestedTx(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	tx := newDefaultTx("unsolicited")
	key := tx.Key()

	// Deliberately no requestTxFromPeer: the tx arrives unsolicited.
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{tx}},
		Src:       peer,
	})

	require.False(t, pool.Has(key), "unrequested tx must not enter the mempool")
	require.Zero(t, app.CheckTxCalls(), "unrequested tx must not be processed through CheckTx")
	require.Empty(t, reactor.receivedBuffer.signerKeys(), "unrequested tx must not be buffered")
	require.True(t, pool.seenTracker.Has(key, peerID), "sender must be recorded as having the tx")
}

func TestReactorDropsStaleSequenceTx(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	tx := newDefaultTx("stale-tx")
	key := tx.Key()

	// Announced as future (seq 3 > expected 1), requested, and then the
	// signer's sequence advances past it before the tx arrives.
	require.True(t, reactor.mempool.seenTracker.AddPendingTx(key, peerID, signer, 3))
	requestTxFromPeer(t, reactor, peer, key)
	app.SetSequence(string(signer), 5)

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{tx}},
		Src:       peer,
	})

	require.False(t, pool.Has(key), "stale-sequence tx must not enter the mempool")
	require.Empty(t, reactor.receivedBuffer.signerKeys(), "stale-sequence tx must not be buffered")
	require.Zero(t, app.CheckTxCalls(), "stale-sequence tx must not be processed through CheckTx")
	require.Nil(t, pool.seenTracker.Get(key), "tracker must forget the tx")
}

// requestTxFromPeer drives the production request path so a subsequent receive
// is treated as solicited (CAT only accepts txs it requested). Going through
// reactor.requestTx keeps the scheduler entry and seenTracker.MarkRequested
// state identical to real operation, rather than reconstructing it by hand.
func requestTxFromPeer(t *testing.T, reactor *Reactor, peer *mocks.Peer, key types.TxKey) {
	t.Helper()
	peerID := reactor.ids.GetIDForPeer(peer.ID())
	require.NotZero(t, peerID, "peer must be initialized before requesting a tx from it")
	// A tx is only ever requested from a peer that announced it via SeenTx, which
	// marks the peer as having the tx. Mirror that so downstream broadcasts skip
	// the sender, matching real behavior.
	reactor.mempool.PeerHasTx(peerID, key)
	peer.On("TrySend", mock.MatchedBy(func(e p2p.Envelope) bool {
		return e.ChannelID == MempoolWantsChannel
	})).Return(true).Maybe()
	require.True(t, reactor.requestTx(key, peer), "failed to request tx from peer")
}

// sequenceTrackingApp is a test application that implements SequenceQuerier
type sequenceTrackingApp struct {
	*kvstore.Application
	mtx                sync.Mutex
	sequences          map[string]uint64
	querySequenceCalls map[string]int
	checkTxCalls       int
}

func newSequenceTrackingApp() *sequenceTrackingApp {
	return &sequenceTrackingApp{
		Application:        kvstore.NewApplication(db.NewMemDB()),
		sequences:          make(map[string]uint64),
		querySequenceCalls: make(map[string]int),
	}
}

func (app *sequenceTrackingApp) CheckTx(ctx context.Context, req *abcitypes.RequestCheckTx) (*abcitypes.ResponseCheckTx, error) {
	app.mtx.Lock()
	app.checkTxCalls++
	app.mtx.Unlock()

	var (
		priority int64
		sender   string
	)

	parts := bytes.Split(req.Tx, []byte("="))
	if len(parts) == 3 {
		v, err := strconv.ParseInt(string(parts[2]), 10, 64)
		if err != nil {
			return &abcitypes.ResponseCheckTx{
				Priority:  priority,
				Code:      100,
				GasWanted: 1,
			}, nil
		}
		priority = v
		sender = string(parts[0])
	} else {
		return &abcitypes.ResponseCheckTx{
			Priority:  priority,
			Code:      101,
			GasWanted: 1,
			Log:       "invalid-tx-format",
		}, nil
	}

	return &abcitypes.ResponseCheckTx{
		Priority:  priority,
		Address:   []byte(sender),
		Code:      abcitypes.CodeTypeOK,
		GasWanted: 1,
	}, nil
}

func (app *sequenceTrackingApp) QuerySequence(ctx context.Context, req *abcitypes.RequestQuerySequence) (*abcitypes.ResponseQuerySequence, error) {
	app.mtx.Lock()
	defer app.mtx.Unlock()

	app.querySequenceCalls[string(req.Signer)]++
	sequence := app.sequences[string(req.Signer)]
	return &abcitypes.ResponseQuerySequence{Sequence: sequence}, nil
}

// QuerySequenceCalls returns how many times QuerySequence was called for signer.
func (app *sequenceTrackingApp) QuerySequenceCalls(signer string) int {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	return app.querySequenceCalls[signer]
}

// CheckTxCalls returns how many times CheckTx has been invoked.
func (app *sequenceTrackingApp) CheckTxCalls() int {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	return app.checkTxCalls
}

func (app *sequenceTrackingApp) SetSequence(signer string, sequence uint64) {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	app.sequences[signer] = sequence
}

func TestReactorSequenceValidation(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("test-signer")

	t.Run("matching sequence requests tx", func(t *testing.T) {
		pool.Flush()
		t.Cleanup(pool.Flush)
		tx1 := newDefaultTx("test-tx-1")
		txKey1 := tx1.Key()

		// Set expected sequence in app
		app.SetSequence(string(signer), 5)

		peer := genPeer()
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)

		// Expect WantTx to be sent
		peer.On("TrySend", p2p.Envelope{
			ChannelID: MempoolWantsChannel,
			Message: &protomem.Message{
				Sum: &protomem.Message_WantTx{
					WantTx: &protomem.WantTx{TxKey: txKey1[:]},
				},
			},
		}).Return(true)

		// Send SeenTx with matching sequence
		reactor.Receive(p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message: &protomem.SeenTx{
				TxKey:    txKey1[:],
				Signer:   signer,
				Sequence: 5,
			},
			Src: peer,
		})

		peer.AssertExpectations(t)
	})

	t.Run("mismatched sequence skips tx request", func(t *testing.T) {
		pool.Flush()
		t.Cleanup(pool.Flush)
		tx2 := newDefaultTx("test-tx-2")
		txKey2 := tx2.Key()

		// Set expected sequence in app
		app.SetSequence(string(signer), 10)

		peer := genPeer()
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)

		// Should NOT expect WantTx to be sent (sequence mismatch)
		// Don't set up any expectations on the peer mock

		// Send SeenTx with mismatched sequence
		reactor.Receive(p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message: &protomem.SeenTx{
				TxKey:    txKey2[:],
				Signer:   signer,
				Sequence: 7, // mismatch with expected 10
			},
			Src: peer,
		})

		// Verify no WantTx was sent
		peer.AssertExpectations(t)
	})

	t.Run("future sequence is saved without tx request", func(t *testing.T) {
		pool.Flush()
		t.Cleanup(pool.Flush)
		tx4 := newDefaultTx("test-tx-4")
		txKey4 := tx4.Key()

		app.SetSequence(string(signer), 10)

		peer := genPeer()
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)

		reactor.Receive(p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message: &protomem.SeenTx{
				TxKey:    txKey4[:],
				Signer:   signer,
				Sequence: 11,
			},
			Src: peer,
		})

		peer.AssertExpectations(t)
		require.Zero(t, reactor.requests.ForTx(txKey4))

		entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
		require.Len(t, entries, 1)
		require.Equal(t, txKey4, entries[0].txKey)
		require.Equal(t, signer, entries[0].pendingTxInfo.signer)
		require.Equal(t, uint64(11), entries[0].pendingTxInfo.sequence)
		require.Equal(t, []uint16{reactor.ids.GetIDForPeer(peer.ID())}, entries[0].peerIDs())
	})
}

// Checks that an unsolicited tx is first tracked as a peer-only entry,
//
//	then upgraded to pending when a later SeenTx has a future signer/sequence.
func TestSeenTxUpgradesPeerEntryToPending(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	tx := types.Tx("invalid-tx-format")
	txKey := tx.Key()
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// Pull-only: an unrequested tx would be dropped, so set the precondition
	// (peer has the tx) directly instead of via an unsolicited receive.
	reactor.mempool.PeerHasTx(peerID, txKey)

	require.False(t, pool.Has(txKey))

	entry := reactor.mempool.seenTracker.Get(txKey)
	require.NotNil(t, entry)
	require.Equal(t, map[uint16]struct{}{peerID: {}}, entry.peers)
	require.Nil(t, entry.pendingTxInfo)
	require.Empty(t, reactor.mempool.seenTracker.PendingTxsForSigner([]byte("sender")))

	signer := []byte("sender")
	app.SetSequence(string(signer), 5)

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    txKey[:],
			Signer:   signer,
			Sequence: 6,
		},
		Src: peer,
	})

	peer.AssertExpectations(t)
	require.Zero(t, reactor.requests.ForTx(txKey))

	entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
	require.Len(t, entries, 1)
	require.Equal(t, txKey, entries[0].txKey)
	require.Equal(t, signer, entries[0].pendingTxInfo.signer)
	require.Equal(t, uint64(6), entries[0].pendingTxInfo.sequence)
	require.Equal(t, []uint16{peerID}, entries[0].peerIDs())
}

func TestReactorRequestsQueuedTxAfterSequenceBecomesAvailable(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	sourcePeer := genPeer()
	_, err = reactor.InitPeer(sourcePeer)
	require.NoError(t, err)
	sourcePeer.On("TrySend", matchDataChannel).Return(true).Maybe()

	targetTx := newDefaultTx("future-tx")
	targetKey := targetTx.Key()

	wantEnvelope := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: targetKey[:]},
			},
		},
	}
	sourcePeer.On("TrySend", wantEnvelope).Return(true)

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    targetKey[:],
			Signer:   signer,
			Sequence: 2,
		},
		Src: sourcePeer,
	})

	require.Len(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer), 1)

	providerPeer := genPeer()
	_, err = reactor.InitPeer(providerPeer)
	require.NoError(t, err)
	providerPeer.On("TrySend", matchDataChannel).Return(true).Maybe()

	app.SetSequence(string(signer), 2)

	priorTx := newDefaultTx("prior-tx")
	requestTxFromPeer(t, reactor, providerPeer, priorTx.Key())
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{priorTx}},
		Src:       providerPeer,
	})

	require.Eventually(t, func() bool {
		return reactor.requests.ForTx(targetKey) != 0
	}, time.Second, 10*time.Millisecond)

	sourcePeer.AssertExpectations(t)
	entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
	require.Len(t, entries, 1)
	require.EqualValues(t, reactor.ids.GetIDForPeer(sourcePeer.ID()), reactor.requests.ForTx(targetKey))
}

func TestPendingSeenClearedWhenTxArrives(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	sourcePeer := genPeer()
	_, err = reactor.InitPeer(sourcePeer)
	require.NoError(t, err)
	sourcePeer.On("TrySend", matchDataChannel).Return(true).Maybe()

	targetTx := newDefaultTx("future-tx")
	targetKey := targetTx.Key()

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    targetKey[:],
			Signer:   signer,
			Sequence: 2,
		},
		Src: sourcePeer,
	})

	require.Len(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer), 1)

	providerPeer := genPeer()
	_, err = reactor.InitPeer(providerPeer)
	require.NoError(t, err)
	providerPeer.On("TrySend", matchDataChannel).Return(true).Maybe()

	requestTxFromPeer(t, reactor, providerPeer, targetKey)
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{targetTx}},
		Src:       providerPeer,
	})

	require.Empty(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer))
	sourcePeer.AssertNotCalled(t, "TrySend", mock.Anything)
}

func TestPendingSeenClearedOnPeerRemoval(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	sourcePeer := genPeer()
	_, err = reactor.InitPeer(sourcePeer)
	require.NoError(t, err)

	targetTx := newDefaultTx("future-tx")
	targetKey := targetTx.Key()

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    targetKey[:],
			Signer:   signer,
			Sequence: 2,
		},
		Src: sourcePeer,
	})

	require.Len(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer), 1)

	reactor.RemovePeer(sourcePeer, "disconnect")

	// With its only peer gone, the pending entry is dropped entirely.
	require.Empty(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer))
	require.Nil(t, reactor.mempool.seenTracker.Get(targetKey))
}

func TestPendingSeenDroppedWhenSequenceAdvances(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	sourcePeer := genPeer()
	_, err = reactor.InitPeer(sourcePeer)
	require.NoError(t, err)
	sourcePeer.On("TrySend", mock.Anything).Return(true).Maybe()
	sourcePeer.On("TrySend", matchDataChannel).Return(true).Maybe()

	targetTx := newDefaultTx("future-tx")
	targetKey := targetTx.Key()

	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    targetKey[:],
			Signer:   signer,
			Sequence: 2,
		},
		Src: sourcePeer,
	})

	require.Len(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer), 1)

	app.SetSequence(string(signer), 4)
	reactor.processPendingSeenForSigner(context.Background(), signer)

	require.Empty(t, reactor.mempool.seenTracker.PendingTxsForSigner(signer))
	sourcePeer.AssertNotCalled(t, "TrySend", mock.Anything)

}

func TestProcessPendingSeenForSignerRequestsConsecutiveSequences(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 5)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	// Add consecutive sequences 5, 6, 7 to pending
	txs := make([]types.Tx, 3)
	keys := make([]types.TxKey, 3)
	for i := 0; i < 3; i++ {
		txs[i] = newDefaultTx("tx-" + strconv.Itoa(i))
		keys[i] = txs[i].Key()
		peerID := reactor.ids.GetIDForPeer(peer.ID())
		reactor.mempool.seenTracker.AddPendingTx(keys[i], peerID, signer, uint64(5+i))
	}

	// Set up expectations for WantTx messages
	for _, key := range keys {
		peer.On("TrySend", p2p.Envelope{
			ChannelID: MempoolWantsChannel,
			Message: &protomem.Message{
				Sum: &protomem.Message_WantTx{
					WantTx: &protomem.WantTx{TxKey: key[:]},
				},
			},
		}).Return(true).Once()
	}

	reactor.processPendingSeenForSigner(context.Background(), signer)

	peer.AssertExpectations(t)

	// All entries should have an in-flight request
	entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
	require.Len(t, entries, 3)
	for _, entry := range entries {
		require.NotZero(t, reactor.requests.ForTx(entry.txKey), "entry for seq %d should be requested", entry.pendingTxInfo.sequence)
	}
}

func TestProcessPendingSeenForSignerStopsAtGap(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 5)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	// Add sequences 5, 6, 8 (gap at 7)
	tx5 := newDefaultTx("tx-5")
	tx6 := newDefaultTx("tx-6")
	tx8 := newDefaultTx("tx-8")
	key5 := tx5.Key()
	key6 := tx6.Key()
	key8 := tx8.Key()

	peerID := reactor.ids.GetIDForPeer(peer.ID())
	reactor.mempool.seenTracker.AddPendingTx(key5, peerID, signer, 5)
	reactor.mempool.seenTracker.AddPendingTx(key6, peerID, signer, 6)
	reactor.mempool.seenTracker.AddPendingTx(key8, peerID, signer, 8) // gap - sequence 7 is missing

	// Only sequences 5 and 6 should be requested (stops at gap)
	peer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key5[:]},
			},
		},
	}).Return(true).Once()

	peer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key6[:]},
			},
		},
	}).Return(true).Once()

	reactor.processPendingSeenForSigner(context.Background(), signer)

	peer.AssertExpectations(t)

	// Entry for sequence 8 should NOT be requested
	require.Zero(t, reactor.requests.ForTx(key8), "entry for seq 8 should NOT be requested due to gap")
}

func TestProcessPendingSeenForSignerSkipsAlreadyInMempool(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 5)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peer.On("TrySend", matchDataChannel).Return(true).Maybe()

	// Add tx for sequence 5 to mempool first
	tx5 := newDefaultTx("tx-5")
	key5 := tx5.Key()
	err = pool.CheckTx(tx5, nil, mempool.TxInfo{})
	require.NoError(t, err)
	require.True(t, pool.Has(key5))

	// Add sequences 5, 6 to pending (5 is already in mempool)
	tx6 := newDefaultTx("tx-6")
	key6 := tx6.Key()

	peerID := reactor.ids.GetIDForPeer(peer.ID())
	reactor.mempool.seenTracker.AddPendingTx(key5, peerID, signer, 5)
	reactor.mempool.seenTracker.AddPendingTx(key6, peerID, signer, 6)

	// Only sequence 6 should be requested (5 is already in mempool)
	peer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key6[:]},
			},
		},
	}).Return(true).Once()

	reactor.processPendingSeenForSigner(context.Background(), signer)

	peer.AssertExpectations(t)

	// Sequence 5 should be removed from pending (was in mempool)
	entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
	for _, entry := range entries {
		require.NotEqual(t, uint64(5), entry.pendingTxInfo.sequence, "entry for seq 5 should be removed")
	}
}

func TestProcessPendingSeenForSignerRespectsMaxBuffer(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	// Add more than maxReceivedBufferSize consecutive sequences
	peerID := reactor.ids.GetIDForPeer(peer.ID())
	numTxs := maxReceivedBufferSize + 10
	for i := 0; i < numTxs; i++ {
		tx := newDefaultTx("tx-" + strconv.Itoa(i))
		reactor.mempool.seenTracker.AddPendingTx(tx.Key(), peerID, signer, uint64(1+i))
	}

	// Expect only maxReceivedBufferSize requests
	peer.On("TrySend", mock.Anything).Return(true).Maybe()

	reactor.processPendingSeenForSigner(context.Background(), signer)

	// Count how many were requested
	entries := reactor.mempool.seenTracker.PendingTxsForSigner(signer)
	requestedCount := 0
	for _, entry := range entries {
		if reactor.requests.ForTx(entry.txKey) != 0 {
			requestedCount++
		}
	}

	require.LessOrEqual(t, requestedCount, maxReceivedBufferSize,
		"should not request more than maxReceivedBufferSize transactions")
}

func TestProcessPendingSeenForSignerSkipsAlreadyRequested(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 5)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)

	tx5 := newDefaultTx("tx-5")
	tx6 := newDefaultTx("tx-6")
	key5 := tx5.Key()
	key6 := tx6.Key()

	peerID := reactor.ids.GetIDForPeer(peer.ID())
	reactor.mempool.seenTracker.AddPendingTx(key5, peerID, signer, 5)
	reactor.mempool.seenTracker.AddPendingTx(key6, peerID, signer, 6)

	// Mark sequence 5 as already requested
	require.True(t, reactor.requests.Add(key5, peerID, nil))

	// Only sequence 6 should be newly requested
	peer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key6[:]},
			},
		},
	}).Return(true).Once()

	reactor.processPendingSeenForSigner(context.Background(), signer)

	peer.AssertExpectations(t)
}

func TestRequestTxReservesBeforeSending(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	peerA := genPeer()
	peerB := genPeer()
	_, err = reactor.InitPeer(peerA)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peerB)
	require.NoError(t, err)

	tx := newDefaultTx("tx")
	key := tx.Key()

	peerA.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key[:]},
			},
		},
	}).Return(true).Once()

	require.True(t, reactor.requestTx(key, peerA))

	// While the WantTx to peerA is outstanding, requesting the same key
	// again must not send another WantTx, whatever peer it targets.
	require.False(t, reactor.requestTx(key, peerB))
	require.False(t, reactor.requestTx(key, peerA))

	require.EqualValues(t, reactor.ids.GetIDForPeer(peerA.ID()), reactor.requests.ForTx(key))
	peerA.AssertExpectations(t)
	peerB.AssertNotCalled(t, "TrySend", mock.Anything)
}

func TestRequestTimeoutDropsUnresponsivePeerAndAsksAnother(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{MaxGossipDelay: 100 * time.Millisecond})
	require.NoError(t, err)

	peerA := genPeer()
	peerB := genPeer()
	_, err = reactor.InitPeer(peerA)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peerB)
	require.NoError(t, err)
	peerAID := reactor.ids.GetIDForPeer(peerA.ID())
	peerBID := reactor.ids.GetIDForPeer(peerB.ID())

	tx := newDefaultTx("tx")
	key := tx.Key()

	// both peers have announced the tx
	reactor.mempool.PeerHasTx(peerAID, key)
	reactor.mempool.PeerHasTx(peerBID, key)

	wantEnvelope := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key[:]},
			},
		},
	}

	peerA.On("TrySend", wantEnvelope).Return(true).Once()
	peerB.On("TrySend", wantEnvelope).Return(true).Once()

	require.True(t, reactor.requestTx(key, peerA))

	// peerA never responds: after MaxGossipDelay the request must move to peerB
	require.Eventually(t, func() bool {
		return reactor.requests.ForTx(key) == peerBID
	}, 2*time.Second, 10*time.Millisecond)

	// the unresponsive peer is no longer considered a source for this tx
	require.False(t, reactor.mempool.seenTracker.Has(key, peerAID))
	require.True(t, reactor.mempool.seenTracker.Has(key, peerBID))

	peerA.AssertExpectations(t)
	peerB.AssertExpectations(t)
}

func TestRequestTxRollsBackReservationOnFailedSend(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	peerA := genPeer()
	peerB := genPeer()
	_, err = reactor.InitPeer(peerA)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peerB)
	require.NoError(t, err)

	tx := newDefaultTx("tx")
	key := tx.Key()

	wantEnvelope := p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key[:]},
			},
		},
	}

	peerA.On("TrySend", wantEnvelope).Return(false).Once()
	require.False(t, reactor.requestTx(key, peerA))
	require.Zero(t, reactor.requests.ForTx(key))

	// With the reservation rolled back, the tx can be requested from
	// another peer.
	peerB.On("TrySend", wantEnvelope).Return(true).Once()
	require.True(t, reactor.requestTx(key, peerB))
	require.EqualValues(t, reactor.ids.GetIDForPeer(peerB.ID()), reactor.requests.ForTx(key))
	peerA.AssertExpectations(t)
	peerB.AssertExpectations(t)
}

func TestTryRequestQueuedTxRespectsPerPeerLimit(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	// Create two peers
	peer1 := genPeer()
	peer2 := genPeer()
	_, err = reactor.InitPeer(peer1)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peer2)
	require.NoError(t, err)

	peer1ID := reactor.ids.GetIDForPeer(peer1.ID())
	peer2ID := reactor.ids.GetIDForPeer(peer2.ID())

	// Fill peer1 to capacity with fake requests
	for i := 0; i < maxRequestsPerPeer; i++ {
		tx := types.Tx(fmt.Sprintf("fill-tx-%d", i))
		reactor.requests.Add(tx.Key(), peer1ID, nil)
	}
	require.Equal(t, maxRequestsPerPeer, reactor.requests.CountForPeer(peer1ID))

	// Create a pending entry that both peers have seen
	targetTx := newDefaultTx("target-tx")
	targetKey := targetTx.Key()

	// Add both peers to the entry (peer1 first, then peer2)
	reactor.mempool.seenTracker.AddPendingTx(targetKey, peer1ID, signer, 1)
	// Simulate peer2 also seeing the tx by adding it to seenTracker
	reactor.mempool.PeerHasTx(peer2ID, targetKey)

	entry := reactor.mempool.seenTracker.Get(targetKey)
	require.NotNil(t, entry)

	// peer1 is at capacity, so request should NOT go to peer1
	// peer2 should be tried via findNewPeerToRequestTx fallback
	peer2.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: targetKey[:]},
			},
		},
	}).Return(true).Once()

	result := reactor.tryRequestQueuedTx(entry)
	require.True(t, result)

	// Verify the request went to peer2, not peer1
	require.True(t, reactor.requests.Has(peer2ID, targetKey))
	require.False(t, reactor.requests.Has(peer1ID, targetKey))

	peer2.AssertExpectations(t)
}

func TestTryRequestQueuedTxFallsBackToAlternativePeer(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	defer cleanup()

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)

	// Create three peers
	peer1 := genPeer()
	peer2 := genPeer()
	peer3 := genPeer()
	_, err = reactor.InitPeer(peer1)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peer2)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peer3)
	require.NoError(t, err)

	peer1ID := reactor.ids.GetIDForPeer(peer1.ID())
	peer2ID := reactor.ids.GetIDForPeer(peer2.ID())
	peer3ID := reactor.ids.GetIDForPeer(peer3.ID())

	// Fill peer1 and peer2 to capacity
	for i := 0; i < maxRequestsPerPeer; i++ {
		tx1 := types.Tx(fmt.Sprintf("fill-tx-1-%d", i))
		tx2 := types.Tx(fmt.Sprintf("fill-tx-2-%d", i))
		reactor.requests.Add(tx1.Key(), peer1ID, nil)
		reactor.requests.Add(tx2.Key(), peer2ID, nil)
	}

	// Create a pending entry with peer1, peer2, and peer3
	targetTx := newDefaultTx("target-tx")
	targetKey := targetTx.Key()

	// Add all three peers to the pending entry
	reactor.mempool.seenTracker.AddPendingTx(targetKey, peer1ID, signer, 1)
	// We need to manually add peer2 and peer3 to the entry's peer list
	// Since add() only records the first peer, we simulate this by adding to seenTracker
	reactor.mempool.PeerHasTx(peer2ID, targetKey)
	reactor.mempool.PeerHasTx(peer3ID, targetKey)

	entry := reactor.mempool.seenTracker.Get(targetKey)
	require.NotNil(t, entry)

	// peer1 and peer2 are at capacity, so request should go to peer3
	peer3.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: targetKey[:]},
			},
		},
	}).Return(true).Once()

	result := reactor.tryRequestQueuedTx(entry)
	require.True(t, result)

	// Verify the request went to peer3
	require.True(t, reactor.requests.Has(peer3ID, targetKey))
	require.False(t, reactor.requests.Has(peer1ID, targetKey))
	require.False(t, reactor.requests.Has(peer2ID, targetKey))

	peer3.AssertExpectations(t)
}

func wantTxEnvelope(key types.TxKey) p2p.Envelope {
	return p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key[:]},
			},
		},
	}
}

// TestReactorSeenTxAtPeerCapacityIsQueued verifies that SeenTx is queued when
// the peer has no free request slots and requested once a slot is released.
func TestReactorSeenTxAtPeerCapacityIsQueued(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// fill the peer to capacity with fake requests
	fillKeys := make([]types.TxKey, maxRequestsPerPeer)
	for i := 0; i < maxRequestsPerPeer; i++ {
		fillKeys[i] = types.Tx(fmt.Sprintf("fill-tx-%d", i)).Key()
		require.True(t, reactor.requests.Add(fillKeys[i], peerID, nil))
	}

	// the peer announces a requestable tx (sequence matches the expected one)
	tx := newDefaultTx("hello")
	key := tx.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
		Src:       peer,
	})

	// no slot was free so nothing was sent, but the announcement must be
	// queued for retry rather than dropped
	peer.AssertNotCalled(t, "TrySend", mock.Anything)
	require.Zero(t, reactor.requests.ForTx(key))
	pending := pool.seenTracker.PendingTxsForSigner(signer)
	require.Len(t, pending, 1)
	require.Equal(t, key, pending[0].txKey)

	// One of the filled requests is delivered, which frees a request slot and
	// must retry the queued announcement without a height signal.
	sent := make(chan struct{}, 1)
	peer.On("TrySend", wantTxEnvelope(key)).Return(true).Once().Run(func(mock.Arguments) {
		sent <- struct{}{}
	})
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-tx-0")}},
		Src:       peer,
	})

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("queued SeenTx was not retried after a response freed a request slot")
	}
	require.Equal(t, peerID, reactor.requests.ForTx(key))
	peer.AssertExpectations(t)
}

// TestReactorQueuedSeenTxRetriedOnRequestTimeout verifies that releasing a
// request slot by a timeout also retries a queued SeenTx announcement.
func TestReactorQueuedSeenTxRetriedOnRequestTimeout(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{MaxGossipDelay: 100 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(reactor.requests.Close)

	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// fill the peer to capacity with requests that time out
	for i := 0; i < maxRequestsPerPeer; i++ {
		key := types.Tx(fmt.Sprintf("fill-tx-%d", i)).Key()
		require.True(t, reactor.requests.Add(key, peerID, reactor.onRequestTimeout))
	}

	// the peer announces a requestable tx while it is at capacity
	tx := newDefaultTx("queued-tx")
	key := tx.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
		Src:       peer,
	})
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signer), 1)
	require.Zero(t, reactor.requests.ForTx(key))

	sent := make(chan struct{}, 1)
	peer.On("TrySend", wantTxEnvelope(key)).Return(true).Once().Run(func(mock.Arguments) {
		sent <- struct{}{}
	})

	// when a filled request times out, the released slot is used for the
	// queued announcement without waiting for a height signal
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("queued SeenTx was not retried after a request timeout released a slot")
	}
	require.Equal(t, peerID, reactor.requests.ForTx(key))
	peer.AssertExpectations(t)
}

// TestReactorQueuedSeenTxRetriedAfterAnotherPeerRelease verifies that a slot
// released by another peer does not swallow the retry for the peer that holds
// the queued announcement.
func TestReactorQueuedSeenTxRetriedAfterAnotherPeerRelease(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	peerA := genPeer()
	peerB := genPeer()
	_, err = reactor.InitPeer(peerA)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peerB)
	require.NoError(t, err)
	peerBID := reactor.ids.GetIDForPeer(peerB.ID())

	// fill both peers to capacity
	for _, peer := range []struct {
		peer   *mocks.Peer
		prefix string
	}{{peerA, "fill-a"}, {peerB, "fill-b"}} {
		peerID := reactor.ids.GetIDForPeer(peer.peer.ID())
		for i := 0; i < maxRequestsPerPeer; i++ {
			key := types.Tx(fmt.Sprintf("%s-%d", peer.prefix, i)).Key()
			require.True(t, reactor.requests.Add(key, peerID, nil))
		}
	}

	// peerB announces a requestable tx while it is at capacity
	tx := newDefaultTx("queued-tx")
	key := tx.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
		Src:       peerB,
	})
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signer), 1)

	sent := make(chan struct{}, 1)
	peerB.On("TrySend", wantTxEnvelope(key)).Return(true).Once().Run(func(mock.Arguments) {
		sent <- struct{}{}
	})

	// Deliver a response for a request held by peerA, then for one held by
	// peerB, inside the same retry window. The second release must not be lost.
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-a-0")}},
		Src:       peerA,
	})
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-b-0")}},
		Src:       peerB,
	})

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("queued SeenTx was not retried after the announcing peer released a request slot")
	}
	require.Equal(t, peerBID, reactor.requests.ForTx(key))
	peerB.AssertExpectations(t)
}

// TestReactorCapacityRetrySkipsUnrelatedSigners verifies that a released slot
// only retries signers with a queued entry naming the peer that released it.
func TestReactorCapacityRetrySkipsUnrelatedSigners(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signerB := []byte("signer-b")
	signerA := []byte("signer-a")
	app.SetSequence(string(signerB), 1)
	app.SetSequence(string(signerA), 1)

	peerA := genPeer()
	peerB := genPeer()
	_, err = reactor.InitPeer(peerA)
	require.NoError(t, err)
	_, err = reactor.InitPeer(peerB)
	require.NoError(t, err)

	for _, peer := range []struct {
		peer   *mocks.Peer
		prefix string
	}{{peerA, "fill-a"}, {peerB, "fill-b"}} {
		peerID := reactor.ids.GetIDForPeer(peer.peer.ID())
		for i := 0; i < maxRequestsPerPeer; i++ {
			key := types.Tx(fmt.Sprintf("%s-%d", peer.prefix, i)).Key()
			require.True(t, reactor.requests.Add(key, peerID, nil))
		}
	}

	txFromB := newDefaultTx("tx-from-b")
	txFromBKey := txFromB.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: txFromBKey[:], Signer: signerB, Sequence: 1},
		Src:       peerB,
	})
	txFromA := newDefaultTx("tx-from-a")
	txFromAKey := txFromA.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: txFromAKey[:], Signer: signerA, Sequence: 1},
		Src:       peerA,
	})
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signerB), 1)
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signerA), 1)

	signerAQueries := app.QuerySequenceCalls(string(signerA))
	sent := make(chan struct{}, 1)
	peerB.On("TrySend", wantTxEnvelope(txFromB.Key())).Return(true).Once().Run(func(mock.Arguments) {
		sent <- struct{}{}
	})

	// Free a slot on peerB only.
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-b-0")}},
		Src:       peerB,
	})

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("queued SeenTx for peerB was not retried")
	}
	require.Equal(t, signerAQueries, app.QuerySequenceCalls(string(signerA)),
		"a signer queued only via peerA must not be queried when peerB releases a slot")
	peerB.AssertExpectations(t)
}

// TestReactorCapacityRetryStopsOnShutdown verifies that a scheduled retry pass
// is canceled when the reactor stops and does not query the application or
// request the queued tx afterwards.
func TestReactorCapacityRetryStopsOnShutdown(t *testing.T) {
	app := newSequenceTrackingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// fill the peer to capacity with fake requests
	for i := 0; i < maxRequestsPerPeer; i++ {
		key := types.Tx(fmt.Sprintf("fill-tx-%d", i)).Key()
		require.True(t, reactor.requests.Add(key, peerID, nil))
	}

	tx := newDefaultTx("queued-tx")
	key := tx.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
		Src:       peer,
	})
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signer), 1)
	require.Zero(t, reactor.requests.ForTx(key))

	// A response frees a slot and schedules the retry pass.
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-tx-0")}},
		Src:       peer,
	})

	queriesBeforeStop := app.QuerySequenceCalls(string(signer))

	// Stop before the retry interval elapses.
	reactor.OnStop()

	time.Sleep(capacityRetryInterval + 500*time.Millisecond)

	require.Equal(t, queriesBeforeStop, app.QuerySequenceCalls(string(signer)),
		"retry must not query the application after reactor stop")
	require.Zero(t, reactor.requests.ForTx(key),
		"retry must not request the queued tx after reactor stop")
}

// querySequenceBlockingApp blocks QuerySequence until its context is canceled
// once blocking is armed, standing in for an application connection that stops
// answering.
type querySequenceBlockingApp struct {
	*sequenceTrackingApp
	block        atomic.Bool
	queryEntered chan struct{}
}

func newQuerySequenceBlockingApp() *querySequenceBlockingApp {
	return &querySequenceBlockingApp{
		sequenceTrackingApp: newSequenceTrackingApp(),
		queryEntered:        make(chan struct{}, 10),
	}
}

func (app *querySequenceBlockingApp) QuerySequence(ctx context.Context, req *abcitypes.RequestQuerySequence) (*abcitypes.ResponseQuerySequence, error) {
	if !app.block.Load() {
		return app.sequenceTrackingApp.QuerySequence(ctx, req)
	}
	select {
	case app.queryEntered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestReactorCapacityRetryAbortsBlockedQueryOnShutdown verifies that a retry
// pass blocked on an application query does not hold up reactor shutdown.
func TestReactorCapacityRetryAbortsBlockedQueryOnShutdown(t *testing.T) {
	app := newQuerySequenceBlockingApp()
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)

	reactor, err := NewReactor(pool, &ReactorOptions{})
	require.NoError(t, err)

	signer := []byte("test-signer")
	app.SetSequence(string(signer), 1)

	peer := genPeer()
	_, err = reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// fill the peer to capacity with fake requests
	for i := 0; i < maxRequestsPerPeer; i++ {
		key := types.Tx(fmt.Sprintf("fill-tx-%d", i)).Key()
		require.True(t, reactor.requests.Add(key, peerID, nil))
	}

	tx := newDefaultTx("queued-tx")
	key := tx.Key()
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.SeenTx{TxKey: key[:], Signer: signer, Sequence: 1},
		Src:       peer,
	})
	require.Len(t, pool.seenTracker.PendingTxsForSigner(signer), 1)
	require.Zero(t, reactor.requests.ForTx(key))

	// From now on the application stops answering queries.
	app.block.Store(true)

	// A response frees a slot and schedules the retry pass.
	reactor.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message:   &protomem.Txs{Txs: [][]byte{[]byte("fill-tx-0")}},
		Src:       peer,
	})

	select {
	case <-app.queryEntered:
	case <-time.After(capacityRetryInterval + 5*time.Second):
		t.Fatal("retry pass did not query the application")
	}

	stopped := make(chan struct{})
	go func() {
		reactor.OnStop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("OnStop blocked on the retry pass query")
	}
}

// TestReactorFindNewPeerSkipsFullPeer verifies that another peer is tried when
// the first has no free request slots.
func TestReactorFindNewPeerSkipsFullPeer(t *testing.T) {
	reactor, pool := setupReactor(t)

	peers := genPeers(2)
	fullPeer, freePeer := peers[0], peers[1]
	for _, peer := range peers {
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)
	}
	fullPeerID := reactor.ids.GetIDForPeer(fullPeer.ID())
	freePeerID := reactor.ids.GetIDForPeer(freePeer.ID())

	// fill one peer to capacity with fake requests
	for i := 0; i < maxRequestsPerPeer; i++ {
		require.True(t, reactor.requests.Add(types.Tx(fmt.Sprintf("fill-tx-%d", i)).Key(), fullPeerID, nil))
	}

	// both peers are known sources for the tx
	tx := newDefaultTx("hello")
	key := tx.Key()
	pool.PeerHasTx(fullPeerID, key)
	pool.PeerHasTx(freePeerID, key)

	freePeer.On("TrySend", p2p.Envelope{
		ChannelID: MempoolWantsChannel,
		Message: &protomem.Message{
			Sum: &protomem.Message_WantTx{
				WantTx: &protomem.WantTx{TxKey: key[:]},
			},
		},
	}).Return(true).Once()

	reactor.findNewPeerToRequestTx(key)

	require.Equal(t, freePeerID, reactor.requests.ForTx(key))
	fullPeer.AssertNotCalled(t, "TrySend", mock.Anything)
	freePeer.AssertExpectations(t)
}

func TestTxsWithTooManyTxsBansPeer(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]
	reactor1 := reactors[1]

	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	// Build a Txs message with more than MaxTxsPerMessage transactions
	txs := make([][]byte, mempool.MaxTxsPerMessage+1)
	for i := range txs {
		txs[i] = []byte(fmt.Sprintf("tx-%d", i))
	}

	reactor0.Receive(p2p.Envelope{
		ChannelID: mempool.MempoolChannel,
		Message:   &protomem.Txs{Txs: txs},
		Src:       peer,
	})

	require.Eventually(t, func() bool {
		return len(reactor0.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "peer should be disconnected after sending too many txs")

	require.Eventually(t, func() bool {
		return len(reactor1.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "reactor1 should see peer disconnected")
}

// TestTxsBatchBansPeer verifies that sending a batch of >1 transactions in a
// single Txs message causes the peer to be disconnected. Transaction batching
// was disabled in https://github.com/tendermint/tendermint/pull/5800 so only
// a single transaction per message is expected.
func TestTxsBatchBansPeer(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]
	reactor1 := reactors[1]

	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	// Send a Txs message containing 2 valid transactions (a batch).
	reactor0.Receive(p2p.Envelope{
		ChannelID: mempool.MempoolChannel,
		Message:   &protomem.Txs{Txs: [][]byte{{0x01}, {0x02}}},
		Src:       peer,
	})

	require.Eventually(t, func() bool {
		return len(reactor0.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "peer should be disconnected after sending a batch of txs")

	require.Eventually(t, func() bool {
		return len(reactor1.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "reactor1 should see peer disconnected")
}

func TestTxsWithEmptyTxBansPeer(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]
	reactor1 := reactors[1]

	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	// Send a Txs message containing one zero-length transaction
	reactor0.Receive(p2p.Envelope{
		ChannelID: mempool.MempoolChannel,
		Message:   &protomem.Txs{Txs: [][]byte{{}}},
		Src:       peer,
	})

	require.Eventually(t, func() bool {
		return len(reactor0.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "peer should be disconnected after sending empty tx")

	require.Eventually(t, func() bool {
		return len(reactor1.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "reactor1 should see peer disconnected")
}

func TestSeenTxWithOversizedSignerBansPeer(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]
	reactor1 := reactors[1]

	// Get peer reference from reactor0's perspective
	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	// Create a signer that exceeds the max length
	oversizedSigner := make([]byte, maxSignerLength+1)
	for i := range oversizedSigner {
		oversizedSigner[i] = byte(i % 256)
	}

	tx := newDefaultTx("test-tx")
	key := tx.Key()

	// Send SeenTx with oversized signer
	reactor0.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    key[:],
			Signer:   oversizedSigner,
			Sequence: 1,
		},
		Src: peer,
	})

	// The peer should be disconnected
	require.Eventually(t, func() bool {
		return len(reactor0.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "peer should be disconnected after sending oversized signer")

	// Verify reactor1 also sees the disconnect
	require.Eventually(t, func() bool {
		return len(reactor1.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "reactor1 should see peer disconnected")
}

func TestSeenTxWithValidSignerNotBanned(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]

	// Get peer reference from reactor0's perspective
	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	// Create a valid signer (at max length)
	validSigner := make([]byte, maxSignerLength)
	for i := range validSigner {
		validSigner[i] = byte(i % 256)
	}

	tx := newDefaultTx("test-tx")
	key := tx.Key()

	// Send SeenTx with valid signer
	reactor0.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    key[:],
			Signer:   validSigner,
			Sequence: 1,
		},
		Src: peer,
	})

	// Give some time for any potential disconnect
	time.Sleep(100 * time.Millisecond)

	// The peer should NOT be disconnected
	require.Len(t, reactor0.Switch.Peers().List(), 1, "peer should not be disconnected for valid signer length")
}

func TestSeenTxWithEmptySignerDisconnects(t *testing.T) {
	config := cfg.TestConfig()
	reactors := makeAndConnectReactors(t, config, 2)

	reactor0 := reactors[0]

	// Get peer reference from reactor0's perspective
	peers := reactor0.Switch.Peers().List()
	require.Len(t, peers, 1)
	peer := peers[0]

	tx := newDefaultTx("test-tx")
	key := tx.Key()

	// Send SeenTx with an empty signer. A missing signer means the peer is
	// running a very old protocol version, so it should be disconnected.
	reactor0.Receive(p2p.Envelope{
		ChannelID: MempoolDataChannel,
		Message: &protomem.SeenTx{
			TxKey:    key[:],
			Signer:   nil,
			Sequence: 0,
		},
		Src: peer,
	})

	// Give the disconnect time to propagate.
	require.Eventually(t, func() bool {
		return len(reactor0.Switch.Peers().List()) == 0
	}, time.Second, 10*time.Millisecond, "peer should be disconnected for empty signer")
}

// TestSeenTxDirectPathEnforcesPerPeerRequestLimit verifies that the direct
// SeenTx→requestTx code path enforces the maxRequestsPerPeer limit. A single
// peer sending more than maxRequestsPerPeer unique SeenTx messages (with a
// valid signer and the expected sequence) should NOT result in more than
// maxRequestsPerPeer outstanding requests to that peer.
func TestSeenTxDirectPathEnforcesPerPeerRequestLimit(t *testing.T) {
	reactor, _ := setupReactor(t)

	peer := genPeer()
	// Allow unlimited WantTx sends (we're counting how many get through)
	peer.On("TrySend", mock.MatchedBy(func(env p2p.Envelope) bool {
		return env.ChannelID == MempoolWantsChannel
	})).Return(true)

	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)
	peerID := reactor.ids.GetIDForPeer(peer.ID())

	// The test app's QuerySequence returns 0, so a SeenTx with Sequence 0 and a
	// valid signer matches the expected sequence and flows to the request path.
	signer := []byte("test-signer")
	totalMessages := maxRequestsPerPeer * 4 // 120 messages from one peer

	for i := 0; i < totalMessages; i++ {
		tx := types.Tx(fmt.Sprintf("fake-seen-tx-%d", i))
		key := tx.Key()
		reactor.Receive(p2p.Envelope{
			ChannelID: MempoolDataChannel,
			Message: &protomem.SeenTx{
				TxKey:    key[:],
				Signer:   signer,
				Sequence: 0,
			},
			Src: peer,
		})
	}

	requestCount := reactor.requests.CountForPeer(peerID)
	t.Logf("peer=%d requests=%d maxRequestsPerPeer=%d", peerID, requestCount, maxRequestsPerPeer)

	// The per-peer request limit should be enforced on the direct SeenTx path.
	// If this assertion fails, it means the SeenTx handler is calling requestTx
	// without checking maxRequestsPerPeer first.
	assert.LessOrEqual(t, requestCount, maxRequestsPerPeer,
		"SeenTx direct path should not exceed maxRequestsPerPeer (%d) but got %d requests",
		maxRequestsPerPeer, requestCount)
}

// plannedPeer is a deterministic peer descriptor used to build mocks.Peer
// instances with known IDs and pre-computed rendezvous rankings.
type plannedPeer struct {
	id         p2p.ID
	persistent bool
	failSend   bool
}

// planPeers generates `total` peers with deterministic IDs, computes their
// rendezvous ranking against (signer, salt), and marks the bottom
// `persistentBottom` ranked peers as persistent (or top `persistentTop` if set
// instead). Use this to control which peers fall outside the natural sticky cap.
func planPeers(signer, salt []byte, total, persistentBottom, persistentTop int) []plannedPeer {
	plans := make([]plannedPeer, total)
	for i := range plans {
		plans[i].id = p2p.ID(fmt.Sprintf("test-peer-%04d-deterministic-id-padding-fillerz", i))
	}
	type scored struct {
		idx   int
		score uint64
	}
	s := make([]scored, total)
	for i := range plans {
		s[i] = scored{i, stickyScore64(signer, string(plans[i].id), salt)}
	}
	sort.Slice(s, func(i, j int) bool {
		if s[i].score == s[j].score {
			return plans[s[i].idx].id < plans[s[j].idx].id
		}
		return s[i].score > s[j].score
	})
	for i := 0; i < persistentTop; i++ {
		plans[s[i].idx].persistent = true
	}
	for i := total - persistentBottom; i < total; i++ {
		plans[s[i].idx].persistent = true
	}
	return plans
}

// newPlannedPeer creates a *mocks.Peer with the given ID, IsPersistent flag,
// and a TrySend stub that succeeds unless failSend is set.
func newPlannedPeer(p plannedPeer) *mocks.Peer {
	peer := &mocks.Peer{}
	peer.On("ID").Return(p.id)
	peer.On("Get", types.PeerStateKey).Return(nil).Maybe()
	peer.On("IsPersistent").Return(p.persistent).Maybe()
	peer.On("TrySend", matchDataChannel).Return(!p.failSend).Maybe()
	return peer
}

// stickyTestReactor builds a reactor wired with the planned peers.
func stickyTestReactor(t *testing.T, opts *ReactorOptions, plans []plannedPeer) (*Reactor, []*mocks.Peer) {
	t.Helper()
	app := &application{kvstore.NewApplication(db.NewMemDB())}
	cc := proxy.NewLocalClientCreator(app)
	pool, cleanup := newMempoolWithApp(cc)
	t.Cleanup(cleanup)
	if opts == nil {
		opts = &ReactorOptions{}
	}
	reactor, err := NewReactor(pool, opts)
	require.NoError(t, err)

	mockPeers := make([]*mocks.Peer, len(plans))
	for i, p := range plans {
		mockPeers[i] = newPlannedPeer(p)
		_, err := reactor.InitPeer(mockPeers[i])
		require.NoError(t, err)
	}
	return reactor, mockPeers
}

// sendRecipientIDs returns the set of peer IDs whose TrySend mock was invoked.
func sendRecipientIDs(peers []*mocks.Peer) map[p2p.ID]bool {
	recipients := make(map[p2p.ID]bool)
	for _, p := range peers {
		for _, c := range p.Calls {
			if c.Method == "TrySend" {
				recipients[p.ID()] = true
				break
			}
		}
	}
	return recipients
}

// TestBroadcastSeenTxIncludesPersistentBeyondCap verifies persistent peers ranked
// outside the natural top-maxSeenTxBroadcast still receive the SeenTx, additively.
func TestBroadcastSeenTxIncludesPersistentBeyondCap(t *testing.T) {
	const totalPeers = 30
	const persistentCount = 4

	signer := []byte("signer-A")
	salt := []byte("salt-A")
	plans := planPeers(signer, salt, totalPeers, persistentCount, 0)

	reactor, peers := stickyTestReactor(t, &ReactorOptions{
		StickyPeerSalt:           salt,
		MaxPersistentStickyPeers: persistentCount,
	}, plans)

	persistentIDs := make(map[p2p.ID]bool)
	for _, p := range plans {
		if p.persistent {
			persistentIDs[p.id] = true
		}
	}
	require.Len(t, persistentIDs, persistentCount)

	ordered := selectStickyPeers(signer, reactor.ids.GetAll(), totalPeers, salt)

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0xab}, 32))
	reactor.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	recipients := sendRecipientIDs(peers)
	for i := 0; i < maxSeenTxBroadcast; i++ {
		require.True(t, recipients[ordered[i].peer.ID()], "natural top-%d peer missing at index %d", maxSeenTxBroadcast, i)
	}
	for id := range persistentIDs {
		require.True(t, recipients[id], "persistent peer %s missing from broadcast", id)
	}
	require.Len(t, recipients, maxSeenTxBroadcast+persistentCount)
}

// TestBroadcastSeenTxNoPersistentNoChange verifies behavior is unchanged when no
// persistent peers are connected: only the natural top-maxSeenTxBroadcast receive.
func TestBroadcastSeenTxNoPersistentNoChange(t *testing.T) {
	const totalPeers = 30

	signer := []byte("signer-B")
	salt := []byte("salt-B")
	plans := planPeers(signer, salt, totalPeers, 0, 0)

	reactor, peers := stickyTestReactor(t, &ReactorOptions{StickyPeerSalt: salt}, plans)
	ordered := selectStickyPeers(signer, reactor.ids.GetAll(), totalPeers, salt)

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0xcd}, 32))
	reactor.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	recipients := sendRecipientIDs(peers)
	require.Len(t, recipients, maxSeenTxBroadcast)
	for i := 0; i < maxSeenTxBroadcast; i++ {
		require.True(t, recipients[ordered[i].peer.ID()])
	}
}

// TestBroadcastSeenTxFailedSendDoesNotCount verifies that a SeenTx that can't be
// queued for a peer does not count toward maxSeenTxBroadcast, so the next
// ranked peer receives it instead, and the failed peer is not recorded as
// having the tx.
func TestBroadcastSeenTxFailedSendDoesNotCount(t *testing.T) {
	const totalPeers = 30

	signer := []byte("signer-F")
	salt := []byte("salt-F")
	plans := planPeers(signer, salt, totalPeers, 0, 0)
	top := 0
	for i := range plans {
		if stickyScore64(signer, string(plans[i].id), salt) > stickyScore64(signer, string(plans[top].id), salt) {
			top = i
		}
	}
	plans[top].failSend = true

	reactor, peers := stickyTestReactor(t, &ReactorOptions{StickyPeerSalt: salt}, plans)
	ordered := selectStickyPeers(signer, reactor.ids.GetAll(), totalPeers, salt)
	require.Equal(t, plans[top].id, ordered[0].peer.ID())

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0xef}, 32))
	reactor.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	// The failed peer was attempted, plus maxSeenTxBroadcast successful sends.
	recipients := sendRecipientIDs(peers)
	require.Len(t, recipients, maxSeenTxBroadcast+1)
	for i := 0; i <= maxSeenTxBroadcast; i++ {
		require.True(t, recipients[ordered[i].peer.ID()], "ranked peer missing at index %d", i)
	}
	require.False(t, reactor.mempool.seenTracker.Has(txKey, ordered[0].id))
	for i := 1; i <= maxSeenTxBroadcast; i++ {
		require.True(t, reactor.mempool.seenTracker.Has(txKey, ordered[i].id))
	}
}

// TestBroadcastSeenTxPersistentInTopCapNoExtras verifies the broadcast set does
// not grow when persistent peers are already inside the natural top set.
func TestBroadcastSeenTxPersistentInTopCapNoExtras(t *testing.T) {
	const totalPeers = 30

	signer := []byte("signer-C")
	salt := []byte("salt-C")
	// Mark only top-2 ranked peers as persistent so they're already in top-15.
	plans := planPeers(signer, salt, totalPeers, 0, 2)

	reactor, peers := stickyTestReactor(t, &ReactorOptions{StickyPeerSalt: salt}, plans)

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0xef}, 32))
	reactor.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	recipients := sendRecipientIDs(peers)
	require.Len(t, recipients, maxSeenTxBroadcast)
}

// TestBroadcastSeenTxRespectsMaxPersistent verifies extra persistent peers beyond
// MaxPersistentStickyPeers are not added.
func TestBroadcastSeenTxRespectsMaxPersistent(t *testing.T) {
	const totalPeers = 30
	const persistentBottom = 10
	const maxPersistent = 4

	signer := []byte("signer-D")
	salt := []byte("salt-D")
	plans := planPeers(signer, salt, totalPeers, persistentBottom, 0)

	reactor, peers := stickyTestReactor(t, &ReactorOptions{
		StickyPeerSalt:           salt,
		MaxPersistentStickyPeers: maxPersistent,
	}, plans)

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0x12}, 32))
	reactor.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	recipients := sendRecipientIDs(peers)
	require.Len(t, recipients, maxSeenTxBroadcast+maxPersistent)
}

// TestBroadcastSeenTxDeterministicPersistentSelection verifies that the same
// persistent peers are picked across reactors with identical (signer, salt, peers).
func TestBroadcastSeenTxDeterministicPersistentSelection(t *testing.T) {
	const totalPeers = 30
	const persistentBottom = 10
	const maxPersistent = 3

	signer := []byte("signer-E")
	salt := []byte("salt-E")
	plans := planPeers(signer, salt, totalPeers, persistentBottom, 0)

	r1, peers1 := stickyTestReactor(t, &ReactorOptions{
		StickyPeerSalt:           salt,
		MaxPersistentStickyPeers: maxPersistent,
	}, plans)
	r2, peers2 := stickyTestReactor(t, &ReactorOptions{
		StickyPeerSalt:           salt,
		MaxPersistentStickyPeers: maxPersistent,
	}, plans)

	txKey := types.TxKey{}
	copy(txKey[:], bytes.Repeat([]byte{0x77}, 32))
	r1.broadcastSeenTxWithHeight(txKey, 1, signer, 1)
	r2.broadcastSeenTxWithHeight(txKey, 1, signer, 1)

	rec1 := sendRecipientIDs(peers1)
	rec2 := sendRecipientIDs(peers2)
	require.Equal(t, rec1, rec2, "persistent peer selection must be deterministic across reactors")
	require.Len(t, rec1, maxSeenTxBroadcast+maxPersistent)
}

// matchDataChannel matches any envelope sent on the mempool data channel.
var matchDataChannel = mock.MatchedBy(func(e p2p.Envelope) bool { return e.ChannelID == MempoolDataChannel })

func TestTransactionSendQueueByteLimits(t *testing.T) {
	reactor := &Reactor{opts: &ReactorOptions{MaxTxSize: 8 * 1024 * 1024}}
	channels := make(map[byte]*p2p.ChannelDescriptor)
	for _, channel := range reactor.GetChannels() {
		channels[channel.ID] = channel
	}
	for _, id := range []byte{mempool.MempoolChannel, MempoolDataChannel} {
		require.Contains(t, channels, id)
		channel := channels[id]
		require.Equal(t, 17*1024*1024, channel.SendQueueCapacityBytes)
		require.GreaterOrEqual(t, channel.SendQueueCapacityBytes, 2*channel.RecvMessageCapacity)
	}
	require.Contains(t, channels, MempoolWantsChannel)
	require.Zero(t, channels[MempoolWantsChannel].SendQueueCapacityBytes)
}

func TestReactorRetriesWantTxReply(t *testing.T) {
	reactor, pool := setupReactor(t)
	tx := newDefaultTx("hello")
	key := tx.Key()
	require.NoError(t, pool.CheckTx(tx, nil, mempool.TxInfo{}))
	peer := genPeer()
	_, err := reactor.InitPeer(peer)
	require.NoError(t, err)
	peer.On("IsRunning").Return(true)
	peer.On("NodeInfo").Return(p2p.DefaultNodeInfo{Channels: []byte{MempoolDataChannel}})
	peer.On("Status").Return(conn.ConnectionStatus{Channels: []conn.ChannelStatus{
		{ID: MempoolDataChannel, SendQueueCapacity: 1000, SendQueueCapacityBytes: txSendQueueBytes},
	}})
	reply := p2p.Envelope{ChannelID: MempoolDataChannel, Message: &protomem.Txs{Txs: [][]byte{tx}}}
	peer.On("TrySend", reply).Return(false).Once()
	peer.On("TrySend", reply).Return(true).Once()
	peerID := reactor.ids.GetIDForPeer(peer.ID())
	reactor.Receive(p2p.Envelope{Src: peer, ChannelID: MempoolWantsChannel, Message: &protomem.WantTx{TxKey: key[:]}})
	require.False(t, pool.seenTracker.Has(key, peerID))
	reactor.replies.Start()
	defer reactor.replies.Stop()
	require.Eventually(t, func() bool { return pool.seenTracker.Has(key, peerID) }, 2*time.Second, 10*time.Millisecond)
	peer.AssertExpectations(t)
}
