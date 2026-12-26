package conn

import (
	"bytes"
	"encoding/hex"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/internal/leakcheck"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/libs/protoio"
	"github.com/cometbft/cometbft/libs/timer"
	tmp2p "github.com/cometbft/cometbft/proto/tendermint/p2p"
	"github.com/cometbft/cometbft/proto/tendermint/types"
)

const maxPingPongPacketSize = 1024 // bytes

func createTestMConnection(conn net.Conn) *MConnection {
	onReceive := func(chID byte, msgBytes []byte) {
	}
	onError := func(r interface{}) {
	}
	c := createMConnectionWithCallbacks(conn, onReceive, onError)
	c.SetLogger(log.TestingLogger())
	return c
}

func createMConnectionWithCallbacks(
	conn net.Conn,
	onReceive func(chID byte, msgBytes []byte),
	onError func(r interface{}),
) *MConnection {
	cfg := DefaultMConnConfig()
	cfg.PingInterval = 90 * time.Millisecond
	cfg.PongTimeout = 45 * time.Millisecond
	chDescs := []*ChannelDescriptor{{ID: 0x01, Priority: 1, SendQueueCapacity: 1}}
	c := NewMConnectionWithConfig(conn, chDescs, onReceive, onError, cfg)
	c.SetLogger(log.TestingLogger())
	return c
}

func TestMConnectionSendFlushStop(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	clientConn := createTestMConnection(client)
	err := clientConn.Start()
	require.Nil(t, err)
	defer clientConn.Stop() //nolint:errcheck // ignore for tests

	msg := []byte("abc")
	assert.True(t, clientConn.Send(0x01, msg))

	msgLength := 14

	// start the reader in a new routine, so we can flush
	errCh := make(chan error)
	go func() {
		msgB := make([]byte, msgLength)
		_, err := server.Read(msgB)
		if err != nil {
			t.Error(err)
			return
		}
		errCh <- err
	}()

	// stop the conn - it should flush all conns
	clientConn.FlushStop()

	timer := time.NewTimer(3 * time.Second)
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-timer.C:
		t.Error("timed out waiting for msgs to be read")
	}
}

func TestMConnectionSend(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	mconn := createTestMConnection(client)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	msg := []byte("Ant-Man")
	assert.True(t, mconn.Send(0x01, msg))
	// Note: subsequent Send/TrySend calls could pass because we are reading from
	// the send queue in a separate goroutine.
	_, err = server.Read(make([]byte, len(msg)))
	if err != nil {
		t.Error(err)
	}
	assert.True(t, mconn.CanSend(0x01))

	msg = []byte("Spider-Man")
	assert.True(t, mconn.TrySend(0x01, msg))
	_, err = server.Read(make([]byte, len(msg)))
	if err != nil {
		t.Error(err)
	}

	assert.False(t, mconn.CanSend(0x05), "CanSend should return false because channel is unknown")
	assert.False(t, mconn.Send(0x05, []byte("Absorbing Man")), "Send should return false because channel is unknown")
}

func TestMConnectionReceive(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn1 := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn1.Start()
	require.Nil(t, err)
	defer mconn1.Stop() //nolint:errcheck // ignore for tests

	mconn2 := createTestMConnection(server)
	err = mconn2.Start()
	require.Nil(t, err)
	defer mconn2.Stop() //nolint:errcheck // ignore for tests

	msg := []byte("Cyclops")
	assert.True(t, mconn2.Send(0x01, msg))

	select {
	case receivedBytes := <-receivedCh:
		assert.Equal(t, msg, receivedBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected %s, got %+v", msg, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Did not receive %s message in 500ms", msg)
	}
}

func TestMConnectionStatus(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	mconn := createTestMConnection(client)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	status := mconn.Status()
	assert.NotNil(t, status)
	assert.Zero(t, status.Channels[0].SendQueueSize)
}

func TestMConnectionPongTimeoutResultsInError(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	serverGotPing := make(chan struct{})
	go func() {
		// read ping
		var pkt tmp2p.Packet
		_, err := protoio.NewDelimitedReader(server, maxPingPongPacketSize).ReadMsg(&pkt)
		require.NoError(t, err)
		serverGotPing <- struct{}{}
	}()
	<-serverGotPing

	pongTimerExpired := mconn.config.PongTimeout + 200*time.Millisecond
	select {
	case msgBytes := <-receivedCh:
		t.Fatalf("Expected error, but got %v", msgBytes)
	case err := <-errorsCh:
		assert.NotNil(t, err)
	case <-time.After(pongTimerExpired):
		t.Fatalf("Expected to receive error after %v", pongTimerExpired)
	}
}

func TestMConnectionMultiplePongsInTheBeginning(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	// sending 3 pongs in a row (abuse)
	protoWriter := protoio.NewDelimitedWriter(server)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	serverGotPing := make(chan struct{})
	go func() {
		// read ping (one byte)
		var packet tmp2p.Packet
		_, err := protoio.NewDelimitedReader(server, maxPingPongPacketSize).ReadMsg(&packet)
		require.NoError(t, err)
		serverGotPing <- struct{}{}

		// respond with pong
		_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
		require.NoError(t, err)
	}()
	<-serverGotPing

	pongTimerExpired := mconn.config.PongTimeout + 20*time.Millisecond
	select {
	case msgBytes := <-receivedCh:
		t.Fatalf("Expected no data, but got %v", msgBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected no error, but got %v", err)
	case <-time.After(pongTimerExpired):
		assert.True(t, mconn.IsRunning())
	}
}

func TestMConnectionMultiplePings(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	// sending 3 pings in a row (abuse)
	// see https://github.com/tendermint/tendermint/issues/1190
	protoReader := protoio.NewDelimitedReader(server, maxPingPongPacketSize)
	protoWriter := protoio.NewDelimitedWriter(server)
	var pkt tmp2p.Packet

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	assert.True(t, mconn.IsRunning())
}

func TestMConnectionPingPongs(t *testing.T) {
	// check that we are not leaking any go-routines
	defer leakcheck.CheckFn(t, 10*time.Second)()

	server, client := net.Pipe()

	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	serverGotPing := make(chan struct{})
	go func() {
		protoReader := protoio.NewDelimitedReader(server, maxPingPongPacketSize)
		protoWriter := protoio.NewDelimitedWriter(server)
		var pkt tmp2p.PacketPing

		// read ping
		_, err = protoReader.ReadMsg(&pkt)
		require.NoError(t, err)
		serverGotPing <- struct{}{}

		// respond with pong
		_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
		require.NoError(t, err)

		time.Sleep(mconn.config.PingInterval)

		// read ping
		_, err = protoReader.ReadMsg(&pkt)
		require.NoError(t, err)
		serverGotPing <- struct{}{}

		// respond with pong
		_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
		require.NoError(t, err)
	}()
	<-serverGotPing
	<-serverGotPing

	pongTimerExpired := (mconn.config.PongTimeout + 20*time.Millisecond) * 2
	select {
	case msgBytes := <-receivedCh:
		t.Fatalf("Expected no data, but got %v", msgBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected no error, but got %v", err)
	case <-time.After(2 * pongTimerExpired):
		assert.True(t, mconn.IsRunning())
	}
}

func TestMConnectionStopsAndReturnsError(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(chID byte, msgBytes []byte) {
		receivedCh <- msgBytes
	}
	onError := func(r interface{}) {
		errorsCh <- r
	}
	mconn := createMConnectionWithCallbacks(client, onReceive, onError)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	if err := client.Close(); err != nil {
		t.Error(err)
	}

	select {
	case receivedBytes := <-receivedCh:
		t.Fatalf("Expected error, got %v", receivedBytes)
	case err := <-errorsCh:
		assert.NotNil(t, err)
		assert.False(t, mconn.IsRunning())
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Did not receive error in 500ms")
	}
}

func newClientAndServerConnsForReadErrors(t *testing.T, chOnErr chan struct{}) (*MConnection, *MConnection) {
	server, client := NetPipe()

	onReceive := func(chID byte, msgBytes []byte) {}
	onError := func(r interface{}) {}

	// create client conn with two channels
	chDescs := []*ChannelDescriptor{
		{ID: 0x01, Priority: 1, SendQueueCapacity: 1},
		{ID: 0x02, Priority: 1, SendQueueCapacity: 1},
	}
	mconnClient := NewMConnection(client, chDescs, onReceive, onError)
	mconnClient.SetLogger(log.TestingLogger().With("module", "client"))
	err := mconnClient.Start()
	require.Nil(t, err)

	// create server conn with 1 channel
	// it fires on chOnErr when there's an error
	serverLogger := log.TestingLogger().With("module", "server")
	onError = func(r interface{}) {
		chOnErr <- struct{}{}
	}
	mconnServer := createMConnectionWithCallbacks(server, onReceive, onError)
	mconnServer.SetLogger(serverLogger)
	err = mconnServer.Start()
	require.Nil(t, err)
	return mconnClient, mconnServer
}

func expectSend(ch chan struct{}) bool {
	after := time.After(time.Second * 5)
	select {
	case <-ch:
		return true
	case <-after:
		return false
	}
}

func TestMConnectionReadErrorBadEncoding(t *testing.T) {
	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(t, chOnErr)

	client := mconnClient.conn

	// Write it.
	_, err := client.Write([]byte{1, 2, 3, 4, 5})
	require.NoError(t, err)
	assert.True(t, expectSend(chOnErr), "badly encoded msgPacket")

	t.Cleanup(func() {
		if err := mconnClient.Stop(); err != nil {
			t.Log(err)
		}
	})

	t.Cleanup(func() {
		if err := mconnServer.Stop(); err != nil {
			t.Log(err)
		}
	})
}

func TestMConnectionReadErrorUnknownChannel(t *testing.T) {
	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(t, chOnErr)

	msg := []byte("Ant-Man")

	// fail to send msg on channel unknown by client
	assert.False(t, mconnClient.Send(0x03, msg))

	// send msg on channel unknown by the server.
	// should cause an error
	assert.True(t, mconnClient.Send(0x02, msg))
	assert.True(t, expectSend(chOnErr), "unknown channel")

	t.Cleanup(func() {
		if err := mconnClient.Stop(); err != nil {
			t.Log(err)
		}
	})

	t.Cleanup(func() {
		if err := mconnServer.Stop(); err != nil {
			t.Log(err)
		}
	})
}

func TestMConnectionReadErrorLongMessage(t *testing.T) {
	chOnErr := make(chan struct{})
	chOnRcv := make(chan struct{})

	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(t, chOnErr)
	defer mconnClient.Stop() //nolint:errcheck // ignore for tests
	defer mconnServer.Stop() //nolint:errcheck // ignore for tests

	mconnServer.onReceive = func(chID byte, msgBytes []byte) {
		chOnRcv <- struct{}{}
	}

	client := mconnClient.conn
	protoWriter := protoio.NewDelimitedWriter(client)

	// send msg thats just right
	var packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      make([]byte, mconnClient.config.MaxPacketMsgPayloadSize),
	}

	_, err := protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.True(t, expectSend(chOnRcv), "msg just right")

	// send msg thats too long
	packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      make([]byte, mconnClient.config.MaxPacketMsgPayloadSize+100),
	}

	_, err = protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.Error(t, err)
	assert.True(t, expectSend(chOnErr), "msg too long")
}

func TestMConnectionReadErrorUnknownMsgType(t *testing.T) {
	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(t, chOnErr)
	defer mconnClient.Stop() //nolint:errcheck // ignore for tests
	defer mconnServer.Stop() //nolint:errcheck // ignore for tests

	// send msg with unknown msg type
	_, err := protoio.NewDelimitedWriter(mconnClient.conn).WriteMsg(&types.Header{ChainID: "x"})
	require.NoError(t, err)
	assert.True(t, expectSend(chOnErr), "unknown msg type")
}

func TestMConnectionTrySend(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()

	mconn := createTestMConnection(client)
	err := mconn.Start()
	require.Nil(t, err)
	defer mconn.Stop() //nolint:errcheck // ignore for tests

	msg := []byte("Semicolon-Woman")
	resultCh := make(chan string, 2)
	assert.True(t, mconn.TrySend(0x01, msg))
	_, err = server.Read(make([]byte, len(msg)))
	require.NoError(t, err)
	assert.True(t, mconn.CanSend(0x01))
	assert.True(t, mconn.TrySend(0x01, msg))
	assert.False(t, mconn.CanSend(0x01))
	go func() {
		mconn.TrySend(0x01, msg)
		resultCh <- "TrySend"
	}()
	assert.False(t, mconn.CanSend(0x01))
	assert.False(t, mconn.TrySend(0x01, msg))
	assert.Equal(t, "TrySend", <-resultCh)
}

//nolint:lll //ignore line length for tests
func TestConnVectors(t *testing.T) {

	testCases := []struct {
		testName string
		msg      proto.Message
		expBytes string
	}{
		{"PacketPing", &tmp2p.PacketPing{}, "0a00"},
		{"PacketPong", &tmp2p.PacketPong{}, "1200"},
		{"PacketMsg", &tmp2p.PacketMsg{ChannelID: 1, EOF: false, Data: []byte("data transmitted over the wire")}, "1a2208011a1e64617461207472616e736d6974746564206f766572207468652077697265"},
	}

	for _, tc := range testCases {
		tc := tc

		pm := mustWrapPacket(tc.msg)
		bz, err := pm.Marshal()
		require.NoError(t, err, tc.testName)

		require.Equal(t, tc.expBytes, hex.EncodeToString(bz), tc.testName)
	}
}

func TestMConnectionChannelOverflow(t *testing.T) {
	chOnErr := make(chan struct{})
	chOnRcv := make(chan struct{})

	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(t, chOnErr)
	t.Cleanup(stopAll(t, mconnClient, mconnServer))

	mconnServer.onReceive = func(chID byte, msgBytes []byte) {
		chOnRcv <- struct{}{}
	}

	client := mconnClient.conn
	protoWriter := protoio.NewDelimitedWriter(client)

	var packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      []byte(`42`),
	}
	_, err := protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.True(t, expectSend(chOnRcv))

	packet.ChannelID = int32(1025)
	_, err = protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.False(t, expectSend(chOnRcv))

}

func TestRecvPacketMsgReleasesBufferAfterLargeMessage(t *testing.T) {
	const (
		recvBufCap = 4 * 1024        // 4 KiB baseline
		msgSize    = 8 * 1024 * 1024 // 8 MiB message
	)

	ch := &Channel{
		desc: ChannelDescriptor{
			ID:                  0x01,
			Priority:            1,
			RecvBufferCapacity:  recvBufCap,
			RecvMessageCapacity: msgSize + 1024,
		},
		recving: make([]byte, 0, recvBufCap),
	}

	require.Equal(t, recvBufCap, cap(ch.recving))

	data := make([]byte, msgSize)
	msgBytes, err := ch.recvPacketMsg(tmp2p.PacketMsg{Data: data, EOF: true})
	require.NoError(t, err)
	require.Len(t, msgBytes, msgSize)

	// After EOF, the receive buffer must be reset to the baseline capacity
	// rather than retaining the large backing array.
	require.Equal(t, 0, len(ch.recving))
	require.Equal(t, recvBufCap, cap(ch.recving),
		"receive buffer capacity should shrink back to RecvBufferCapacity after EOF")
}

func TestRecvPacketMsgMultiPacketMessage(t *testing.T) {
	const (
		recvBufCap = 4 * 1024 // 4 KiB baseline
		chunkSize  = 1024     // 1 KiB per packet
		numChunks  = 100      // 100 KiB total message
	)

	ch := &Channel{
		desc: ChannelDescriptor{
			ID:                  0x01,
			Priority:            1,
			RecvBufferCapacity:  recvBufCap,
			RecvMessageCapacity: chunkSize*numChunks + 1024,
		},
		recving: make([]byte, 0, recvBufCap),
	}

	// Send non-EOF chunks that accumulate in the buffer.
	for i := 0; i < numChunks-1; i++ {
		msgBytes, err := ch.recvPacketMsg(tmp2p.PacketMsg{
			Data: make([]byte, chunkSize),
			EOF:  false,
		})
		require.NoError(t, err)
		require.Nil(t, msgBytes, "non-EOF packet should not return message bytes")
	}

	// Buffer should have grown to hold the accumulated data.
	require.Equal(t, chunkSize*(numChunks-1), len(ch.recving))

	// Final EOF chunk completes the message.
	msgBytes, err := ch.recvPacketMsg(tmp2p.PacketMsg{
		Data: make([]byte, chunkSize),
		EOF:  true,
	})
	require.NoError(t, err)
	require.Len(t, msgBytes, chunkSize*numChunks)

	// Buffer must be reset to baseline after EOF.
	require.Equal(t, 0, len(ch.recving))
	require.Equal(t, recvBufCap, cap(ch.recving),
		"receive buffer capacity should shrink back to RecvBufferCapacity after EOF")
}

type stopper interface {
	Stop() error
}

func stopAll(t *testing.T, stoppers ...stopper) func() {
	return func() {
		for _, s := range stoppers {
			if err := s.Stop(); err != nil {
				t.Log(err)
			}
		}
	}
}

// writeCountingConn counts Write calls, i.e. flushes of the buffered writer.
type writeCountingConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *writeCountingConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(b)
}

// newFlushTestMConnection returns a started MConnection whose flush throttle
// and ping interval are long enough that only an explicit flush can get a
// packet onto the wire within the test. Channel 0x01 is LowLatency, 0x02 isn't.
func newFlushTestMConnection(t *testing.T, conn net.Conn, flushLowLatency time.Duration) *MConnection {
	t.Helper()
	c := newUnstartedFlushTestMConnection(conn, flushLowLatency)
	c.SetLogger(log.TestingLogger())
	require.NoError(t, c.Start())
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

func newUnstartedFlushTestMConnection(conn net.Conn, flushLowLatency time.Duration) *MConnection {
	cfg := DefaultMConnConfig()
	cfg.FlushThrottle = time.Hour
	cfg.PingInterval = time.Hour
	cfg.PongTimeout = time.Minute
	cfg.FlushLowLatency = flushLowLatency
	chDescs := []*ChannelDescriptor{
		{ID: 0x01, Priority: 1, SendQueueCapacity: 100, LowLatency: true},
		{ID: 0x02, Priority: 1, SendQueueCapacity: 100},
	}
	return NewMConnectionWithConfig(conn, chDescs, func(byte, []byte) {}, func(interface{}) {}, cfg)
}

// requireNoRead asserts nothing reaches the socket within a short window.
// readUntil reads from server until want has arrived and returns what was read.
func readUntil(t *testing.T, server net.Conn, want string) []byte {
	t.Helper()
	require.NoError(t, server.SetReadDeadline(time.Now().Add(2*time.Second)))
	var got []byte
	for !bytes.Contains(got, []byte(want)) {
		buf := make([]byte, 1024)
		n, err := server.Read(buf)
		require.NoError(t, err)
		got = append(got, buf[:n]...)
	}
	return got
}

func requireNoRead(t *testing.T, server net.Conn, msg string) {
	t.Helper()
	require.NoError(t, server.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
	_, err := server.Read(make([]byte, 64))
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), msg)
}

func TestMConnectionFlushLowLatency(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	conn := &writeCountingConn{Conn: client}

	mconn := newFlushTestMConnection(t, conn, 5*time.Millisecond)
	// Spans several packets, which should still go out in a single write.
	msg := make([]byte, 3*mconn.config.MaxPacketMsgPayloadSize+1)
	require.True(t, mconn.Send(0x01, msg))

	require.NoError(t, server.SetReadDeadline(time.Now().Add(time.Second)))
	read := 0
	for read < len(msg) {
		n, err := server.Read(make([]byte, 2*len(msg)))
		require.NoError(t, err, "completed message should reach the socket without the flush timer")
		read += n
	}
	require.EqualValues(t, 1, conn.writes.Load())
}

func TestMConnectionFlushLowLatencyCoalesces(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	conn := &writeCountingConn{Conn: client}

	mconn := newFlushTestMConnection(t, conn, 200*time.Millisecond)
	require.True(t, mconn.Send(0x01, []byte("vote1")))
	time.Sleep(20 * time.Millisecond) // vote1's queue has drained by now
	require.True(t, mconn.Send(0x01, []byte("vote2")))

	readUntil(t, server, "vote2")
	require.EqualValues(t, 1, conn.writes.Load(), "messages sent within flush_low_latency should share one write")
}

func TestMConnectionBulkChannelWaitsForFlushTimer(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	mconn := newFlushTestMConnection(t, client, 5*time.Millisecond)
	require.True(t, mconn.Send(0x02, []byte("tx")))
	requireNoRead(t, server, "non LowLatency channel should stay buffered until the flush timer fires")
}

func TestMConnectionWaitsForFlushTimerWithoutFlushLowLatency(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	mconn := newFlushTestMConnection(t, client, 0)
	require.True(t, mconn.Send(0x01, []byte("vote")))
	requireNoRead(t, server, "packet should stay buffered until the flush timer fires")
}

// bufferConn is a net.Conn whose writes never block.
type bufferConn struct {
	net.Conn
	writes int
}

func (c *bufferConn) Write(b []byte) (int, error) {
	c.writes++
	return len(b), nil
}

func TestMConnectionBatchesQueuedLowLatencyMessages(t *testing.T) {
	newConn := func(t *testing.T) (*MConnection, *bufferConn) {
		conn := &bufferConn{}
		c := newUnstartedFlushTestMConnection(conn, time.Millisecond)
		// normally created in OnStart; sendBatchPacketMsgs arms them.
		c.flushTimer = timer.NewThrottleTimer("flush", time.Hour)
		c.lowLatencyTimer = timer.NewThrottleTimer("flushLowLatency", time.Millisecond)
		t.Cleanup(func() { c.flushTimer.Stop(); c.lowLatencyTimer.Stop() })
		return c, conn
	}
	// armed reports whether the low latency flush fires; no sendRoutine runs here.
	armed := func(c *MConnection) bool {
		select {
		case <-c.lowLatencyTimer.Ch:
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}
	queueVotes := func(c *MConnection, n int) {
		for i := 0; i < n; i++ {
			require.True(t, c.channelsIdx[0x01].sendBytes([]byte("vote"), false))
		}
	}

	t.Run("queued messages share one flush", func(t *testing.T) {
		c, conn := newConn(t)
		queueVotes(c, 5)
		require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		require.Zero(t, conn.writes)
		require.True(t, armed(c))
	})

	t.Run("no flush while the queue is still busy", func(t *testing.T) {
		c, conn := newConn(t)
		queueVotes(c, numBatchPacketMsgs+5)
		w := protoio.NewDelimitedWriter(c.bufConnWriter)
		require.False(t, c.sendBatchPacketMsgs(w, numBatchPacketMsgs))
		require.False(t, armed(c))
		require.True(t, c.sendBatchPacketMsgs(w, numBatchPacketMsgs))
		require.True(t, armed(c))
		require.Zero(t, conn.writes)
	})

	t.Run("batch that drains the queue arms the flush", func(t *testing.T) {
		c, _ := newConn(t)
		queueVotes(c, numBatchPacketMsgs)
		c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs)
		require.True(t, armed(c))
	})

	t.Run("busy bulk channel doesn't hold back votes", func(t *testing.T) {
		c, _ := newConn(t)
		queueVotes(c, 2)
		for i := 0; i < numBatchPacketMsgs; i++ {
			require.True(t, c.channelsIdx[0x02].sendBytes([]byte("tx"), false))
		}
		require.False(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		require.True(t, armed(c))
	})

	t.Run("other flushes clear the pending low latency flush", func(t *testing.T) {
		c, conn := newConn(t)
		c.lowLatencyPending = true
		c.flush() // e.g. the flush timer
		require.True(t, c.channelsIdx[0x02].sendBytes([]byte("tx"), false))
		require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		require.False(t, armed(c))
		require.Zero(t, conn.writes)
	})

	t.Run("other flushes cancel an armed low latency flush", func(t *testing.T) {
		c, _ := newConn(t)
		c.lowLatencyTimer.Stop()
		c.lowLatencyTimer = timer.NewThrottleTimer("flushLowLatency", 50*time.Millisecond)
		queueVotes(c, 1)
		require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		c.flush() // e.g. the flush timer, before the low latency deadline
		require.False(t, armed(c))
	})

	t.Run("bulk only batch is not flushed", func(t *testing.T) {
		c, conn := newConn(t)
		require.True(t, c.channelsIdx[0x02].sendBytes([]byte("tx"), false))
		require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		require.False(t, armed(c))
		require.Zero(t, conn.writes)
	})

	t.Run("lazy alone leaves with the flush throttle", func(t *testing.T) {
		c, conn := newConn(t)
		c.flushTimer.Stop()
		c.flushTimer = timer.NewThrottleTimer("flush", 50*time.Millisecond)
		require.True(t, c.channelsIdx[0x01].sendBytes([]byte("hasvote"), true))
		require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
		require.False(t, armed(c))
		require.Zero(t, conn.writes)
		select {
		case <-c.flushTimer.Ch:
		case <-time.After(time.Second):
			t.Fatal("the flush throttle never fired")
		}
	})

	for name, lazyFirst := range map[string]bool{"lazy ahead of a vote shares its flush": true, "lazy behind a vote shares its flush": false} {
		t.Run(name, func(t *testing.T) {
			c, conn := newConn(t)
			queueLazy := func() { require.True(t, c.channelsIdx[0x01].sendBytes([]byte("hasvote"), true)) }
			if lazyFirst {
				queueLazy()
			}
			queueVotes(c, 1)
			if !lazyFirst {
				queueLazy()
			}
			require.True(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), numBatchPacketMsgs))
			require.True(t, armed(c))
			require.Zero(t, conn.writes)
		})
	}

	t.Run("a queued lazy message doesn't hold back the flush", func(t *testing.T) {
		c, _ := newConn(t)
		queueVotes(c, 1)
		require.True(t, c.channelsIdx[0x01].sendBytes([]byte("hasvote"), true))
		// write only the vote: the lazy message left at the head must not delay arming
		require.False(t, c.sendBatchPacketMsgs(protoio.NewDelimitedWriter(c.bufConnWriter), 1))
		require.True(t, armed(c))
	})
}

func TestMConnectionSendLazyEndToEnd(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	mconn := newFlushTestMConnection(t, client, 5*time.Millisecond)
	require.True(t, mconn.SendLazy(0x01, []byte("hasvote")))
	requireNoRead(t, server, "a lazy message alone waits for the flush throttle")

	require.True(t, mconn.TrySend(0x01, []byte("ballot")))
	got := readUntil(t, server, "ballot")
	require.True(t, bytes.Contains(got, []byte("hasvote")), "the lazy message leaves with the vote's flush")
}

// SendQueueSize looks the channel up by ID, not by position in Status().Channels.
func TestMConnectionSendQueueSizeByChannelID(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()
	chDescs := []*ChannelDescriptor{
		{ID: 0x51, Priority: 1, SendQueueCapacity: 10},
		{ID: 0x50, Priority: 1, SendQueueCapacity: 10},
	}
	c := NewMConnection(client, chDescs, func(byte, []byte) {}, func(interface{}) {})
	for i := 0; i < 3; i++ {
		require.True(t, c.channelsIdx[0x50].trySendBytes([]byte("part"), false))
	}
	require.True(t, c.channelsIdx[0x51].trySendBytes([]byte("want"), false))

	require.Equal(t, 3, c.SendQueueSize(0x50))
	require.Equal(t, 1, c.SendQueueSize(0x51))
	require.Zero(t, c.SendQueueSize(0x52), "unknown channel")
}

// A channel's send queue size stays above zero while the peer reads nothing,
// and drains to zero once it reads.
func TestMConnectionSendQueueSizeDrains(t *testing.T) {
	server, client := NetPipe()
	defer server.Close()
	defer client.Close()
	cfg := DefaultMConnConfig()
	cfg.SendRate, cfg.RecvRate = 1<<30, 1<<30
	chDescs := []*ChannelDescriptor{{ID: 0x50, Priority: 1, SendQueueCapacity: 10}}
	c := NewMConnectionWithConfig(client, chDescs, func(byte, []byte) {}, func(interface{}) {}, cfg)
	c.SetLogger(log.TestingLogger())
	require.NoError(t, c.Start())
	defer c.Stop() //nolint:errcheck // ignore for tests

	msg := make([]byte, 100_000) // larger than the write buffer, so it cannot leave unread
	for i := 0; i < 5; i++ {
		require.True(t, c.TrySend(0x50, msg))
	}
	time.Sleep(100 * time.Millisecond)
	require.Positive(t, c.SendQueueSize(0x50), "nothing leaves the queue while the peer does not read")

	go func() { _, _ = io.Copy(io.Discard, server) }()
	require.Eventually(t, func() bool { return c.SendQueueSize(0x50) == 0 }, 5*time.Second, 10*time.Millisecond)
}

func TestRecvPacketMsgPeerCapacity(t *testing.T) {
	var allowed atomic.Int64
	desc := ChannelDescriptor{
		ID:                  0x01,
		Priority:            1,
		RecvBufferCapacity:  1024,
		RecvMessageCapacity: 64 * 1024,
		PeerRecvMessageCapacity: func(peerID string) int {
			require.Equal(t, "peer", peerID)
			return int(allowed.Load())
		},
	}.ForPeer("peer")
	ch := &Channel{desc: *desc, recving: make([]byte, 0, 1024), Logger: log.NewNopLogger()}
	packet := func(eof bool) tmp2p.PacketMsg { return tmp2p.PacketMsg{Data: make([]byte, 1024), EOF: eof} }

	allowed.Store(2048)
	_, err := ch.recvPacketMsg(packet(false))
	require.NoError(t, err)
	// The limit is fixed for the message in flight.
	allowed.Store(64 * 1024)
	msg, err := ch.recvPacketMsg(packet(true))
	require.NoError(t, err)
	require.Len(t, msg, 2048)

	// A message over the peer's limit is skipped without being buffered,
	// and the connection carries on.
	allowed.Store(1024)
	for i := 0; i < 3; i++ {
		msg, err = ch.recvPacketMsg(packet(false))
		require.NoError(t, err)
		require.Nil(t, msg)
	}
	require.Empty(t, ch.recving)
	// The limit stays fixed while skipping.
	allowed.Store(64 * 1024)
	msg, err = ch.recvPacketMsg(packet(true))
	require.NoError(t, err)
	require.Nil(t, msg)
	msg, err = ch.recvPacketMsg(packet(true))
	require.NoError(t, err)
	require.Len(t, msg, 1024, "the next message is received normally")

	// RecvMessageCapacity still disconnects, while skipping too.
	allowed.Store(1024)
	for i := 0; i < 63; i++ {
		_, err = ch.recvPacketMsg(packet(false))
		require.NoError(t, err)
	}
	_, err = ch.recvPacketMsg(packet(false))
	require.NoError(t, err)
	_, err = ch.recvPacketMsg(packet(true))
	require.Error(t, err)
}
