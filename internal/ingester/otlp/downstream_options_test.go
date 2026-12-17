package otlp

import (
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/stretchr/testify/require"
)

// exporterTo is an exporter, built with opts, whose connections reach b.
func exporterTo(t *testing.T, b *scriptedBackend, opts *ExporterOptions) MetricsExporter {
	t.Helper()
	opts.dialOptions = []grpc.DialOption{dialBufconn(b.lis)}
	exp, err := NewOTLPExporter("passthrough:///backend", opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exp.Close() })
	return exp
}

func TestNewOTLPExporter_MaxSendMsgSizeOverrideRejectsLargerRequests(t *testing.T) {
	b := startScriptedBackend(t, ok)
	exp := exporterTo(t, b, &ExporterOptions{MaxSendMsgSizeBytes: 1000})
	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(2000))))
	require.Zero(t, b.calls.Load())
	require.NoError(t, export(exp, requestOfSize(500)))
}

func TestNewOTLPExporter_ZeroMaxSendMsgSizeKeepsTenMiBDefault(t *testing.T) {
	b := startScriptedBackend(t, ok)
	exp := exporterTo(t, b, &ExporterOptions{})
	require.NoError(t, export(exp, requestOfSize(5*mib)))
	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(11*mib))))
}

func TestNewOTLPExporter_MaxRecvMsgSizeOverrideRejectsLargerResponses(t *testing.T) {
	b := startScriptedBackend(t, responseOfSize(2000))
	exp := exporterTo(t, b, &ExporterOptions{MaxRecvMsgSizeBytes: 1000})
	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(1))))
}

func TestNewOTLPExporter_ZeroMaxRecvMsgSizeKeepsTenMiBDefault(t *testing.T) {
	b := startScriptedBackend(t, responseOfSize(5*mib))
	exp := exporterTo(t, b, &ExporterOptions{})
	require.NoError(t, export(exp, requestOfSize(1)))
}

func TestNewOTLPExporter_RetryMaxAttemptsOverride(t *testing.T) {
	b := startScriptedBackend(t, failWith(codes.Unavailable))
	exp := exporterTo(t, b, &ExporterOptions{Retry: RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}})
	require.Equal(t, codes.Unavailable, status.Code(export(exp, requestOfSize(1))))
	require.EqualValues(t, 3, b.calls.Load())
}

func TestNewOTLPExporter_ZeroRetryKeepsTwoAttemptsOnUnavailable(t *testing.T) {
	b := startScriptedBackend(t, failWith(codes.Unavailable))
	exp := exporterTo(t, b, &ExporterOptions{})
	require.Equal(t, codes.Unavailable, status.Code(export(exp, requestOfSize(1))))
	require.EqualValues(t, 2, b.calls.Load())
}

func TestNewOTLPExporter_RetryableStatusCodesOverride(t *testing.T) {
	b := startScriptedBackend(t, failWith(codes.ResourceExhausted))
	exp := exporterTo(t, b, &ExporterOptions{Retry: RetryPolicy{RetryableStatusCodes: []string{"RESOURCE_EXHAUSTED"}, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}})
	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(1))))
	require.EqualValues(t, 2, b.calls.Load())
}

func TestNewOTLPExporter_DefaultDoesNotRetryOtherCodes(t *testing.T) {
	b := startScriptedBackend(t, failWith(codes.ResourceExhausted))
	exp := exporterTo(t, b, &ExporterOptions{})
	require.Equal(t, codes.ResourceExhausted, status.Code(export(exp, requestOfSize(1))))
	require.EqualValues(t, 1, b.calls.Load())
}

func TestNewOTLPExporter_NonFiniteBackoffMultiplierIsRejected(t *testing.T) {
	_, err := NewOTLPExporter("passthrough:///backend", &ExporterOptions{Retry: RetryPolicy{BackoffMultiplier: math.Inf(1)}})
	require.Error(t, err)
}

// Backoff and connect settings shape timing only, so the merge is checked directly.
func TestMergeExporterOptions_OverridesTimingFields(t *testing.T) {
	got := mergeExporterOptions(&ExporterOptions{
		Retry:             RetryPolicy{InitialBackoff: 3 * time.Second, MaxBackoff: 4 * time.Second, BackoffMultiplier: 2.5},
		ConnectMinTimeout: 5 * time.Second,
		ConnectBaseDelay:  6 * time.Second,
		ConnectMaxDelay:   7 * time.Second,
		ConnectMultiplier: 3.5,
	})
	require.Equal(t, 3*time.Second, got.Retry.InitialBackoff)
	require.Equal(t, 4*time.Second, got.Retry.MaxBackoff)
	require.Equal(t, 2.5, got.Retry.BackoffMultiplier)
	require.Equal(t, 5*time.Second, got.ConnectMinTimeout)
	require.Equal(t, 6*time.Second, got.ConnectBaseDelay)
	require.Equal(t, 7*time.Second, got.ConnectMaxDelay)
	require.Equal(t, 3.5, got.ConnectMultiplier)
}

func TestMergeExporterOptions_ZeroValuesKeepDefaults(t *testing.T) {
	want := ExporterOptions{
		Retry:               RetryPolicy{MaxAttempts: 2, InitialBackoff: 250 * time.Millisecond, MaxBackoff: time.Second, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"UNAVAILABLE"}},
		MaxSendMsgSizeBytes: 10 * mib,
		MaxRecvMsgSizeBytes: 10 * mib,
		ConnectMinTimeout:   500 * time.Millisecond,
		ConnectBaseDelay:    250 * time.Millisecond,
		ConnectMaxDelay:     5 * time.Second,
		ConnectMultiplier:   1.6,
	}
	require.Equal(t, want, mergeExporterOptions(&ExporterOptions{}))
	require.Equal(t, want, mergeExporterOptions(nil))
}

func TestMergeExporterOptions_SendAndRecvSizesLandInTheirOwnFields(t *testing.T) {
	got := mergeExporterOptions(&ExporterOptions{MaxSendMsgSizeBytes: 111, MaxRecvMsgSizeBytes: 222})
	require.Equal(t, 111, got.MaxSendMsgSizeBytes)
	require.Equal(t, 222, got.MaxRecvMsgSizeBytes)
}

func responseOfSize(n int) func() (*metricspb.ExportMetricsServiceResponse, error) {
	return func() (*metricspb.ExportMetricsServiceResponse, error) {
		return &metricspb.ExportMetricsServiceResponse{PartialSuccess: &metricspb.ExportMetricsPartialSuccess{ErrorMessage: strings.Repeat("a", n)}}, nil
	}
}

// dialBufconn routes every dial to lis.
func dialBufconn(lis *bufconn.Listener) grpc.DialOption {
	return dialBufconnBy(func(string) (*bufconn.Listener, error) { return lis, nil })
}

// A DNS target, named with or without the scheme, rejects at construction a
// refresh interval below grpc's 30s minimum interval between lookups.
func TestNewOTLPExporter_RejectsRefreshIntervalBelowFloorForDNSTarget(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"dns:///backends.test.:4317", "dns://127.0.0.1:53/backends.test.:4317", "backends.test.:4317", "localhost:4317"} {
		for _, interval := range []time.Duration{time.Second, 29 * time.Second} {
			exp, err := NewOTLPExporter(endpoint, &ExporterOptions{RefreshInterval: interval})
			require.EqualError(t, err, "downstream refresh interval "+interval.String()+" must be 0 or at least 30s", endpoint)
			require.Nil(t, exp, endpoint)
		}
		exp, err := NewOTLPExporter(endpoint, &ExporterOptions{RefreshInterval: 30 * time.Second})
		require.NoError(t, err, endpoint)
		require.NoError(t, exp.Close())
	}
}

// A target that is not DNS accepts any non-negative refresh interval.
func TestNewOTLPExporter_AcceptsShortRefreshIntervalForNonDNSTarget(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"passthrough:///backends.test:4317", "unix:///tmp/otlp.sock"} {
		exp, err := NewOTLPExporter(endpoint, &ExporterOptions{RefreshInterval: time.Second})
		require.NoError(t, err, endpoint)
		require.NoError(t, exp.Close())
	}
}

// A negative refresh interval is rejected at construction for every target.
func TestNewOTLPExporter_RejectsNegativeRefreshInterval(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"dns:///backends.test.:4317", "backends.test.:4317", "passthrough:///backends.test:4317", "unix:///tmp/otlp.sock"} {
		exp, err := NewOTLPExporter(endpoint, &ExporterOptions{RefreshInterval: -time.Second})
		require.EqualError(t, err, "downstream refresh interval -1s must be 0 or at least 30s", endpoint)
		require.Nil(t, exp, endpoint)
	}
}

// A construction rejected for its refresh interval leaves no goroutine behind.
// Not parallel: counts process-wide goroutines.
func TestNewOTLPExporter_RejectedRefreshIntervalLeaksNoGoroutines(t *testing.T) {
	const rejections = 100
	before := runtime.NumGoroutine()
	for range rejections {
		_, err := NewOTLPExporter("dns:///backends.test.:4317", &ExporterOptions{RefreshInterval: time.Second})
		require.Error(t, err)
	}
	// A leak keeps at least one goroutine per rejection; the margin absorbs unrelated ones.
	require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+rejections/2 }, 5*time.Second, 10*time.Millisecond)
}
