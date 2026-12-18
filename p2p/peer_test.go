package p2p

import (
	"encoding/json"
	"fmt"
	golog "log"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gogotypes "github.com/cosmos/gogoproto/types"
	"github.com/go-kit/kit/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/libs/bytes"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/proto/tendermint/p2p"

	"github.com/cometbft/cometbft/config"
	cmtconn "github.com/cometbft/cometbft/p2p/conn"
)

func TestPeerBasic(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	t.Cleanup(rp.Stop)

	p, err := createOutboundPeerAndPerformHandshake(rp.Addr(), cfg, cmtconn.DefaultMConnConfig())
	require.Nil(err)

	err = p.Start()
	require.Nil(err)
	t.Cleanup(func() {
		if err := p.Stop(); err != nil {
			t.Error(err)
		}
	})

	assert.True(p.IsRunning())
	assert.True(p.IsOutbound())
	assert.False(p.IsPersistent())
	p.persistent = true
	assert.True(p.IsPersistent())
	assert.Equal(rp.Addr().DialString(), p.RemoteAddr().String())
	assert.Equal(rp.ID(), p.ID())
}

// JSON-field loggers (e.g. the zerolog-backed logger celestia-app injects)
// marshal log values with encoding/json, which ignores fmt.Stringer. Without a
// MarshalJSON override, a peer renders as a dump of its exported fields
// (`{"Data":{},"Logger":{"Logger":{}}}`) instead of anything identifying it.
func TestPeerMarshalJSON(t *testing.T) {
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	t.Cleanup(rp.Stop)

	p, err := createOutboundPeerAndPerformHandshake(rp.Addr(), cfg, cmtconn.DefaultMConnConfig())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := p.CloseConn(); err != nil {
			t.Error(err)
		}
	})

	bz, err := json.Marshal(p)
	require.NoError(t, err)

	expected, err := json.Marshal(p.String())
	require.NoError(t, err)
	assert.Equal(t, string(expected), string(bz))
	assert.Contains(t, string(bz), string(p.ID()))
}

func TestPeerSend(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	config := cfg

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: config}
	rp.Start()
	t.Cleanup(rp.Stop)

	p, err := createOutboundPeerAndPerformHandshake(rp.Addr(), config, cmtconn.DefaultMConnConfig())
	require.Nil(err)

	err = p.Start()
	require.Nil(err)

	t.Cleanup(func() {
		if err := p.Stop(); err != nil {
			t.Error(err)
		}
	})

	assert.True(p.CanSend(testCh))
	assert.True(p.Send(Envelope{ChannelID: testCh, Message: &p2p.Message{}}))
}

func TestPeerSendLazy(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { server.Close(); client.Close() })

	mConfig := cmtconn.DefaultMConnConfig()
	mConfig.FlushThrottle = time.Hour
	mConfig.PingInterval = time.Hour
	mConfig.FlushLowLatency = time.Millisecond
	chDescs := []*cmtconn.ChannelDescriptor{{ID: testCh, Priority: 1, LowLatency: true}}
	reactorsByCh := map[byte]Reactor{testCh: NewTestReactor("TestReactor", chDescs, true)}
	nodeInfo := testNodeInfo(PubKeyToID(ed25519.GenPrivKey().PubKey()), "remote")
	p := newPeer(newPeerConn(true, false, client, nil), mConfig, nodeInfo, reactorsByCh, nil, chDescs,
		func(Peer, interface{}, string) {}, newMetricsLabelCache())
	p.SetLogger(log.TestingLogger())
	require.NoError(t, p.Start())
	t.Cleanup(func() { _ = p.Stop() })

	require.True(t, p.Send(Envelope{ChannelID: testCh, Message: &p2p.Message{}, Lazy: true}))
	require.NoError(t, server.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, err := server.Read(make([]byte, 64))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "a lazy message alone waits for the flush throttle")

	require.True(t, p.Send(Envelope{ChannelID: testCh, Message: &p2p.Message{}}))
	require.NoError(t, server.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = server.Read(make([]byte, 64))
	require.NoError(t, err)
}

type testGauge struct {
	mtx sync.Mutex
	v   float64
}

func (g *testGauge) With(...string) metrics.Gauge { return g }
func (g *testGauge) Set(v float64)                { g.mtx.Lock(); g.v = v; g.mtx.Unlock() }
func (g *testGauge) Add(d float64)                { g.mtx.Lock(); g.v += d; g.mtx.Unlock() }
func (g *testGauge) value() float64 {
	g.mtx.Lock()
	defer g.mtx.Unlock()
	return g.v
}

func TestPeerReportsSendQueueBytesUntilStopped(t *testing.T) {
	server, client := net.Pipe() // the server never reads
	t.Cleanup(func() { server.Close(); client.Close() })

	chDescs := []*cmtconn.ChannelDescriptor{{ID: testCh, Priority: 1}}
	reactorsByCh := map[byte]Reactor{testCh: NewTestReactor("TestReactor", chDescs, true)}
	nodeInfo := testNodeInfo(PubKeyToID(ed25519.GenPrivKey().PubKey()), "remote")
	p := newPeer(newPeerConn(true, false, client, nil), cmtconn.DefaultMConnConfig(), nodeInfo, reactorsByCh, nil,
		chDescs, func(Peer, interface{}, string) {}, newMetricsLabelCache())
	p.SetLogger(log.TestingLogger())
	gauge := &testGauge{}
	p.metrics = NopMetrics()
	p.metrics.SendQueueBytes = gauge
	p.metricsTicker.Stop()
	p.metricsTicker = time.NewTicker(time.Millisecond)
	require.NoError(t, p.Start())

	msg := &gogotypes.BytesValue{Value: make([]byte, 200<<10)} // larger than the write buffer
	require.True(t, p.TrySend(Envelope{ChannelID: testCh, Message: msg}))
	size := float64(proto.Size(msg))
	require.Eventually(t, func() bool { return gauge.value() == size }, time.Second, time.Millisecond,
		"the message stuck mid-write counts")

	require.NoError(t, p.Stop())
	require.Eventually(t, func() bool { return gauge.value() == 0 }, time.Second, time.Millisecond,
		"a stopped peer takes its bytes out of the gauge")
}

type testHistogram struct {
	mtx sync.Mutex
	obs []float64
}

func (h *testHistogram) With(...string) metrics.Histogram { return h }
func (h *testHistogram) Observe(v float64)                { h.mtx.Lock(); h.obs = append(h.obs, v); h.mtx.Unlock() }
func (h *testHistogram) observations() []float64 {
	h.mtx.Lock()
	defer h.mtx.Unlock()
	return append([]float64(nil), h.obs...)
}

func TestPeerReportsSendQueuePeakWhenStopped(t *testing.T) {
	server, client := net.Pipe() // the server never reads
	t.Cleanup(func() { server.Close(); client.Close() })

	chDescs := []*cmtconn.ChannelDescriptor{{ID: testCh, Priority: 1}}
	reactorsByCh := map[byte]Reactor{testCh: NewTestReactor("TestReactor", chDescs, true)}
	nodeInfo := testNodeInfo(PubKeyToID(ed25519.GenPrivKey().PubKey()), "remote")
	p := newPeer(newPeerConn(true, false, client, nil), cmtconn.DefaultMConnConfig(), nodeInfo, reactorsByCh, nil,
		chDescs, func(Peer, interface{}, string) {}, newMetricsLabelCache())
	p.SetLogger(log.TestingLogger())
	peaks := &testHistogram{}
	p.metrics = NopMetrics()
	p.metrics.SendQueuePeakBytes = peaks
	p.metricsTicker.Stop()
	p.metricsTicker = time.NewTicker(time.Hour) // never ticks during the test
	require.NoError(t, p.Start())

	msg := &gogotypes.BytesValue{Value: make([]byte, 200<<10)}
	require.True(t, p.TrySend(Envelope{ChannelID: testCh, Message: msg}))
	require.NoError(t, p.Stop())
	require.Eventually(t, func() bool { return len(peaks.observations()) == 1 }, time.Second, time.Millisecond,
		"a peer stopped before its first tick reports its last period")
	require.Equal(t, float64(proto.Size(msg)), peaks.observations()[0])
}

func createOutboundPeerAndPerformHandshake(
	addr *NetAddress,
	config *config.P2PConfig,
	mConfig cmtconn.MConnConfig,
) (*peer, error) {
	chDescs := []*cmtconn.ChannelDescriptor{
		{ID: testCh, Priority: 1},
	}
	reactorsByCh := map[byte]Reactor{testCh: NewTestReactor("TestReactor", chDescs, true)}
	msgTypeByChID := map[byte]proto.Message{
		testCh: &p2p.Message{},
	}
	pk := ed25519.GenPrivKey()
	pc, err := testOutboundPeerConn(addr, config, false, pk)
	if err != nil {
		return nil, err
	}
	timeout := 1 * time.Second
	ourNodeInfo := testNodeInfo(addr.ID, "host_peer")
	peerNodeInfo, err := handshake(pc.conn, timeout, ourNodeInfo)
	if err != nil {
		return nil, err
	}

	p := newPeer(pc, mConfig, peerNodeInfo, reactorsByCh, msgTypeByChID, chDescs, func(p Peer, r interface{}, reactorName string) {}, newMetricsLabelCache())
	p.SetLogger(log.TestingLogger().With("peer", addr))
	return p, nil
}

func testDial(addr *NetAddress, cfg *config.P2PConfig) (net.Conn, error) {
	if cfg.TestDialFail {
		return nil, fmt.Errorf("dial err (peerConfig.DialFail == true)")
	}

	conn, err := addr.DialTimeout(cfg.DialTimeout)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func testOutboundPeerConn(
	addr *NetAddress,
	config *config.P2PConfig,
	persistent bool,
	ourNodePrivKey crypto.PrivKey,
) (peerConn, error) {

	var pc peerConn
	conn, err := testDial(addr, config)
	if err != nil {
		return pc, fmt.Errorf("error creating peer: %w", err)
	}

	pc, err = testPeerConn(conn, config, true, persistent, ourNodePrivKey, addr)
	if err != nil {
		if cerr := conn.Close(); cerr != nil {
			return pc, fmt.Errorf("%v: %w", cerr.Error(), err)
		}
		return pc, err
	}

	// ensure dialed ID matches connection ID
	if addr.ID != pc.ID() {
		if cerr := conn.Close(); cerr != nil {
			return pc, fmt.Errorf("%v: %w", cerr.Error(), err)
		}
		return pc, ErrSwitchAuthenticationFailure{addr, pc.ID()}
	}

	return pc, nil
}

type remotePeer struct {
	PrivKey    crypto.PrivKey
	Config     *config.P2PConfig
	addr       *NetAddress
	channels   bytes.HexBytes
	listenAddr string
	listener   net.Listener
	// advertisedAddr, if set, is the ListenAddr sent in the NodeInfo instead
	// of the listener address.
	advertisedAddr string
}

func (rp *remotePeer) Addr() *NetAddress {
	return rp.addr
}

func (rp *remotePeer) ID() ID {
	return PubKeyToID(rp.PrivKey.PubKey())
}

func (rp *remotePeer) Start() {
	if rp.listenAddr == "" {
		rp.listenAddr = "127.0.0.1:0"
	}

	l, e := net.Listen("tcp", rp.listenAddr) // any available address
	if e != nil {
		golog.Fatalf("net.Listen tcp :0: %+v", e)
	}
	rp.listener = l
	rp.addr = NewNetAddress(PubKeyToID(rp.PrivKey.PubKey()), l.Addr())
	if rp.channels == nil {
		rp.channels = []byte{testCh}
	}
	go rp.accept()
}

func (rp *remotePeer) Stop() {
	rp.listener.Close()
}

func (rp *remotePeer) Dial(addr *NetAddress) (net.Conn, error) {
	conn, err := addr.DialTimeout(1 * time.Second)
	if err != nil {
		return nil, err
	}
	pc, err := testInboundPeerConn(conn, rp.Config, rp.PrivKey)
	if err != nil {
		return nil, err
	}
	_, err = handshake(pc.conn, time.Second, rp.nodeInfo())
	if err != nil {
		return nil, err
	}
	return conn, err
}

func (rp *remotePeer) accept() {
	conns := []net.Conn{}

	for {
		conn, err := rp.listener.Accept()
		if err != nil {
			golog.Printf("Failed to accept conn: %+v", err)
			for _, conn := range conns {
				_ = conn.Close()
			}
			return
		}

		pc, err := testInboundPeerConn(conn, rp.Config, rp.PrivKey)
		if err != nil {
			golog.Fatalf("Failed to create a peer: %+v", err)
		}

		_, err = handshake(pc.conn, time.Second, rp.nodeInfo())
		if err != nil {
			golog.Fatalf("Failed to perform handshake: %+v", err)
		}

		conns = append(conns, conn)
	}
}

func (rp *remotePeer) nodeInfo() NodeInfo {
	listenAddr := rp.listener.Addr().String()
	if rp.advertisedAddr != "" {
		listenAddr = rp.advertisedAddr
	}
	return DefaultNodeInfo{
		ProtocolVersion: defaultProtocolVersion,
		DefaultNodeID:   rp.Addr().ID,
		ListenAddr:      listenAddr,
		Network:         "testing",
		Version:         "1.2.3-rc0-deadbeef",
		Channels:        rp.channels,
		Moniker:         "remote_peer",
	}
}
