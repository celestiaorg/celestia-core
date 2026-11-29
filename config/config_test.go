package config_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cometbft/cometbft/config"
)

func TestDefaultConfig(t *testing.T) {
	assert := assert.New(t)

	// set up some defaults
	cfg := config.DefaultConfig()
	assert.NotNil(cfg.P2P)
	assert.NotNil(cfg.Mempool)
	assert.NotNil(cfg.Consensus)

	// check the root dir stuff...
	cfg.SetRoot("/foo")
	cfg.Genesis = "bar"
	cfg.DBPath = "/opt/data"
	cfg.BlockstorePath = "/opt/blockstore"
	cfg.Mempool.WalPath = "wal/mem/"

	assert.Equal("/foo/bar", cfg.GenesisFile())
	assert.Equal("/opt/data", cfg.DBDir())
	assert.Equal("/opt/blockstore", cfg.BlockstoreDir())
	assert.Equal("/foo/wal/mem", cfg.Mempool.WalDir())
}

func TestConfigValidateBasic(t *testing.T) {
	cfg := config.DefaultConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with timeout_propose
	cfg.Consensus.TimeoutPropose = -10 * time.Second
	assert.Error(t, cfg.ValidateBasic())
	cfg.Consensus.TimeoutPropose = 3 * time.Second

	cfg.Consensus.CreateEmptyBlocks = false
	cfg.Mempool.Type = config.MempoolTypeNop
	assert.Error(t, cfg.ValidateBasic())
}

func TestTLSConfiguration(t *testing.T) {
	assert := assert.New(t)
	cfg := config.DefaultConfig()
	cfg.SetRoot("/home/user")

	cfg.RPC.TLSCertFile = "file.crt"
	assert.Equal("/home/user/config/file.crt", cfg.RPC.CertFile())
	cfg.RPC.TLSKeyFile = "file.key"
	assert.Equal("/home/user/config/file.key", cfg.RPC.KeyFile())

	cfg.RPC.TLSCertFile = "/abs/path/to/file.crt"
	assert.Equal("/abs/path/to/file.crt", cfg.RPC.CertFile())
	cfg.RPC.TLSKeyFile = "/abs/path/to/file.key"
	assert.Equal("/abs/path/to/file.key", cfg.RPC.KeyFile())
}

func TestBaseConfigValidateBasic(t *testing.T) {
	cfg := config.TestBaseConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with log format
	cfg.LogFormat = "invalid"
	assert.Error(t, cfg.ValidateBasic())
}

func TestBaseConfigValidateBasicPrivValGRPCTLS(t *testing.T) {
	cfg := config.TestBaseConfig()

	// cert, key and client CA must be set together
	cfg.PrivValidatorGRPCCert = "server.crt"
	assert.ErrorContains(t, cfg.ValidateBasic(), "must be set together")

	cfg.PrivValidatorGRPCKey = "server.key"
	assert.ErrorContains(t, cfg.ValidateBasic(), "must be set together")

	cfg.PrivValidatorGRPCClientCA = "ca.crt"
	assert.NoError(t, cfg.ValidateBasic())

	cfg.PrivValidatorGRPCCert = ""
	assert.ErrorContains(t, cfg.ValidateBasic(), "must be set together")
}

func TestValidatePrivValTLSComplete(t *testing.T) {
	partial := []struct{ cert, key, ca string }{
		{"server.crt", "", ""},
		{"", "server.key", ""},
		{"", "", "ca.crt"},
		{"server.crt", "server.key", ""},
		{"server.crt", "", "ca.crt"},
		{"", "server.key", "ca.crt"},
	}

	// Partial TLS is refused regardless of address or the insecure override.
	for _, addr := range []string{"127.0.0.1:26669", "0.0.0.0:26669"} {
		for _, allowInsecure := range []bool{false, true} {
			for _, p := range partial {
				cfg := config.TestBaseConfig()
				cfg.PrivValidatorGRPCListenAddr = addr
				cfg.PrivValidatorGRPCAllowInsecure = allowInsecure
				cfg.PrivValidatorGRPCCert = p.cert
				cfg.PrivValidatorGRPCKey = p.key
				cfg.PrivValidatorGRPCClientCA = p.ca
				assert.ErrorContains(t, cfg.ValidatePrivValTLSComplete(), "must be set together", addr, allowInsecure, p)
				assert.False(t, cfg.PrivValTLSEnabled())
			}
		}
	}

	// No TLS fields and all TLS fields are both accepted.
	cfg := config.TestBaseConfig()
	assert.NoError(t, cfg.ValidatePrivValTLSComplete())
	assert.False(t, cfg.PrivValTLSEnabled())

	cfg.PrivValidatorGRPCCert = "server.crt"
	cfg.PrivValidatorGRPCKey = "server.key"
	cfg.PrivValidatorGRPCClientCA = "ca.crt"
	assert.NoError(t, cfg.ValidatePrivValTLSComplete())
	assert.True(t, cfg.PrivValTLSEnabled())
}

func TestValidatePrivValidatorGRPCExposure(t *testing.T) {
	loopback := []string{"127.0.0.1:26669", "[::1]:26669"}
	// Hostnames, including localhost, are resolved by net.Listen and may bind beyond loopback.
	exposed := []string{"0.0.0.0:26669", "10.0.0.5:26669", ":26669", "signer.example.com:26669", "localhost:26669"}

	// Loopback addresses need no TLS.
	for _, addr := range loopback {
		cfg := config.TestBaseConfig()
		cfg.PrivValidatorGRPCListenAddr = addr
		assert.NoError(t, cfg.ValidatePrivValidatorGRPCExposure(), addr)
	}

	for _, addr := range exposed {
		cfg := config.TestBaseConfig()
		cfg.PrivValidatorGRPCListenAddr = addr

		// Non-localhost without TLS is refused.
		assert.ErrorContains(t, cfg.ValidatePrivValidatorGRPCExposure(), "without mutual TLS", addr)

		// Full mutual TLS is accepted.
		cfg.PrivValidatorGRPCCert = "server.crt"
		cfg.PrivValidatorGRPCKey = "server.key"
		cfg.PrivValidatorGRPCClientCA = "ca.crt"
		assert.NoError(t, cfg.ValidatePrivValidatorGRPCExposure(), addr)

		// The insecure override bypasses the check.
		cfg = config.TestBaseConfig()
		cfg.PrivValidatorGRPCListenAddr = addr
		cfg.PrivValidatorGRPCAllowInsecure = true
		assert.NoError(t, cfg.ValidatePrivValidatorGRPCExposure(), addr)
	}

	// A rejected "localhost" names the loopback IP literal that keeps plaintext working.
	cfg := config.TestBaseConfig()
	cfg.PrivValidatorGRPCListenAddr = "localhost:26669"
	assert.ErrorContains(t, cfg.ValidatePrivValidatorGRPCExposure(), `use "127.0.0.1" instead of "localhost"`)
}

func TestRPCConfigValidateBasic(t *testing.T) {
	cfg := config.TestRPCConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"GRPCMaxOpenConnections",
		"MaxOpenConnections",
		"MaxSubscriptionClients",
		"MaxSubscriptionsPerClient",
		"TimeoutBroadcastTxCommit",
		"MaxBodyBytes",
		"MaxHeaderBytes",
		"MaxRequestBatchSize",
	}

	for _, fieldName := range fieldsToTest {
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(0)
	}
}

func TestP2PConfigValidateBasic(t *testing.T) {
	cfg := config.TestP2PConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"MaxNumInboundPeers",
		"MaxNumOutboundPeers",
		"FlushThrottleTimeout",
		"FlushLowLatency",
		"MaxPacketMsgPayloadSize",
		"SendRate",
		"RecvRate",
	}

	for _, fieldName := range fieldsToTest {
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(0)
	}
}

func TestMempoolConfigValidateBasic(t *testing.T) {
	cfg := config.TestMempoolConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"Size",
		"MaxTxsBytes",
		"CacheSize",
		"MaxTxBytes",
	}

	for _, fieldName := range fieldsToTest {
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(0)
	}

	reflect.ValueOf(cfg).Elem().FieldByName("Type").SetString("invalid")
	assert.Error(t, cfg.ValidateBasic())
}

func TestStateSyncConfigValidateBasic(t *testing.T) {
	cfg := config.TestStateSyncConfig()
	require.NoError(t, cfg.ValidateBasic())
}

func TestBlockSyncConfigValidateBasic(t *testing.T) {
	cfg := config.TestBlockSyncConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with version
	cfg.Version = "v1"
	assert.Error(t, cfg.ValidateBasic())

	cfg.Version = "invalid"
	assert.Error(t, cfg.ValidateBasic())
}

func TestConsensusConfig_ValidateBasic(t *testing.T) {
	//nolint: lll
	testcases := map[string]struct {
		modify    func(*config.ConsensusConfig)
		expectErr bool
	}{
		"TimeoutPropose":                       {func(c *config.ConsensusConfig) { c.TimeoutPropose = time.Second }, false},
		"TimeoutPropose negative":              {func(c *config.ConsensusConfig) { c.TimeoutPropose = -1 }, true},
		"TimeoutProposeDelta":                  {func(c *config.ConsensusConfig) { c.TimeoutProposeDelta = time.Second }, false},
		"TimeoutProposeDelta negative":         {func(c *config.ConsensusConfig) { c.TimeoutProposeDelta = -1 }, true},
		"TimeoutPrevote":                       {func(c *config.ConsensusConfig) { c.TimeoutPrevote = time.Second }, false},
		"TimeoutPrevote negative":              {func(c *config.ConsensusConfig) { c.TimeoutPrevote = -1 }, true},
		"TimeoutPrevoteDelta":                  {func(c *config.ConsensusConfig) { c.TimeoutPrevoteDelta = time.Second }, false},
		"TimeoutPrevoteDelta negative":         {func(c *config.ConsensusConfig) { c.TimeoutPrevoteDelta = -1 }, true},
		"TimeoutPrecommit":                     {func(c *config.ConsensusConfig) { c.TimeoutPrecommit = time.Second }, false},
		"TimeoutPrecommit negative":            {func(c *config.ConsensusConfig) { c.TimeoutPrecommit = -1 }, true},
		"TimeoutPrecommitDelta":                {func(c *config.ConsensusConfig) { c.TimeoutPrecommitDelta = time.Second }, false},
		"TimeoutPrecommitDelta negative":       {func(c *config.ConsensusConfig) { c.TimeoutPrecommitDelta = -1 }, true},
		"TimeoutCommit":                        {func(c *config.ConsensusConfig) { c.TimeoutCommit = time.Second }, false},
		"TimeoutCommit negative":               {func(c *config.ConsensusConfig) { c.TimeoutCommit = -1 }, true},
		"PeerGossipSleepDuration":              {func(c *config.ConsensusConfig) { c.PeerGossipSleepDuration = time.Second }, false},
		"PeerGossipSleepDuration negative":     {func(c *config.ConsensusConfig) { c.PeerGossipSleepDuration = -1 }, true},
		"PeerQueryMaj23SleepDuration":          {func(c *config.ConsensusConfig) { c.PeerQueryMaj23SleepDuration = time.Second }, false},
		"PeerQueryMaj23SleepDuration negative": {func(c *config.ConsensusConfig) { c.PeerQueryMaj23SleepDuration = -1 }, true},
		"DoubleSignCheckHeight negative":       {func(c *config.ConsensusConfig) { c.DoubleSignCheckHeight = -1 }, true},

		"LegacyPacingTimeoutCommit negative":           {func(c *config.ConsensusConfig) { c.LegacyPacingTimeoutCommit = -1 }, true},
		"LegacyPacingDelayedPrecommitTimeout negative": {func(c *config.ConsensusConfig) { c.LegacyPacingDelayedPrecommitTimeout = -1 }, true},
	}
	for desc, tc := range testcases {
		tc := tc // appease linter
		t.Run(desc, func(t *testing.T) {
			cfg := config.DefaultConsensusConfig()
			tc.modify(cfg)

			err := cfg.ValidateBasic()
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestInstrumentationConfigValidateBasic(t *testing.T) {
	cfg := config.TestInstrumentationConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with maximum open connections
	cfg.MaxOpenConnections = -1
	assert.Error(t, cfg.ValidateBasic())
}

func TestProposeWithCustomTimeout(t *testing.T) {
	cfg := config.DefaultConsensusConfig()

	//  customTimeout is 0, should fallback to default timeout
	round := int32(1)
	expectedTimeout := time.Duration(cfg.TimeoutPropose.Nanoseconds()+cfg.TimeoutProposeDelta.Nanoseconds()*int64(round)) * time.Nanosecond
	assert.Equal(t, expectedTimeout, cfg.ProposeWithCustomTimeout(round, time.Duration(0)))

	// customTimeout is not 0
	customTimeout := 2 * time.Second
	expectedTimeout = time.Duration(customTimeout.Nanoseconds()+cfg.TimeoutProposeDelta.Nanoseconds()*int64(round)) * time.Nanosecond
	assert.Equal(t, expectedTimeout, cfg.ProposeWithCustomTimeout(round, customTimeout))
}

func TestCommitWithCustomTimeout(t *testing.T) {
	cfg := config.DefaultConsensusConfig()

	// customTimeout is 0, should fallback to default timeout
	inputTime := time.Now()
	expectedTime := inputTime.Add(cfg.TimeoutCommit)
	assert.Equal(t, expectedTime, cfg.CommitWithCustomTimeout(inputTime, time.Duration(0)))

	// customTimeout is not 0
	customTimeout := 2 * time.Second
	expectedTime = inputTime.Add(customTimeout)
	assert.Equal(t, expectedTime, cfg.CommitWithCustomTimeout(inputTime, customTimeout))
}

func TestBlockstoreDir(t *testing.T) {
	cfg := config.DefaultConfig()

	// Test 1: When BlockstorePath is not set, it should default to DBDir
	cfg.SetRoot("/foo")
	cfg.DBPath = "data"
	cfg.BlockstorePath = ""
	assert.Equal(t, cfg.DBDir(), cfg.BlockstoreDir())

	// Test 2: When BlockstorePath is set, it should use that path
	cfg.BlockstorePath = "blockstore"
	assert.Equal(t, "/foo/blockstore", cfg.BlockstoreDir())

	// Test 3: Test with absolute paths
	cfg.BlockstorePath = "/opt/blockstore"
	assert.Equal(t, "/opt/blockstore", cfg.BlockstoreDir())
}

func TestStorageConfigValidateBasic(t *testing.T) {
	cfg := config.DefaultStorageConfig()
	require.NoError(t, cfg.ValidateBasic())
	for size, ok := range map[int]bool{-1: false, 0: true, 256: true, 257: false} {
		cfg.BlockstoreMemtableSizeMB = size
		require.Equal(t, ok, cfg.ValidateBasic() == nil, "size %d", size)
	}
}

func TestBlockSyncMaxRequesters(t *testing.T) {
	cfg := config.DefaultBlockSyncConfig()
	require.Equal(t, 40, cfg.MaxRequesters)
	for n, ok := range map[int]bool{-1: false, 0: true, 1: false, 2: true, 40: true, 1000: true, 1001: false} {
		cfg.MaxRequesters = n
		if ok {
			require.NoError(t, cfg.ValidateBasic(), n)
		} else {
			require.ErrorContains(t, cfg.ValidateBasic(), "max_requesters", n)
		}
	}
}

func TestBlockSyncConfigSpeedups(t *testing.T) {
	cfg := config.DefaultBlockSyncConfig()
	require.Equal(t, "catchup", cfg.Speedups)
	require.True(t, cfg.SpeedupsCatchupOnly())
	for mode, ok := range map[string]bool{"catchup": true, "always": true, "off": true, "": true, "on": false, "Always": false} {
		cfg.Speedups = mode
		if ok {
			require.NoError(t, cfg.ValidateBasic(), mode)
		} else {
			require.ErrorContains(t, cfg.ValidateBasic(), "speedups", mode)
		}
		require.Equal(t, mode == "" || mode == "catchup", cfg.SpeedupsCatchupOnly(), mode)
	}
}

func TestStorageConfigWALFsync(t *testing.T) {
	cfg := config.DefaultStorageConfig()
	require.Equal(t, "auto", cfg.DBWALFsync)
	for mode, ok := range map[string]bool{"auto": true, "catchup": true, "always": true, "": true, "never": false, "nosync": false} {
		cfg.DBWALFsync = mode
		if ok {
			require.NoError(t, cfg.ValidateBasic(), mode)
		} else {
			require.ErrorContains(t, cfg.ValidateBasic(), "db_wal_fsync", mode)
		}
	}
}

func TestStorageConfigPebbleTuning(t *testing.T) {
	cfg := config.DefaultStorageConfig()
	require.True(t, cfg.PebbleTuning)
	require.Zero(t, cfg.PebbleCacheSizeMB)
	require.Equal(t, 20480, cfg.PebbleMemoryReserveMB)
	for _, tc := range []struct {
		set func(*config.StorageConfig, int)
		key string
		max int
	}{
		{func(c *config.StorageConfig, v int) { c.PebbleCacheSizeMB = v }, "pebble_cache_size_mb", 1 << 20},
		{func(c *config.StorageConfig, v int) { c.PebbleMemoryReserveMB = v }, "pebble_memory_reserve_mb", 1 << 20},
	} {
		for v, ok := range map[int]bool{-1: false, 0: true, 1: true, tc.max: true, tc.max + 1: false} {
			c := config.DefaultStorageConfig()
			tc.set(c, v)
			if ok {
				require.NoError(t, c.ValidateBasic(), "%s=%d", tc.key, v)
			} else {
				require.ErrorContains(t, c.ValidateBasic(), tc.key, "%s=%d", tc.key, v)
			}
		}
	}
}
