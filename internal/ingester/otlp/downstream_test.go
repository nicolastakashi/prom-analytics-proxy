package otlp

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	mpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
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

// TestForwarder_UnavailableAttemptsFollowRetryPolicy verifies a downstream that
// keeps answering Unavailable sees maxAttempts calls per forward, not more, and
// that ingester_exporter_retries_total counts the maxAttempts-1 retries, also
// when the downstream cannot be reached at all.
func TestForwarder_UnavailableAttemptsFollowRetryPolicy(t *testing.T) {
	t.Parallel()
	const maxAttempts = 2
	// Subtests run in sequence: they share the process-wide retries counter.
	for _, tc := range []struct {
		name        string
		size        int
		unreachable bool
	}{{name: "small"}, {name: "over 256 KiB", size: 300 << 10}, {name: "unreachable", unreachable: true}} {
		t.Run(tc.name, func(t *testing.T) {
			backend := startScriptedTCPBackend(t, failWith(codes.Unavailable))
			addr := backend.addr
			if tc.unreachable {
				lis, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				require.NoError(t, lis.Close())
				addr = lis.Addr().String()
			}

			exp, err := NewOTLPExporter(addr, &ExporterOptions{
				Retry: RetryPolicy{MaxAttempts: maxAttempts, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"UNAVAILABLE"}},
			})
			require.NoError(t, err)
			defer func() { _ = exp.Close() }()

			f := &forwarder{exporter: exp, timeout: 5 * time.Second}
			req := &metricspb.ExportMetricsServiceRequest{}
			if tc.size > 0 {
				req.ResourceMetrics = []*mpb.ResourceMetrics{{SchemaUrl: strings.Repeat("x", tc.size)}}
			}
			retries := metricValue(t, "ingester_exporter_retries_total", map[string]string{})
			err = f.forward(context.Background(), req)

			assert.Equal(t, codes.Unavailable, status.Code(err))
			if !tc.unreachable {
				assert.EqualValues(t, maxAttempts, backend.calls.Load())
			}
			assert.Equal(t, retries+maxAttempts-1, metricValue(t, "ingester_exporter_retries_total", map[string]string{}))
		})
	}
}

// TestForwarder_TimeoutEndsRetryWait verifies that when the forward timeout
// expires while the gRPC retry policy waits to retry, the forward returns
// DeadlineExceeded without another attempt.
func TestForwarder_TimeoutEndsRetryWait(t *testing.T) {
	t.Parallel()
	backend := startScriptedTCPBackend(t, failWith(codes.Unavailable))

	exp, err := NewOTLPExporter(backend.addr, &ExporterOptions{
		Retry: RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Minute, MaxBackoff: time.Minute, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"UNAVAILABLE"}},
	})
	require.NoError(t, err)
	defer func() { _ = exp.Close() }()

	f := &forwarder{exporter: exp, timeout: 200 * time.Millisecond}
	err = f.forward(context.Background(), &metricspb.ExportMetricsServiceRequest{})

	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	assert.EqualValues(t, 1, backend.calls.Load())
}

// refusingServer is an HTTP/2 server that refuses its first gRPC stream with
// RST_STREAM REFUSED_STREAM, which tells grpc-go the server never processed the
// request, and answers every later stream with an empty OK response.
type refusingServer struct {
	streams atomic.Int32
}

func (s *refusingServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if _, err := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); err != nil {
		return
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		return
	}
	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	writeHeaders := func(id uint32, endStream bool, fields ...string) error {
		hbuf.Reset()
		for i := 0; i < len(fields); i += 2 {
			_ = enc.WriteField(hpack.HeaderField{Name: fields[i], Value: fields[i+1]})
		}
		return fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, EndHeaders: true, EndStream: endStream, BlockFragment: hbuf.Bytes()})
	}
	reply := func(id uint32) error {
		if err := writeHeaders(id, false, ":status", "200", "content-type", "application/grpc"); err != nil {
			return err
		}
		// One uncompressed, zero-length message: an empty ExportMetricsServiceResponse.
		if err := fr.WriteData(id, false, make([]byte, 5)); err != nil {
			return err
		}
		return writeHeaders(id, true, "grpc-status", "0")
	}
	var refused uint32
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				err = fr.WriteSettingsAck()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				err = fr.WritePing(true, f.Data)
			}
		case *http2.HeadersFrame:
			if s.streams.Add(1) == 1 {
				refused = f.StreamID
				err = fr.WriteRSTStream(f.StreamID, http2.ErrCodeRefusedStream)
			} else if f.StreamEnded() {
				err = reply(f.StreamID)
			}
		case *http2.DataFrame:
			if f.StreamEnded() && f.StreamID != refused {
				err = reply(f.StreamID)
			}
		}
		if err != nil {
			return
		}
	}
}

// TestForwarder_TransparentRetryIsNotCounted verifies that a transparent retry,
// which grpc-go makes on its own when the server refuses a stream unprocessed,
// is not counted in ingester_exporter_retries_total.
func TestForwarder_TransparentRetryIsNotCounted(t *testing.T) {
	// Not parallel: it reads the process-wide retries counter, which the
	// parallel retry tests change.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()
	srv := &refusingServer{}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go srv.serve(conn)
		}
	}()

	// The refused stream fails with Unavailable, which this policy does not
	// retry: only a transparent retry can make the forward succeed.
	exp, err := NewOTLPExporter(lis.Addr().String(), &ExporterOptions{
		Retry: RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"RESOURCE_EXHAUSTED"}},
	})
	require.NoError(t, err)
	defer func() { _ = exp.Close() }()

	f := &forwarder{exporter: exp, timeout: 5 * time.Second}
	retries := metricValue(t, "ingester_exporter_retries_total", map[string]string{})
	err = f.forward(context.Background(), &metricspb.ExportMetricsServiceRequest{})

	require.NoError(t, err)
	assert.EqualValues(t, 2, srv.streams.Load(), "the refused stream should be retried transparently, once")
	assert.Equal(t, retries, metricValue(t, "ingester_exporter_retries_total", map[string]string{}))
}

// The refresh interval is off by default and set by its flag or env var; a flag overrides the env var.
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
	t.Parallel()
	cfg := &config.Config{}
	cfg.Ingester.OTLP.DownstreamAddress = "dns:///backends.test.:4317"
	cfg.Ingester.OTLP.DownstreamRefreshInterval = -time.Minute
	exp, err := initDownstreamExporter(cfg)
	require.ErrorContains(t, err, "refresh interval")
	require.Nil(t, exp)
}
