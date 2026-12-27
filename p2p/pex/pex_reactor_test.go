package pex

import (
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/mock"
	tmp2p "github.com/cometbft/cometbft/proto/tendermint/p2p"
)

var cfg *config.P2PConfig

func init() {
	cfg = config.DefaultP2PConfig()
	cfg.PexReactor = true
	cfg.AllowDuplicateIP = true
}

func TestPEXReactorBasic(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	assert.NotNil(t, r)
	assert.NotEmpty(t, r.GetChannels())
}

func TestPEXReactorAddRemovePeer(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	size := book.Size()
	peer := p2p.CreateRandomPeer(false)

	r.AddPeer(peer)
	assert.Equal(t, size+1, book.Size())

	r.RemovePeer(peer, "peer not available")

	outboundPeer := p2p.CreateRandomPeer(true)

	r.AddPeer(outboundPeer)
	assert.Equal(t, size+1, book.Size(), "outbound peers should not be added to the address book")

	r.RemovePeer(outboundPeer, "peer not available")
}

// --- FAIL: TestPEXReactorRunning (11.10s)
//
//	pex_reactor_test.go:411: expected all switches to be connected to at
//	least one peer (switches: 0 => {outbound: 1, inbound: 0}, 1 =>
//	{outbound: 0, inbound: 1}, 2 => {outbound: 0, inbound: 0}, )
//
// EXPLANATION: peers are getting rejected because in switch#addPeer we check
// if any peer (who we already connected to) has the same IP. Even though local
// peers have different IP addresses, they all have the same underlying remote
// IP: 127.0.0.1.
func TestPEXReactorRunning(t *testing.T) {
	N := 3
	switches := make([]*p2p.Switch, N)

	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	books := make([]AddrBook, N)
	logger := log.TestingLogger()

	// create switches
	for i := 0; i < N; i++ {
		switches[i] = p2p.MakeSwitch(cfg, i, func(i int, sw *p2p.Switch) *p2p.Switch {
			books[i] = NewAddrBook(filepath.Join(dir, fmt.Sprintf("addrbook%d.json", i)), false)
			books[i].SetLogger(logger.With("pex", i))
			sw.SetAddrBook(books[i])

			sw.SetLogger(logger.With("pex", i))

			r := NewReactor(books[i], &ReactorConfig{})
			r.SetLogger(logger.With("pex", i))
			r.SetEnsurePeersPeriod(250 * time.Millisecond)
			sw.AddReactor("pex", r)

			return sw
		})
	}

	addOtherNodeAddrToAddrBook := func(switchIndex, otherSwitchIndex int) {
		addr := switches[otherSwitchIndex].NetAddress()
		err := books[switchIndex].AddAddress(addr, addr)
		require.NoError(t, err)
	}

	addOtherNodeAddrToAddrBook(0, 1)
	addOtherNodeAddrToAddrBook(1, 0)
	addOtherNodeAddrToAddrBook(2, 1)

	for _, sw := range switches {
		err := sw.Start() // start switch and reactors
		require.Nil(t, err)
	}

	assertPeersWithTimeout(t, switches, 10*time.Millisecond, 60*time.Second, N-1)

	// stop them
	for _, s := range switches {
		err := s.Stop()
		require.NoError(t, err)
	}
}

func TestPEXReactorReceive(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	peer := p2p.CreateRandomPeer(false)

	// we have to send a request to receive responses
	r.RequestAddrs(peer)

	size := book.Size()
	msg := &tmp2p.PexAddrs{Addrs: []tmp2p.NetAddress{peer.SocketAddr().ToProto()}}
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: msg})
	assert.Equal(t, size+1, book.Size())

	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
}

// socketAddrPeer is a peer whose socket address differs from the address it advertises.
type socketAddrPeer struct {
	p2p.Peer
	socketAddr *p2p.NetAddress
}

func (p socketAddrPeer) SocketAddr() *p2p.NetAddress { return p.socketAddr }

func TestPEXReactorUsesSocketAddrAsSource(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	advertised := mock.NewPeer(nil)
	socketAddr := p2p.CreateRandomPeer(false).SocketAddr()
	socketAddr.ID = advertised.ID()
	peer := socketAddrPeer{Peer: advertised, socketAddr: socketAddr}

	// inbound peer
	r.AddPeer(peer)
	advertisedAddr, err := p2p.PeerAddress(peer)
	require.NoError(t, err)
	assert.Equal(t, socketAddr, book.(*addrBook).addrLookup[advertisedAddr.ID].Src)

	// addresses the peer sends us
	r.RequestAddrs(peer)
	addr := p2p.CreateRandomPeer(false).SocketAddr()
	require.NoError(t, r.ReceiveAddrs([]*p2p.NetAddress{addr}, peer))
	assert.Equal(t, socketAddr, book.(*addrBook).addrLookup[addr.ID].Src)
}

func TestPEXReactorRequestMessageAbuse(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(r)
	sw.SetAddrBook(book)

	peer := mock.NewPeer(nil)
	peerAddr := peer.SocketAddr()
	p2p.AddPeerToSwitchPeerSet(sw, peer)
	assert.True(t, sw.Peers().Has(peer.ID()))
	err := book.AddAddress(peerAddr, peerAddr)
	require.NoError(t, err)
	require.True(t, book.HasAddress(peerAddr))

	id := string(peer.ID())

	// first time creates the entry
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, r.lastReceivedRequests.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	// next time sets the last time value
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, r.lastReceivedRequests.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	// third time is too many too soon - peer is removed
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.False(t, r.lastReceivedRequests.Has(id))
	assert.False(t, sw.Peers().Has(peer.ID()))
	assert.True(t, book.IsBanned(peerAddr))
}

func TestPEXReactorRequestIntervalValidation(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	// Set a shorter ensurePeersPeriod to avoid long test times
	// Using 3 seconds instead of default 30 seconds
	testEnsurePeersPeriod := 3 * time.Second
	r.SetEnsurePeersPeriod(testEnsurePeersPeriod)

	sw := createSwitchAndAddReactors(r)
	sw.SetAddrBook(book)

	peer := mock.NewPeer(nil)
	peerAddr := peer.SocketAddr()
	p2p.AddPeerToSwitchPeerSet(sw, peer)
	assert.True(t, sw.Peers().Has(peer.ID()))
	err := book.AddAddress(peerAddr, peerAddr)
	require.NoError(t, err)
	require.True(t, book.HasAddress(peerAddr))

	id := string(peer.ID())

	// With ensurePeersPeriod of 3s, minReceiveRequestInterval should be 1s (3s / 3)
	expectedMinInterval := testEnsurePeersPeriod / 3
	assert.Equal(t, expectedMinInterval, r.minReceiveRequestInterval())

	// First request should always be accepted (creates the entry)
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, r.lastReceivedRequests.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	// Second request should also be accepted (sets the lastReceived time)
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, r.lastReceivedRequests.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	// Third request sent too soon (within minInterval) should be rejected
	// Sleep for half the minimum interval to ensure we're too early
	time.Sleep(expectedMinInterval / 2)
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.False(t, r.lastReceivedRequests.Has(id), "Peer should be disconnected for sending request too soon")
	assert.False(t, sw.Peers().Has(peer.ID()), "Peer should be removed from switch")
	assert.True(t, book.IsBanned(peerAddr), "Peer should be banned")
}

func TestPEXReactorRequestIntervalAccepted(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	// Set a shorter ensurePeersPeriod to avoid long test times
	// Using 3 seconds instead of default 30 seconds
	testEnsurePeersPeriod := 3 * time.Second
	r.SetEnsurePeersPeriod(testEnsurePeersPeriod)

	sw := createSwitchAndAddReactors(r)
	sw.SetAddrBook(book)

	peer := mock.NewPeer(nil)
	peerAddr := peer.SocketAddr()
	p2p.AddPeerToSwitchPeerSet(sw, peer)
	assert.True(t, sw.Peers().Has(peer.ID()))
	err := book.AddAddress(peerAddr, peerAddr)
	require.NoError(t, err)
	require.True(t, book.HasAddress(peerAddr))

	id := string(peer.ID())

	// With ensurePeersPeriod of 3s, minReceiveRequestInterval should be 1s (3s / 3)
	expectedMinInterval := testEnsurePeersPeriod / 3
	assert.Equal(t, expectedMinInterval, r.minReceiveRequestInterval())

	// First and second requests for initialization
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, sw.Peers().Has(peer.ID()))

	// Wait for the minimum interval to pass
	time.Sleep(expectedMinInterval + 10*time.Millisecond)

	// Third request sent after appropriate interval should be accepted
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
	assert.True(t, r.lastReceivedRequests.Has(id), "Peer should remain connected after sending request at proper interval")
	assert.True(t, sw.Peers().Has(peer.ID()), "Peer should remain in switch")
	assert.False(t, book.IsBanned(peerAddr), "Peer should not be banned")
}

func TestPEXReactorAddrsMessageAbuse(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(r)
	sw.SetAddrBook(book)

	peer := mock.NewPeer(nil)
	p2p.AddPeerToSwitchPeerSet(sw, peer)
	assert.True(t, sw.Peers().Has(peer.ID()))

	id := string(peer.ID())

	// request addrs from the peer
	r.RequestAddrs(peer)
	assert.True(t, r.requestsSent.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	msg := &tmp2p.PexAddrs{Addrs: []tmp2p.NetAddress{peer.SocketAddr().ToProto()}}

	// receive some addrs. should clear the request
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: msg})
	assert.False(t, r.requestsSent.Has(id))
	assert.True(t, sw.Peers().Has(peer.ID()))

	// receiving more unsolicited addrs causes a disconnect and ban
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: msg})
	assert.False(t, sw.Peers().Has(peer.ID()))
	assert.True(t, book.IsBanned(peer.SocketAddr()))
}

func TestCheckSeeds(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	// 1. test creating peer with no seeds works
	peerSwitch := testCreateDefaultPeer(dir, 0)
	require.Nil(t, peerSwitch.Start())
	peerSwitch.Stop() //nolint:errcheck // ignore for tests

	// 2. create seed
	seed := testCreateSeed(dir, 1, []*p2p.NetAddress{}, []*p2p.NetAddress{})

	// 3. test create peer with online seed works
	peerSwitch = testCreatePeerWithSeed(dir, 2, seed)
	require.Nil(t, peerSwitch.Start())
	peerSwitch.Stop() //nolint:errcheck // ignore for tests

	// 4. test create peer with all seeds having unresolvable DNS fails
	badPeerConfig := &ReactorConfig{
		Seeds: []string{
			"ed3dfd27bfc4af18f67a49862f04cc100696e84d@bad.network.addr:26657",
			"d824b13cb5d40fa1d8a614e089357c7eff31b670@anotherbad.network.addr:26657",
		},
	}
	peerSwitch = testCreatePeerWithConfig(dir, 2, badPeerConfig)
	require.Error(t, peerSwitch.Start())
	peerSwitch.Stop() //nolint:errcheck // ignore for tests

	// 5. test create peer with one good seed address succeeds
	badPeerConfig = &ReactorConfig{
		Seeds: []string{
			"ed3dfd27bfc4af18f67a49862f04cc100696e84d@bad.network.addr:26657",
			"d824b13cb5d40fa1d8a614e089357c7eff31b670@anotherbad.network.addr:26657",
			seed.NetAddress().String(),
		},
	}
	peerSwitch = testCreatePeerWithConfig(dir, 2, badPeerConfig)
	require.Nil(t, peerSwitch.Start())
	peerSwitch.Stop() //nolint:errcheck // ignore for tests
}

func TestPEXReactorUsesSeedsIfNeeded(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	// 1. create seed
	seed := testCreateSeed(dir, 0, []*p2p.NetAddress{}, []*p2p.NetAddress{})
	require.Nil(t, seed.Start())
	defer seed.Stop() //nolint:errcheck // ignore for tests

	// 2. create usual peer with only seed configured.
	peer := testCreatePeerWithSeed(dir, 1, seed)
	require.Nil(t, peer.Start())
	defer peer.Stop() //nolint:errcheck // ignore for tests

	// 3. check that the peer connects to seed immediately
	assertPeersWithTimeout(t, []*p2p.Switch{peer}, 10*time.Millisecond, 3*time.Second, 1)
}

func TestConnectionSpeedForPeerReceivedFromSeed(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	var id int
	var knownAddrs []*p2p.NetAddress

	// 1. Create some peers
	for id = 0; id < 3; id++ {
		peer := testCreateDefaultPeer(dir, id)
		require.NoError(t, peer.Start())
		addr := peer.NetAddress()
		defer peer.Stop() //nolint:errcheck // ignore for tests

		knownAddrs = append(knownAddrs, addr)
		t.Log("Created peer", id, addr)
	}

	// 2. Create seed node which knows about the previous peers
	seed := testCreateSeed(dir, id, knownAddrs, knownAddrs)
	require.NoError(t, seed.Start())
	defer seed.Stop() //nolint:errcheck // ignore for tests
	t.Log("Created seed", id, seed.NetAddress())

	// 3. Create a node with only seed configured.
	id++
	node := testCreatePeerWithSeed(dir, id, seed)
	require.NoError(t, node.Start())
	defer node.Stop() //nolint:errcheck // ignore for tests
	t.Log("Created node", id, node.NetAddress())

	// 4. Check that the node connects to seed immediately
	assertPeersWithTimeout(t, []*p2p.Switch{node}, 10*time.Millisecond, 3*time.Second, 1)

	// 5. Check that the node connects to the peers reported by the seed node
	assertPeersWithTimeout(t, []*p2p.Switch{node}, 10*time.Millisecond, 1*time.Second, 2)

	// 6. Assert that the configured maximum number of inbound/outbound peers
	// are respected, see https://github.com/cometbft/cometbft/issues/486
	outbound, inbound, dialing := node.NumPeers()
	assert.LessOrEqual(t, inbound, cfg.MaxNumInboundPeers)
	assert.LessOrEqual(t, outbound, cfg.MaxNumOutboundPeers)
	assert.LessOrEqual(t, dialing, cfg.MaxNumOutboundPeers+cfg.MaxNumInboundPeers-outbound-inbound)
}

func TestPEXReactorSeedMode(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	pexRConfig := &ReactorConfig{SeedMode: true, SeedDisconnectWaitPeriod: 10 * time.Millisecond}
	pexR, book := createReactor(pexRConfig)
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)
	err = sw.Start()
	require.NoError(t, err)
	defer sw.Stop() //nolint:errcheck // ignore for tests

	assert.Zero(t, sw.Peers().Size())

	peerSwitch := testCreateDefaultPeer(dir, 1)
	require.NoError(t, peerSwitch.Start())
	defer peerSwitch.Stop() //nolint:errcheck // ignore for tests

	// 1. Test crawlPeers dials the peer
	pexR.crawlPeers([]*p2p.NetAddress{peerSwitch.NetAddress()})
	assert.Equal(t, 1, sw.Peers().Size())
	assert.True(t, sw.Peers().Has(peerSwitch.NodeInfo().ID()))

	// 2. attemptDisconnects should not disconnect because of wait period
	pexR.attemptDisconnects()
	assert.Equal(t, 1, sw.Peers().Size())

	// sleep for SeedDisconnectWaitPeriod
	time.Sleep(pexRConfig.SeedDisconnectWaitPeriod + 1*time.Millisecond)

	// 3. attemptDisconnects should disconnect after wait period
	pexR.attemptDisconnects()
	assert.Equal(t, 0, sw.Peers().Size())
}

func TestPEXReactorDoesNotDisconnectFromPersistentPeerInSeedMode(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	pexRConfig := &ReactorConfig{SeedMode: true, SeedDisconnectWaitPeriod: 1 * time.Millisecond}
	pexR, book := createReactor(pexRConfig)
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)
	err = sw.Start()
	require.NoError(t, err)
	defer sw.Stop() //nolint:errcheck // ignore for tests

	assert.Zero(t, sw.Peers().Size())

	peerSwitch := testCreateDefaultPeer(dir, 1)
	require.NoError(t, peerSwitch.Start())
	defer peerSwitch.Stop() //nolint:errcheck // ignore for tests

	err = sw.AddPersistentPeers([]string{peerSwitch.NetAddress().String()})
	require.NoError(t, err)

	// 1. Test crawlPeers dials the peer
	pexR.crawlPeers([]*p2p.NetAddress{peerSwitch.NetAddress()})
	assert.Equal(t, 1, sw.Peers().Size())
	assert.True(t, sw.Peers().Has(peerSwitch.NodeInfo().ID()))

	// sleep for SeedDisconnectWaitPeriod
	time.Sleep(pexRConfig.SeedDisconnectWaitPeriod + 1*time.Millisecond)

	// 2. attemptDisconnects should not disconnect because the peer is persistent
	pexR.attemptDisconnects()
	assert.Equal(t, 1, sw.Peers().Size())
}

func TestPEXReactorDialsPeerUpToMaxAttemptsInSeedMode(t *testing.T) {
	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	pexR, book := createReactor(&ReactorConfig{SeedMode: true})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)
	// No need to start sw since crawlPeers is called manually here.

	peer := mock.NewPeer(nil)
	addr := peer.SocketAddr()

	err = book.AddAddress(addr, addr)
	require.NoError(t, err)

	assert.True(t, book.HasAddress(addr))

	// imitate maxAttemptsToDial reached
	pexR.attemptsToDial.Store(addr.DialString(), _attemptsToDial{maxAttemptsToDial + 1, time.Now()})
	pexR.crawlPeers([]*p2p.NetAddress{addr})

	assert.False(t, book.HasAddress(addr))
}

// connect a peer to a seed, wait a bit, then stop it.
// this should give it time to request addrs and for the seed
// to call FlushStop, and allows us to test calling Stop concurrently
// with FlushStop. Before a fix, this non-deterministically reproduced
// https://github.com/tendermint/tendermint/issues/3231.
func TestPEXReactorSeedModeFlushStop(t *testing.T) {
	N := 2
	switches := make([]*p2p.Switch, N)

	// directory to store address books
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	books := make([]AddrBook, N)
	logger := log.TestingLogger()

	// create switches
	for i := 0; i < N; i++ {
		switches[i] = p2p.MakeSwitch(cfg, i, func(i int, sw *p2p.Switch) *p2p.Switch {
			books[i] = NewAddrBook(filepath.Join(dir, fmt.Sprintf("addrbook%d.json", i)), false)
			books[i].SetLogger(logger.With("pex", i))
			sw.SetAddrBook(books[i])

			sw.SetLogger(logger.With("pex", i))

			config := &ReactorConfig{}
			if i == 0 {
				// first one is a seed node
				config = &ReactorConfig{SeedMode: true}
			}
			r := NewReactor(books[i], config)
			r.SetLogger(logger.With("pex", i))
			r.SetEnsurePeersPeriod(250 * time.Millisecond)
			sw.AddReactor("pex", r)

			return sw
		})
	}

	for _, sw := range switches {
		err := sw.Start() // start switch and reactors
		require.Nil(t, err)
	}

	reactor := switches[0].Reactors()["pex"].(*Reactor)
	peerID := switches[1].NodeInfo().ID()

	err = switches[1].DialPeerWithAddress(switches[0].NetAddress())
	assert.NoError(t, err)

	// sleep up to a second while waiting for the peer to send us a message.
	// this isn't perfect since it's possible the peer sends us a msg and we FlushStop
	// before this loop catches it. but non-deterministically it works pretty well.
	for i := 0; i < 1000; i++ {
		v := reactor.lastReceivedRequests.Get(string(peerID))
		if v != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// by now the FlushStop should have happened. Try stopping the peer.
	// it should be safe to do this.
	peers := switches[0].Peers().List()
	for _, peer := range peers {
		err := peer.Stop()
		require.NoError(t, err)
	}

	// stop the switches
	for _, s := range switches {
		err := s.Stop()
		require.NoError(t, err)
	}
}

func TestPEXReactorDoesNotAddPrivatePeersToAddrBook(t *testing.T) {
	peer := p2p.CreateRandomPeer(false)

	pexR, book := createReactor(&ReactorConfig{})
	book.AddPrivateIDs([]string{string(peer.NodeInfo().ID())})
	defer teardownReactor(book)

	// we have to send a request to receive responses
	pexR.RequestAddrs(peer)

	size := book.Size()
	msg := &tmp2p.PexAddrs{Addrs: []tmp2p.NetAddress{peer.SocketAddr().ToProto()}}
	pexR.Receive(p2p.Envelope{
		ChannelID: PexChannel,
		Src:       peer,
		Message:   msg,
	})
	assert.Equal(t, size, book.Size())

	pexR.AddPeer(peer)
	assert.Equal(t, size, book.Size())
}

func TestPEXReactorDialPeer(t *testing.T) {
	pexR, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)

	peer := mock.NewPeer(nil)
	addr := peer.SocketAddr()

	assert.Equal(t, 0, pexR.AttemptsToDial(addr))

	// 1st unsuccessful attempt
	err := pexR.dialPeer(addr)
	require.Error(t, err)

	assert.Equal(t, 1, pexR.AttemptsToDial(addr))

	// 2nd unsuccessful attempt
	err = pexR.dialPeer(addr)
	require.Error(t, err)

	// must be skipped because it is too early
	assert.Equal(t, 1, pexR.AttemptsToDial(addr))

	if !testing.Short() {
		time.Sleep(30 * time.Second)

		// 3rd attempt
		err = pexR.dialPeer(addr)
		require.Error(t, err)

		assert.Equal(t, 2, pexR.AttemptsToDial(addr))
	}
}

func TestPEXReactorDialDisconnectedPeerInterval(t *testing.T) {
	// Let this test run in parallel with other tests
	// since we have to wait for 30s
	t.Parallel()

	// Create a reactor and address book
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	pexR, book := createReactor(&ReactorConfig{SeedMode: true})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)
	// No need to start sw since crawlPeers is called manually here
	// since this is a seed node

	// Use a documentation/test IP (192.0.2.1) that should consistently timeout
	// rather than produce connection refused errors
	peer := mock.NewPeer(net.ParseIP("192.0.2.1"))
	addr := peer.SocketAddr()

	err = book.AddAddress(addr, addr)
	require.NoError(t, err)

	assert.True(t, book.HasAddress(addr))

	// First dial attempt should fail since it's a mock peer
	err = pexR.dialPeer(addr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timeout")
	assert.Equal(t, 1, pexR.AttemptsToDial(addr))

	// Try again immediately - should be skipped due to 30s wait
	err = pexR.dialPeer(addr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too early to dial")
	assert.Equal(t, 1, pexR.AttemptsToDial(addr))

	// Wait for 30s
	time.Sleep(30 * time.Second)

	// Try again after backoff
	err = pexR.dialPeer(addr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timeout")
	assert.Equal(t, 2, pexR.AttemptsToDial(addr))
}

func assertPeersWithTimeout(
	t *testing.T,
	switches []*p2p.Switch,
	checkPeriod, timeout time.Duration,
	nPeers int,
) {
	var (
		ticker    = time.NewTicker(checkPeriod)
		timeoutCh = time.After(timeout)
	)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// check peers are connected
			allGood := true
			for _, s := range switches {
				outbound, inbound, _ := s.NumPeers()
				if outbound+inbound < nPeers {
					allGood = false
					break
				}
			}
			if allGood {
				return
			}
		case <-timeoutCh:
			numPeersStr := ""
			for i, s := range switches {
				outbound, inbound, _ := s.NumPeers()
				numPeersStr += fmt.Sprintf("%d => {outbound: %d, inbound: %d}, ", i, outbound, inbound)
			}
			t.Errorf(
				"expected all switches to be connected to at least %d peer(s) (switches: %s)",
				nPeers, numPeersStr,
			)
			return
		}
	}
}

// Creates a peer with the provided config
func testCreatePeerWithConfig(dir string, id int, config *ReactorConfig) *p2p.Switch {
	peer := p2p.MakeSwitch(
		cfg,
		id,
		func(i int, sw *p2p.Switch) *p2p.Switch {
			book := NewAddrBook(filepath.Join(dir, fmt.Sprintf("addrbook%d.json", id)), false)
			book.SetLogger(log.TestingLogger().With("book", id))
			sw.SetAddrBook(book)

			r := NewReactor(
				book,
				config,
			)
			r.SetLogger(log.TestingLogger().With("pex", id))
			sw.AddReactor("pex", r)
			return sw
		},
	)
	return peer
}

// Creates a peer with the default config
func testCreateDefaultPeer(dir string, id int) *p2p.Switch {
	return testCreatePeerWithConfig(dir, id, &ReactorConfig{})
}

// Creates a seed which knows about the provided addresses / source address pairs.
// Starting and stopping the seed is left to the caller
func testCreateSeed(dir string, id int, knownAddrs, srcAddrs []*p2p.NetAddress) *p2p.Switch {
	seed := p2p.MakeSwitch(
		cfg,
		id,
		func(i int, sw *p2p.Switch) *p2p.Switch {
			book := NewAddrBook(filepath.Join(dir, "addrbookSeed.json"), false)
			book.SetLogger(log.TestingLogger())
			for j := 0; j < len(knownAddrs); j++ {
				book.AddAddress(knownAddrs[j], srcAddrs[j]) //nolint:errcheck // ignore for tests
				book.MarkGood(knownAddrs[j].ID)
			}
			sw.SetAddrBook(book)

			sw.SetLogger(log.TestingLogger())

			r := NewReactor(book, &ReactorConfig{})
			r.SetLogger(log.TestingLogger())
			sw.AddReactor("pex", r)
			return sw
		},
	)
	return seed
}

// Creates a peer which knows about the provided seed.
// Starting and stopping the peer is left to the caller
func testCreatePeerWithSeed(dir string, id int, seed *p2p.Switch) *p2p.Switch {
	conf := &ReactorConfig{
		Seeds: []string{seed.NetAddress().String()},
	}
	return testCreatePeerWithConfig(dir, id, conf)
}

func createReactor(conf *ReactorConfig) (r *Reactor, book AddrBook) {
	// directory to store address book
	dir, err := os.MkdirTemp("", "pex_reactor")
	if err != nil {
		panic(err)
	}
	book = NewAddrBook(filepath.Join(dir, "addrbook.json"), true)
	book.SetLogger(log.TestingLogger())

	r = NewReactor(book, conf)
	r.SetLogger(log.TestingLogger())
	return
}

func teardownReactor(book AddrBook) {
	// FIXME Shouldn't rely on .(*addrBook) assertion
	err := os.RemoveAll(filepath.Dir(book.(*addrBook).FilePath()))
	if err != nil {
		panic(err)
	}
}

func createSwitchAndAddReactors(reactors ...p2p.Reactor) *p2p.Switch {
	sw := p2p.MakeSwitch(cfg, 0, func(i int, sw *p2p.Switch) *p2p.Switch { return sw })
	sw.SetLogger(log.TestingLogger())
	for _, r := range reactors {
		sw.AddReactor(r.String(), r)
		r.SetSwitch(sw)
	}
	return sw
}

func TestPexVectors(t *testing.T) {
	addr := tmp2p.NetAddress{
		ID:   "1",
		IP:   "127.0.0.1",
		Port: 9090,
	}

	testCases := []struct {
		testName string
		msg      proto.Message
		expBytes string
	}{
		{"PexRequest", &tmp2p.PexRequest{}, "0a00"},
		{"PexAddrs", &tmp2p.PexAddrs{Addrs: []tmp2p.NetAddress{addr}}, "12130a110a013112093132372e302e302e31188247"},
	}

	for _, tc := range testCases {
		tc := tc

		w := tc.msg.(p2p.Wrapper).Wrap()
		bz, err := proto.Marshal(w)
		require.NoError(t, err)

		require.Equal(t, tc.expBytes, hex.EncodeToString(bz), tc.testName)
	}
}

func TestPEXReactorFallsBackToSeedsWhenAddressBookIsEmpty(t *testing.T) {
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	// Create a seed node
	seed := testCreateSeed(dir, 0, []*p2p.NetAddress{}, []*p2p.NetAddress{})
	require.NoError(t, seed.Start())
	defer seed.Stop() //nolint:errcheck // ignore for tests

	// Create a reactor with the seed configured in its config
	// Doing this manually so we can have access to the address book
	pexR, book := createReactor(&ReactorConfig{
		Seeds: []string{seed.NetAddress().String()},
	})
	defer teardownReactor(book)

	// Create and start the switch
	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)
	err = sw.Start()
	require.NoError(t, err)
	defer sw.Stop() //nolint:errcheck // ignore for tests

	// Address book should be empty
	assert.Equal(t, 0, len(book.GetSelection()))

	// Wait for the reactor to attempt to dial the seed
	time.Sleep(100 * time.Millisecond)

	// Verify that we connected to the seed
	outbound, inbound, _ := sw.NumPeers()
	assert.Equal(t, 1, outbound+inbound, "Should have connected to the seed")
	assert.True(t, sw.Peers().Has(seed.NodeInfo().ID()), "Should have connected to the seed")
}

func TestPEXReactorWhenAddressBookIsSmallerThanMaxDials(t *testing.T) {
	dir, err := os.MkdirTemp("", "pex_reactor")
	require.Nil(t, err)
	defer os.RemoveAll(dir)

	// A non-strict book accepts local addresses, so the test does not dial random
	// internet hosts that may hold the connection open past the dial timeout.
	book := NewAddrBook(filepath.Join(dir, "addrbook.json"), false)
	book.SetLogger(log.TestingLogger())
	pexR := NewReactor(book, &ReactorConfig{})
	pexR.SetLogger(log.TestingLogger())

	sw := createSwitchAndAddReactors(pexR)
	sw.SetAddrBook(book)

	peers := closedLocalAddrs(t, 3)
	for _, peerAddr := range peers {
		err = book.AddAddress(peerAddr, peerAddr)
		require.NoError(t, err)
	}

	pexR.SetEnsurePeersPeriod(1 * time.Millisecond)

	pexR.ensurePeers(true)

	// check that we dialed all the peers; dials run in goroutines
	require.Eventually(t, func() bool {
		for _, peer := range peers {
			if pexR.AttemptsToDial(peer) != 1 {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
}

// closedLocalAddrs returns n distinct closed local ports, which refuse dials at once.
// All listeners stay open until every port is chosen, so the OS cannot reuse a port.
func closedLocalAddrs(t *testing.T, n int) []*p2p.NetAddress {
	t.Helper()
	listeners := make([]net.Listener, n)
	addrs := make([]*p2p.NetAddress, n)
	for i := range addrs {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listeners[i] = ln
		tcpAddr := ln.Addr().(*net.TCPAddr)
		addrs[i] = p2p.NewNetAddressIPPort(tcpAddr.IP, uint16(tcpAddr.Port))
		addrs[i].ID = p2p.PubKeyToID(ed25519.GenPrivKey().PubKey())
	}
	for _, ln := range listeners {
		require.NoError(t, ln.Close())
	}
	return addrs
}

// createTestAddresses creates a slice of NetAddress for testing
func createTestAddresses(count int) []*p2p.NetAddress {
	addrs := make([]*p2p.NetAddress, count)
	for i := 0; i < count; i++ {
		addrs[i] = &p2p.NetAddress{
			ID:   p2p.ID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
			IP:   net.ParseIP("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"),
			Port: uint16(8000 + i),
		}
	}
	return addrs
}

func TestCapAddresses(t *testing.T) {
	t.Run("message fits within limit", func(t *testing.T) {
		addrs := createTestAddresses(maxGetSelection)

		result := capAddresses(addrs)

		assert.Equal(t, len(addrs), len(result.Addrs))
		assert.True(t, result.Size() <= maxMsgSize)

		originalProto := p2p.NetAddressesToProto(addrs)
		for i, addr := range result.Addrs {
			assert.Equal(t, originalProto[i], addr)
		}
	})

	t.Run("empty address list", func(t *testing.T) {
		var addrs []*p2p.NetAddress

		result := capAddresses(addrs)

		assert.Equal(t, 0, len(result.Addrs))
		assert.True(t, result.Size() <= maxMsgSize)
	})

	t.Run("message exceeds limit and gets filtered", func(t *testing.T) {
		addrs := createTestAddresses(maxGetSelection + 2000)

		initialMsg := tmp2p.PexAddrs{Addrs: p2p.NetAddressesToProto(addrs)}
		require.True(t, initialMsg.Size() > maxMsgSize, "Test setup: initial message should exceed maxMsgSize")

		result := capAddresses(addrs)

		assert.True(t, result.Size() <= maxMsgSize, "Filtered message should fit within maxMsgSize")
		assert.Less(t, len(result.Addrs), len(addrs), "Should have fewer addresses after filtering")
		assert.Greater(t, len(result.Addrs), 0, "Should have at least one address")
	})

	t.Run("nil input", func(t *testing.T) {
		result := capAddresses(nil)

		assert.NotNil(t, result)
		assert.Equal(t, 0, len(result.Addrs))
		assert.True(t, result.Size() <= maxMsgSize)
	})
}

// TestIsDuplicatePeerIDRejection pins the classification used in dialPeer to
// decide whether a rejected dial should be treated as success-equivalent (a
// peer with the same ID is already connected, e.g. via an inbound race) or
// as a normal failure that should bump the attempt counter and trigger the
// 30s backoff.
//
// The narrow case (id match) is what makes the de-flake fix safe: an attacker
// who shares an IP with an honest address — but presents a different peer ID
// (or no ID at all, as in duplicate-IP rejections) — cannot suppress backoff
// for the honest address.
func TestIsDuplicatePeerIDRejection(t *testing.T) {
	const wantedID p2p.ID = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	const otherID p2p.ID = "cafebabecafebabecafebabecafebabecafebabe"

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "ErrRejected duplicate-by-ID, matching ID -> success-equivalent",
			err:  p2p.NewErrRejectedDuplicateID(wantedID),
			want: true,
		},
		{
			name: "ErrRejected duplicate-by-ID, mismatched ID -> normal failure",
			err:  p2p.NewErrRejectedDuplicateID(otherID),
			want: false,
		},
		{
			name: "ErrRejected duplicate-by-IP (no peer ID) -> normal failure",
			err:  p2p.NewErrRejectedDuplicateIP(),
			want: false,
		},
		{
			name: "ErrSwitchDuplicatePeerID, matching ID -> success-equivalent",
			err:  p2p.ErrSwitchDuplicatePeerID{ID: wantedID},
			want: true,
		},
		{
			name: "ErrSwitchDuplicatePeerID, mismatched ID -> normal failure",
			err:  p2p.ErrSwitchDuplicatePeerID{ID: otherID},
			want: false,
		},
		{
			name: "unrelated error -> normal failure",
			err:  fmt.Errorf("dial tcp: i/o timeout"),
			want: false,
		},
		{
			name: "nil error -> normal failure",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isDuplicatePeerIDRejection(tc.err, wantedID)
			assert.Equal(t, tc.want, got)
		})
	}
}

// hostNamePeer is a mock peer that advertises a host name as its ListenAddr.
type hostNamePeer struct {
	*mock.Peer
	listenAddr string
}

func (p hostNamePeer) NodeInfo() p2p.NodeInfo {
	return p2p.DefaultNodeInfo{
		DefaultNodeID: p.ID(),
		ListenAddr:    p.listenAddr,
	}
}

// TestPEXReactorAddInboundHostNamePeer checks that an inbound peer that
// advertises a host name is added to the address book without resolving the
// host name: the IP of the connection is used with the advertised port.
func TestPEXReactorAddInboundHostNamePeer(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	// The .invalid TLD never resolves (RFC 6761), so a lookup would fail.
	peer := hostNamePeer{Peer: mock.NewPeer(nil), listenAddr: "peer.invalid:30000"}
	want := p2p.NewNetAddressIPPort(peer.SocketAddr().IP, 30000)
	want.ID = peer.ID()

	size := book.Size()
	r.AddPeer(peer)
	assert.Equal(t, size+1, book.Size())
	assert.True(t, book.HasAddress(want))
}

// TestPEXReactorReceiveAddrsFromHostNamePeer checks that a PEX response from
// a peer that advertises a host name is accepted without resolving it.
func TestPEXReactorReceiveAddrsFromHostNamePeer(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	sw := createSwitchAndAddReactors(r)
	sw.SetAddrBook(book)

	// The .invalid TLD never resolves (RFC 6761), so a lookup would fail.
	peer := hostNamePeer{Peer: mock.NewPeer(nil), listenAddr: "peer.invalid:26656"}
	p2p.AddPeerToSwitchPeerSet(sw, peer)

	r.RequestAddrs(peer)
	require.True(t, r.requestsSent.Has(string(peer.ID())))

	_, addr := p2p.CreateRoutableAddr()
	size := book.Size()
	msg := &tmp2p.PexAddrs{Addrs: []tmp2p.NetAddress{addr.ToProto()}}
	r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: msg})

	assert.Equal(t, size+1, book.Size())
	assert.True(t, book.HasAddress(addr))
	assert.False(t, r.requestsSent.Has(string(peer.ID())))
	assert.True(t, sw.Peers().Has(peer.ID()), "peer must not be disconnected")
}

// fullQueuePeer is a mock peer whose send queue is full: Send waits until
// the test releases it, and TrySend returns false at once.
type fullQueuePeer struct {
	*mock.Peer
	release  chan struct{}
	trySends chan struct{}
}

func newFullQueuePeer() *fullQueuePeer {
	return &fullQueuePeer{
		Peer:     mock.NewPeer(nil),
		release:  make(chan struct{}),
		trySends: make(chan struct{}, 10),
	}
}

func (p *fullQueuePeer) Send(p2p.Envelope) bool {
	<-p.release
	return false
}

func (p *fullQueuePeer) TrySend(p2p.Envelope) bool {
	p.trySends <- struct{}{}
	return false
}

func TestReceiveDoesNotBlockOnSlowPeer(t *testing.T) {
	testCases := []struct {
		name     string
		seedMode bool
	}{
		{name: "default", seedMode: false},
		{name: "seed mode", seedMode: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r, book := createReactor(&ReactorConfig{SeedMode: tc.seedMode})
			defer teardownReactor(book)
			sw := createSwitchAndAddReactors(r)
			sw.SetAddrBook(book)

			peer := newFullQueuePeer()
			defer close(peer.release)
			p2p.AddPeerToSwitchPeerSet(sw, peer)

			done := make(chan struct{})
			go func() {
				defer close(done)
				r.Receive(p2p.Envelope{ChannelID: PexChannel, Src: peer, Message: &tmp2p.PexRequest{}})
			}()

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Receive did not return while the peer's send queue was full")
			}
			require.Len(t, peer.trySends, 1, "the reply should use TrySend")
		})
	}
}

// TestPEXReactorRelayedOwnAddressKeepsEntry checks that an entry for the
// sender's own ID in a PEX response does not change the address stored for it.
func TestPEXReactorRelayedOwnAddressKeepsEntry(t *testing.T) {
	for _, state := range []string{"new", "old", "banned"} {
		t.Run(state, func(t *testing.T) {
			r, book := createReactor(&ReactorConfig{})
			defer teardownReactor(book)

			peer := p2p.CreateRandomPeer(false)
			_, stored := p2p.CreateRoutableAddr()
			_, relayed := p2p.CreateRoutableAddr()
			stored.ID, relayed.ID = peer.ID(), peer.ID()
			require.False(t, stored.Equals(relayed))
			require.NoError(t, book.AddAddress(stored, peer.SocketAddr()))
			switch state {
			case "old":
				book.MarkGood(peer.ID())
			case "banned":
				book.MarkBad(stored, 0)
			}

			r.RequestAddrs(peer)
			require.NoError(t, r.ReceiveAddrs([]*p2p.NetAddress{relayed}, peer))
			book.ReinstateBadPeers()
			require.Equal(t, []*p2p.NetAddress{stored}, book.GetSelection())
		})
	}
}

// TestPEXReactorInboundPeerCorrectsEntry checks that the address an inbound
// peer reports in the handshake replaces an unverified address stored for it.
func TestPEXReactorInboundPeerCorrectsEntry(t *testing.T) {
	r, book := createReactor(&ReactorConfig{})
	defer teardownReactor(book)

	peer := p2p.CreateRandomPeer(false)
	own, err := p2p.PeerAddress(peer)
	require.NoError(t, err)
	_, stored := p2p.CreateRoutableAddr()
	stored.ID = peer.ID()
	require.False(t, stored.Equals(own))
	_, other := p2p.CreateRoutableAddr()
	require.NoError(t, book.AddAddress(stored, other))

	r.AddPeer(peer)
	require.Equal(t, []*p2p.NetAddress{own}, book.GetSelection())
}
