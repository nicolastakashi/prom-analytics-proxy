package db

import (
	"context"
	"fmt"
	"testing"
	"time"
)

const (
	benchCatalogSize = 1000
	benchInsertBatch = 500
	benchReadRows    = 100000
)

// benchBackends are the providers the benchmarks compare.
var benchBackends = []struct {
	name    string
	backend testBackend
}{
	{"postgresql", postgreSQLTestBackend},
	{"sqlite", sqliteTestBackend},
}

// benchSelectorCount is the number of selector references of query i: 60% one,
// 25% two, 10% three, 5% four.
func benchSelectorCount(i int) int {
	switch m := i % 20; {
	case m < 12:
		return 1
	case m < 17:
		return 2
	case m < 19:
		return 3
	default:
		return 4
	}
}

// benchMatchers derives query i's selector references: __name__ at k=0 and at
// each odd k, job at each even k above 0.
func benchMatchers(i int) LabelMatchers {
	n := benchSelectorCount(i)
	ms := make(LabelMatchers, 0, n)
	for k := range n {
		switch {
		case k%2 == 0 && k > 0:
			ms = append(ms, map[string]string{"job": fmt.Sprintf("job-%d", (i+k)%20)})
		default:
			ms = append(ms, map[string]string{"__name__": benchMetric((i*7 + k*13) % benchCatalogSize)})
		}
	}
	return ms
}

func benchMetric(i int) string { return fmt.Sprintf("bench_metric_%d", i) }

// seedBenchProvider fills p with a catalog of benchCatalogSize metrics and
// rows queries spread over the hour before now, in batches. It returns the
// range covering them.
func seedBenchProvider(b *testing.B, p Provider, rows int) TimeRange {
	b.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	items := make([]MetricCatalogItem, 0, benchCatalogSize)
	for i := range benchCatalogSize {
		items = append(items, MetricCatalogItem{Name: benchMetric(i), Type: "gauge", Help: "bench"})
	}
	mustUpsertCatalog(b, p, items)

	for start := 0; start < rows; start += benchInsertBatch {
		batch := make([]Query, 0, benchInsertBatch)
		for i := start; i < min(start+benchInsertBatch, rows); i++ {
			q := multiMatcherQuery(now.Add(-time.Duration(i%3600)*time.Second), benchMatchers(i)...)
			q.QueryParam = fmt.Sprintf("bench_query_%d", i%50)
			q.Fingerprint = fmt.Sprintf("fp-%d", i%50)
			q.Duration = time.Duration(1+i%100) * time.Millisecond
			batch = append(batch, q)
		}
		if err := p.Insert(ctx, batch); err != nil {
			b.Fatalf("Insert: %v", err)
		}
	}
	tr, err := NewTimeRange(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		b.Fatal(err)
	}
	return tr
}

// BenchmarkRefreshMetricsUsageSummary measures one refresh over a catalog of
// benchCatalogSize fresh metrics and the given number of query rows.
func BenchmarkRefreshMetricsUsageSummary(b *testing.B) {
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			for _, rows := range []int{10000, 100000} {
				b.Run(fmt.Sprintf("queries%d", rows), func(b *testing.B) {
					p := bb.backend.newProvider(b)
					tr := seedBenchProvider(b, p, rows)
					for b.Loop() {
						if err := p.RefreshMetricsUsageSummary(context.Background(), tr); err != nil {
							b.Fatalf("RefreshMetricsUsageSummary: %v", err)
						}
					}
				})
			}
		})
	}
}

// benchMetricReads measures each metric-scoped read over benchReadRows rows.
func benchMetricReads(b *testing.B, backend testBackend) {
	p := backend.newProvider(b)
	tr := seedBenchProvider(b, p, benchReadRows)
	ctx := context.Background()
	metric := benchMetric(0)

	reads := []struct {
		name string
		run  func() error
	}{
		{"GetQueriesBySerieName", func() error {
			_, err := p.GetQueriesBySerieName(ctx, QueriesBySerieNameParams{SerieName: metric, TimeRange: tr, Page: 1, PageSize: 10, SortBy: "avgDuration", SortOrder: "desc"})
			return err
		}},
		{"GetQueryRate", func() error {
			_, err := p.GetQueryRate(ctx, tr, metric, "")
			return err
		}},
		{"GetQueryLatencyTrends", func() error {
			_, err := p.GetQueryLatencyTrends(ctx, tr, metric, "")
			return err
		}},
		{"GetMetricQueryPerformanceStatistics", func() error {
			_, err := p.GetMetricQueryPerformanceStatistics(ctx, metric, tr)
			return err
		}},
	}
	for _, r := range reads {
		b.Run(r.name, func(b *testing.B) {
			for b.Loop() {
				if err := r.run(); err != nil {
					b.Fatalf("%s: %v", r.name, err)
				}
			}
		})
	}
}

// BenchmarkMetricReads measures the metric-scoped reads on each provider.
func BenchmarkMetricReads(b *testing.B) {
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) { benchMetricReads(b, bb.backend) })
	}
}
