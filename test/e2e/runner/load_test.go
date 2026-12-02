package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	e2e "github.com/cometbft/cometbft/test/e2e/pkg"
	"github.com/cometbft/cometbft/types"
)

// A request that the node never answers, for example while the node is
// partitioned, must not block the load worker forever: the next transaction
// must still be sent.
func TestLoadProcessRecoversFromUnansweredRequest(t *testing.T) {
	old := loadRequestTimeout
	loadRequestTimeout = 200 * time.Millisecond
	t.Cleanup(func() { loadRequestTimeout = old })

	var requests atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if requests.Add(1) == 1 {
			<-release // the reply to the first request is lost
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"code":0,"data":"","log":"","codespace":"","hash":""}}`, req.ID)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.ParseUint(portStr, 10, 32)
	require.NoError(t, err)
	node := &e2e.Node{Name: "validator01", ExternalIP: net.ParseIP(host), ProxyPort: uint32(port)}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	txCh := make(chan types.Tx)
	chSuccess := make(chan struct{}, 1)
	go loadProcess(ctx, txCh, chSuccess, node)
	go func() {
		defer close(txCh)
		for _, tx := range []types.Tx{types.Tx("a=1"), types.Tx("b=2")} {
			select {
			case txCh <- tx:
			case <-ctx.Done():
				return
			}
		}
	}()

	select {
	case <-chSuccess:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not send the next transaction after an unanswered request")
	}
}

// The runner starts the load before it starts the nodes. Starting the node
// containers can take longer than the initial timeout on a slow runner, and
// that time must not count against the load.
func TestLoadWaitsForNodesToStart(t *testing.T) {
	old := loadInitialTimeout
	loadInitialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { loadInitialTimeout = old })

	// Reserve a port for a node that is not up yet.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"code":0,"data":"","log":"","codespace":"","hash":""}}`, req.ID)
	}))
	t.Cleanup(srv.Close)
	nodeUp := time.AfterFunc(3*loadInitialTimeout, func() {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("listen on reserved port: %v", err)
			return
		}
		srv.Listener = l
		srv.Start()
	})
	t.Cleanup(func() { nodeUp.Stop() })

	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.ParseUint(portStr, 10, 32)
	require.NoError(t, err)
	testnet := &e2e.Testnet{
		Nodes:             []*e2e.Node{{Name: "validator01", ExternalIP: net.ParseIP(host), ProxyPort: uint32(port)}},
		LoadTxSizeBytes:   1024,
		LoadTxBatchSize:   1,
		LoadTxConnections: 1,
		LoadMaxTxs:        1,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, Load(ctx, testnet))
}
