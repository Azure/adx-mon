package config

import (
	"math"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
)

func TestConfig_TransferBatchOptions(t *testing.T) {
	var cfg Config
	require.NoError(t, toml.Unmarshal([]byte("max-batch-segments = 100\ntransfer-batch-size = 9437184\nmax-transfer-size = 52428800\n"), &cfg))
	require.Equal(t, 100, cfg.MaxBatchSegments)
	require.Equal(t, int64(9437184), cfg.TransferBatchSize)
	require.Equal(t, int64(52428800), cfg.MaxTransferSize)

	// They are unset by default, so the collector's defaults apply.
	cfg = Config{}
	require.NoError(t, toml.Unmarshal([]byte(""), &cfg))
	require.Zero(t, cfg.MaxBatchSegments)
	require.Zero(t, cfg.TransferBatchSize)
	require.Zero(t, cfg.MaxTransferSize)
}

func TestConfig_TransferHTTPOptions(t *testing.T) {
	var cfg Config
	require.NoError(t, toml.Unmarshal([]byte("transfer-max-idle-conns-per-host = 12\ntransfer-idle-conn-timeout-seconds = 120\n"), &cfg))
	require.Equal(t, 12, cfg.TransferMaxIdleConnsPerHost)
	require.Equal(t, int64(120), cfg.TransferIdleConnTimeoutSeconds)
	require.NoError(t, cfg.Validate())

	// Omitted fields keep zero values so the Collector replicator applies its existing defaults.
	cfg = Config{}
	require.NoError(t, toml.Unmarshal([]byte(""), &cfg))
	require.Zero(t, cfg.TransferMaxIdleConnsPerHost)
	require.Zero(t, cfg.TransferIdleConnTimeoutSeconds)
	require.NoError(t, cfg.Validate())

	cfg.TransferMaxIdleConnsPerHost = -1
	require.EqualError(t, cfg.Validate(), "transfer-max-idle-conns-per-host must not be negative")
	cfg = Config{TransferIdleConnTimeoutSeconds: -1}
	require.EqualError(t, cfg.Validate(), "transfer-idle-conn-timeout-seconds must not be negative")

	maxValidSeconds := int64(math.MaxInt64) / int64(time.Second)
	cfg.TransferIdleConnTimeoutSeconds = maxValidSeconds
	require.NoError(t, cfg.Validate())
	cfg.TransferIdleConnTimeoutSeconds = maxValidSeconds + 1
	require.ErrorContains(t, cfg.Validate(), "transfer-idle-conn-timeout-seconds must not exceed")
}
