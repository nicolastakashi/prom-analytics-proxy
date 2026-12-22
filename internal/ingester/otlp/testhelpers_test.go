package otlp

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const mib = 1024 * 1024

// scriptedBackend answers Export through handler and counts calls. It is
// reached through lis, or through addr when started on a real TCP listener.
type scriptedBackend struct {
	metricspb.UnimplementedMetricsServiceServer
	handler func() (*metricspb.ExportMetricsServiceResponse, error)
	calls   atomic.Int64
	lis     *bufconn.Listener
	addr    string
	srv     *grpc.Server
}

func (b *scriptedBackend) Export(context.Context, *metricspb.ExportMetricsServiceRequest) (*metricspb.ExportMetricsServiceResponse, error) {
	b.calls.Add(1)
	return b.handler()
}

func (b *scriptedBackend) serve(t *testing.T, lis net.Listener) {
	b.srv = grpc.NewServer(grpc.MaxRecvMsgSize(64 * mib))
	metricspb.RegisterMetricsServiceServer(b.srv, b)
	go func() { _ = b.srv.Serve(lis) }()
	t.Cleanup(b.srv.Stop)
}

// startScriptedBackend serves handler on an in-memory listener.
func startScriptedBackend(t *testing.T, handler func() (*metricspb.ExportMetricsServiceResponse, error)) *scriptedBackend {
	t.Helper()
	b := &scriptedBackend{handler: handler, lis: bufconn.Listen(1 << 16)}
	b.serve(t, b.lis)
	return b
}

func ok() (*metricspb.ExportMetricsServiceResponse, error) {
	return &metricspb.ExportMetricsServiceResponse{}, nil
}

func failWith(c codes.Code) func() (*metricspb.ExportMetricsServiceResponse, error) {
	return func() (*metricspb.ExportMetricsServiceResponse, error) { return nil, status.Error(c, "scripted") }
}

func requestOfSize(n int) *metricspb.ExportMetricsServiceRequest {
	return &metricspb.ExportMetricsServiceRequest{ResourceMetrics: []*resourcepb.ResourceMetrics{{SchemaUrl: strings.Repeat("a", n)}}}
}

func export(exp MetricsExporter, req *metricspb.ExportMetricsServiceRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exp.Export(ctx, req)
}

// dialBufconnBy routes each dial to the listener pick returns for its address.
func dialBufconnBy(pick func(addr string) (*bufconn.Listener, error)) grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		lis, err := pick(addr)
		if err != nil {
			return nil, err
		}
		return lis.DialContext(ctx)
	})
}

// exportEvery exports an empty request every period for span, each call bounded
// by perCall, and returns how many failed. It sleeps, so it suits a synctest bubble.
func exportEvery(exp MetricsExporter, period, span, perCall time.Duration) (failed int) {
	for end := time.Now().Add(span); time.Now().Before(end); time.Sleep(period) {
		ctx, cancel := context.WithTimeout(context.Background(), perCall)
		if exp.Export(ctx, &metricspb.ExportMetricsServiceRequest{}) != nil {
			failed++
		}
		cancel()
	}
	return failed
}

// closeConnOnCleanup closes exp's connection directly, so a faulty Close fails
// its own test instead of leaking goroutines that crash the enclosing synctest bubble.
func closeConnOnCleanup(t *testing.T, exp MetricsExporter) {
	t.Helper()
	t.Cleanup(func() { _ = exp.(*otlpExporter).conn.Close() })
}
