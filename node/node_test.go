package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/cometbft/cometbft/abci/example/kvstore"
	abci "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/evidence"
	"github.com/cometbft/cometbft/internal/test"
	"github.com/cometbft/cometbft/libs/log"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	mempl "github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/mempool/cat"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/p2p/conn"
	p2pmock "github.com/cometbft/cometbft/p2p/mock"
	"github.com/cometbft/cometbft/privval"
	privvalproto "github.com/cometbft/cometbft/proto/tendermint/privval"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	cmttime "github.com/cometbft/cometbft/types/time"
	"github.com/cometbft/cometbft/version"
)

func TestNodeStartStop(t *testing.T) {
	config := test.ResetTestRoot("node_node_test")
	defer os.RemoveAll(config.RootDir)

	// create & start node
	n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
		testFreeConfig(t, config)
		n, err := DefaultNewNode(config, log.TestingLogger())
		if err != nil {
			return nil, err
		}
		return n, n.Start()
	})

	t.Logf("Started node %v", n.sw.NodeInfo())

	// wait for the node to produce a block
	blocksSub, err := n.EventBus().Subscribe(context.Background(), "node_test", types.EventQueryNewBlock)
	require.NoError(t, err)
	select {
	case <-blocksSub.Out():
	case <-blocksSub.Canceled():
		t.Fatal("blocksSub was canceled")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the node to produce a block")
	}

	// stop the node
	go func() {
		err = n.Stop()
		require.NoError(t, err)
	}()

	select {
	case <-n.Quit():
	case <-time.After(5 * time.Second):
		pid := os.Getpid()
		p, err := os.FindProcess(pid)
		if err != nil {
			panic(err)
		}
		err = p.Signal(syscall.SIGABRT)
		fmt.Println(err)
		t.Fatal("timed out waiting for shutdown")
	}
}

func TestSplitAndTrimEmpty(t *testing.T) {
	testCases := []struct {
		s        string
		sep      string
		cutset   string
		expected []string
	}{
		{"a,b,c", ",", " ", []string{"a", "b", "c"}},
		{" a , b , c ", ",", " ", []string{"a", "b", "c"}},
		{" a, b, c ", ",", " ", []string{"a", "b", "c"}},
		{" a, ", ",", " ", []string{"a"}},
		{"   ", ",", " ", []string{}},
	}

	for _, tc := range testCases {
		assert.Equal(t, tc.expected, splitAndTrimEmpty(tc.s, tc.sep, tc.cutset), "%s", tc.s)
	}
}

func TestNodeDelayedStart(t *testing.T) {
	config := test.ResetTestRoot("node_delayed_start_test")
	defer os.RemoveAll(config.RootDir)

	// create & start node
	n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
		testFreeConfig(t, config)
		n, err := DefaultNewNode(config, log.TestingLogger())
		if err != nil {
			return nil, err
		}
		n.GenesisDoc().GenesisTime = cmttime.Now().Add(2 * time.Second)
		return n, n.Start()
	})
	defer n.Stop() //nolint:errcheck // ignore for tests

	startTime := cmttime.Now()
	assert.Equal(t, true, startTime.After(n.GenesisDoc().GenesisTime))
}

func TestNodeSetAppVersion(t *testing.T) {
	config := test.ResetTestRoot("node_app_version_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)

	// create & start node
	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)

	// default config uses the kvstore app
	appVersion := kvstore.AppVersion

	// check version is set in state
	state, err := n.stateStore.Load()
	require.NoError(t, err)
	assert.Equal(t, state.Version.Consensus.App, appVersion)

	// check version is set in node info
	assert.Equal(t, n.nodeInfo.(p2p.DefaultNodeInfo).ProtocolVersion.App, appVersion)
}

func TestNodeSoftwareVersion(t *testing.T) {
	for _, appVersion := range []string{"", "dev", "10", "10.6.0\n"} {
		assert.Equal(t, version.TMCoreSemVer, nodeSoftwareVersion(appVersion))
	}
	assert.Equal(t, version.TMCoreSemVer+"-celestia-app.10.6.0", nodeSoftwareVersion("v10.6.0"))
	assert.Equal(t, version.TMCoreSemVer+"-celestia-app.10.6.0-mocha+abc", nodeSoftwareVersion("10.6.0-mocha+abc"))
}

// blockingInfoApp is an ABCI query connection whose Info ignores the context
// and does not return until release is closed.
type blockingInfoApp struct {
	proxy.AppConnQuery
	release chan struct{}
}

func (a blockingInfoApp) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	<-a.release
	return &abci.ResponseInfo{Version: "10.6.0"}, nil
}

// TestAppSoftwareVersionDoesNotWaitForBlockedApp checks that an app whose
// Info ignores the context cannot stall node construction.
func TestAppSoftwareVersionDoesNotWaitForBlockedApp(t *testing.T) {
	app := blockingInfoApp{release: make(chan struct{})}
	defer close(app.release)

	done := make(chan string, 1)
	go func() { done <- appSoftwareVersion(context.Background(), app, log.NewNopLogger()) }()

	select {
	case got := <-done:
		assert.Empty(t, got)
	case <-time.After(10 * time.Second):
		t.Fatal("appSoftwareVersion waited for an app that ignores the context")
	}
}

func TestNodeInfoAdvertisesAllReactorChannels(t *testing.T) {
	config := test.ResetTestRoot("node_nodeinfo_channels_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)

	advertised := make(map[byte]bool)
	for _, ch := range n.nodeInfo.(p2p.DefaultNodeInfo).Channels {
		advertised[ch] = true
	}

	for name, reactor := range n.sw.Reactors() {
		for _, ch := range reactor.GetChannels() {
			assert.True(t, advertised[ch.ID],
				"reactor %s channel %#x is not advertised in NodeInfo; peers will refuse sends on it", name, ch.ID)
		}
	}
}

func TestPprofServer(t *testing.T) {
	config := test.ResetTestRoot("node_pprof_test")
	defer os.RemoveAll(config.RootDir)

	n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
		testFreeConfig(t, config)
		config.RPC.PprofListenAddress = testFreeAddr(t)

		// should not work yet
		_, err := http.Get("http://" + config.RPC.PprofListenAddress) //nolint: bodyclose
		assert.Error(t, err)

		n, err := DefaultNewNode(config, log.TestingLogger())
		if err != nil {
			return nil, err
		}
		return n, n.Start()
	})
	defer func() {
		require.NoError(t, n.Stop())
	}()
	assert.NotNil(t, n.pprofSrv)

	// The pprof server starts listening in a background goroutine, so it may
	// not accept connections immediately after Start returns.
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + config.RPC.PprofListenAddress + "/debug/pprof")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "pprof server did not respond with 200")
}

func TestNodeSetPrivValTCP(t *testing.T) {
	addr := "tcp://" + testFreeAddr(t)

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)
	config.BaseConfig.PrivValidatorListenAddr = addr //nolint:staticcheck

	dialer := privval.DialTCPFn(addr, 100*time.Millisecond, ed25519.GenPrivKey())
	dialerEndpoint := privval.NewSignerDialerEndpoint(
		log.TestingLogger(),
		dialer,
	)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	signerServer := privval.NewSignerServer(
		dialerEndpoint,
		test.DefaultTestChainID,
		types.NewMockPV(),
	)

	go func() {
		err := signerServer.Start()
		if err != nil {
			panic(err)
		}
	}()
	defer signerServer.Stop() //nolint:errcheck // ignore for tests

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	assert.IsType(t, &privval.RetrySignerClient{}, n.PrivValidator())
}

// address without a protocol must result in error
func TestPrivValidatorListenAddrNoProtocol(t *testing.T) {
	addrNoPrefix := testFreeAddr(t)

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)
	config.BaseConfig.PrivValidatorListenAddr = addrNoPrefix //nolint:staticcheck

	_, err := DefaultNewNode(config, log.TestingLogger())
	assert.Error(t, err)
}

func TestNodeSetPrivValIPC(t *testing.T) {
	tmpfile := "/tmp/kms." + cmtrand.Str(6) + ".sock"
	defer os.Remove(tmpfile) // clean up

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)
	config.BaseConfig.PrivValidatorListenAddr = "unix://" + tmpfile //nolint:staticcheck

	dialer := privval.DialUnixFn(tmpfile)
	dialerEndpoint := privval.NewSignerDialerEndpoint(
		log.TestingLogger(),
		dialer,
	)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	pvsc := privval.NewSignerServer(
		dialerEndpoint,
		test.DefaultTestChainID,
		types.NewMockPV(),
	)

	go func() {
		err := pvsc.Start()
		require.NoError(t, err)
	}()
	defer pvsc.Stop() //nolint:errcheck // ignore for tests

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	assert.IsType(t, &privval.RetrySignerClient{}, n.PrivValidator())
}

// testFreeAddr claims a free port so we don't block on listener being ready.
func testFreeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	return fmt.Sprintf("127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
}

// testFreeConfig overrides the default test config to use free ports
// instead of hardcoded ports that cause "address already in use" errors
// when tests run in parallel.
func testFreeConfig(t *testing.T, config *cfg.Config) {
	t.Helper()
	config.P2P.ListenAddress = "tcp://" + testFreeAddr(t)
	config.RPC.ListenAddress = "tcp://" + testFreeAddr(t)
	config.RPC.GRPCListenAddress = "tcp://" + testFreeAddr(t)
}

// isAddrInUseErr reports whether err is a TCP bind-in-use failure.
func isAddrInUseErr(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}

// startNodeRetryingPortConflicts retries newAndStart on EADDRINUSE: another
// process can grab a testFreeAddr port between its close and Node.Start()'s
// real bind.
func startNodeRetryingPortConflicts(t *testing.T, newAndStart func() (*Node, error)) *Node {
	t.Helper()
	const maxAttempts = 3
	var n *Node
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		n, err = newAndStart()
		if err == nil {
			return n
		}
		if !isAddrInUseErr(err) || attempt == maxAttempts {
			require.NoError(t, err)
		}
		t.Logf("attempt %d/%d: retrying after port conflict: %v", attempt, maxAttempts, err)
	}
	return n
}

// create a proposal block using real and full
// mempool and evidence pool and validate it.
func TestCreateProposalBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := test.ResetTestRoot("node_create_proposal")
	defer os.RemoveAll(config.RootDir)
	cc := proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication())
	proxyApp := proxy.NewAppConns(cc, proxy.NopMetrics())
	err := proxyApp.Start()
	require.Nil(t, err)
	defer proxyApp.Stop() //nolint:errcheck // ignore for tests

	logger := log.TestingLogger()

	var height int64 = 1
	state, stateDB, privVals := state(1, height)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	var (
		partSize uint32 = 256
		maxBytes int64  = 16384
	)
	maxEvidenceBytes := maxBytes / 2
	state.ConsensusParams.Block.MaxBytes = maxBytes
	state.ConsensusParams.Evidence.MaxBytes = maxEvidenceBytes
	proposerAddr, _ := state.Validators.GetByIndex(0)

	// Make Mempool
	memplMetrics := mempl.NopMetrics()
	mempool := cat.NewTxPool(
		logger,
		config.Mempool,
		proxyApp.Mempool(),
		state.LastBlockHeight,
		cat.WithMetrics(memplMetrics),
		cat.WithPreCheck(sm.TxPreCheck(state)),
		cat.WithPostCheck(sm.TxPostCheck(state)),
	)

	// Make EvidencePool
	evidenceDB := dbm.NewMemDB()
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	evidencePool, err := evidence.NewPool(evidenceDB, stateStore, blockStore)
	require.NoError(t, err)
	evidencePool.SetLogger(logger)

	// fill the evidence pool with more evidence
	// than can fit in a block
	var currentBytes int64
	for currentBytes <= maxEvidenceBytes {
		ev, err := types.NewMockDuplicateVoteEvidenceWithValidator(height, time.Now(), privVals[0], "test-chain")
		require.NoError(t, err)
		currentBytes += int64(len(ev.Bytes()))
		evidencePool.ReportConflictingVotes(ev.VoteA, ev.VoteB)
	}

	evList, size := evidencePool.PendingEvidence(state.ConsensusParams.Evidence.MaxBytes)
	require.Less(t, size, state.ConsensusParams.Evidence.MaxBytes+1)
	evData := &types.EvidenceData{Evidence: evList}
	require.EqualValues(t, size, evData.ByteSize())

	// fill the mempool with more txs
	// than can fit in a block
	txLength := 100
	for i := 0; i <= int(maxBytes)/txLength; i++ {
		tx := cmtrand.Bytes(txLength)
		err := mempool.CheckTx(tx, nil, mempl.TxInfo{})
		assert.NoError(t, err)
	}

	blockExec := sm.NewBlockExecutor(
		stateStore,
		logger,
		proxyApp.Consensus(),
		mempool,
		evidencePool,
		blockStore,
	)

	extCommit := &types.ExtendedCommit{Height: height - 1}
	block, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		extCommit,
		proposerAddr,
	)
	require.NoError(t, err)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.Less(t, partSet.ByteSize(), maxBytes)

	partSetFromHeader := types.NewPartSetFromHeader(partSet.Header(), partSize)
	for partSetFromHeader.Count() < partSetFromHeader.Total() {
		added, err := partSetFromHeader.AddPart(partSet.GetPart(int(partSetFromHeader.Count())))
		require.NoError(t, err)
		require.True(t, added)
	}
	assert.EqualValues(t, partSetFromHeader.ByteSize(), partSet.ByteSize())

	err = blockExec.ValidateBlock(state, block)
	assert.NoError(t, err)
}

func TestMaxProposalBlockSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := test.ResetTestRoot("node_create_proposal")
	defer os.RemoveAll(config.RootDir)
	cc := proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication())
	proxyApp := proxy.NewAppConns(cc, proxy.NopMetrics())
	err := proxyApp.Start()
	require.Nil(t, err)
	defer proxyApp.Stop() //nolint:errcheck // ignore for tests

	logger := log.TestingLogger()

	var height int64 = 1
	state, stateDB, _ := state(1, height)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	var maxBytes int64 = 16384
	var partSize uint32 = 256
	state.ConsensusParams.Block.MaxBytes = maxBytes
	proposerAddr, _ := state.Validators.GetByIndex(0)

	// Make Mempool
	memplMetrics := mempl.NopMetrics()
	mempool := cat.NewTxPool(
		logger,
		config.Mempool,
		proxyApp.Mempool(),
		state.LastBlockHeight,
		cat.WithMetrics(memplMetrics),
		cat.WithPreCheck(sm.TxPreCheck(state)),
		cat.WithPostCheck(sm.TxPostCheck(state)),
	)

	blockStore := store.NewBlockStore(dbm.NewMemDB())

	// fill the mempool with one txs just below the maximum size
	txLength := int(types.MaxDataBytesNoEvidence(maxBytes, 1))
	tx := cmtrand.Bytes(txLength - 4) // to account for the varint
	err = mempool.CheckTx(tx, nil, mempl.TxInfo{})
	assert.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		logger,
		proxyApp.Consensus(),
		mempool,
		sm.EmptyEvidencePool{},
		blockStore,
	)

	extCommit := &types.ExtendedCommit{Height: height - 1}
	block, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		extCommit,
		proposerAddr,
	)
	require.NoError(t, err)

	pb, err := block.ToProto()
	require.NoError(t, err)
	assert.Less(t, int64(pb.Size()), maxBytes)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.EqualValues(t, partSet.ByteSize(), int64(pb.Size()))
}

func TestNodeNewNodeCustomReactors(t *testing.T) {
	config := test.ResetTestRoot("node_new_node_custom_reactors_test")
	defer os.RemoveAll(config.RootDir)

	cr := p2pmock.NewReactor()
	cr.Channels = []*conn.ChannelDescriptor{
		{
			ID:                  byte(0x35),
			Priority:            5,
			SendQueueCapacity:   100,
			RecvMessageCapacity: 100,
		},
	}
	customBlocksyncReactor := p2pmock.NewReactor()

	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)

	n := startNodeRetryingPortConflicts(t, func() (*Node, error) {
		testFreeConfig(t, config)
		n, err := NewNode(config,
			privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()),
			nodeKey,
			proxy.DefaultClientCreator(config.ProxyApp, config.ABCI, config.DBDir()),
			DefaultGenesisDocProviderFunc(config),
			cfg.DefaultDBProvider,
			DefaultMetricsProvider(config.Instrumentation),
			log.TestingLogger(),
			CustomReactors(map[string]p2p.Reactor{"FOO": cr, "BLOCKSYNC": customBlocksyncReactor}),
		)
		if err != nil {
			return nil, err
		}
		return n, n.Start()
	})
	defer n.Stop() //nolint:errcheck // ignore for tests

	assert.True(t, cr.IsRunning())
	assert.Equal(t, cr, n.Switch().Reactor("FOO"))

	assert.True(t, customBlocksyncReactor.IsRunning())
	assert.Equal(t, customBlocksyncReactor, n.Switch().Reactor("BLOCKSYNC"))

	channels := n.NodeInfo().(p2p.DefaultNodeInfo).Channels
	assert.Contains(t, channels, mempl.MempoolChannel)
	assert.Contains(t, channels, cr.Channels[0].ID)
}

func state(nVals int, height int64) (sm.State, dbm.DB, []types.PrivValidator) {
	privVals := make([]types.PrivValidator, nVals)
	vals := make([]types.GenesisValidator, nVals)
	for i := 0; i < nVals; i++ {
		privVal := types.NewMockPV()
		privVals[i] = privVal
		vals[i] = types.GenesisValidator{
			Address: privVal.PrivKey.PubKey().Address(),
			PubKey:  privVal.PrivKey.PubKey(),
			Power:   1000,
			Name:    fmt.Sprintf("test%d", i),
		}
	}
	s, _ := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID:    "test-chain",
		Validators: vals,
		AppHash:    nil,
	})

	// save validators to db for 2 heights
	stateDB := dbm.NewMemDB()
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	if err := stateStore.Save(s); err != nil {
		panic(err)
	}

	for i := 1; i < int(height); i++ {
		s.LastBlockHeight++
		s.LastValidators = s.Validators.Copy()
		if err := stateStore.Save(s); err != nil {
			panic(err)
		}
	}
	return s, stateDB, privVals
}

func TestNodePrivValidatorGRPCServer(t *testing.T) {
	config := test.ResetTestRoot("node_privval_grpc_test")
	defer os.RemoveAll(config.RootDir)

	n := startPrivValGRPCNode(t, config)
	defer func() { _ = n.Stop() }()
	addr := n.config.PrivValidatorGRPCListenAddr

	// Connect a gRPC client to the node's privval gRPC server.
	conn, err := grpc.NewClient(
		addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	client := privvalproto.NewPrivValidatorAPIClient(conn)

	rawBytes := []byte("fiber commitment payload")
	uniqueID := "fiber-commitment"

	resp, err := client.SignRawBytes(context.Background(), &privvalproto.SignRawBytesRequest{
		ChainId:  n.genesisDoc.ChainID,
		RawBytes: rawBytes,
		UniqueId: uniqueID,
	})
	require.NoError(t, err)
	assert.Nil(t, resp.Error)
	assert.NotEmpty(t, resp.Signature)

	// Verify the signature using the node's privval public key.
	pubKey, err := n.privValidator.GetPubKey()
	require.NoError(t, err)

	signBytes, err := types.RawBytesMessageSignBytes(n.genesisDoc.ChainID, uniqueID, rawBytes)
	require.NoError(t, err)
	assert.True(t, pubKey.VerifySignature(signBytes, resp.Signature))
}

// blockLimitsApp is a kvstore app that reports per-block limits in Info.
type blockLimitsApp struct {
	*kvstore.Application
	blockLimits abci.BlockLimits
}

func (app *blockLimitsApp) Info(ctx context.Context, req *abci.RequestInfo) (*abci.ResponseInfo, error) {
	res, err := app.Application.Info(ctx, req)
	if err != nil {
		return nil, err
	}
	res.BlockLimits = app.blockLimits
	return res, nil
}

func TestNodeSetsMempoolBlockLimitsFromInfo(t *testing.T) {
	config := test.ResetTestRoot("node_mempool_block_limits_test")
	defer os.RemoveAll(config.RootDir)
	testFreeConfig(t, config)

	limits := abci.BlockLimits{
		MaxSdkGas:          100_000_000,
		MaxSdkMessages:     300,
		MaxZkProofMessages: 64,
		MaxIsmSignatures:   2048,
	}
	app := &blockLimitsApp{
		Application: kvstore.NewInMemoryApplication(),
		blockLimits: limits,
	}

	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)

	n, err := NewNode(config,
		privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()),
		nodeKey,
		proxy.NewLocalClientCreator(app),
		DefaultGenesisDocProviderFunc(config),
		cfg.DefaultDBProvider,
		DefaultMetricsProvider(config.Instrumentation),
		log.TestingLogger(),
	)
	require.NoError(t, err)

	txPool, ok := n.Mempool().(*cat.TxPool)
	require.True(t, ok)
	require.Equal(t, limits, txPool.BlockLimits())
}

// limitsAtSwitchReactor is a block sync reactor that records the limits the
// mempool has when state sync hands over to it.
type limitsAtSwitchReactor struct {
	txPool         *cat.TxPool
	limitsAtSwitch abci.BlockLimits
	switched       bool
}

func (r *limitsAtSwitchReactor) SwitchToBlockSync(sm.State) error {
	r.limitsAtSwitch = r.txPool.BlockLimits()
	r.switched = true
	return nil
}

// State sync can hand over to consensus without applying a block, so the
// mempool needs the limits before block sync starts.
func TestCompleteStateSyncSetsMempoolBlockLimits(t *testing.T) {
	config := test.ResetTestRoot("node_state_sync_block_limits_test")
	defer os.RemoveAll(config.RootDir)

	limits := abci.BlockLimits{
		MaxSdkGas:          100_000_000,
		MaxSdkMessages:     300,
		MaxZkProofMessages: 64,
		MaxIsmSignatures:   2048,
	}
	app := &blockLimitsApp{
		Application: kvstore.NewInMemoryApplication(),
		blockLimits: limits,
	}
	proxyApp := proxy.NewAppConns(proxy.NewLocalClientCreator(app), proxy.NopMetrics())
	require.NoError(t, proxyApp.Start())
	defer proxyApp.Stop() //nolint:errcheck // ignore for tests

	var height int64 = 3
	syncedState, stateDB, _ := state(1, height)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{DiscardABCIResponses: false})
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	commit := &types.Commit{Height: syncedState.LastBlockHeight}

	txPool := cat.NewTxPool(
		log.TestingLogger(),
		config.Mempool,
		proxyApp.Mempool(),
		syncedState.LastBlockHeight,
	)
	require.Equal(t, abci.BlockLimits{}, txPool.BlockLimits())

	bcR := &limitsAtSwitchReactor{txPool: txPool}
	err := completeStateSync(log.TestingLogger(), syncedState, commit, stateStore, blockStore, bcR, proxyApp, txPool)
	require.NoError(t, err)

	require.True(t, bcR.switched)
	require.Equal(t, limits, bcR.limitsAtSwitch)
}
