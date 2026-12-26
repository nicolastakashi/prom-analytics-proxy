package db

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testHistogramSummaryMetricsCatalog verifies histogram and summary
// component series are stored with their types and filtered by type.
func testHistogramSummaryMetricsCatalog(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	histogramItems := []MetricCatalogItem{
		{Name: "access_evaluation_duration_bucket", Type: "histogram_bucket", Help: "Access evaluation duration (histogram buckets)", Unit: "seconds"},
		{Name: "access_evaluation_duration_count", Type: "histogram_count", Help: "Access evaluation duration (histogram count)", Unit: ""},
		{Name: "access_evaluation_duration_sum", Type: "histogram_sum", Help: "Access evaluation duration (histogram sum)", Unit: "seconds"},
	}

	summaryItems := []MetricCatalogItem{
		{Name: "request_latency", Type: "summary", Help: "Request latency", Unit: "seconds"},
		{Name: "request_latency_count", Type: "summary_count", Help: "Request latency (summary count)", Unit: ""},
		{Name: "request_latency_sum", Type: "summary_sum", Help: "Request latency (summary sum)", Unit: "seconds"},
	}

	mustUpsertCatalog(t, p, append(histogramItems, summaryItems...))

	typesOf := func(items []MetricCatalogItem) map[string]string {
		out := map[string]string{}
		for _, m := range items {
			out[m.Name] = m.Type
		}
		return out
	}
	listed := func(typ string) map[string]string {
		res, err := p.GetSeriesMetadata(context.Background(), SeriesMetadataParams{Page: 1, PageSize: 10, SortBy: "name", SortOrder: "asc", Type: typ})
		require.NoError(t, err, "GetSeriesMetadata %s", typ)
		rows := rowsOf[models.MetricMetadata](t, res)
		assert.Equal(t, len(rows), res.Total, "%s: Total", typ)
		out := map[string]string{}
		for _, m := range rows {
			out[m.Name] = m.Type
		}
		return out
	}
	assert.Equal(t, typesOf(append(histogramItems, summaryItems...)), listed("all"))
	assert.Equal(t, typesOf(histogramItems), listed("histogram"))
	assert.Equal(t, typesOf(summaryItems), listed("summary"))
}

func TestPostgreSQL_HistogramSummaryMetricsCatalog(t *testing.T) {
	t.Parallel()
	testHistogramSummaryMetricsCatalog(t, postgreSQLTestBackend)
}

func TestSQLite_HistogramSummaryMetricsCatalog(t *testing.T) {
	t.Parallel()
	testHistogramSummaryMetricsCatalog(t, sqliteTestBackend)
}

func testMetricsJobIndexAndListJobs(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertJobIndex(t, p, []MetricJobIndexItem{
		{Name: "up", Job: "prometheus"},
		{Name: "up", Job: "node"},
		{Name: "process_cpu_seconds_total", Job: "node"},
	})

	jobs, err := p.ListJobs(context.Background())
	assert.NoError(t, err, "ListJobs")
	assert.ElementsMatch(t, []string{"node", "prometheus"}, jobs)
}

func TestPostgreSQL_MetricsJobIndex_And_ListJobs(t *testing.T) {
	t.Parallel()
	testMetricsJobIndexAndListJobs(t, postgreSQLTestBackend)
}

func TestSQLite_MetricsJobIndex_And_ListJobs(t *testing.T) {
	t.Parallel()
	testMetricsJobIndexAndListJobs(t, sqliteTestBackend)
}

// testUpsertMetricsCatalogCreatesDefaultUnusedSummaryRow verifies every
// catalog row has a zero-count metrics_usage_summary row before any refresh,
// and that this placeholder is not is_unused: never evaluated is distinct from
// confirmed unused. See
// https://github.com/nicolastakashi/prom-analytics-proxy/issues/570.
func testUpsertMetricsCatalogCreatesDefaultUnusedSummaryRow(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "metric_a", Type: "gauge", Help: "a"},
		{Name: "metric_b", Type: "counter", Help: "b"},
	})

	for _, name := range []string{"metric_a", "metric_b"} {
		assert.Equal(t, summaryRow{}, mustSummaryRow(t, b, p, name), name)
	}
}

func TestPostgreSQL_UpsertMetricsCatalog_CreatesDefaultUnusedSummaryRow(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogCreatesDefaultUnusedSummaryRow(t, postgreSQLTestBackend)
}

func TestSQLite_UpsertMetricsCatalog_CreatesDefaultUnusedSummaryRow(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogCreatesDefaultUnusedSummaryRow(t, sqliteTestBackend)
}

func testRefreshMetricsUsageSummaryAndGetSeriesMetadata(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "up", Type: "gauge", Help: "up metric"}})
	mustUpsertJobIndex(t, p, []MetricJobIndexItem{{Name: "up", Job: "prometheus"}})

	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{instantQuery(now.Add(-5*time.Minute), "up")})
	mustInsertRules(t, p, []RulesUsage{{
		Serie:      "up",
		GroupName:  "default",
		Name:       "up_alert",
		Expression: "up == 0",
		Kind:       string(RuleUsageKindAlert),
		Labels:     []string{"severity"},
		CreatedAt:  now.Add(-10 * time.Minute),
	}})
	mustInsertDashboards(t, p, []DashboardUsage{{
		Id:        "dash1",
		Serie:     "up",
		Name:      "Up Overview",
		URL:       "http://example/d/dash1",
		CreatedAt: now.Add(-15 * time.Minute),
	}})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), presenceWindow(t, now.Add(-1*time.Hour))))
	assert.Equal(t, summaryRow{Alert: 1, Dashboard: 1, Query: 1}, mustSummaryRow(t, b, p, "up"))

	res, err := p.GetSeriesMetadata(context.Background(), SeriesMetadataParams{
		Page:      1,
		PageSize:  10,
		SortBy:    "name",
		SortOrder: "asc",
		Filter:    "up",
		Type:      "all",
		Job:       "prometheus",
	})
	require.NoError(t, err, "GetSeriesMetadata")
	assert.Equal(t, 1, res.Total)
	data := rowsOf[models.MetricMetadata](t, res)
	require.Len(t, data, 1)
	assert.Equal(t, [4]int{1, 0, 1, 1}, [4]int{data[0].AlertCount, data[0].RecordCount, data[0].DashboardCount, data[0].QueryCount},
		"alert, record, dashboard, query counts")
	lastQueried, err := time.Parse(time.RFC3339, data[0].LastQueriedAt)
	require.NoError(t, err, "LastQueriedAt %q", data[0].LastQueriedAt)
	assert.WithinDuration(t, now.Add(-5*time.Minute), lastQueried, time.Second)
}

func TestPostgreSQL_RefreshMetricsUsageSummary_And_GetSeriesMetadata(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryAndGetSeriesMetadata(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_And_GetSeriesMetadata(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryAndGetSeriesMetadata(t, sqliteTestBackend)
}

// testRefreshMetricsUsageSummaryExcludesStaleCatalogRows verifies a refresh
// skips catalog rows whose last_synced_at is outside the window, even when
// usage evidence falls inside it: they keep their previous summary. See
// https://github.com/nicolastakashi/prom-analytics-proxy/issues/579.
func testRefreshMetricsUsageSummaryExcludesStaleCatalogRows(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "fresh_metric", Type: "gauge", Help: "still scraped"},
		{Name: "stale_metric", Type: "gauge", Help: "no longer scraped"},
	})

	b.markCatalogStale(t, p, "stale_metric")

	now := time.Now().UTC()
	// Usage evidence for BOTH metrics, inside the refresh window below - if
	// the catalog-freshness filter didn't exist, both would come out used.
	mustInsertQueries(t, p, []Query{
		instantQuery(now.Add(-time.Minute), "fresh_metric"),
		instantQuery(now.Add(-time.Minute), "stale_metric"),
	})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	fresh := mustSummaryRow(t, b, p, "fresh_metric")
	assert.Greater(t, fresh.Query, 0, "fresh_metric should have been recomputed with real usage")
	assert.False(t, fresh.Unused, "fresh_metric should be marked used")

	stale := mustSummaryRow(t, b, p, "stale_metric")
	assert.Equal(t, summaryRow{Alert: 0, Record: 0, Dashboard: 0, Query: 0, Unused: false}, stale,
		"stale_metric's summary should remain untouched at its placeholder values - got %+v", stale)
}

func TestPostgreSQL_RefreshMetricsUsageSummary_ExcludesStaleCatalogRows(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryExcludesStaleCatalogRows(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_ExcludesStaleCatalogRows(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryExcludesStaleCatalogRows(t, sqliteTestBackend)
}

// testRefreshMetricsUsageSummaryExcludesOutOfWindowRulesUsage verifies a rule
// whose presence window falls outside the refresh's TimeRange does not count
// toward alert_count/record_count.
func testRefreshMetricsUsageSummaryExcludesOutOfWindowRulesUsage(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "in_window_metric", Type: "gauge", Help: "actively alerting"},
		{Name: "out_of_window_metric", Type: "gauge", Help: "alert retired long ago"},
	})
	mustInsertRules(t, p, []RulesUsage{
		{Serie: "in_window_metric", GroupName: "g", Name: "a1", Expression: "e", Kind: string(RuleUsageKindAlert), Labels: []string{"l"}},
		{Serie: "out_of_window_metric", GroupName: "g", Name: "a2", Expression: "e", Kind: string(RuleUsageKindAlert), Labels: []string{"l"}},
	})

	b.retireUsage(t, p, "RulesUsage", "serie", "out_of_window_metric")

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), presenceWindow(t, time.Now().UTC().AddDate(0, 0, -30))))

	inWindow := mustSummaryRow(t, b, p, "in_window_metric")
	assert.Equal(t, summaryRow{Alert: 1, Record: 0, Dashboard: 0, Query: 0, Unused: false}, inWindow,
		"in_window_metric's alert rule falls inside the refresh window and must be counted - got %+v", inWindow)

	outOfWindow := mustSummaryRow(t, b, p, "out_of_window_metric")
	assert.Equal(t, summaryRow{Alert: 0, Record: 0, Dashboard: 0, Query: 0, Unused: true}, outOfWindow,
		"out_of_window_metric's rule presence ended before the refresh window started, so it must not be counted as used - got %+v", outOfWindow)
}

func TestPostgreSQL_RefreshMetricsUsageSummary_ExcludesOutOfWindowRulesUsage(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryExcludesOutOfWindowRulesUsage(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_ExcludesOutOfWindowRulesUsage(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryExcludesOutOfWindowRulesUsage(t, sqliteTestBackend)
}

func testGetSeriesMetadataUsageFilters(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "used_metric", Type: "gauge", Help: "used metric"},
		{Name: "unused_metric", Type: "gauge", Help: "unused metric"},
	})
	mustInsertQueries(t, p, []Query{instantQuery(now.Add(-5*time.Minute), "used_metric")})

	assert.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-1*time.Hour), now)))
	// Catalogued after the only refresh run: never evaluated, so not unused.
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "never_evaluated_metric", Type: "gauge", Help: "never evaluated metric"}})

	tests := []struct {
		name      string
		usage     string
		wantNames []string
	}{
		{name: "all metrics", usage: SeriesMetadataUsageAll, wantNames: []string{"never_evaluated_metric", "unused_metric", "used_metric"}},
		{name: "used metrics", usage: SeriesMetadataUsageUsed, wantNames: []string{"used_metric"}},
		{name: "unused metrics", usage: SeriesMetadataUsageUnused, wantNames: []string{"unused_metric"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := p.GetSeriesMetadata(context.Background(), SeriesMetadataParams{
				Page: 1, PageSize: 10, SortBy: "name", SortOrder: "asc", Type: "all", Usage: tt.usage,
			})
			require.NoError(t, err, "GetSeriesMetadata")
			names := keysOf(rowsOf[models.MetricMetadata](t, res), func(m models.MetricMetadata) string { return m.Name })
			assert.ElementsMatch(t, tt.wantNames, names)
		})
	}
}

func TestPostgreSQL_GetSeriesMetadata_UsageFilters(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataUsageFilters(t, postgreSQLTestBackend)
}

func TestSQLite_GetSeriesMetadata_UsageFilters(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataUsageFilters(t, sqliteTestBackend)
}

// testGetSeriesMetadataByNamesPopulatesIsUnused verifies IsUnused reflects
// metrics_usage_summary.is_unused rather than the four usage counts, which
// cannot distinguish confirmed zero usage from never evaluated.
func testGetSeriesMetadataByNamesPopulatesIsUnused(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "evaluated_unused_metric", Type: "gauge", Help: "evaluated, confirmed unused"},
	})
	// No usage anywhere: the refresh confirms it unused.
	assert.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-1*time.Hour), now)))

	// Catalogued after the only refresh run: never evaluated.
	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "fresh_metric", Type: "gauge", Help: "never evaluated"},
	})

	results, err := p.GetSeriesMetadataByNames(context.Background(), []string{"evaluated_unused_metric", "fresh_metric"}, "")
	assert.NoError(t, err, "GetSeriesMetadataByNames")

	byName := make(map[string]models.MetricMetadata, len(results))
	for _, mm := range results {
		byName[mm.Name] = mm
	}

	if assert.Contains(t, byName, "evaluated_unused_metric") {
		assert.True(t, byName["evaluated_unused_metric"].IsUnused, "a metric confirmed unused by RefreshMetricsUsageSummary must report IsUnused=true")
	}
	if assert.Contains(t, byName, "fresh_metric") {
		assert.False(t, byName["fresh_metric"].IsUnused, "a never-evaluated metric must not report IsUnused=true merely because its counts are zero")
	}
}

func TestPostgreSQL_GetSeriesMetadataByNames_PopulatesIsUnused(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataByNamesPopulatesIsUnused(t, postgreSQLTestBackend)
}

func TestSQLite_GetSeriesMetadataByNames_PopulatesIsUnused(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataByNamesPopulatesIsUnused(t, sqliteTestBackend)
}

// testUpsertMetricsCatalogDuplicateNameInSameCallLastOccurrenceWins
// verifies a name repeated within one call resolves to its last occurrence's
// values instead of failing the call.
func testUpsertMetricsCatalogDuplicateNameInSameCallLastOccurrenceWins(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{
		{Name: "dup_metric", Type: "gauge", Help: "first"},
		{Name: "other_metric", Type: "counter", Help: "unrelated"},
		{Name: "dup_metric", Type: "counter", Help: "second"},
	})

	var gotType, gotHelp string
	err := rawDB(p).QueryRowContext(context.Background(),
		b.rebind(`SELECT type, help FROM metrics_catalog WHERE name = ?`), "dup_metric").Scan(&gotType, &gotHelp)
	assert.NoError(t, err)
	assert.Equal(t, "counter", gotType, "the later occurrence in the same call must win")
	assert.Equal(t, "second", gotHelp)
}

func TestPostgreSQL_UpsertMetricsCatalog_DuplicateNameInSameCall_LastOccurrenceWins(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogDuplicateNameInSameCallLastOccurrenceWins(t, postgreSQLTestBackend)
}

func TestSQLite_UpsertMetricsCatalog_DuplicateNameInSameCall_LastOccurrenceWins(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogDuplicateNameInSameCallLastOccurrenceWins(t, sqliteTestBackend)
}

// testUpsertMetricsCatalogManyRowsEachRowGetsItsOwnValues verifies each row
// in a multi-row call keeps its own field values: a bulk statement binding
// columns positionally can swap them across rows without failing.
func testUpsertMetricsCatalogManyRowsEachRowGetsItsOwnValues(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	items := []MetricCatalogItem{
		{Name: "metric_alpha", Type: "gauge", Help: "help alpha", Unit: "bytes"},
		{Name: "metric_beta", Type: "counter", Help: "help beta", Unit: "seconds"},
		{Name: "metric_gamma", Type: "histogram", Help: "help gamma", Unit: "requests"},
	}
	mustUpsertCatalog(t, p, items)

	for _, want := range items {
		var gotType, gotHelp, gotUnit string
		err := rawDB(p).QueryRowContext(context.Background(),
			b.rebind(`SELECT type, help, unit FROM metrics_catalog WHERE name = ?`), want.Name).
			Scan(&gotType, &gotHelp, &gotUnit)
		assert.NoError(t, err, "row for %s", want.Name)
		assert.Equal(t, want.Type, gotType, "%s: type", want.Name)
		assert.Equal(t, want.Help, gotHelp, "%s: help", want.Name)
		assert.Equal(t, want.Unit, gotUnit, "%s: unit", want.Name)
	}
}

func TestPostgreSQL_UpsertMetricsCatalog_ManyRows_EachRowGetsItsOwnValues(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogManyRowsEachRowGetsItsOwnValues(t, postgreSQLTestBackend)
}

func TestSQLite_UpsertMetricsCatalog_ManyRows_EachRowGetsItsOwnValues(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogManyRowsEachRowGetsItsOwnValues(t, sqliteTestBackend)
}

// testRefreshMetricsUsageSummaryWarnsWhenAllRowsAreStale verifies a refresh
// logs a warning when every catalog row fails the freshness filter: it then
// touches no rows and returns no error, so without the warning a stalled
// metadata sync freezes summaries silently.
func testRefreshMetricsUsageSummaryWarnsWhenAllRowsAreStale(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "stale_metric", Type: "gauge", Help: "gone"}})

	b.markCatalogStale(t, p, "stale_metric")

	var logs bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prevLogger)

	now := time.Now().UTC()
	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Contains(t, logs.String(), "refresh summary touched no rows",
		"expected a warning when the freshness filter matches zero rows against a non-empty catalog")
}

// Serial: the scenario swaps the process-wide default logger.
func TestPostgreSQL_RefreshMetricsUsageSummary_WarnsWhenAllRowsAreStale(t *testing.T) {
	testRefreshMetricsUsageSummaryWarnsWhenAllRowsAreStale(t, postgreSQLTestBackend)
}

// Serial: the scenario swaps the process-wide default logger.
func TestSQLite_RefreshMetricsUsageSummary_WarnsWhenAllRowsAreStale(t *testing.T) {
	testRefreshMetricsUsageSummaryWarnsWhenAllRowsAreStale(t, sqliteTestBackend)
}

// testRefreshMetricsUsageSummaryNoWarnOnEmptyCatalog verifies an empty
// catalog, which also touches no rows, logs no warning: it is a fresh
// deployment, not a stalled sync.
func testRefreshMetricsUsageSummaryNoWarnOnEmptyCatalog(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	var logs bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prevLogger)

	now := time.Now().UTC()
	err := p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now))
	assert.NoError(t, err, "RefreshMetricsUsageSummary")

	assert.NotContains(t, logs.String(), "refresh summary touched no rows",
		"an empty catalog is the normal steady state and must not be logged as a stalled sync")
}

// Serial: the scenario swaps the process-wide default logger.
func TestPostgreSQL_RefreshMetricsUsageSummary_NoWarnOnEmptyCatalog(t *testing.T) {
	testRefreshMetricsUsageSummaryNoWarnOnEmptyCatalog(t, postgreSQLTestBackend)
}

// Serial: the scenario swaps the process-wide default logger.
func TestSQLite_RefreshMetricsUsageSummary_NoWarnOnEmptyCatalog(t *testing.T) {
	testRefreshMetricsUsageSummaryNoWarnOnEmptyCatalog(t, sqliteTestBackend)
}

// testUpsertMetricsCatalogResyncMarksFreshAndKeepsUsage verifies re-syncing a
// stale catalog row makes later refreshes evaluate it again, without
// resetting the usage its summary already holds.
func testUpsertMetricsCatalogResyncMarksFreshAndKeepsUsage(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	ctx := context.Background()
	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "m", Type: "gauge", Help: "m"}})
	mustInsertQueries(t, p, []Query{instantQuery(now.Add(-5*time.Minute), "m")})
	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.Add(-1*time.Hour))))

	b.markCatalogStale(t, p, "m")
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "m", Type: "gauge", Help: "m"}})
	assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, "m"), "re-sync keeps the evaluated usage")

	// Usage that only a refresh treating m as fresh would count.
	mustInsertRules(t, p, []RulesUsage{{Serie: "m", GroupName: "g", Name: "a", Expression: "m > 0", Kind: string(RuleUsageKindAlert), Labels: []string{}, CreatedAt: now}})
	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.Add(-1*time.Hour))))
	assert.Equal(t, summaryRow{Alert: 1, Query: 1}, mustSummaryRow(t, b, p, "m"), "the re-synced row is evaluated again")
}

func TestPostgreSQL_UpsertMetricsCatalog_ResyncMarksFreshAndKeepsUsage(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogResyncMarksFreshAndKeepsUsage(t, postgreSQLTestBackend)
}

func TestSQLite_UpsertMetricsCatalog_ResyncMarksFreshAndKeepsUsage(t *testing.T) {
	t.Parallel()
	testUpsertMetricsCatalogResyncMarksFreshAndKeepsUsage(t, sqliteTestBackend)
}

// testUsageReinsertExtendsPresence verifies re-inserting a rule or dashboard
// seen long ago extends its presence, so a long-lived one keeps its metric
// used.
func testUsageReinsertExtendsPresence(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	ctx := context.Background()
	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "m_rule", Type: "gauge"}, {Name: "m_dash", Type: "gauge"}})
	rule := RulesUsage{Serie: "m_rule", GroupName: "g", Name: "a", Expression: "m_rule > 0", Kind: string(RuleUsageKindAlert), Labels: []string{}, CreatedAt: now}
	dash := DashboardUsage{Id: "d", Serie: "m_dash", Name: "D", URL: "http://d", CreatedAt: now}
	mustInsertRules(t, p, []RulesUsage{rule})
	mustInsertDashboards(t, p, []DashboardUsage{dash})

	b.retireUsage(t, p, "RulesUsage", "serie", "m_rule")
	b.retireUsage(t, p, "DashboardUsage", "serie", "m_dash")
	mustInsertRules(t, p, []RulesUsage{rule})
	mustInsertDashboards(t, p, []DashboardUsage{dash})

	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.AddDate(0, 0, -30))))
	assert.Equal(t, summaryRow{Alert: 1}, mustSummaryRow(t, b, p, "m_rule"))
	assert.Equal(t, summaryRow{Dashboard: 1}, mustSummaryRow(t, b, p, "m_dash"))
}

func TestPostgreSQL_UsageReinsertExtendsPresence(t *testing.T) {
	t.Parallel()
	testUsageReinsertExtendsPresence(t, postgreSQLTestBackend)
}

func TestSQLite_UsageReinsertExtendsPresence(t *testing.T) {
	t.Parallel()
	testUsageReinsertExtendsPresence(t, sqliteTestBackend)
}

// testRefreshMetricsUsageSummaryHonorsUsageWindows verifies only dashboards
// present in the window and queries inside it count, and that dashboard
// usage alone keeps a metric used.
func testRefreshMetricsUsageSummaryHonorsUsageWindows(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	ctx := context.Background()
	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "m_dash"}, {Name: "m_old_dash"}, {Name: "m_late_query"}})
	mustInsertDashboards(t, p, []DashboardUsage{
		{Id: "d1", Serie: "m_dash", Name: "D1", URL: "http://d/1", CreatedAt: now},
		{Id: "d2", Serie: "m_old_dash", Name: "D2", URL: "http://d/2", CreatedAt: now},
	})
	b.retireUsage(t, p, "DashboardUsage", "serie", "m_old_dash")
	mustInsertQueries(t, p, []Query{instantQuery(now.Add(time.Hour), "m_late_query")})

	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.Add(-1*time.Hour))))
	assert.Equal(t, summaryRow{Dashboard: 1}, mustSummaryRow(t, b, p, "m_dash"), "dashboard usage alone is usage")
	assert.Equal(t, summaryRow{Unused: true}, mustSummaryRow(t, b, p, "m_old_dash"), "dashboard gone before the window")
	assert.Equal(t, summaryRow{Unused: true}, mustSummaryRow(t, b, p, "m_late_query"), "query after the window")
}

func TestPostgreSQL_RefreshMetricsUsageSummary_HonorsUsageWindows(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryHonorsUsageWindows(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_HonorsUsageWindows(t *testing.T) {
	t.Parallel()
	testRefreshMetricsUsageSummaryHonorsUsageWindows(t, sqliteTestBackend)
}

// testSeriesMetadataJobScope verifies the job filter scopes both the unused
// listing and the by-name lookup, and that the lookup reports when a metric
// was last queried.
func testSeriesMetadataJobScope(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	ctx := context.Background()
	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "m1"}, {Name: "m2"}, {Name: "m3"}})
	mustUpsertJobIndex(t, p, []MetricJobIndexItem{{Name: "m1", Job: "a"}, {Name: "m2", Job: "b"}, {Name: "m3", Job: "a"}})
	queried := now.Add(-5 * time.Minute)
	mustInsertQueries(t, p, []Query{instantQuery(queried, "m3")})
	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.Add(-1*time.Hour))))

	res, err := p.GetSeriesMetadata(ctx, SeriesMetadataParams{Page: 1, PageSize: 10, SortBy: "name", SortOrder: "asc", Type: "all", Usage: SeriesMetadataUsageUnused, Job: "a"})
	require.NoError(t, err)
	unused := keysOf(rowsOf[models.MetricMetadata](t, res), func(m models.MetricMetadata) string { return m.Name })
	assert.Equal(t, []string{"m1"}, unused, "unused metrics of job a")

	byName, err := p.GetSeriesMetadataByNames(ctx, []string{"m1", "m2", "m3"}, "a")
	require.NoError(t, err)
	got := map[string]models.MetricMetadata{}
	for _, m := range byName {
		got[m.Name] = m
	}
	assert.ElementsMatch(t, []string{"m1", "m3"}, slices.Collect(maps.Keys(got)), "metrics of job a")
	lastQueried, err := time.Parse(time.RFC3339, got["m3"].LastQueriedAt)
	require.NoError(t, err, "LastQueriedAt %q", got["m3"].LastQueriedAt)
	assert.WithinDuration(t, queried, lastQueried, time.Second)
}

func TestPostgreSQL_SeriesMetadata_JobScope(t *testing.T) {
	t.Parallel()
	testSeriesMetadataJobScope(t, postgreSQLTestBackend)
}

func TestSQLite_SeriesMetadata_JobScope(t *testing.T) {
	t.Parallel()
	testSeriesMetadataJobScope(t, sqliteTestBackend)
}

// testGetSeriesMetadataOrdering verifies the default order is most queried
// first, and that the unused listing honors the requested sort order.
func testGetSeriesMetadataOrdering(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	ctx := context.Background()
	now := time.Now().UTC()
	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "a_popular"}, {Name: "b_rare"}, {Name: "c_unused"}, {Name: "d_unused"}})
	var qs []Query
	for name, n := range map[string]int{"a_popular": 3, "b_rare": 1} {
		for range n {
			qs = append(qs, instantQuery(now.Add(-5*time.Minute), name))
		}
	}
	mustInsertQueries(t, p, qs)
	require.NoError(t, p.RefreshMetricsUsageSummary(ctx, presenceWindow(t, now.Add(-1*time.Hour))))

	names := func(params SeriesMetadataParams) []string {
		params.Page, params.PageSize = 1, 10
		res, err := p.GetSeriesMetadata(ctx, params)
		require.NoError(t, err)
		return keysOf(rowsOf[models.MetricMetadata](t, res), func(m models.MetricMetadata) string { return m.Name })
	}
	assert.Equal(t, []string{"a_popular", "b_rare"}, names(SeriesMetadataParams{Type: "all", Usage: SeriesMetadataUsageUsed}), "default order: most queried first, not by name")
	assert.Equal(t, []string{"d_unused", "c_unused"}, names(SeriesMetadataParams{Type: "all", Usage: SeriesMetadataUsageUnused, SortBy: "name", SortOrder: "desc"}))
}

func TestPostgreSQL_GetSeriesMetadata_Ordering(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataOrdering(t, postgreSQLTestBackend)
}

func TestSQLite_GetSeriesMetadata_Ordering(t *testing.T) {
	t.Parallel()
	testGetSeriesMetadataOrdering(t, sqliteTestBackend)
}

// summaryLastQueriedAt reads name's last_queried_at through the series
// metadata listing.
func summaryLastQueriedAt(t *testing.T, p Provider, name string) time.Time {
	t.Helper()
	res, err := p.GetSeriesMetadata(context.Background(), SeriesMetadataParams{
		Page: 1, PageSize: 10, SortBy: "name", SortOrder: "asc", Filter: name, Type: "all",
	})
	require.NoError(t, err, "GetSeriesMetadata")
	data := rowsOf[models.MetricMetadata](t, res)
	require.Len(t, data, 1)
	got, err := time.Parse(time.RFC3339, data[0].LastQueriedAt)
	require.NoError(t, err, "LastQueriedAt %q", data[0].LastQueriedAt)
	return got
}

// testRefreshLastQueriedIsLatest verifies a metric's last_queried_at is the
// timestamp of its most recent query in the window.
func testRefreshLastQueriedIsLatest(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "latest_metric", Type: "gauge", Help: "h"}})
	now := time.Now().UTC().Truncate(time.Second)
	later := now.Add(-time.Minute)
	mustInsertQueries(t, p, []Query{
		instantQuery(later.Add(-10*time.Minute), "latest_metric"),
		instantQuery(later, "latest_metric"),
		instantQuery(later.Add(-5*time.Minute), "latest_metric"),
	})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.True(t, later.Equal(summaryLastQueriedAt(t, p, "latest_metric")), "last_queried_at want %s", later)
}

func TestPostgreSQL_RefreshMetricsUsageSummary_LastQueriedIsLatest(t *testing.T) {
	t.Parallel()
	testRefreshLastQueriedIsLatest(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_LastQueriedIsLatest(t *testing.T) {
	t.Parallel()
	testRefreshLastQueriedIsLatest(t, sqliteTestBackend)
}

// testRefreshToleratesUnparsableMatchers verifies a window holding queries
// stored with null or empty matchers refreshes without error and still
// credits the other queries.
func testRefreshToleratesUnparsableMatchers(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "a", Type: "gauge", Help: "h"}})
	now := time.Now().UTC()
	unparsable := instantQuery(now.Add(-3*time.Minute), "a")
	unparsable.LabelMatchers = nil
	empty := instantQuery(now.Add(-2*time.Minute), "a")
	empty.LabelMatchers = LabelMatchers{}
	mustInsertQueries(t, p, []Query{unparsable, empty, instantQuery(now.Add(-time.Minute), "a")})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Query: 1}, mustSummaryRow(t, b, p, "a"))
}

func TestPostgreSQL_RefreshMetricsUsageSummary_ToleratesUnparsableMatchers(t *testing.T) {
	t.Parallel()
	testRefreshToleratesUnparsableMatchers(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_ToleratesUnparsableMatchers(t *testing.T) {
	t.Parallel()
	testRefreshToleratesUnparsableMatchers(t, sqliteTestBackend)
}

// testRefreshIgnoresQueryWithoutName verifies a query with no __name__
// matcher is credited to no catalog metric, even one named like a matcher
// value.
func testRefreshIgnoresQueryWithoutName(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	mustUpsertCatalog(t, p, []MetricCatalogItem{{Name: "x", Type: "gauge", Help: "h"}})
	now := time.Now().UTC()
	mustInsertQueries(t, p, []Query{multiMatcherQuery(now.Add(-time.Minute), map[string]string{"job": "x"})})

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, now.Add(-time.Hour), now)))

	assert.Equal(t, summaryRow{Unused: true}, mustSummaryRow(t, b, p, "x"))
}

func TestPostgreSQL_RefreshMetricsUsageSummary_IgnoresQueryWithoutName(t *testing.T) {
	t.Parallel()
	testRefreshIgnoresQueryWithoutName(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_IgnoresQueryWithoutName(t *testing.T) {
	t.Parallel()
	testRefreshIgnoresQueryWithoutName(t, sqliteTestBackend)
}

// testRefreshWindowEdgesInclusive verifies a refresh counts queries at
// exactly the range's From and To, and not one second outside either.
func testRefreshWindowEdgesInclusive(t *testing.T, b testBackend) {
	p := b.newProvider(t)

	from := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	to := from.Add(2 * time.Hour)
	edges := map[string]time.Time{
		"at_from":     from,
		"at_to":       to,
		"before_from": from.Add(-time.Second),
		"after_to":    to.Add(time.Second),
	}
	var items []MetricCatalogItem
	var qs []Query
	for name, ts := range edges {
		items = append(items, MetricCatalogItem{Name: name, Type: "gauge", Help: "h"})
		qs = append(qs, instantQuery(ts, name))
	}
	mustUpsertCatalog(t, p, items)
	mustInsertQueries(t, p, qs)

	require.NoError(t, p.RefreshMetricsUsageSummary(context.Background(), mustTimeRange(t, from, to)))

	for name, want := range map[string]summaryRow{
		"at_from":     {Query: 1},
		"at_to":       {Query: 1},
		"before_from": {Unused: true},
		"after_to":    {Unused: true},
	} {
		assert.Equal(t, want, mustSummaryRow(t, b, p, name), name)
	}
}

func TestPostgreSQL_RefreshMetricsUsageSummary_WindowEdgesInclusive(t *testing.T) {
	t.Parallel()
	testRefreshWindowEdgesInclusive(t, postgreSQLTestBackend)
}

func TestSQLite_RefreshMetricsUsageSummary_WindowEdgesInclusive(t *testing.T) {
	t.Parallel()
	testRefreshWindowEdgesInclusive(t, sqliteTestBackend)
}
