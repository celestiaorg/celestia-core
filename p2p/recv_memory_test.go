package p2p

import (
	"context"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func acquireAsync(b *RecvMemoryLimiter, ctx context.Context, peer ID, n int64) chan *RecvMemoryReservation {
	ch := make(chan *RecvMemoryReservation, 1)
	go func() {
		r, err := b.Acquire(ctx, nil, peer, n)
		if err != nil {
			close(ch)
			return
		}
		ch <- r
	}()
	return ch
}

func requireBlocked(t *testing.T, ch chan *RecvMemoryReservation) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal("acquired, expected to wait")
	case <-time.After(50 * time.Millisecond):
	}
}

func requireGranted(t *testing.T, ch chan *RecvMemoryReservation) *RecvMemoryReservation {
	t.Helper()
	select {
	case r, ok := <-ch:
		require.True(t, ok, "acquire failed")
		return r
	case <-time.After(time.Second):
		t.Fatal("still waiting")
		return nil
	}
}

func TestRecvMemoryLimiterPeerShareIsolatesPeers(t *testing.T) {
	b := NewRecvMemoryLimiter(10, 100)
	ctx := context.Background()
	a1, err := b.Acquire(ctx, nil, "a", 8)
	require.NoError(t, err)

	waiting := acquireAsync(b, ctx, "a", 5)
	requireBlocked(t, waiting)

	// Peer a waiting on its own share must not delay peer b.
	r, ok := b.TryAcquire("b", 10)
	require.True(t, ok)
	r.Release()

	a1.Release()
	requireGranted(t, waiting).Release()
	require.Zero(t, b.Used())
}

func TestRecvMemoryLimiterTotalIsFIFO(t *testing.T) {
	b := NewRecvMemoryLimiter(100, 10)
	ctx := context.Background()
	held, err := b.Acquire(ctx, nil, "a", 6)
	require.NoError(t, err)

	big := acquireAsync(b, ctx, "b", 8)
	requireBlocked(t, big)

	// A small request that would fit must not overtake the earlier big one.
	_, ok := b.TryAcquire("c", 2)
	require.False(t, ok)
	small := acquireAsync(b, ctx, "c", 2)
	requireBlocked(t, small)

	held.Release()
	r := requireGranted(t, big)
	got := requireGranted(t, small)
	require.Equal(t, int64(10), b.Used())
	r.Release()
	got.Release()
	require.Zero(t, b.Used())
}

func TestRecvMemoryLimiterAdmitsOneOversizedMessage(t *testing.T) {
	b := NewRecvMemoryLimiter(10, 20)
	r, ok := b.TryAcquire("a", 50)
	require.True(t, ok, "an empty peer and limiter admit one oversized message")
	_, ok = b.TryAcquire("a", 1)
	require.False(t, ok)
	_, ok = b.TryAcquire("b", 1)
	require.False(t, ok, "the oversized message holds the whole total")
	r.Release()
	require.Zero(t, b.Used())
}

func TestRecvMemoryLimiterShrinkWakesWaiters(t *testing.T) {
	b := NewRecvMemoryLimiter(100, 10)
	ctx := context.Background()
	r, err := b.Acquire(ctx, nil, "a", 10)
	require.NoError(t, err)
	w := acquireAsync(b, ctx, "b", 5)
	requireBlocked(t, w)
	r.Shrink(4)
	requireGranted(t, w).Release()
	r.Shrink(8) // never grows
	require.Equal(t, int64(4), b.Used())
	r.Release()
	r.Release()
	require.Zero(t, b.Used())
}

func TestRecvMemoryLimiterCancelAndClose(t *testing.T) {
	b := NewRecvMemoryLimiter(100, 10)
	r, err := b.Acquire(context.Background(), nil, "a", 10)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	w := acquireAsync(b, ctx, "b", 5)
	requireBlocked(t, w)
	cancel()
	_, ok := <-w
	require.False(t, ok)

	closed := acquireAsync(b, context.Background(), "c", 5)
	requireBlocked(t, closed)
	b.Close()
	_, ok = <-closed
	require.False(t, ok)
	_, err = b.Acquire(context.Background(), nil, "d", 1)
	require.ErrorIs(t, err, ErrRecvMemoryLimiterClosed)

	r.Release()
	require.Zero(t, b.Used())
	require.Empty(t, b.waiters)
	require.Empty(t, b.peers)
}

func TestRecvMemoryLimiterStopChannel(t *testing.T) {
	b := NewRecvMemoryLimiter(100, 10)
	r, err := b.Acquire(context.Background(), nil, "a", 10)
	require.NoError(t, err)
	stop := make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		_, err := b.Acquire(context.Background(), stop, "b", 5)
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	require.ErrorIs(t, <-errc, ErrRecvMemoryWaitStopped)
	r.Release()
	require.Zero(t, b.Used())
	require.Empty(t, b.waiters)
}

func TestRecvMemoryLimiterConcurrentBound(t *testing.T) {
	const perPeer, total, maxN = 64, 256, 48
	b := NewRecvMemoryLimiter(perPeer, total)
	var exceeded atomic.Bool
	b.onChange = func(used int64) {
		if used > total {
			exceeded.Store(true)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for p := 0; p < 16; p++ {
		peer := ID(string(rune('a' + p)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(p)))
			var held []*RecvMemoryReservation
			for ctx.Err() == nil {
				if len(held) > 0 && rng.Intn(2) == 0 {
					i := rng.Intn(len(held))
					if rng.Intn(3) == 0 {
						held[i].Shrink(int64(rng.Intn(maxN)))
					}
					held[i].Release()
					held = append(held[:i], held[i+1:]...)
					continue
				}
				short, done := context.WithTimeout(ctx, time.Millisecond)
				r, err := b.Acquire(short, nil, peer, int64(1+rng.Intn(maxN)))
				done()
				if err == nil {
					held = append(held, r)
				}
			}
			for _, r := range held {
				r.Release()
			}
		}()
	}
	wg.Wait()
	require.False(t, exceeded.Load(), "total exceeded")
	require.Zero(t, b.Used())
	require.Empty(t, b.waiters)
	require.Empty(t, b.peers)
}

// A head waiter that gives up must let the waiters behind it in, and must
// not make TryAcquire fail for memory that is free.
func TestRecvMemoryLimiterCanceledHeadWakesFollowers(t *testing.T) {
	b := NewRecvMemoryLimiter(1000, 100)
	held, ok := b.TryAcquire("a", 60)
	require.True(t, ok)
	ctx, cancel := context.WithCancel(context.Background())
	head := acquireAsync(b, ctx, "b", 80)
	requireBlocked(t, head)
	follower := acquireAsync(b, context.Background(), "c", 30)
	requireBlocked(t, follower)

	cancel()
	_, ok = <-head
	require.False(t, ok)
	requireGranted(t, follower).Release()
	r, ok := b.TryAcquire("d", 30)
	require.True(t, ok)
	r.Release()
	held.Release()
	require.Zero(t, b.Used())
}
