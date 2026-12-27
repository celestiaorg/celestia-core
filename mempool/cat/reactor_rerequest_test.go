package cat

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/filecoin-project/go-clock"
	"github.com/stretchr/testify/require"

	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/p2p/mocks"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/types"
)

// wrapperRejectingApp rejects index wrappers. Like the real application, it
// returns an error next to the response when it cannot decode the bytes.
type wrapperRejectingApp struct {
	*sequenceEnforcingApp
	returnErr bool
}

func (app *wrapperRejectingApp) CheckTx(ctx context.Context, req *abcitypes.RequestCheckTx) (*abcitypes.ResponseCheckTx, error) {
	if _, isWrapper := types.UnmarshalIndexWrapper(req.Tx); !isWrapper {
		return app.sequenceEnforcingApp.CheckTx(ctx, req)
	}
	if _, err := app.sequenceTrackingApp.CheckTx(ctx, req); err != nil { // counts the call
		return nil, err
	}
	rsp := &abcitypes.ResponseCheckTx{Code: 1, Log: "undecodable tx"}
	if app.returnErr {
		return rsp, errors.New(rsp.Log)
	}
	return rsp, nil
}

func wrapperRejectingReactor(t *testing.T, numPeers int, returnErr bool) (*Reactor, *TxPool, *wrapperRejectingApp, []*mocks.Peer) {
	t.Helper()
	reactor, pool, app, peers := sequenceEnforcingReactor(t, numPeers)
	wrapped := &wrapperRejectingApp{sequenceEnforcingApp: app, returnErr: returnErr}
	client, err := proxy.NewLocalClientCreator(wrapped).NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { _ = client.Stop() })
	pool.proxyAppConn = proxy.NewAppConnMempool(client, proxy.NopMetrics())
	return reactor, pool, wrapped, peers
}

// sameKeyTx returns bytes that differ from tx but have the same key.
func sameKeyTx(t *testing.T, tx types.Tx) types.Tx {
	t.Helper()
	other, err := types.MarshalIndexWrapper(tx)
	require.NoError(t, err)
	require.Equal(t, tx.Key(), other.Key())
	return other
}

// TestReactorRejectedDeliveryAsksAnotherPeer checks that a requested tx is
// requested from another announcer when the delivered bytes are rejected, and
// that the peer that delivered them does not get the request back.
func TestReactorRejectedDeliveryAsksAnotherPeer(t *testing.T) {
	for _, returnErr := range []bool{false, true} {
		t.Run(fmt.Sprintf("app error %t", returnErr), func(t *testing.T) {
			reactor, pool, _, peers := wrapperRejectingReactor(t, 3, returnErr)
			first, second, third := peers[0], peers[1], peers[2]
			signer := []byte("sender-000-0")
			tx := newDefaultTx("same-key")
			key := tx.Key()

			receiveSeenTx(reactor, first, key, signer, 0)
			receiveSeenTx(reactor, second, key, signer, 0)
			receiveTx(reactor, first, sameKeyTx(t, tx))
			require.EqualValues(t, reactor.ids.GetIDForPeer(second.ID()), reactor.requests.ForTx(key), "the other announcer is asked")

			receiveSeenTx(reactor, third, key, signer, 0)
			receiveSeenTx(reactor, first, key, signer, 0)
			receiveTx(reactor, second, sameKeyTx(t, tx))
			require.EqualValues(t, reactor.ids.GetIDForPeer(third.ID()), reactor.requests.ForTx(key), "a peer is asked only once")

			receiveSeenTx(reactor, first, key, signer, 0)
			receiveTx(reactor, third, tx)
			require.True(t, pool.Has(key))
			require.Zero(t, reactor.requests.ForTx(key))
		})
	}
}

// TestReactorRejectedPeerCannotReopenRequest checks that an announcement from
// a peer whose delivery was rejected does not open a new request to it.
func TestReactorRejectedPeerCannotReopenRequest(t *testing.T) {
	reactor, _, _, peers := wrapperRejectingReactor(t, 2, false)
	signer := []byte("sender-000-0")
	tx := newDefaultTx("reopen")
	key := tx.Key()

	receiveSeenTx(reactor, peers[0], key, signer, 0)
	receiveSeenTx(reactor, peers[1], key, signer, 0)
	receiveTx(reactor, peers[0], sameKeyTx(t, tx))
	secondID := reactor.ids.GetIDForPeer(peers[1].ID())
	require.True(t, reactor.requests.Remove(key, secondID))

	receiveSeenTx(reactor, peers[0], key, signer, 0)
	require.Zero(t, reactor.requests.ForTx(key))
	receiveSeenTx(reactor, peers[1], key, signer, 0)
	require.Equal(t, secondID, reactor.requests.ForTx(key))
}

// TestReactorRejectedDeliveryRetriesAreBounded checks that a tx that every
// peer's delivery fails for is not fetched from every announcer.
func TestReactorRejectedDeliveryRetriesAreBounded(t *testing.T) {
	const numPeers = 10
	reactor, _, app, peers := wrapperRejectingReactor(t, numPeers, false)
	signer := []byte("sender-000-0")
	tx := newDefaultTx("bounded")
	key := tx.Key()
	for _, peer := range peers {
		receiveSeenTx(reactor, peer, key, signer, 0)
	}

	for i := 0; i < numPeers; i++ {
		owner := reactor.requests.ForTx(key)
		if owner == 0 {
			break
		}
		receiveTx(reactor, reactor.ids.GetPeer(owner), sameKeyTx(t, tx))
	}
	require.Zero(t, reactor.requests.ForTx(key))
	require.Equal(t, 1+maxRejectedRetries, app.CheckTxCalls())
}

// TestReactorFullPoolDoesNotRetry checks that a tx the application accepted
// but the pool has no room for is not fetched again from another peer.
func TestReactorFullPoolDoesNotRetry(t *testing.T) {
	reactor, pool, _, peers := wrapperRejectingReactor(t, 2, false)
	pool.config.Size = 0
	signer := []byte("sender-000-0")
	tx := newDefaultTx("full")
	key := tx.Key()
	receiveSeenTx(reactor, peers[0], key, signer, 0)
	receiveSeenTx(reactor, peers[1], key, signer, 0)
	receiveTx(reactor, peers[0], tx)
	require.False(t, pool.Has(key))
	require.True(t, pool.WasRecentlyEvicted(key))
	require.Zero(t, reactor.requests.ForTx(key))
}

// TestReactorEarlyRejectionWaitsForGap checks that after an early tx is
// rejected, peers that announced it as ahead of its signer are not asked until
// the gap closes.
func TestReactorEarlyRejectionWaitsForGap(t *testing.T) {
	reactor, pool, app, peers := sequenceEnforcingReactor(t, 2)
	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)
	tx := newDefaultTx("early")
	key := tx.Key()
	app.txSequences[string(tx)] = 3

	receiveSeenTx(reactor, peers[0], key, signer, 1)
	receiveSeenTx(reactor, peers[1], key, signer, 3)
	receiveTx(reactor, peers[0], tx)
	require.Zero(t, reactor.requests.ForTx(key))

	app.SetSequence(string(signer), 3)
	reactor.refreshPendingSeenQueues()
	require.EqualValues(t, reactor.ids.GetIDForPeer(peers[1].ID()), reactor.requests.ForTx(key))
	receiveTx(reactor, peers[1], tx)
	require.True(t, pool.Has(key))
}

// TestReactorRejectedBufferedTxAsksAnotherPeer checks that a tx buffered ahead
// of its signer's sequence is requested from another announcer when it is
// rejected once its gap closed.
func TestReactorRejectedBufferedTxAsksAnotherPeer(t *testing.T) {
	reactor, pool, app, peers := wrapperRejectingReactor(t, 2, false)
	signer := []byte("sender-000-0")
	app.SetSequence(string(signer), 1)
	tx := newDefaultTx("buffered")
	key := tx.Key()

	receiveSeenTx(reactor, peers[0], key, signer, 2)
	receiveSeenTx(reactor, peers[1], key, signer, 2)
	requestTxFromPeer(t, reactor, peers[0], key)
	receiveTx(reactor, peers[0], sameKeyTx(t, tx))
	require.NotNil(t, reactor.receivedBuffer.get(signer, 2))

	app.SetSequence(string(signer), 2)
	reactor.refreshPendingSeenQueues()
	require.EqualValues(t, reactor.ids.GetIDForPeer(peers[1].ID()), reactor.requests.ForTx(key))
	receiveTx(reactor, peers[1], tx)
	require.True(t, pool.Has(key))
}

// TestReactorTimeoutRetryDoesNotFavorClaims checks that a queued claim does
// not decide which announcer is asked after a request times out.
func TestReactorTimeoutRetryDoesNotFavorClaims(t *testing.T) {
	const attempts = 200
	inSequence := 0
	for i := 0; i < attempts; i++ {
		tracker := NewSeenTracker()
		key := types.Tx("retry-order").Key()
		require.True(t, tracker.AddPendingTx(key, 1, []byte("signer"), 6))
		require.True(t, tracker.AddPeer(key, 2))
		candidates := tracker.RequestCandidates(key)
		require.ElementsMatch(t, []uint16{1, 2}, candidates)
		if candidates[0] == 2 {
			inSequence++
		}
	}
	require.Greater(t, inSequence, attempts/4)
	require.Less(t, inSequence, 3*attempts/4)
}

// TestReactorKeepsSourcesWhileRequesting checks that the peers known to have a
// tx are kept while the tx is being requested, and dropped seenEntryTTL after
// the last request.
func TestReactorKeepsSourcesWhileRequesting(t *testing.T) {
	reactor, _, _, peers := sequenceEnforcingReactor(t, 5)
	mockClock := clock.NewMock()
	mockClock.Set(time.Now())
	tracker := reactor.mempool.seenTracker
	tracker.clock = mockClock
	signer := []byte("sender-000-0")
	key := newDefaultTx("keep-sources").Key()
	for _, peer := range peers {
		receiveSeenTx(reactor, peer, key, signer, 0)
	}

	for left := len(peers); left > 1; left-- {
		mockClock.Add(seenEntryTTL - time.Second)
		reactor.refreshPendingSeenQueues()
		require.Len(t, tracker.PeersForTx(key), left)
		expireRequest(t, reactor, key, reactor.requests.ForTx(key))
		require.NotZero(t, reactor.requests.ForTx(key), "every announcer is asked")
	}

	mockClock.Add(seenEntryTTL + time.Second)
	reactor.refreshPendingSeenQueues()
	require.Nil(t, tracker.Get(key))
}

// TestReactorSilentPeersDoNotKeepRequest checks that peers that never answer,
// and that reconnect and announce the tx again, do not keep the request away
// from the other announcers.
func TestReactorSilentPeersDoNotKeepRequest(t *testing.T) {
	const maxRounds = 100
	reactor, pool, _, peers := sequenceEnforcingReactor(t, 5)
	signer := []byte("sender-000-0")
	tx := newDefaultTx("silent-peers")
	key := tx.Key()
	silent := map[uint16]*mocks.Peer{}

	receiveSeenTx(reactor, peers[0], key, signer, 0)
	silent[reactor.ids.GetIDForPeer(peers[0].ID())] = peers[0]
	receiveSeenTx(reactor, peers[1], key, signer, 1)
	silent[reactor.ids.GetIDForPeer(peers[1].ID())] = peers[1]
	for _, peer := range peers[2:] {
		receiveSeenTx(reactor, peer, key, signer, 0)
	}

	for i := 0; i < maxRounds; i++ {
		owner := reactor.requests.ForTx(key)
		peer, isSilent := silent[owner]
		if !isSilent {
			break
		}
		expireRequest(t, reactor, key, owner)
		reactor.RemovePeer(peer, "reconnect")
		delete(silent, owner)
		_, err := reactor.InitPeer(peer)
		require.NoError(t, err)
		silent[reactor.ids.GetIDForPeer(peer.ID())] = peer
		receiveSeenTx(reactor, peer, key, signer, 1)
	}
	owner := reactor.requests.ForTx(key)
	require.NotZero(t, owner)
	require.NotContains(t, silent, owner)
	receiveTx(reactor, reactor.ids.GetPeer(owner), tx)
	require.True(t, pool.Has(key))
}
