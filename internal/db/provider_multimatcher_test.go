package db

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonZeroTrendValues returns the non-zero GetQueryLatencyTrends values for
// metric and fingerprint.
func nonZeroTrendValues(t *testing.T, p Provider, tr TimeRange, metric, fingerprint string) []float64 {
	t.Helper()
	trends, err := p.GetQueryLatencyTrends(context.Background(), tr, metric, fingerprint)
	require.NoError(t, err, "GetQueryLatencyTrends")
	var vals []float64
	for _, r := range trends {
		if r.Value != 0 {
			vals = append(vals, r.Value)
		}
	}
	return vals
}

// assertMetricReadsCountOnce verifies the metric-scoped reads count exactly
// one query for multi_metric when its query holds the given selector
// references, and exclude another metric's query.
func assertMetricReadsCountOnce(t *testing.T, b testBackend, matchers ...map[string]string) {
	t.Helper()
	ctx := context.Background()
	p := b.newProvider(t)

	now := time.Now().UTC().Truncate(time.Minute)
	q := multiMatcherQuery(now, matchers...)
	q.Duration = 20 * time.Millisecond
	mustInsertQueries(t, p, []Query{q, instantQuery(now, "other_metric")})

	tr := mustTimeRange(t, now.Add(-10*time.Minute), now.Add(10*time.Minute))

	res, err := p.GetQueriesBySerieName(ctx, QueriesBySerieNameParams{SerieName: "multi_metric", TimeRange: tr, Page: 1, PageSize: 10})
	require.NoError(t, err, "GetQueriesBySerieName")
	assert.Equal(t, 1, res.Total, "GetQueriesBySerieName total")
	assert.Equal(t, []string{"multi_matcher_query"},
		keysOf(rowsOf[QueriesBySerieNameResult](t, res), func(r QueriesBySerieNameResult) string { return r.Query }))

	rate, err := p.GetQueryRate(ctx, tr, "multi_metric", "")
	require.NoError(t, err, "GetQueryRate")
	require.NotNil(t, rate.SuccessTotal)
	require.NotNil(t, rate.ErrorTotal)
	assert.Equal(t, [2]int{1, 0}, [2]int{*rate.SuccessTotal, *rate.ErrorTotal}, "success, error totals")

	assert.Equal(t, []float64{20}, nonZeroTrendValues(t, p, tr, "multi_metric", ""), "one bucket holding the query's duration")

	perf, err := p.GetMetricQueryPerformanceStatistics(ctx, "multi_metric", tr)
	require.NoError(t, err, "GetMetricQueryPerformanceStatistics")
	require.NotNil(t, perf.TotalQueries)
	assert.Equal(t, 1, *perf.TotalQueries, "total queries")
}

// testMetricReadsCountNameFirstQueryOnce verifies a query selecting the metric
// first, with further selector references after it, is counted once.
func testMetricReadsCountNameFirstQueryOnce(t *testing.T, b testBackend) {
	assertMetricReadsCountOnce(t, b, map[string]string{"__name__": "multi_metric"}, map[string]string{"job": "x"})
}

func TestPostgreSQL_MetricReads_CountNameFirstQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsCountNameFirstQueryOnce(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_CountNameFirstQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsCountNameFirstQueryOnce(t, sqliteTestBackend)
}

// TestPostgreSQL_MetricReads_FindNameInAnyPosition verifies a query selecting
// the metric after other selector references is found.
func TestPostgreSQL_MetricReads_FindNameInAnyPosition(t *testing.T) {
	t.Parallel()
	assertMetricReadsCountOnce(t, postgreSQLTestBackend, map[string]string{"job": "x"}, map[string]string{"__name__": "multi_metric"})
}

// testRefreshCountsRepeatedNameOnce verifies a metric selected twice by one
// query is credited one query.
func testRefreshCountsRepeatedNameOnce(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "repeated_metric", Type: "gauge", Help: "h"}})
	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{multiMatcherQuery(now.Add(-time.Minute),
		map[string]string{"__name__": "repeated_metric"}, map[string]string{"__name__": "repeated_metric"})})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, "repeated_metric"))
}

func TestPostgreSQL_RefreshMetricsUsageSummary_CountsRepeatedNameOnce(t *testing.T) {
	t.Parallel()
	testRefreshCountsRepeatedNameOnce(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_CountsRepeatedNameOnce(t *testing.T) {
	t.Parallel()
	testRefreshCountsRepeatedNameOnce(t, sqliteTestBackend)
}

// testMetricReadsAverageEachQueryOnce verifies the metric-scoped latency
// reads average each query row once, however many selector references it holds.
func testMetricReadsAverageEachQueryOnce(t *testing.T, b testBackend) {
	ctx := context.Background()
	p := b.newProvider(t)

	now := time.Now().UTC().Truncate(time.Minute)
	one := multiMatcherQuery(now, map[string]string{"__name__": "m"})
	one.Duration = 10 * time.Millisecond
	two := multiMatcherQuery(now, map[string]string{"__name__": "m"}, map[string]string{"job": "x"})
	two.Duration = 40 * time.Millisecond
	mustInsertQueries(t, p, []Query{one, two})

	tr := mustTimeRange(t, now.Add(-10*time.Minute), now.Add(10*time.Minute))

	res, err := p.GetQueriesBySerieName(ctx, QueriesBySerieNameParams{SerieName: "m", TimeRange: tr, Page: 1, PageSize: 10})
	require.NoError(t, err, "GetQueriesBySerieName")
	rows := rowsOf[QueriesBySerieNameResult](t, res)
	require.Len(t, rows, 1, "one row per query string")
	assert.Equal(t, 25.0, rows[0].AvgDuration, "GetQueriesBySerieName average duration")

	assert.Equal(t, []float64{25}, nonZeroTrendValues(t, p, tr, "m", ""), "one bucket averaging both queries")
}

func TestPostgreSQL_MetricReads_AverageEachQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsAverageEachQueryOnce(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_AverageEachQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsAverageEachQueryOnce(t, sqliteTestBackend)
}

// testMetricReadsFilterByFingerprint verifies the rate and latency reads scoped
// to a metric and a fingerprint see only that fingerprint's queries.
func testMetricReadsFilterByFingerprint(t *testing.T, b testBackend) {
	ctx := context.Background()
	p := b.newProvider(t)

	now := time.Now().UTC().Truncate(time.Minute)
	a := instantQuery(now, "fp_metric")
	a.Fingerprint, a.Duration = "fp-a", 10*time.Millisecond
	other := instantQuery(now, "fp_metric")
	other.Fingerprint, other.Duration = "fp-b", 30*time.Millisecond
	mustInsertQueries(t, p, []Query{a, other})

	tr := mustTimeRange(t, now.Add(-10*time.Minute), now.Add(10*time.Minute))

	rate, err := p.GetQueryRate(ctx, tr, "fp_metric", "fp-a")
	require.NoError(t, err, "GetQueryRate")
	require.NotNil(t, rate.SuccessTotal)
	require.NotNil(t, rate.ErrorTotal)
	assert.Equal(t, [2]int{1, 0}, [2]int{*rate.SuccessTotal, *rate.ErrorTotal}, "success, error totals")

	assert.Equal(t, []float64{10}, nonZeroTrendValues(t, p, tr, "fp_metric", "fp-a"))
}

func TestPostgreSQL_MetricReads_FilterByFingerprint(t *testing.T) {
	t.Parallel()
	testMetricReadsFilterByFingerprint(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_FilterByFingerprint(t *testing.T) {
	t.Parallel()
	testMetricReadsFilterByFingerprint(t, sqliteTestBackend)
}
