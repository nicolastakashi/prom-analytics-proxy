package otlp

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/db"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1pb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// scriptedDependency is a dependency whose calls return what setAnswer
// scripts, counting those that reach it.
type scriptedDependency struct {
	calls atomic.Int64 // calls that reached the dependency

	scriptMu sync.Mutex
	answer   func(ctx context.Context) error
}

// setAnswer makes later calls return answer(ctx); nil: succeed.
func (d *scriptedDependency) setAnswer(answer func(ctx context.Context) error) {
	d.scriptMu.Lock()
	defer d.scriptMu.Unlock()
	d.answer = answer
}

// failWith makes later calls fail with err; nil: succeed.
func (d *scriptedDependency) failWith(err error) {
	d.setAnswer(func(context.Context) error { return err })
}

func (d *scriptedDependency) respond(ctx context.Context) error {
	d.calls.Add(1)
	d.scriptMu.Lock()
	answer := d.answer
	d.scriptMu.Unlock()
	if answer == nil {
		return nil
	}
	return answer(ctx)
}

// mostJitter draws the whole backoff as the delay.
func mostJitter(n int64) int64 { return n - 1 }

// fakeStore answers every usage lookup with no records and records each
// catalog upsert, failing it with err. It is safe for concurrent use.
type fakeStore struct {
	mu      sync.Mutex
	err     error
	upserts [][]db.MetricCatalogItem
}

func (s *fakeStore) GetSeriesMetadataByNames(context.Context, []string, string) ([]models.MetricMetadata, error) {
	return nil, nil
}

func (s *fakeStore) UpsertMetricsCatalog(_ context.Context, items []db.MetricCatalogItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upserts = append(s.upserts, items)
	return s.err
}

// setErr makes later upserts fail with err.
func (s *fakeStore) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *fakeStore) upsertedNames() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]string
	for _, items := range s.upserts {
		var names []string
		for _, item := range items {
			names = append(names, item.Name)
		}
		out = append(out, names)
	}
	return out
}

// metricsRequest returns an Export request carrying metrics.
func metricsRequest(metrics ...*metricsv1pb.Metric) *metricspb.ExportMetricsServiceRequest {
	return &metricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricsv1pb.ResourceMetrics{{
			ScopeMetrics: []*metricsv1pb.ScopeMetrics{{Metrics: metrics}},
		}},
	}
}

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
	return &metricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricsv1pb.ResourceMetrics{{SchemaUrl: strings.Repeat("a", n)}}}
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
