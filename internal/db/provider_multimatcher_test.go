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
// one query for name when its query holds the given selector references, and
// exclude another metric's query and one that only holds name as another
// selector reference's value.
func assertMetricReadsCountOnce(t *testing.T, b testBackend, name string, matchers ...map[string]string) {
	t.Helper()
	ctx := context.Background()
	p := b.newProvider(t)

	now := time.Now().UTC().Truncate(time.Minute)
	q := multiMatcherQuery(now, matchers...)
	q.Duration = 20 * time.Millisecond
	decoy := multiMatcherQuery(now, map[string]string{"job": name}, map[string]string{"__name__": "decoy_metric"})
	decoy.QueryParam = "decoy_query"
	mustInsertQueries(t, p, []Query{q, instantQuery(now, "other_metric"), decoy})

	tr := mustTimeRange(t, now.Add(-10*time.Minute), now.Add(10*time.Minute))

	res, err := p.GetQueriesBySerieName(ctx, QueriesBySerieNameParams{SerieName: name, TimeRange: tr, Page: 1, PageSize: 10})
	require.NoError(t, err, "GetQueriesBySerieName")
	assert.Equal(t, 1, res.Total, "GetQueriesBySerieName total")
	assert.Equal(t, []string{"multi_matcher_query"},
		keysOf(rowsOf[QueriesBySerieNameResult](t, res), func(r QueriesBySerieNameResult) string { return r.Query }))

	rate, err := p.GetQueryRate(ctx, tr, name, "")
	require.NoError(t, err, "GetQueryRate")
	require.NotNil(t, rate.SuccessTotal)
	require.NotNil(t, rate.ErrorTotal)
	assert.Equal(t, [2]int{1, 0}, [2]int{*rate.SuccessTotal, *rate.ErrorTotal}, "success, error totals")

	assert.Equal(t, []float64{20}, nonZeroTrendValues(t, p, tr, name, ""), "one bucket holding the query's duration")

	perf, err := p.GetMetricQueryPerformanceStatistics(ctx, name, tr)
	require.NoError(t, err, "GetMetricQueryPerformanceStatistics")
	require.NotNil(t, perf.TotalQueries)
	assert.Equal(t, 1, *perf.TotalQueries, "total queries")
}

// testMetricReadsCountNameFirstQueryOnce verifies a query selecting the metric
// first, with further selector references after it, is counted once.
func testMetricReadsCountNameFirstQueryOnce(t *testing.T, b testBackend) {
	assertMetricReadsCountOnce(t, b, "multi_metric", map[string]string{"__name__": "multi_metric"}, map[string]string{"job": "x"})
}

func TestPostgreSQL_MetricReads_CountNameFirstQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsCountNameFirstQueryOnce(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_CountNameFirstQueryOnce(t *testing.T) {
	t.Parallel()
	testMetricReadsCountNameFirstQueryOnce(t, sqliteTestBackend)
}

// testMetricReadsFindNameInAnyPosition verifies a query selecting the metric
// after other selector references is found, and counted once when it selects
// the metric more than once.
func testMetricReadsFindNameInAnyPosition(t *testing.T, b testBackend) {
	name := map[string]string{"__name__": "multi_metric"}
	for label, matchers := range map[string][]map[string]string{
		"second": {{"job": "x"}, name},
		"third":  {{"job": "x"}, {"env": "y"}, name},
		"twice":  {name, {"job": "x"}, name},
	} {
		t.Run(label, func(t *testing.T) {
			assertMetricReadsCountOnce(t, b, "multi_metric", matchers...)
		})
	}
}

func TestPostgreSQL_MetricReads_FindNameInAnyPosition(t *testing.T) {
	t.Parallel()
	testMetricReadsFindNameInAnyPosition(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_FindNameInAnyPosition(t *testing.T) {
	t.Parallel()
	testMetricReadsFindNameInAnyPosition(t, sqliteTestBackend)
}

// testMetricReadsFindEscapedName verifies a metric name holding quotes,
// backslashes and control characters is found by the metric-scoped reads.
func testMetricReadsFindEscapedName(t *testing.T, b testBackend) {
	name := "weird\"name<x>&y\\z\n\x7f"
	assertMetricReadsCountOnce(t, b, name, map[string]string{"__name__": name})
}

func TestPostgreSQL_MetricReads_FindEscapedName(t *testing.T) {
	t.Parallel()
	testMetricReadsFindEscapedName(t, postgreSQLTestBackend)
}

func TestSQLite_MetricReads_FindEscapedName(t *testing.T) {
	t.Parallel()
	testMetricReadsFindEscapedName(t, sqliteTestBackend)
}

// testRefreshCountsEachQueryOnce verifies query_count counts a query once for
// a metric, however many of its selectors select it.
func testRefreshCountsEachQueryOnce(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "repeated_metric", Type: "gauge", Help: "h"}})
	now := time.Now().UTC()
	repeated := map[string]string{"__name__": "repeated_metric"}
	// The queries share a timestamp, and two share their matchers too.
	at := now.Add(-time.Minute)
	mustInsertQueries(t, p, []Query{
		multiMatcherQuery(at, repeated, repeated),
		multiMatcherQuery(at, repeated, repeated),
		multiMatcherQuery(at, repeated, map[string]string{"__name__": "repeated_metric", "job": "x"}),
	})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Query: 3}, mustSummaryRow(t, b, p, "repeated_metric"))
}

func TestPostgreSQL_RefreshMetricsUsageSummary_CountsEachQueryOnce(t *testing.T) {
	t.Parallel()
	testRefreshCountsEachQueryOnce(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_CountsEachQueryOnce(t *testing.T) {
	t.Parallel()
	testRefreshCountsEachQueryOnce(t, sqliteTestBackend)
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

// testRefreshCreditsEverySelector verifies a query selecting several metrics
// credits each, with no rule or dashboard usage needed to count as used.
func testRefreshCreditsEverySelector(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "num_metric", Type: "counter", Help: "h"},
		{Name: "den_metric", Type: "counter", Help: "h"},
	})
	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{multiMatcherQuery(now.Add(-time.Minute),
		map[string]string{"__name__": "num_metric"}, map[string]string{"__name__": "den_metric"})})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	for _, name := range []string{"num_metric", "den_metric"} {
		assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, name), name)
		assert.False(t, summaryLastQueriedAt(t, p, name).IsZero(), "%s last_queried_at set", name)
	}
}

func TestPostgreSQL_RefreshMetricsUsageSummary_CreditsEverySelector(t *testing.T) {
	t.Parallel()
	testRefreshCreditsEverySelector(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_CreditsEverySelector(t *testing.T) {
	t.Parallel()
	testRefreshCreditsEverySelector(t, sqliteTestBackend)
}

// testRefreshCreditsNameInThirdPosition verifies a metric selected after two
// matchers without a name is credited.
func testRefreshCreditsNameInThirdPosition(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "late_metric", Type: "gauge", Help: "h"}})
	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{multiMatcherQuery(now.Add(-time.Minute),
		map[string]string{"job": "x"}, map[string]string{"env": "y"}, map[string]string{"__name__": "late_metric"})})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, "late_metric"))
	assert.False(t, summaryLastQueriedAt(t, p, "late_metric").IsZero(), "last_queried_at set")
}

func TestPostgreSQL_RefreshMetricsUsageSummary_CreditsNameInThirdPosition(t *testing.T) {
	t.Parallel()
	testRefreshCreditsNameInThirdPosition(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_CreditsNameInThirdPosition(t *testing.T) {
	t.Parallel()
	testRefreshCreditsNameInThirdPosition(t, sqliteTestBackend)
}

// testRefreshCountsQueriesAcrossShapes verifies a metric's count is the number
// of queries selecting it, whatever the position of its selector or the other
// metrics the same query selects.
func testRefreshCountsQueriesAcrossShapes(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "shared_metric", Type: "counter", Help: "h"},
		{Name: "partner_metric", Type: "counter", Help: "h"},
	})
	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{
		instantQuery(now.Add(-3*time.Minute), "shared_metric"),
		multiMatcherQuery(now.Add(-2*time.Minute),
			map[string]string{"__name__": "shared_metric"}, map[string]string{"__name__": "partner_metric"}),
		multiMatcherQuery(now.Add(-time.Minute),
			map[string]string{"job": "x"}, map[string]string{"__name__": "shared_metric"}),
	})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Query: 3}, mustSummaryRow(t, b, p, "shared_metric"), "shared_metric")
	assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, "partner_metric"), "partner_metric")
}

func TestPostgreSQL_RefreshMetricsUsageSummary_CountsQueriesAcrossShapes(t *testing.T) {
	t.Parallel()
	testRefreshCountsQueriesAcrossShapes(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_CountsQueriesAcrossShapes(t *testing.T) {
	t.Parallel()
	testRefreshCountsQueriesAcrossShapes(t, sqliteTestBackend)
}

// TestSQLite_MetricArgs_EncodingIsSubstringOfStoredLabelMatchers verifies the
// prefilter value for a name appears in the labelMatchers text Insert stores,
// for names JSON encoding escapes and for a non-ASCII name.
func TestSQLite_MetricArgs_EncodingIsSubstringOfStoredLabelMatchers(t *testing.T) {
	t.Parallel()
	p := sqliteTestBackend.newProvider(t)
	now := time.Now().UTC()

	names := []string{`quote"name`, `back\slash`, "less<than", "greater>than", "amp&ersand", "m\u00e9trique_\u65e5\u672c", "plain_name"}
	for i, name := range names {
		q := instantQuery(now, name)
		q.QueryParam = name
		mustInsertQueries(t, p, []Query{q})

		var stored string
		require.NoError(t, rawDB(p).QueryRowContext(context.Background(),
			`SELECT labelMatchers FROM queries WHERE queryParam = ?`, name).Scan(&stored), "name %d", i)
		encoded, ok := sqliteMetricArgs(name)[0].(string)
		require.True(t, ok)
		assert.Contains(t, stored, encoded, "stored labelMatchers holds the encoded name")
	}
}
