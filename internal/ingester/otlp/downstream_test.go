package otlp

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	mpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	assert.Len(t, cfg.LoadBalancingConfig, 1)
	assert.Contains(t, cfg.LoadBalancingConfig[0], "round_robin")

	// Verify method config is still present
	assert.Len(t, cfg.MethodConfig, 1)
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
	assert.Len(t, cfg.MethodConfig, 1)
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
	assert.Len(t, cfg.MethodConfig, 1)
}

type countingMetricsServer struct {
	metricspb.UnimplementedMetricsServiceServer
	calls atomic.Int32
}

func (s *countingMetricsServer) Export(context.Context, *metricspb.ExportMetricsServiceRequest) (*metricspb.ExportMetricsServiceResponse, error) {
	s.calls.Add(1)
	return nil, status.Error(codes.Unavailable, "downstream unavailable")
}

// TestForwarder_UnavailableAttemptsFollowRetryPolicy verifies a downstream that
// keeps answering Unavailable sees MaxAttempts calls per forward, not more.
func TestForwarder_UnavailableAttemptsFollowRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{{"small", 0}, {"over 256 KiB", 300 << 10}} {
		t.Run(tc.name, func(t *testing.T) { testUnavailableAttempts(t, tc.size) })
	}
}

func testUnavailableAttempts(t *testing.T, size int) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	counter := &countingMetricsServer{}
	metricspb.RegisterMetricsServiceServer(srv, counter)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	exp, err := NewOTLPExporter(lis.Addr().String(), "grpc", &ExporterOptions{
		Retry: RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"UNAVAILABLE"}},
	})
	require.NoError(t, err)
	defer func() { _ = exp.Close() }()

	f := &forwarder{exporter: exp, timeout: 5 * time.Second}
	req := &metricspb.ExportMetricsServiceRequest{}
	if size > 0 {
		req.ResourceMetrics = []*mpb.ResourceMetrics{{SchemaUrl: strings.Repeat("x", size)}}
	}
	err = f.forward(context.Background(), req)

	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.EqualValues(t, 2, counter.calls.Load())
}
