package p2p

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/service"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/libs/trace"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p/conn"
	p2pproto "github.com/cometbft/cometbft/proto/tendermint/p2p"
)

var cfg *config.P2PConfig

func init() {
	cfg = config.DefaultP2PConfig()
	cfg.PexReactor = true
	cfg.AllowDuplicateIP = true
}

type PeerMessage struct {
	Contents proto.Message
	Counter  int
}

type TestReactor struct {
	BaseReactor

	mtx         cmtsync.Mutex
	channels    []*conn.ChannelDescriptor
	logMessages bool
	msgsCounter int

	msgsReceived map[byte][]PeerMessage

	peerCnt   int
	peerLimit int
}

func NewTestReactor(name string, channels []*conn.ChannelDescriptor, logMessages bool) *TestReactor {
	tr := &TestReactor{
		channels:     channels,
		logMessages:  logMessages,
		msgsReceived: make(map[byte][]PeerMessage),
	}
	tr.BaseReactor = *NewBaseReactor(name, tr, WithIncomingQueueSize(10))
	tr.SetLogger(log.TestingLogger())
	return tr
}

func (tr *TestReactor) GetChannels() []*conn.ChannelDescriptor {
	return tr.channels
}

func (tr *TestReactor) InitPeer(p Peer) (Peer, error) {
	if tr.peerLimit != 0 && tr.peerCnt >= tr.peerLimit {
		return nil, errors.New("peer limit reached")
	}
	return p, nil
}

func (tr *TestReactor) AddPeer(Peer) {
	tr.peerCnt++
}

func (tr *TestReactor) RemovePeer(Peer, interface{}) {
	if tr.peerLimit == 0 {
		return
	}
	tr.peerCnt--
}

func (tr *TestReactor) Receive(e Envelope) {
	if tr.logMessages {
		tr.mtx.Lock()
		defer tr.mtx.Unlock()
		fmt.Printf("Received: %X, %X\n", e.ChannelID, e.Message)
		tr.msgsReceived[e.ChannelID] = append(tr.msgsReceived[e.ChannelID], PeerMessage{Contents: e.Message, Counter: tr.msgsCounter})
		tr.msgsCounter++
	}
}

func (tr *TestReactor) getMsgs(chID byte) []PeerMessage {
	tr.mtx.Lock()
	defer tr.mtx.Unlock()
	return tr.msgsReceived[chID]
}

//-----------------------------------------------------------------------------

// convenience method for creating two switches connected to each other.
// XXX: note this uses net.Pipe and not a proper TCP conn
func MakeSwitchPair(initSwitch func(int, *Switch) *Switch) (*Switch, *Switch) {
	// Create two switches that will be interconnected.
	switches := MakeConnectedSwitches(cfg, 2, initSwitch, Connect2Switches)
	return switches[0], switches[1]
}

func initSwitchFunc(_ int, sw *Switch) *Switch {
	sw.SetAddrBook(&AddrBookMock{
		Addrs:    make(map[string]struct{}),
		OurAddrs: make(map[string]struct{}),
	})

	// Make two reactors of two channels each
	sw.AddReactor("foo", NewTestReactor("foo", []*conn.ChannelDescriptor{
		{ID: byte(0x00), Priority: 10, MessageType: &p2pproto.Message{}},
		{ID: byte(0x01), Priority: 10, MessageType: &p2pproto.Message{}},
	}, true))
	sw.AddReactor("bar", NewTestReactor("bar", []*conn.ChannelDescriptor{
		{ID: byte(0x02), Priority: 10, MessageType: &p2pproto.Message{}},
		{ID: byte(0x03), Priority: 10, MessageType: &p2pproto.Message{}},
	}, true))

	return sw
}

func TestSwitches(t *testing.T) {
	s1, s2 := MakeSwitchPair(initSwitchFunc)
	t.Cleanup(func() {
		if err := s1.Stop(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := s2.Stop(); err != nil {
			t.Error(err)
		}
	})

	if s1.Peers().Size() != 1 {
		t.Errorf("expected exactly 1 peer in s1, got %v", s1.Peers().Size())
	}
	if s2.Peers().Size() != 1 {
		t.Errorf("expected exactly 1 peer in s2, got %v", s2.Peers().Size())
	}

	// Lets send some messages
	ch0Msg := &p2pproto.PexAddrs{
		Addrs: []p2pproto.NetAddress{
			{
				ID: "1",
			},
		},
	}
	ch1Msg := &p2pproto.PexAddrs{
		Addrs: []p2pproto.NetAddress{
			{
				ID: "1",
			},
		},
	}
	ch2Msg := &p2pproto.PexAddrs{
		Addrs: []p2pproto.NetAddress{
			{
				ID: "2",
			},
		},
	}
	s1.Broadcast(Envelope{ChannelID: byte(0x00), Message: ch0Msg})
	s1.Broadcast(Envelope{ChannelID: byte(0x01), Message: ch1Msg})
	s1.Broadcast(Envelope{ChannelID: byte(0x02), Message: ch2Msg})
	assertMsgReceivedWithTimeout(t,
		ch0Msg,
		byte(0x00),
		s2.Reactor("foo").(*TestReactor), 200*time.Millisecond, 5*time.Second)
	assertMsgReceivedWithTimeout(t,
		ch1Msg,
		byte(0x01),
		s2.Reactor("foo").(*TestReactor), 200*time.Millisecond, 5*time.Second)
	assertMsgReceivedWithTimeout(t,
		ch2Msg,
		byte(0x02),
		s2.Reactor("bar").(*TestReactor), 200*time.Millisecond, 5*time.Second)
}

func assertMsgReceivedWithTimeout(
	t *testing.T,
	msg proto.Message,
	channel byte,
	reactor *TestReactor,
	checkPeriod,
	timeout time.Duration,
) {
	ticker := time.NewTicker(checkPeriod)
	for {
		select {
		case <-ticker.C:
			msgs := reactor.getMsgs(channel)
			expectedBytes, err := proto.Marshal(msgs[0].Contents)
			require.NoError(t, err)
			gotBytes, err := proto.Marshal(msg)
			require.NoError(t, err)
			if len(msgs) > 0 {
				if !bytes.Equal(expectedBytes, gotBytes) {
					t.Fatalf("Unexpected message bytes. Wanted: %X, Got: %X", msg, msgs[0].Counter)
				}
				return
			}

		case <-time.After(timeout):
			t.Fatalf("Expected to have received 1 message in channel #%v, got zero", channel)
		}
	}
}

func TestSwitchFiltersOutItself(t *testing.T) {
	s1 := MakeSwitch(cfg, 1, initSwitchFunc)

	// simulate s1 having a public IP by creating a remote peer with the same ID
	rp := &remotePeer{PrivKey: s1.nodeKey.PrivKey, Config: cfg}
	rp.Start()

	// addr should be rejected in addPeer based on the same ID
	err := s1.DialPeerWithAddress(rp.Addr())
	if assert.Error(t, err) {
		if err, ok := err.(ErrRejected); ok {
			if !err.IsSelf() {
				t.Errorf("expected self to be rejected")
			}
		} else {
			t.Errorf("expected ErrRejected")
		}
	}

	assert.True(t, s1.addrBook.OurAddress(rp.Addr()))
	assert.False(t, s1.addrBook.HasAddress(rp.Addr()))

	rp.Stop()

	assertNoPeersAfterTimeout(t, s1, 100*time.Millisecond)
}

func TestSwitchPeerFilter(t *testing.T) {
	var (
		filters = []PeerFilterFunc{
			func(_ IPeerSet, _ Peer) error { return nil },
			func(_ IPeerSet, _ Peer) error { return fmt.Errorf("denied") },
			func(_ IPeerSet, _ Peer) error { return nil },
		}
		sw = MakeSwitch(
			cfg,
			1,
			initSwitchFunc,
			SwitchPeerFilters(filters...),
		)
	)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	t.Cleanup(rp.Stop)

	p, err := sw.transport.Dial(*rp.Addr(), peerConfig{
		chDescs: sw.chDescs,
		onPeerError: func(peer Peer, reason interface{}, reactorName string) {
			sw.StopPeerForError(peer, reason, reactorName)
		},
		isPersistent: sw.IsPeerPersistent,
		reactorsByCh: sw.reactorsByCh,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = sw.addPeer(p)
	if err, ok := err.(ErrRejected); ok {
		if !err.IsFiltered() {
			t.Errorf("expected peer to be filtered")
		}
	} else {
		t.Errorf("expected ErrRejected")
	}
}

func TestSwitchPeerFilterTimeout(t *testing.T) {
	var (
		filters = []PeerFilterFunc{
			func(_ IPeerSet, _ Peer) error {
				time.Sleep(10 * time.Millisecond)
				return nil
			},
		}
		sw = MakeSwitch(
			cfg,
			1,
			initSwitchFunc,
			SwitchFilterTimeout(5*time.Millisecond),
			SwitchPeerFilters(filters...),
		)
	)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Log(err)
		}
	})

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	p, err := sw.transport.Dial(*rp.Addr(), peerConfig{
		chDescs: sw.chDescs,
		onPeerError: func(peer Peer, reason interface{}, reactorName string) {
			sw.StopPeerForError(peer, reason, reactorName)
		},
		isPersistent: sw.IsPeerPersistent,
		reactorsByCh: sw.reactorsByCh,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = sw.addPeer(p)
	if _, ok := err.(ErrFilterTimeout); !ok {
		t.Errorf("expected ErrFilterTimeout")
	}
}

func TestSwitchPeerFilterDuplicate(t *testing.T) {
	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	p, err := sw.transport.Dial(*rp.Addr(), peerConfig{
		chDescs: sw.chDescs,
		onPeerError: func(peer Peer, reason interface{}, reactorName string) {
			sw.StopPeerForError(peer, reason, reactorName)
		},
		isPersistent: sw.IsPeerPersistent,
		reactorsByCh: sw.reactorsByCh,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := sw.addPeer(p); err != nil {
		t.Fatal(err)
	}

	err = sw.addPeer(p)
	if errRej, ok := err.(ErrRejected); ok {
		if !errRej.IsDuplicate() {
			t.Errorf("expected peer to be duplicate. got %v", errRej)
		}
	} else {
		t.Errorf("expected ErrRejected, got %v", err)
	}
}

func assertNoPeersAfterTimeout(t *testing.T, sw *Switch, timeout time.Duration) {
	time.Sleep(timeout)
	if sw.Peers().Size() != 0 {
		t.Fatalf("Expected %v to not connect to some peers, got %d", sw, sw.Peers().Size())
	}
}

func TestSwitchStopsNonPersistentPeerOnError(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	if err != nil {
		t.Error(err)
	}
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// simulate remote peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	p, err := sw.transport.Dial(*rp.Addr(), peerConfig{
		chDescs: sw.chDescs,
		onPeerError: func(peer Peer, reason interface{}, reactorName string) {
			sw.StopPeerForError(peer, reason, reactorName)
		},
		isPersistent: sw.IsPeerPersistent,
		reactorsByCh: sw.reactorsByCh,
	})
	require.Nil(err)

	err = sw.addPeer(p)
	require.Nil(err)

	require.NotNil(sw.Peers().Get(rp.ID()))

	// simulate failure by closing connection
	err = p.(*peer).CloseConn()
	require.NoError(err)

	assertNoPeersAfterTimeout(t, sw, 100*time.Millisecond)
	assert.False(p.IsRunning())
}

func TestSwitchStopPeerForError(t *testing.T) {
	s := httptest.NewServer(promhttp.Handler())
	defer s.Close()

	scrapeMetrics := func() string {
		resp, err := http.Get(s.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		buf, _ := io.ReadAll(resp.Body)
		return string(buf)
	}

	namespace, subsystem, name := config.TestInstrumentationConfig().Namespace, MetricsSubsystem, "peers"
	re := regexp.MustCompile(namespace + `_` + subsystem + `_` + name + ` ([0-9\.]+)`)
	peersMetricValue := func() float64 {
		matches := re.FindStringSubmatch(scrapeMetrics())
		f, _ := strconv.ParseFloat(matches[1], 64)
		return f
	}

	p2pMetrics := PrometheusMetrics(namespace)

	// make two connected switches
	sw1, sw2 := MakeSwitchPair(func(i int, sw *Switch) *Switch {
		// set metrics on sw1
		if i == 0 {
			opt := WithMetrics(p2pMetrics)
			opt(sw)
		}
		return initSwitchFunc(i, sw)
	})

	assert.Equal(t, len(sw1.Peers().List()), 1)
	assert.EqualValues(t, 1, peersMetricValue())

	// send messages to the peer from sw1
	p := sw1.Peers().List()[0]
	p.Send(Envelope{
		ChannelID: 0x1,
		Message:   &p2pproto.Message{},
	})

	// stop sw2. this should cause the p to fail,
	// which results in calling StopPeerForError internally
	t.Cleanup(func() {
		if err := sw2.Stop(); err != nil {
			t.Error(err)
		}
	})

	// now call StopPeerForError explicitly, eg. from a reactor
	sw1.StopPeerForError(p, fmt.Errorf("some err"), "test")

	assert.Equal(t, len(sw1.Peers().List()), 0)
	assert.EqualValues(t, 0, peersMetricValue())
}

func TestSwitchReconnectsToOutboundPersistentPeer(t *testing.T) {
	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// 1. simulate failure by closing connection
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	err = sw.AddPersistentPeers([]string{rp.Addr().String()})
	require.NoError(t, err)

	err = sw.DialPeerWithAddress(rp.Addr())
	require.Nil(t, err)
	require.NotNil(t, sw.Peers().Get(rp.ID()))

	p := sw.Peers().List()[0]
	err = p.(*peer).CloseConn()
	require.NoError(t, err)

	waitUntilSwitchHasAtLeastNPeers(sw, 1)
	assert.False(t, p.IsRunning())        // old peer instance
	assert.Equal(t, 1, sw.Peers().Size()) // new peer instance

	// 2. simulate first time dial failure
	rp = &remotePeer{
		PrivKey: ed25519.GenPrivKey(),
		Config:  cfg,
		// Use different interface to prevent duplicate IP filter, this will break
		// beyond two peers.
		listenAddr: "127.0.0.1:0",
	}
	rp.Start()
	defer rp.Stop()

	conf := config.DefaultP2PConfig()
	conf.TestDialFail = true // will trigger a reconnect
	err = sw.addOutboundPeerWithConfig(rp.Addr(), conf)
	require.NotNil(t, err)
	// DialPeerWithAddres - sw.peerConfig resets the dialer
	waitUntilSwitchHasAtLeastNPeers(sw, 2)
	assert.Equal(t, 2, sw.Peers().Size())
}

func TestSwitchReconnectsToInboundPersistentPeer(t *testing.T) {
	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// 1. simulate failure by closing the connection
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	err = sw.AddPersistentPeers([]string{rp.Addr().String()})
	require.NoError(t, err)

	conn, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	require.NotNil(t, sw.Peers().Get(rp.ID()))

	conn.Close()

	waitUntilSwitchHasAtLeastNPeers(sw, 1)
	assert.Equal(t, 1, sw.Peers().Size())
}

// TestSwitchInboundPersistentPeerMatchedByID checks that an inbound peer is
// marked persistent by its authenticated ID, even if it advertises a host
// name, and that the host name is not resolved.
func TestSwitchInboundPersistentPeerMatchedByID(t *testing.T) {
	lookups := 0
	origLookupIP := lookupIP
	lookupIP = func(host string) ([]net.IP, error) {
		lookups++
		return nil, errors.New("unexpected DNS lookup of " + host)
	}
	t.Cleanup(func() { lookupIP = origLookupIP })

	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// The .invalid TLD never resolves (RFC 6761).
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg, advertisedAddr: "peer.invalid:26656"}
	rp.Start()
	defer rp.Stop()

	err = sw.AddPersistentPeers([]string{rp.Addr().String()})
	require.NoError(t, err)

	conn, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	defer conn.Close()

	require.Eventually(t, func() bool { return sw.Peers().Get(rp.ID()) != nil }, 5*time.Second, 10*time.Millisecond)
	p := sw.Peers().Get(rp.ID())
	assert.False(t, p.IsOutbound())
	assert.True(t, p.IsPersistent(), "inbound peer with a persistent peer ID must be persistent")
	assert.Zero(t, lookups, "the advertised host name must not be resolved")
}

// TestSwitchReconnectsInboundPersistentPeerToConfiguredAddr checks that an
// inbound persistent peer is redialed at its configured address, not at the
// address it advertised, and that the new connection is persistent.
func TestSwitchReconnectsInboundPersistentPeerToConfiguredAddr(t *testing.T) {
	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// Nothing listens on the advertised port.
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg, advertisedAddr: "127.0.0.1:1"}
	rp.Start()
	defer rp.Stop()

	err = sw.AddPersistentPeers([]string{rp.Addr().String()})
	require.NoError(t, err)

	conn, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return sw.Peers().Get(rp.ID()) != nil }, 5*time.Second, 10*time.Millisecond)
	p := sw.Peers().Get(rp.ID())
	require.False(t, p.IsOutbound())
	require.True(t, p.IsPersistent())

	conn.Close()

	require.Eventually(t, func() bool {
		p := sw.Peers().Get(rp.ID())
		return p != nil && p.IsOutbound()
	}, 5*time.Second, 10*time.Millisecond, "persistent peer must be redialed at its configured address")
	p = sw.Peers().Get(rp.ID())
	assert.Equal(t, rp.Addr().String(), p.SocketAddr().String())
	assert.True(t, p.IsPersistent())
}

// TestAddPersistentPeersUnresolvableHost checks that a persistent peer whose
// host can not be resolved, including a host that is not a valid DNS name,
// is logged and skipped rather than failing.
func TestAddPersistentPeersUnresolvableHost(t *testing.T) {
	var lookedUp []string
	origLookupIP := lookupIP
	lookupIP = func(host string) ([]net.IP, error) {
		lookedUp = append(lookedUp, host)
		if host == "my_peer-" { // resolves via /etc/hosts, say
			return []net.IP{net.ParseIP("1.2.3.4")}, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() { lookupIP = origLookupIP })

	nodeKey := NodeKey{PrivKey: ed25519.GenPrivKey()}
	id := nodeKey.ID()
	addrs := []string{
		IDAddressString(id, "-bad.example.com:26656"),
		IDAddressString(id, "bad..example.com:26656"),
		IDAddressString(id, "my_peer-:26656"),
	}

	netAddrs, errs := NewNetAddressStrings(addrs)
	require.Len(t, errs, 2)
	for _, err := range errs {
		assert.IsType(t, ErrNetAddressLookup{}, err)
	}
	require.Len(t, netAddrs, 1)
	assert.Equal(t, "1.2.3.4", netAddrs[0].IP.String())
	assert.Equal(t, []string{"-bad.example.com", "bad..example.com", "my_peer-"}, lookedUp)

	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	t.Cleanup(func() { _ = sw.transport.(*MultiplexTransport).Close() })
	require.NoError(t, sw.AddPersistentPeers(addrs))
	assert.True(t, sw.IsPeerPersistent(netAddrs[0]))
}

func TestSwitchDialPeersAsync(t *testing.T) {
	if testing.Short() {
		return
	}

	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()

	err = sw.DialPeersAsync([]string{rp.Addr().String()})
	require.NoError(t, err)
	// DialPeersAsync sleeps for up to dialRandomizerIntervalMilliseconds before
	// dialing, and the handshake runs after that, so wait for the peer itself.
	require.Eventually(t, func() bool { return sw.Peers().Get(rp.ID()) != nil },
		dialRandomizerIntervalMilliseconds*time.Millisecond+5*time.Second, 10*time.Millisecond)
}

func waitUntilSwitchHasAtLeastNPeers(sw *Switch, n int) {
	for i := 0; i < 20; i++ {
		time.Sleep(250 * time.Millisecond)
		has := sw.Peers().Size()
		if has >= n {
			break
		}
	}
}

func TestSwitchFullConnectivity(t *testing.T) {
	switches := MakeConnectedSwitches(cfg, 3, initSwitchFunc, Connect2Switches)
	defer func() {
		for _, sw := range switches {
			sw := sw
			t.Cleanup(func() {
				if err := sw.Stop(); err != nil {
					t.Error(err)
				}
			})
		}
	}()

	for i, sw := range switches {
		if sw.Peers().Size() != 2 {
			t.Fatalf("Expected each switch to be connected to 2 other, but %d switch only connected to %d", sw.Peers().Size(), i)
		}
	}
}

func TestSwitchAcceptRoutine(t *testing.T) {
	cfg.MaxNumInboundPeers = 5

	// Create some unconditional peers.
	const unconditionalPeersNum = 2
	var (
		unconditionalPeers   = make([]*remotePeer, unconditionalPeersNum)
		unconditionalPeerIDs = make([]string, unconditionalPeersNum)
	)
	for i := 0; i < unconditionalPeersNum; i++ {
		peer := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
		peer.Start()
		unconditionalPeers[i] = peer
		unconditionalPeerIDs[i] = string(peer.ID())
	}

	// make switch
	sw := MakeSwitch(cfg, 1, initSwitchFunc)
	err := sw.AddUnconditionalPeerIDs(unconditionalPeerIDs)
	require.NoError(t, err)
	err = sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		err := sw.Stop()
		require.NoError(t, err)
	})

	// 0. check there are no peers
	assert.Equal(t, 0, sw.Peers().Size())

	// 1. check we connect up to MaxNumInboundPeers
	peers := make([]*remotePeer, 0)
	for i := 0; i < cfg.MaxNumInboundPeers; i++ {
		peer := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
		peers = append(peers, peer)
		peer.Start()
		c, err := peer.Dial(sw.NetAddress())
		require.NoError(t, err)
		// spawn a reading routine to prevent connection from closing
		go func(c net.Conn) {
			for {
				one := make([]byte, 1)
				_, err := c.Read(one)
				if err != nil {
					return
				}
			}
		}(c)
	}
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, cfg.MaxNumInboundPeers, sw.Peers().Size())

	// 2. check we close new connections if we already have MaxNumInboundPeers peers
	peer := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	peer.Start()
	conn, err := peer.Dial(sw.NetAddress())
	require.NoError(t, err)
	// check conn is closed
	one := make([]byte, 1)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	_, err = conn.Read(one)
	assert.Error(t, err)
	assert.Equal(t, cfg.MaxNumInboundPeers, sw.Peers().Size())
	peer.Stop()

	// 3. check we connect to unconditional peers despite the limit.
	for _, peer := range unconditionalPeers {
		c, err := peer.Dial(sw.NetAddress())
		require.NoError(t, err)
		// spawn a reading routine to prevent connection from closing
		go func(c net.Conn) {
			for {
				one := make([]byte, 1)
				_, err := c.Read(one)
				if err != nil {
					return
				}
			}
		}(c)
	}
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, cfg.MaxNumInboundPeers+unconditionalPeersNum, sw.Peers().Size())

	for _, peer := range peers {
		peer.Stop()
	}
	for _, peer := range unconditionalPeers {
		peer.Stop()
	}
}

type errorTransport struct {
	acceptErr error
}

func (et errorTransport) NetAddress() NetAddress {
	panic("not implemented")
}

func (et errorTransport) Accept(peerConfig) (Peer, error) {
	return nil, et.acceptErr
}

func (errorTransport) Dial(NetAddress, peerConfig) (Peer, error) {
	panic("not implemented")
}

func (errorTransport) Cleanup(Peer) {
	panic("not implemented")
}

func TestSwitchAcceptRoutineErrorCases(t *testing.T) {
	sw := NewSwitch(cfg, errorTransport{ErrFilterTimeout{}})
	assert.NotPanics(t, func() {
		err := sw.Start()
		require.NoError(t, err)
		err = sw.Stop()
		require.NoError(t, err)
	})

	sw = NewSwitch(cfg, errorTransport{ErrRejected{conn: nil, err: errors.New("filtered"), isFiltered: true}})
	assert.NotPanics(t, func() {
		err := sw.Start()
		require.NoError(t, err)
		err = sw.Stop()
		require.NoError(t, err)
	})
	// TODO(melekes) check we remove our address from addrBook

	sw = NewSwitch(cfg, errorTransport{ErrTransportClosed{}})
	assert.NotPanics(t, func() {
		err := sw.Start()
		require.NoError(t, err)
		err = sw.Stop()
		require.NoError(t, err)
	})
}

// mockReactor checks that InitPeer never called before RemovePeer. If that's
// not true, InitCalledBeforeRemoveFinished will return true.
type mockReactor struct {
	BaseReactor

	// atomic
	removePeerInProgress           uint32
	initCalledBeforeRemoveFinished uint32
}

func (r *mockReactor) RemovePeer(Peer, interface{}) {
	atomic.StoreUint32(&r.removePeerInProgress, 1)
	defer atomic.StoreUint32(&r.removePeerInProgress, 0)
	time.Sleep(100 * time.Millisecond)
}

func (r *mockReactor) InitPeer(peer Peer) (Peer, error) {
	if atomic.LoadUint32(&r.removePeerInProgress) == 1 {
		atomic.StoreUint32(&r.initCalledBeforeRemoveFinished, 1)
	}

	return peer, nil
}

func (r *mockReactor) AddPeer(Peer) {}

func (r *mockReactor) InitCalledBeforeRemoveFinished() bool {
	return atomic.LoadUint32(&r.initCalledBeforeRemoveFinished) == 1
}

// see stopAndRemovePeer
func TestSwitchInitPeerIsNotCalledBeforeRemovePeer(t *testing.T) {
	// make reactor
	reactor := &mockReactor{}
	reactor.BaseReactor = *NewBaseReactor("mockReactor", reactor, WithIncomingQueueSize(10))

	// make switch
	sw := MakeSwitch(cfg, 1, func(i int, sw *Switch) *Switch {
		sw.AddReactor("mockReactor", reactor)
		sw.AddReactor("foo", NewTestReactor("foo", []*conn.ChannelDescriptor{
			{ID: byte(0x00), Priority: 10},
			{ID: byte(0x01), Priority: 10},
		}, false))
		return sw
	})
	err := sw.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	})

	// add peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()
	rpConn, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	defer rpConn.Close()

	// wait till the switch adds rp to the peer set, then stop the peer asynchronously
	require.Eventually(t, func() bool {
		if peer := sw.Peers().Get(rp.ID()); peer != nil {
			go sw.StopPeerForError(peer, "test", "mockReactor")
			return true
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "peer was never added to switch")

	// simulate peer reconnecting to us
	rpConn2, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	defer rpConn2.Close()
	// wait till the switch adds rp to the peer set
	time.Sleep(50 * time.Millisecond)

	// make sure reactor.RemovePeer is finished before InitPeer is called
	assert.False(t, reactor.InitCalledBeforeRemoveFinished())
}

// TestPeerRemovedFromReactorOnStopWithNilReason verifies that peers are properly
// removed from reactors even when stopAndRemovePeer is called with reason=nil
func TestPeerRemovedFromReactorOnStopWithNilReason(t *testing.T) {
	// make reactor
	reactor := NewTestReactor("foo", []*conn.ChannelDescriptor{
		{ID: byte(0x00), Priority: 10},
		{ID: byte(0x01), Priority: 10},
	}, false)

	// make switch
	sw := MakeSwitch(cfg, 1, func(i int, sw *Switch) *Switch {
		sw.AddReactor("foo", reactor)
		return sw
	})
	err := sw.Start()
	require.NoError(t, err)
	defer func() {
		if err := sw.Stop(); err != nil {
			t.Error(err)
		}
	}()

	// add peer
	rp := &remotePeer{PrivKey: ed25519.GenPrivKey(), Config: cfg}
	rp.Start()
	defer rp.Stop()
	rpConn, err := rp.Dial(sw.NetAddress())
	require.NoError(t, err)
	defer rpConn.Close()

	// wait till the switch adds rp to the peer set
	var peer Peer
	require.Eventually(t, func() bool {
		peer = sw.Peers().Get(rp.ID())
		return peer != nil
	}, 5*time.Second, 20*time.Millisecond, "peer was never added to switch")

	// verify peer is in reactor's peer set
	reactorPeerSet := sw.peerSetForReactor(reactor)
	require.NotNil(t, reactorPeerSet)
	require.True(t, reactorPeerSet.Has(peer.ID()), "peer should be in reactor peer set")

	// stop and remove peer with nil reason (simulating OnStop or StopPeerGracefully)
	sw.stopAndRemovePeer(peer, nil)

	// verify peer is removed from reactor's peer set
	assert.False(t, reactorPeerSet.Has(peer.ID()), "peer should be removed from reactor peer set even with nil reason")

	// verify peer is removed from switch's peer set
	assert.False(t, sw.Peers().Has(peer.ID()), "peer should be removed from switch peer set")
}

func BenchmarkSwitchBroadcast(b *testing.B) {
	s1, s2 := MakeSwitchPair(func(i int, sw *Switch) *Switch {
		// Make bar reactors of bar channels each
		sw.AddReactor("foo", NewTestReactor("foo", []*conn.ChannelDescriptor{
			{ID: byte(0x00), Priority: 10},
			{ID: byte(0x01), Priority: 10},
		}, false))
		sw.AddReactor("bar", NewTestReactor("bar", []*conn.ChannelDescriptor{
			{ID: byte(0x02), Priority: 10},
			{ID: byte(0x03), Priority: 10},
		}, false))
		return sw
	})

	b.Cleanup(func() {
		if err := s1.Stop(); err != nil {
			b.Error(err)
		}
	})

	b.Cleanup(func() {
		if err := s2.Stop(); err != nil {
			b.Error(err)
		}
	})

	// Allow time for goroutines to boot up
	time.Sleep(1 * time.Second)

	b.ResetTimer()

	numSuccess, numFailure := 0, 0

	// Send random message from foo channel to another
	for i := 0; i < b.N; i++ {
		chID := byte(i % 4)
		successChan := s1.Broadcast(Envelope{ChannelID: chID})
		for s := range successChan {
			if s {
				numSuccess++
			} else {
				numFailure++
			}
		}
	}

	b.Logf("success: %v, failure: %v", numSuccess, numFailure)
}

func TestSwitchRemovalErr(t *testing.T) {
	sw1, sw2 := MakeSwitchPair(func(i int, sw *Switch) *Switch {
		return initSwitchFunc(i, sw)
	})
	assert.Equal(t, len(sw1.Peers().List()), 1)
	p := sw1.Peers().List()[0]

	sw2.StopPeerForError(p, fmt.Errorf("peer should error"), "test")

	assert.Equal(t, sw2.peers.Add(p).Error(), ErrPeerRemoval{}.Error())
}

func TestReactorSpecificBroadcast(t *testing.T) {
	t.Parallel()
	const (
		totalPeers       = 50
		reactorPeerLimit = 10
		reactorName      = "limited"
	)
	switches := MakeConnectedSwitches(cfg, totalPeers, func(i int, sw *Switch) *Switch {
		tr := NewTestReactor("reactorName", []*conn.ChannelDescriptor{
			{ID: byte(0x04), Priority: 10, MessageType: &p2pproto.Message{}},
		}, false)
		tr.peerLimit = reactorPeerLimit
		tr.logMessages = true
		sw = initSwitchFunc(i, sw)
		for _, r := range sw.Reactors() {
			r.(*TestReactor).logMessages = true
		}
		sw.AddReactor(reactorName, tr)
		return sw
	}, Connect2Switches)

	// make sure all switches are connected
	for _, sw := range switches {
		assert.Equal(t, totalPeers-1, sw.Peers().Size())
		assert.Equal(t, reactorPeerLimit, sw.Reactor(reactorName).(*TestReactor).peerCnt)
	}

	// make some noise - broadcast from the first switch on reactors "foo", "bar" and "limited"
	channelIDs := []byte{0x01, 0x03, 0x04}
	for _, channelID := range channelIDs {
		ok := <-switches[0].Broadcast(Envelope{ChannelID: channelID, Message: &p2pproto.PexRequest{}})
		assert.True(t, ok)
	}
	time.Sleep(1 * time.Second)

	// check other reactors to ensure proper communication
	fooCnt := 0
	barCnt := 0
	limitedCnt := 0
	for _, sw := range switches[1:] {
		if len(sw.Reactor("foo").(*TestReactor).getMsgs(byte(0x01))) > 0 {
			fooCnt++
		}
		if len(sw.Reactor("bar").(*TestReactor).getMsgs(byte(0x03))) > 0 {
			barCnt++
		}
		if len(sw.Reactor(reactorName).(*TestReactor).getMsgs(byte(0x04))) > 0 {
			limitedCnt++
		}
	}

	assert.Equal(t, totalPeers-1, fooCnt)
	assert.Equal(t, totalPeers-1, barCnt)
	assert.Equal(t, reactorPeerLimit, limitedCnt)
}

func TestReactorSpecificPeerRemoval(t *testing.T) {
	// Create two switches with the standard setup (foo and bar reactors)
	sw1, sw2 := MakeSwitchPair(initSwitchFunc)

	t.Cleanup(func() {
		if err := sw1.Stop(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := sw2.Stop(); err != nil {
			t.Error(err)
		}
	})

	// Wait for connections to establish
	time.Sleep(100 * time.Millisecond)

	// Verify initial setup
	require.Equal(t, 1, sw1.Peers().Size(), "Switch 1 should have 1 peer initially")
	require.Equal(t, 1, sw2.Peers().Size(), "Switch 2 should have 1 peer initially")

	peers := sw1.Peers().List()
	require.Len(t, peers, 1, "Should have exactly one peer")
	peer := peers[0]

	// Verify peer is connected to both reactors initially
	// require.Equal(t, 2, initialConnections, "Peer should be connected to both reactors initially")

	// Test basic communication works before removal
	testMsg := &p2pproto.PexAddrs{
		Addrs: []p2pproto.NetAddress{{ID: "test"}},
	}

	ok1 := <-sw1.Broadcast(Envelope{ChannelID: byte(0x00), Message: testMsg}) // foo reactor
	ok2 := <-sw1.Broadcast(Envelope{ChannelID: byte(0x02), Message: testMsg}) // bar reactor

	require.True(t, ok1, "Initial broadcast on foo reactor should succeed")
	require.True(t, ok2, "Initial broadcast on bar reactor should succeed")

	// Test 1: Call StopPeerGracefully
	fooReactor := sw1.Reactor("foo")
	require.NotNil(t, fooReactor, "Should have foo reactor")

	sw1.StopPeerGracefully(peer, fooReactor.String())
	time.Sleep(100 * time.Millisecond)

	// Check the state after calling StopPeerGracefully first time
	// require.Equal(t, 1, sw1.countActivePeerConnections(peer), "Peer should be connected to only one reactor after removal")
	require.True(t, peer.IsRunning())
	require.NotNil(t, sw1.Peers().Get(peer.ID()), "Peer should still be in the peer set")

	// Test 2: Remove from the second reactor
	barReactor := sw1.Reactor("bar")
	require.NotNil(t, barReactor, "Should have bar reactor")

	sw1.StopPeerGracefully(peer, barReactor.String())
	time.Sleep(100 * time.Millisecond)

	// Check the state after calling StopPeerGracefully second time
	// Peer should be removed from reactor and stopped.
	// require.Equal(t, 0, sw1.countActivePeerConnections(peer), "Peer should be connected to no reactors after second removal")
	require.Nil(t, sw1.Peers().Get(peer.ID()), "Peer should be removed from the peer set")
	require.False(t, peer.IsRunning())
}

// disconnectTracer counts the traced peer disconnects.
type disconnectTracer struct{ disconnects int }

func (*disconnectTracer) IsCollecting(string) bool { return true }
func (*disconnectTracer) Stop()                    {}
func (tr *disconnectTracer) Write(e trace.Entry) {
	if update, ok := e.(schema.PeerUpdate); ok && update.Action == string(schema.PeerDisconnect) {
		tr.disconnects++
	}
}

// removalReactor counts the calls of RemovePeer.
type removalReactor struct {
	BaseReactor
	removed int
}

func (r *removalReactor) RemovePeer(Peer, interface{}) { r.removed++ }

// startedMockPeer returns a running mock peer with the given ID.
func startedMockPeer(t *testing.T, id ID) *mockPeer {
	p := &mockPeer{ip: net.IP{127, 0, 0, 1}, id: id}
	p.BaseService = *service.NewBaseService(nil, "mockPeer", p)
	require.NoError(t, p.Start())
	return p
}

// TestSwitchStopOtherConnection checks that stopping a second connection to a
// peer keeps the first one in the peer set and in the reactors, and does not
// trace a disconnect.
func TestSwitchStopOtherConnection(t *testing.T) {
	reactor, tracer := &removalReactor{}, &disconnectTracer{}
	reactor.BaseReactor = *NewBaseReactor("removalReactor", reactor)
	sw := MakeSwitch(cfg, 1, func(_ int, sw *Switch) *Switch {
		sw.AddReactor("removal", reactor)
		return sw
	}, WithTracer(tracer))
	t.Cleanup(func() { _ = sw.transport.(*MultiplexTransport).Close() })
	id := newMockPeer(nil).ID()
	added, other := startedMockPeer(t, id), startedMockPeer(t, id)
	require.NoError(t, sw.peers.Add(added))

	sw.stopAndRemovePeer(other, "test")
	require.False(t, other.IsRunning())
	require.True(t, added.IsRunning())
	require.Equal(t, Peer(added), sw.Peers().Get(id))
	require.Zero(t, reactor.removed)
	require.Zero(t, tracer.disconnects)

	sw.stopAndRemovePeer(added, "test")
	require.False(t, sw.Peers().Has(id))
	require.Equal(t, 1, reactor.removed)
	require.Equal(t, 1, tracer.disconnects)
}

// TestSwitchStopOtherConnectionGracefully checks that a graceful stop of a
// second connection to a peer stops only that connection and keeps the state
// of the first one in the reactors.
func TestSwitchStopOtherConnectionGracefully(t *testing.T) {
	reactor := &removalReactor{}
	reactor.BaseReactor = *NewBaseReactor("removalReactor", reactor)
	sw := MakeSwitch(cfg, 1, func(_ int, sw *Switch) *Switch {
		sw.AddReactor("removal", reactor)
		return sw
	})
	t.Cleanup(func() { _ = sw.transport.(*MultiplexTransport).Close() })
	id := newMockPeer(nil).ID()
	added, other := startedMockPeer(t, id), startedMockPeer(t, id)
	require.NoError(t, sw.peers.Add(added))
	require.NoError(t, sw.peerSetForReactor(reactor).Add(added))

	sw.StopPeerGracefully(other, reactor.String())
	require.Zero(t, reactor.removed)
	require.False(t, other.IsRunning())
	require.True(t, added.IsRunning())
	require.Equal(t, Peer(added), sw.Peers().Get(id))
	require.True(t, sw.peerSetForReactor(reactor).Has(id))

	sw.StopPeerGracefully(added, reactor.String())
	require.False(t, added.IsRunning())
	require.False(t, sw.Peers().Has(id))
	require.NotZero(t, reactor.removed)
}

// movedPeer is a peer whose IP changed and that has no valid listen address.
type movedPeer struct{ *mockPeer }

func (movedPeer) IsPersistent() bool { return false }
func (movedPeer) HasIPChanged() bool { return true }

// TestSwitchStopPeerWithoutAddress checks that the switch does not reconnect to
// a peer whose address is unknown.
func TestSwitchStopPeerWithoutAddress(t *testing.T) {
	sw := MakeSwitch(cfg, 1, func(_ int, sw *Switch) *Switch { return sw })
	t.Cleanup(func() { _ = sw.transport.(*MultiplexTransport).Close() })
	p := movedPeer{startedMockPeer(t, newMockPeer(nil).ID())}
	require.NoError(t, sw.peers.Add(p))

	sw.StopPeerForError(p, errors.New("test"), "test")
	time.Sleep(50 * time.Millisecond) // a reconnect runs in its own goroutine
	require.False(t, sw.Peers().Has(p.ID()))
}
