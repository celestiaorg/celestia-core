package p2p

import (
	"encoding/json"
	"fmt"
	golog "log"
	"net"
	"os"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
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

	assert.True(p.CanSend(testCh, 0))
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

// marshalCountingMsg is a proto message of a fixed size that counts how often
// it is encoded.
type marshalCountingMsg struct {
	size     int
	marshals *int
}

func (m *marshalCountingMsg) Reset()         {}
func (m *marshalCountingMsg) String() string { return "marshalCountingMsg" }
func (m *marshalCountingMsg) ProtoMessage()  {}
func (m *marshalCountingMsg) XXX_Size() int  { return m.size }
func (m *marshalCountingMsg) XXX_Marshal(b []byte, _ bool) ([]byte, error) {
	*m.marshals++
	return append(b, make([]byte, m.size)...), nil
}

func TestPeerTrySendDoesNotEncodeWithoutRoom(t *testing.T) {
	server, client := net.Pipe() // the server never reads
	t.Cleanup(func() { server.Close(); client.Close() })

	chDescs := []*cmtconn.ChannelDescriptor{{ID: testCh, Priority: 1, SendQueueCapacityBytes: 300 << 10}}
	reactorsByCh := map[byte]Reactor{testCh: NewTestReactor("TestReactor", chDescs, true)}
	nodeInfo := testNodeInfo(PubKeyToID(ed25519.GenPrivKey().PubKey()), "remote")
	p := newPeer(newPeerConn(true, false, client, nil), cmtconn.DefaultMConnConfig(), nodeInfo, reactorsByCh, nil,
		chDescs, func(Peer, interface{}, string) {}, newMetricsLabelCache())
	p.SetLogger(log.TestingLogger())
	require.NoError(t, p.Start())
	t.Cleanup(func() { _ = p.Stop() })

	marshals := 0
	// Larger than the connection's write buffer, so with nothing reading it
	// cannot be fully written, and its bytes stay counted.
	msg := &marshalCountingMsg{size: 200 << 10, marshals: &marshals}
	require.True(t, p.TrySend(Envelope{ChannelID: testCh, Message: msg}))
	require.False(t, p.CanSend(testCh, msg.size))
	require.False(t, p.TrySend(Envelope{ChannelID: testCh, Message: msg}))
	require.Equal(t, 1, marshals, "a TrySend without room must not encode the message")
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
