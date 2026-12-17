package otlp

import (
	"encoding/json"
	"flag"
	"net"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildServiceConfigJSON_WithRoundRobinBalancer(t *testing.T) {
	opts := ExporterOptions{
		BalancerName: "round_robin",
		Retry: RetryPolicy{
			MaxAttempts:          3,
			InitialBackoff:       100 * time.Millisecond,
			MaxBackoff:           2 * time.Second,
			BackoffMultiplier:    1.5,
			RetryableStatusCodes: []string{"UNAVAILABLE", "RESOURCE_EXHAUSTED"},
		},
		MaxSendMsgSizeBytes: 10 * 1024 * 1024,
		MaxRecvMsgSizeBytes: 10 * 1024 * 1024,
	}

	configJSON, err := buildServiceConfigJSON(opts)
	require.NoError(t, err)

	var cfg grpcServiceConfigJSON
	err = json.Unmarshal([]byte(configJSON), &cfg)
	require.NoError(t, err)

	// Verify load balancing config is present
	assert.NotNil(t, cfg.LoadBalancingConfig)
	require.Len(t, cfg.LoadBalancingConfig, 1)
	assert.Contains(t, cfg.LoadBalancingConfig[0], "round_robin")

	// Verify method config is still present
	require.Len(t, cfg.MethodConfig, 1)
	require.Len(t, cfg.MethodConfig[0].Name, 1)
	assert.Equal(t, "opentelemetry.proto.collector.metrics.v1.MetricsService", cfg.MethodConfig[0].Name[0].Service)
	assert.Equal(t, "Export", cfg.MethodConfig[0].Name[0].Method)
	assert.Equal(t, 3, cfg.MethodConfig[0].RetryPolicy.MaxAttempts)
}

func TestBuildServiceConfigJSON_WithoutBalancer(t *testing.T) {
	opts := ExporterOptions{
		BalancerName: "",
		Retry: RetryPolicy{
			MaxAttempts:          2,
			InitialBackoff:       250 * time.Millisecond,
			MaxBackoff:           1 * time.Second,
			BackoffMultiplier:    1.6,
			RetryableStatusCodes: []string{"UNAVAILABLE"},
		},
		MaxSendMsgSizeBytes: 10 * 1024 * 1024,
		MaxRecvMsgSizeBytes: 10 * 1024 * 1024,
	}

	configJSON, err := buildServiceConfigJSON(opts)
	require.NoError(t, err)

	var cfg grpcServiceConfigJSON
	err = json.Unmarshal([]byte(configJSON), &cfg)
	require.NoError(t, err)

	// Verify load balancing config is NOT present when balancer name is empty
	assert.Nil(t, cfg.LoadBalancingConfig)

	// Verify method config is still present
	require.Len(t, cfg.MethodConfig, 1)
	require.Len(t, cfg.MethodConfig[0].Name, 1)
	assert.Equal(t, "opentelemetry.proto.collector.metrics.v1.MetricsService", cfg.MethodConfig[0].Name[0].Service)
	assert.Equal(t, "Export", cfg.MethodConfig[0].Name[0].Method)
}

func TestBuildServiceConfigJSON_UnknownBalancer(t *testing.T) {
	opts := ExporterOptions{
		BalancerName: "unknown_balancer",
		Retry: RetryPolicy{
			MaxAttempts:          2,
			InitialBackoff:       250 * time.Millisecond,
			MaxBackoff:           1 * time.Second,
			BackoffMultiplier:    1.6,
			RetryableStatusCodes: []string{"UNAVAILABLE"},
		},
		MaxSendMsgSizeBytes: 10 * 1024 * 1024,
		MaxRecvMsgSizeBytes: 10 * 1024 * 1024,
	}

	configJSON, err := buildServiceConfigJSON(opts)
	require.NoError(t, err)

	var cfg grpcServiceConfigJSON
	err = json.Unmarshal([]byte(configJSON), &cfg)
	require.NoError(t, err)

	// Unknown balancer should not add load balancing config
	assert.Nil(t, cfg.LoadBalancingConfig)

	// Verify method config is still present
	require.Len(t, cfg.MethodConfig, 1)
}

func TestInitDownstreamExporter_EmptyAddressHasNoDownstream(t *testing.T) {
	exp, err := initDownstreamExporter(&config.Config{})
	require.NoError(t, err)
	require.Nil(t, exp)
}

func TestInitDownstreamExporter_AddressYieldsExporter(t *testing.T) {
	cfg := &config.Config{}
	cfg.Ingester.OTLP.DownstreamAddress = "passthrough:///backend"
	exp, err := initDownstreamExporter(cfg)
	require.NoError(t, err)
	require.NotNil(t, exp)
	require.NoError(t, exp.Close())
}

func TestDownstreamExporterOptions_MapsEveryConfigField(t *testing.T) {
	cfg := &config.Config{}
	o := &cfg.Ingester.OTLP
	o.DownstreamGRPCMaxSendMsgSizeBytes = 1
	o.DownstreamGRPCMaxRecvMsgSizeBytes = 2
	o.BalancerName = "round_robin"
	o.DownstreamRetryMaxAttempts = 3
	o.DownstreamRetryInitialBackoff = 4 * time.Second
	o.DownstreamRetryMaxBackoff = 5 * time.Second
	o.DownstreamRetryBackoffMultiplier = 6.5
	o.DownstreamRetryCodes = []string{"ABORTED"}
	o.DownstreamConnectMinTimeout = 7 * time.Second
	o.DownstreamConnectBaseDelay = 8 * time.Second
	o.DownstreamConnectMaxDelay = 9 * time.Second
	o.DownstreamConnectBackoffMultiplier = 10.5
	o.DownstreamRefreshInterval = 11 * time.Minute

	require.Equal(t, ExporterOptions{
		MaxSendMsgSizeBytes: 1,
		MaxRecvMsgSizeBytes: 2,
		BalancerName:        "round_robin",
		Retry:               RetryPolicy{MaxAttempts: 3, InitialBackoff: 4 * time.Second, MaxBackoff: 5 * time.Second, BackoffMultiplier: 6.5, RetryableStatusCodes: []string{"ABORTED"}},
		ConnectMinTimeout:   7 * time.Second,
		ConnectBaseDelay:    8 * time.Second,
		ConnectMaxDelay:     9 * time.Second,
		ConnectMultiplier:   10.5,
		RefreshInterval:     11 * time.Minute,
	}, downstreamExporterOptions(cfg))
}

// Each retry setting reaches its own service config field.
func TestBuildServiceConfigJSON_RetrySettingsLandInTheirOwnFields(t *testing.T) {
	got, err := buildServiceConfigJSON(ExporterOptions{Retry: RetryPolicy{
		MaxAttempts:       4,
		InitialBackoff:    100 * time.Millisecond,
		MaxBackoff:        2 * time.Second,
		BackoffMultiplier: 1.5,
	}})
	require.NoError(t, err)
	require.Contains(t, got, `"maxAttempts":4`)
	require.Contains(t, got, `"initialBackoff":"0.1s"`)
	require.Contains(t, got, `"maxBackoff":"2s"`)
	require.Contains(t, got, `"backoffMultiplier":1.5`)
}

// The mapped size limits are applied: an oversized request is rejected before it is sent.
func TestInitDownstreamExporter_AppliesConfiguredMaxSendMsgSize(t *testing.T) {
	backend := startScriptedTCPBackend(t, ok)

	cfg := &config.Config{}
	cfg.Ingester.OTLP.DownstreamAddress = backend.addr
	cfg.Ingester.OTLP.DownstreamGRPCMaxSendMsgSizeBytes = 1000
	exp, err := initDownstreamExporter(cfg)
	require.NoError(t, err)
	require.NotNil(t, exp)
	t.Cleanup(func() { _ = exp.Close() })

	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(2000))))
	require.Zero(t, backend.calls.Load())
	require.NoError(t, export(exp, requestOfSize(500)))
}

// Close releases the connection: later exports fail without reaching the backend.
func TestNewOTLPExporter_CloseRejectsFurtherExports(t *testing.T) {
	b := startScriptedBackend(t, ok)
	exp := exporterTo(t, b, &ExporterOptions{})
	require.NoError(t, export(exp, &metricspb.ExportMetricsServiceRequest{}))
	require.NoError(t, exp.Close())
	require.Error(t, exp.Close())
	require.Equal(t, codes.Canceled, status.Code(export(exp, &metricspb.ExportMetricsServiceRequest{})))
	require.EqualValues(t, 1, b.calls.Load())
}

// startScriptedTCPBackend serves handler on a loopback TCP listener at addr.
func startScriptedTCPBackend(t *testing.T, handler func() (*metricspb.ExportMetricsServiceResponse, error)) *scriptedBackend {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b := &scriptedBackend{handler: handler, addr: lis.Addr().String()}
	b.serve(t, lis)
	return b
}

// The refresh interval is off by default and set by its flag, env var or config file key; a flag overrides the env var.
// Not parallel: swaps config.DefaultConfig and sets an environment variable.
func TestRegisterOTLPFlags_DownstreamRefreshInterval(t *testing.T) {
	saved := *config.DefaultConfig
	t.Cleanup(func() { *config.DefaultConfig = saved })

	parse := func(args ...string) time.Duration {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		RegisterOTLPFlags(fs)
		require.NoError(t, config.ApplyEnv(fs))
		require.NoError(t, fs.Parse(args))
		return config.DefaultConfig.Ingester.OTLP.DownstreamRefreshInterval
	}

	require.Zero(t, parse())
	require.Equal(t, 90*time.Second, parse("-otlp-downstream-refresh-interval=90s"))

	t.Setenv("PROM_ANALYTICS_PROXY_OTLP_DOWNSTREAM_REFRESH_INTERVAL", "2m")
	require.Equal(t, 2*time.Minute, parse())
	require.Equal(t, 3*time.Minute, parse("-otlp-downstream-refresh-interval=3m"))
}

// The mapped refresh interval is validated when the downstream exporter is built.
func TestInitDownstreamExporter_RejectsUnusableRefreshInterval(t *testing.T) {
	cfg := &config.Config{}
	cfg.Ingester.OTLP.DownstreamAddress = "dns:///backends.test.:4317"
	cfg.Ingester.OTLP.DownstreamRefreshInterval = -time.Minute
	exp, err := initDownstreamExporter(cfg)
	require.ErrorContains(t, err, "refresh interval")
	require.Nil(t, exp)
}
