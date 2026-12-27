package coregrpc

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtcfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool/mocks"
	"github.com/cometbft/cometbft/rpc/core"
	"github.com/cometbft/cometbft/types"
)

// newTestBlockAPI returns a BlockAPI suitable for unit-testing the
// broadcast / listener bookkeeping paths. It avoids spinning up a full
// node — only fields read by these paths are populated.
func newTestBlockAPI(t *testing.T) *BlockAPI {
	t.Helper()
	env := &core.Environment{Logger: log.NewNopLogger()}
	return NewBlockAPI(env)
}

// mustAddHeightListener registers a height listener and fails the test if
// the listener cap rejects it.
func mustAddHeightListener(t *testing.T, api *BlockAPI) chan SubscribeNewHeightsResponse {
	t.Helper()
	ch, err := api.addHeightListener()
	require.NoError(t, err)
	return ch
}

// fillChannel writes n placeholder events to ch without blocking the test
// if ch's capacity is smaller than n.
func fillChannel(t *testing.T, ch chan SubscribeNewHeightsResponse, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case ch <- SubscribeNewHeightsResponse{Height: int64(i)}:
		default:
			t.Fatalf("channel full after %d writes (cap=%d)", i, cap(ch))
		}
	}
}

// TestBroadcastToListeners_DoesNotBlockOnSlowSubscriber verifies that a
// listener whose channel buffer is full does not block the broadcaster.
// Regression for https://github.com/celestiaorg/celestia-core/issues/2967.
func TestBroadcastToListeners_DoesNotBlockOnSlowSubscriber(t *testing.T) {
	api := newTestBlockAPI(t)

	slow := mustAddHeightListener(t, api)
	fast := mustAddHeightListener(t, api)

	// Saturate the slow listener's channel (cap=50, see addHeightListener).
	fillChannel(t, slow, cap(slow))

	done := make(chan struct{})
	go func() {
		api.broadcastToListeners(context.Background(), 100, []byte("hash"), time.Time{}, false)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcastToListeners blocked on slow subscriber")
	}

	// Fast listener still receives the broadcast event.
	select {
	case ev := <-fast:
		assert.Equal(t, int64(100), ev.Height)
		assert.Equal(t, []byte("hash"), ev.Hash)
	case <-time.After(1 * time.Second):
		t.Fatal("fast subscriber did not receive the broadcast")
	}
}

// TestBroadcastToListeners_DoesNotHoldLockDuringSend verifies that
// addHeightListener / removeHeightListener can make progress while a
// broadcast is in flight to a saturated subscriber. Regression for
// https://github.com/celestiaorg/celestia-core/issues/2967.
func TestBroadcastToListeners_DoesNotHoldLockDuringSend(t *testing.T) {
	api := newTestBlockAPI(t)

	slow := mustAddHeightListener(t, api)
	fillChannel(t, slow, cap(slow))

	// Run the broadcast concurrently. With the bug present, this acquires
	// the lock and then blocks indefinitely on the saturated channel.
	// We synchronize on `started` and yield briefly so the broadcast
	// goroutine has actually entered broadcastToListeners and acquired
	// the lock before the test contends for it.
	started := make(chan struct{})
	go func() {
		close(started)
		api.broadcastToListeners(context.Background(), 100, []byte("hash"), time.Time{}, false)
	}()
	<-started
	time.Sleep(5 * time.Millisecond)

	// addHeightListener must not block on the broadcaster's lock.
	addDone := make(chan chan SubscribeNewHeightsResponse, 1)
	go func() {
		ch, _ := api.addHeightListener()
		addDone <- ch
	}()

	var newCh chan SubscribeNewHeightsResponse
	select {
	case newCh = <-addDone:
	case <-time.After(2 * time.Second):
		t.Fatal("addHeightListener blocked while broadcast was in flight")
	}

	// removeHeightListener must also not block.
	removeDone := make(chan struct{})
	go func() {
		api.removeHeightListener(newCh)
		close(removeDone)
	}()

	select {
	case <-removeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("removeHeightListener blocked while broadcast was in flight")
	}
}

// TestBroadcastToListeners_DeliversToAllSubscribersWhenAllDrain verifies
// that with all subscribers actively draining their channels, every
// broadcast reaches every subscriber.
func TestBroadcastToListeners_DeliversToAllSubscribersWhenAllDrain(t *testing.T) {
	api := newTestBlockAPI(t)

	const numSubs = 4
	const numEvents = 25

	chans := make([]chan SubscribeNewHeightsResponse, numSubs)
	for i := range chans {
		chans[i] = mustAddHeightListener(t, api)
	}

	var wg sync.WaitGroup
	received := make([][]int64, numSubs)
	for i, ch := range chans {
		i, ch := i, ch
		wg.Add(1)
		go func() {
			defer wg.Done()
			for len(received[i]) < numEvents {
				select {
				case ev := <-ch:
					received[i] = append(received[i], ev.Height)
				case <-time.After(2 * time.Second):
					return
				}
			}
		}()
	}

	for h := int64(1); h <= numEvents; h++ {
		api.broadcastToListeners(context.Background(), h, []byte("hash"), time.Time{}, false)
	}

	wg.Wait()

	for i, got := range received {
		require.Len(t, got, numEvents, "subscriber %d missed events", i)
		for j, h := range got {
			assert.Equal(t, int64(j+1), h, "subscriber %d out-of-order", i)
		}
	}
}

// TestStop_DoesNotDeadlock is a regression test for
// https://github.com/celestiaorg/celestia-core/issues/3003.
// Stop acquires blockAPI.Lock() and then calls closeAllListeners which
// also tries to acquire the same non-reentrant mutex, causing the
// gRPC server shutdown path to hang indefinitely.
func TestStop_DoesNotDeadlock(t *testing.T) {
	env := &core.Environment{Logger: log.NewNopLogger()}
	api := NewBlockAPI(env)

	// Register a couple of listeners so closeAllListeners has work to do.
	_ = mustAddHeightListener(t, api)
	_ = mustAddHeightListener(t, api)

	done := make(chan error, 1)
	go func() {
		done <- api.Stop(context.Background())
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() deadlocked: did not return within 2s")
	}
}

// TestBroadcastToListeners_DoesNotDeadlockOnPanic guards against the same
// reentrant-mutex pattern as TestStop_DoesNotDeadlock, but in
// broadcastToListeners. broadcastToListeners holds blockAPI.Lock() while
// sending to each listener; if a send panics (e.g. channel closed by
// SubscribeNewHeights returning) the recover handler calls
// removeHeightListener, which tries to acquire the same non-reentrant
// mutex and deadlocks the goroutine forever.
func TestBroadcastToListeners_DoesNotDeadlockOnPanic(t *testing.T) {
	env := &core.Environment{Logger: log.NewNopLogger()}
	api := NewBlockAPI(env)

	// Close the listener's channel so the next send panics with
	// "send on closed channel", triggering the recover path.
	ch := mustAddHeightListener(t, api)
	close(ch)

	done := make(chan struct{})
	go func() {
		api.broadcastToListeners(context.Background(), 1, []byte("hash"), time.Time{}, false)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcastToListeners() deadlocked: did not return within 2s")
	}

	api.Lock()
	_, exists := api.heightListeners[ch]
	api.Unlock()
	require.False(t, exists, "listener should be removed after the recover path runs")
}

// TestBroadcastToListeners_IncludesTimeAndCatchingUp verifies that Time and
// CatchingUp are forwarded to subscribers (issue #3112).
func TestBroadcastToListeners_IncludesTimeAndCatchingUp(t *testing.T) {
	api := newTestBlockAPI(t)
	ch := mustAddHeightListener(t, api)

	blockTime := time.Date(2026, 6, 9, 15, 6, 13, 0, time.UTC)
	api.broadcastToListeners(context.Background(), 42, []byte("abc"), blockTime, true)

	select {
	case ev := <-ch:
		assert.Equal(t, int64(42), ev.Height)
		assert.Equal(t, []byte("abc"), ev.Hash)
		assert.True(t, ev.Time.Equal(blockTime), "got %v want %v", ev.Time, blockTime)
		assert.True(t, ev.CatchingUp)
	case <-time.After(1 * time.Second):
		t.Fatal("subscriber did not receive the broadcast")
	}
}

// fakeHeightsStream is a minimal BlockAPI_SubscribeNewHeightsServer whose
// lifetime is controlled by ctx.
type fakeHeightsStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *fakeHeightsStream) Context() context.Context                { return s.ctx }
func (s *fakeHeightsStream) Send(*SubscribeNewHeightsResponse) error { return nil }

func heightListenerCount(api *BlockAPI) int {
	api.Lock()
	defer api.Unlock()
	return len(api.heightListeners)
}

// TestSubscribeNewHeights_RespectsListenerCap verifies that SubscribeNewHeights
// rejects streams beyond the listener cap with ResourceExhausted, and that
// listeners are released when their stream ends so the slot can be reused.
func TestSubscribeNewHeights_RespectsListenerCap(t *testing.T) {
	const limit = 3
	api := newTestBlockAPI(t)
	api.maxHeightListeners = limit

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < limit; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = api.SubscribeNewHeights(&SubscribeNewHeightsRequest{}, &fakeHeightsStream{ctx: ctx})
		}()
	}
	require.Eventually(t, func() bool { return heightListenerCount(api) == limit },
		2*time.Second, 5*time.Millisecond)

	// The next stream must be rejected immediately rather than registered.
	errCh := make(chan error, 1)
	go func() {
		errCh <- api.SubscribeNewHeights(&SubscribeNewHeightsRequest{}, &fakeHeightsStream{ctx: ctx})
	}()
	select {
	case err := <-errCh:
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
	case <-time.After(2 * time.Second):
		t.Fatal("SubscribeNewHeights admitted a stream beyond the listener cap")
	}
	require.Equal(t, limit, heightListenerCount(api))

	// Ending the streams must release their listeners.
	cancel()
	wg.Wait()
	require.Equal(t, 0, heightListenerCount(api))

	// A freed slot can be reused.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.SubscribeNewHeights(&SubscribeNewHeightsRequest{}, &fakeHeightsStream{ctx: ctx2})
	}()
	require.Eventually(t, func() bool { return heightListenerCount(api) == 1 },
		2*time.Second, 5*time.Millisecond)
	cancel2()
	require.NoError(t, <-done)
	require.Equal(t, 0, heightListenerCount(api))
}

func TestNewBlockAPI_DefaultListenerCap(t *testing.T) {
	api := newTestBlockAPI(t)
	require.Equal(t, MaxHeightListeners, api.maxHeightListeners)
}

// TestBroadcastTxSubscriptionsPerIP checks that the subscription limit for one
// client applies to all connections from the same IP address.
func TestBroadcastTxSubscriptionsPerIP(t *testing.T) {
	eventBus := types.NewEventBus()
	require.NoError(t, eventBus.Start())
	defer func() { require.NoError(t, eventBus.Stop()) }()

	// the transactions pass CheckTx and are never committed
	mempool := &mocks.Mempool{}
	mempool.On("CheckTx", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		args.Get(1).(func(*abci.ResponseCheckTx))(&abci.ResponseCheckTx{})
	}).Return(nil)
	rpcConfig := cmtcfg.DefaultRPCConfig()
	rpcConfig.TimeoutBroadcastTxCommit = 5 * time.Second
	rpcConfig.MaxSubscriptionsPerClient = 2
	env := &core.Environment{EventBus: eventBus, Mempool: mempool, Config: *rpcConfig, Logger: log.NewNopLogger()}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	RegisterBroadcastAPIServer(server, &broadcastAPI{env: env})
	go server.Serve(listener) //nolint:errcheck
	defer server.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// dial returns a client with its own connection from the given local IP.
	dial := func(ip string) BroadcastAPIClient {
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
		conn, err := grpc.NewClient(listener.Addr().String(),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp", addr)
			}))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		return NewBroadcastAPIClient(conn)
	}

	for i := range rpcConfig.MaxSubscriptionsPerClient {
		client, tx := dial("127.0.0.1"), []byte{byte(i)}
		go client.BroadcastTx(ctx, &RequestBroadcastTx{Tx: tx}) //nolint:errcheck
	}
	require.Eventually(t, func() bool {
		return eventBus.NumClientSubscriptions("127.0.0.1") == rpcConfig.MaxSubscriptionsPerClient
	}, 3*time.Second, 10*time.Millisecond, "connections from one IP address share a limit")
	require.Equal(t, 1, eventBus.NumClients())

	_, err = dial("127.0.0.1").BroadcastTx(ctx, &RequestBroadcastTx{Tx: []byte("same IP")})
	require.ErrorContains(t, err, "max_subscriptions_per_client")

	other := dial("127.0.0.2")
	go other.BroadcastTx(ctx, &RequestBroadcastTx{Tx: []byte("other IP")}) //nolint:errcheck
	require.Eventually(t, func() bool { return eventBus.NumClients() == 2 }, 3*time.Second, 10*time.Millisecond,
		"another IP address has its own limit")
}

// TestBroadcastTxCancelReleasesSubscription checks that a client that cancels
// a BroadcastTx call does not keep its subscription until the commit timeout.
func TestBroadcastTxCancelReleasesSubscription(t *testing.T) {
	eventBus := types.NewEventBus()
	require.NoError(t, eventBus.Start())
	defer func() { require.NoError(t, eventBus.Stop()) }()

	// the transaction passes CheckTx and is never committed
	mempool := &mocks.Mempool{}
	mempool.On("CheckTx", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		args.Get(1).(func(*abci.ResponseCheckTx))(&abci.ResponseCheckTx{})
	}).Return(nil)
	rpcConfig := cmtcfg.DefaultRPCConfig()
	rpcConfig.TimeoutBroadcastTxCommit = time.Minute
	env := &core.Environment{EventBus: eventBus, Mempool: mempool, Config: *rpcConfig, Logger: log.NewNopLogger()}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	RegisterBroadcastAPIServer(server, &broadcastAPI{env: env})
	go server.Serve(listener) //nolint:errcheck
	defer server.Stop()

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go NewBroadcastAPIClient(conn).BroadcastTx(ctx, &RequestBroadcastTx{Tx: []byte("tx")}) //nolint:errcheck
	require.Eventually(t, func() bool {
		return eventBus.NumClientSubscriptions("127.0.0.1") == 1
	}, 3*time.Second, 10*time.Millisecond, "the call holds one subscription")

	cancel()
	require.Eventually(t, func() bool {
		return eventBus.NumClientSubscriptions("127.0.0.1") == 0
	}, 3*time.Second, 10*time.Millisecond, "a canceled call releases its subscription")
}
