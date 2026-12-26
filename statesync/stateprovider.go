package statesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/cometbft/cometbft/libs/log"
	cmtsync "github.com/cometbft/cometbft/libs/sync"
	"github.com/cometbft/cometbft/light"
	lightprovider "github.com/cometbft/cometbft/light/provider"
	lighthttp "github.com/cometbft/cometbft/light/provider/http"
	lightrpc "github.com/cometbft/cometbft/light/rpc"
	lightdb "github.com/cometbft/cometbft/light/store/db"
	cmtstate "github.com/cometbft/cometbft/proto/tendermint/state"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
)

//go:generate ../scripts/mockery_generate.sh StateProvider

// witnessParamsTimeout bounds the wait for the witnesses' consensus params.
const witnessParamsTimeout = 10 * time.Second

// StateProvider is a provider of trusted state data for bootstrapping a node. This refers
// to the state.State object, not the state machine.
type StateProvider interface {
	// AppHash returns the app hash after the given height has been committed.
	AppHash(ctx context.Context, height uint64) ([]byte, error)
	// Commit returns the commit at the given height.
	Commit(ctx context.Context, height uint64) (*types.Commit, error)
	// State returns a state object at the given height.
	State(ctx context.Context, height uint64) (sm.State, error)
}

// lightClientStateProvider is a state provider using the light client.
type lightClientStateProvider struct {
	cmtsync.Mutex // light.Client is not concurrency-safe
	lc            *light.Client
	version       cmtstate.Version
	initialHeight int64
	providers     map[lightprovider.Provider]string
}

// NewLightClientStateProvider creates a new StateProvider using a light client and RPC clients.
func NewLightClientStateProvider(
	ctx context.Context,
	chainID string,
	version cmtstate.Version,
	initialHeight int64,
	servers []string,
	trustOptions light.TrustOptions,
	logger log.Logger,
) (StateProvider, error) {
	if len(servers) < 2 {
		return nil, fmt.Errorf("at least 2 RPC servers are required, got %v", len(servers))
	}

	providers := make([]lightprovider.Provider, 0, len(servers))
	providerRemotes := make(map[lightprovider.Provider]string)
	for _, server := range servers {
		client, err := rpcClient(server)
		if err != nil {
			return nil, fmt.Errorf("failed to set up RPC client: %w", err)
		}
		provider := lighthttp.NewWithClient(chainID, client)
		providers = append(providers, provider)
		// We store the RPC addresses keyed by provider, so we can find the address of the primary
		// provider used by the light client and use it to fetch consensus parameters.
		providerRemotes[provider] = server
	}

	lc, err := light.NewClient(ctx, chainID, trustOptions, providers[0], providers[1:],
		lightdb.New(dbm.NewMemDB(), ""), light.Logger(logger), light.MaxRetryAttempts(5))
	if err != nil {
		return nil, err
	}
	return &lightClientStateProvider{
		lc:            lc,
		version:       version,
		initialHeight: initialHeight,
		providers:     providerRemotes,
	}, nil
}

// AppHash implements StateProvider.
func (s *lightClientStateProvider) AppHash(ctx context.Context, height uint64) ([]byte, error) {
	s.Lock()
	defer s.Unlock()

	// We have to fetch the next height, which contains the app hash for the previous height.
	header, err := s.lc.VerifyLightBlockAtHeight(ctx, int64(height+1), time.Now())
	if err != nil {
		return nil, err
	}
	// We also try to fetch the blocks at height H and H+2, since we need these
	// when building the state while restoring the snapshot. This avoids the race
	// condition where we try to restore a snapshot before H+2 exists.
	//
	// FIXME This is a hack, since we can't add new methods to the interface without
	// breaking it. We should instead have a Has(ctx, height) method which checks
	// that the state provider has access to the necessary data for the height.
	// We piggyback on AppHash() since it's called when adding snapshots to the pool.
	_, err = s.lc.VerifyLightBlockAtHeight(ctx, int64(height+2), time.Now())
	if err != nil {
		return nil, err
	}
	return header.AppHash, nil
}

// Commit implements StateProvider.
func (s *lightClientStateProvider) Commit(ctx context.Context, height uint64) (*types.Commit, error) {
	s.Lock()
	defer s.Unlock()
	lightBlock, err := s.lc.VerifyLightBlockAtHeight(ctx, int64(height), time.Now())
	if err != nil {
		return nil, err
	}
	// The light client does not verify commit signatures for light blocks
	// verified backwards from the trusted height, so verify the commit against
	// the light block's validator set before it is used to bootstrap the node.
	if err := lightBlock.ValidatorSet.VerifyCommit(
		s.lc.ChainID(), lightBlock.Commit.BlockID, lightBlock.Height, lightBlock.Commit,
	); err != nil {
		return nil, fmt.Errorf("invalid commit at height %d: %w", height, err)
	}
	return lightBlock.Commit, nil
}

// State implements StateProvider.
func (s *lightClientStateProvider) State(ctx context.Context, height uint64) (sm.State, error) {
	s.Lock()
	defer s.Unlock()

	state := sm.State{
		ChainID:       s.lc.ChainID(),
		Version:       s.version,
		InitialHeight: s.initialHeight,
	}
	if state.InitialHeight == 0 {
		state.InitialHeight = 1
	}

	// The snapshot height maps onto the state heights as follows:
	//
	// height: last block, i.e. the snapshotted height
	// height+1: current block, i.e. the first block we'll process after the snapshot
	// height+2: next block, i.e. the second block after the snapshot
	//
	// We need to fetch the NextValidators from height+2 because if the application changed
	// the validator set at the snapshot height then this only takes effect at height+2.
	lastLightBlock, err := s.lc.VerifyLightBlockAtHeight(ctx, int64(height), time.Now())
	if err != nil {
		return sm.State{}, err
	}
	currentLightBlock, err := s.lc.VerifyLightBlockAtHeight(ctx, int64(height+1), time.Now())
	if err != nil {
		return sm.State{}, err
	}
	nextLightBlock, err := s.lc.VerifyLightBlockAtHeight(ctx, int64(height+2), time.Now())
	if err != nil {
		return sm.State{}, err
	}

	state.Version = cmtstate.Version{
		Consensus: currentLightBlock.Version,
		Software:  version.TMCoreSemVer,
	}
	state.LastBlockHeight = lastLightBlock.Height
	state.LastBlockTime = lastLightBlock.Time
	state.LastBlockID = lastLightBlock.Commit.BlockID
	state.AppHash = currentLightBlock.AppHash
	state.LastResultsHash = currentLightBlock.LastResultsHash
	state.LastValidators = lastLightBlock.ValidatorSet
	state.Validators = currentLightBlock.ValidatorSet
	state.NextValidators = nextLightBlock.ValidatorSet
	state.LastHeightValidatorsChanged = nextLightBlock.Height

	// We'll also need to fetch consensus params via RPC, using light client verification.
	primaryURL, ok := s.providers[s.lc.Primary()]
	if !ok || primaryURL == "" {
		return sm.State{}, fmt.Errorf("could not find address for primary light client provider")
	}
	primaryRPC, err := rpcClient(primaryURL)
	if err != nil {
		return sm.State{}, fmt.Errorf("unable to create RPC client: %w", err)
	}
	witnessClients, err := s.witnessRPCClients()
	if err != nil {
		return sm.State{}, err
	}
	rpcclient := lightrpc.NewClient(primaryRPC, s.lc)
	result, err := rpcclient.ConsensusParams(ctx, &currentLightBlock.Height)
	if err != nil {
		return sm.State{}, fmt.Errorf("unable to fetch consensus parameters for height %v: %w",
			currentLightBlock.Height, err)
	}
	// Defense in depth: lightrpc.Client.ConsensusParams already binds the
	// response to the requested height, but re-check here so a future client
	// that skips that binding cannot poison the bootstrapped state.
	if result.BlockHeight != currentLightBlock.Height {
		return sm.State{}, fmt.Errorf("consensus parameters height %d does not match requested height %d",
			result.BlockHeight, currentLightBlock.Height)
	}
	// The header commits to the block params only, so the other params are
	// trusted only if a witness confirms them.
	if err := confirmConsensusParams(ctx, result, witnessClients); err != nil {
		return sm.State{}, err
	}
	state.ConsensusParams = result.ConsensusParams
	state.LastHeightConsensusParamsChanged = currentLightBlock.Height

	return state, nil
}

// consensusParamsClient fetches consensus params from a server.
type consensusParamsClient interface {
	ConsensusParams(ctx context.Context, height *int64) (*ctypes.ResultConsensusParams, error)
}

// witnessRPCClients returns an RPC client for each current light client witness.
func (s *lightClientStateProvider) witnessRPCClients() ([]consensusParamsClient, error) {
	witnesses := s.lc.Witnesses()
	clients := make([]consensusParamsClient, 0, len(witnesses))
	for _, witness := range witnesses {
		url, ok := s.providers[witness]
		if !ok || url == "" {
			return nil, fmt.Errorf("could not find address for witness light client provider %v", witness)
		}
		client, err := rpcClient(url)
		if err != nil {
			return nil, fmt.Errorf("unable to create RPC client: %w", err)
		}
		clients = append(clients, client)
	}
	return clients, nil
}

// confirmConsensusParams checks the primary's consensus params against the ones
// each witness reports for the same height. At least one witness must answer,
// and every answer must equal the primary's. Like the light client, this
// assumes that one of the servers is honest.
func confirmConsensusParams(ctx context.Context, primary *ctypes.ResultConsensusParams, witnesses []consensusParamsClient) error {
	want, err := marshalConsensusParams(primary.ConsensusParams)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, witnessParamsTimeout)
	defer cancel()

	type answer struct {
		result *ctypes.ResultConsensusParams
		err    error
	}
	answers := make(chan answer, len(witnesses))
	for _, witness := range witnesses {
		go func() {
			height := primary.BlockHeight
			result, err := witness.ConsensusParams(ctx, &height)
			answers <- answer{result, err}
		}()
	}

	confirmed := false
	var errs []error
	for range witnesses {
		a := <-answers
		if a.err != nil {
			errs = append(errs, a.err)
			continue
		}
		if a.result.BlockHeight != primary.BlockHeight {
			errs = append(errs, fmt.Errorf("witness answered with consensus parameters for height %d", a.result.BlockHeight))
			continue
		}
		got, err := marshalConsensusParams(a.result.ConsensusParams)
		if err != nil {
			return err
		}
		if !bytes.Equal(want, got) {
			return fmt.Errorf("the RPC servers disagree on the consensus parameters for height %d: primary %v, witness %v",
				primary.BlockHeight, primary.ConsensusParams, a.result.ConsensusParams)
		}
		confirmed = true
	}
	if !confirmed {
		return fmt.Errorf("no witness confirmed the consensus parameters for height %d: %w", primary.BlockHeight, errors.Join(errs...))
	}
	return nil
}

func marshalConsensusParams(params types.ConsensusParams) ([]byte, error) {
	pb := params.ToProto()
	return pb.Marshal()
}

// rpcClient sets up a new RPC client
func rpcClient(server string) (*rpchttp.HTTP, error) {
	if !strings.Contains(server, "://") {
		server = "http://" + server
	}
	c, err := rpchttp.New(server, "/websocket")
	if err != nil {
		return nil, err
	}
	return c, nil
}
