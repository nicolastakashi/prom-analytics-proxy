package otlp

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/db"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1pb "go.opentelemetry.io/proto/otlp/metrics/v1"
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
func metricsRequest(metrics ...*metricsv1pb.Metric) *colmetricspb.ExportMetricsServiceRequest {
	return &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricsv1pb.ResourceMetrics{{
			ScopeMetrics: []*metricsv1pb.ScopeMetrics{{Metrics: metrics}},
		}},
	}
}
