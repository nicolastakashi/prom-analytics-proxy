package otlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1pb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

var errCacheDown = errors.New("cache down")

// cacheFailures are the cache call failures that count toward opening the
// cache circuit.
var cacheFailures = []struct {
	name   string
	answer func(ctx context.Context) error
}{
	{"redis error", func(context.Context) error { return errCacheDown }},
	{"timeout", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
}

// TestUsageCache_OpensAfterConsecutiveFailures verifies that once enough
// consecutive cache calls fail or time out, the cache is no longer called,
// the gauge reads 0, and Export still forwards what the database resolves.
func TestUsageCache_OpensAfterConsecutiveFailures(t *testing.T) {
	for _, tc := range cacheFailures {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCacheFixture(t)
				f.cache.setAnswer(tc.answer)

				f.openCircuit(t)
				assert.Zero(t, f.up())
				calls := f.cache.calls.Load()

				assert.Equal(t, []string{"used_metric"}, f.export(t, "unused_metric", "used_metric"))
				assert.Equal(t, calls, f.cache.calls.Load())
			})
		})
	}
}

// TestUsageCache_WriteBackFailuresCountTowardOpening verifies a failed
// write-back counts toward the consecutive failure threshold like a failed
// read: with both failing, an export spends two of the threshold.
func TestUsageCache_WriteBackFailuresCountTowardOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.cache.failWith(errCacheDown)
		exports := (circuitFailureThreshold + 1) / 2

		for range exports - 1 {
			f.export(t, "unused_metric")
		}
		assert.Equal(t, 1.0, f.up())
		f.export(t, "unused_metric")
		assert.Zero(t, f.up())
	})
}

// TestUsageCache_RefusedCallsLeaveNoTrace verifies that while the circuit is
// open, neither the read nor the write-back reaches the cache, and a refused
// call is not counted as a failure, not observed in the latency histograms,
// and its names count as neither cache hits nor misses.
func TestUsageCache_RefusedCallsLeaveNoTrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.cache.failWith(errCacheDown)
		f.openCircuit(t)
		errs := func(op string) float64 {
			return metricValue(t, "ingester_metric_cache_errors_total", map[string]string{"operation": op, "reason": "error"})
		}
		resolved := func() []float64 {
			return []float64{
				metricValue(t, "ingester_metric_cache_misses_total", map[string]string{}),
				metricValue(t, "ingester_metric_cache_hits_total", map[string]string{"state": "used"}),
				metricValue(t, "ingester_metric_cache_hits_total", map[string]string{"state": "unused"}),
			}
		}
		gets, sets := f.cache.gets.Load(), f.cache.sets.Load()
		getErrs, setErrs, resolvedBefore := errs("get"), errs("set"), resolved()
		reads := histogramCount(t, "ingester_metric_cache_lookup_seconds")
		writes := histogramCount(t, "ingester_metric_cache_write_seconds")

		f.export(t, "unused_metric", "used_metric")

		assert.Equal(t, gets, f.cache.gets.Load())
		assert.Equal(t, sets, f.cache.sets.Load())
		assert.Equal(t, resolvedBefore, resolved(), "refused names counted as cache misses or hits")
		assert.Equal(t, getErrs, errs("get"))
		assert.Equal(t, setErrs, errs("set"))
		assert.Equal(t, reads, histogramCount(t, "ingester_metric_cache_lookup_seconds"))
		assert.Equal(t, writes, histogramCount(t, "ingester_metric_cache_write_seconds"))
	})
}

// TestUsageCache_TrialAfterBackoffClosesCircuit verifies the cache is not
// called until the open delay has elapsed; then a single trial call is made,
// and when the cache answers it the circuit closes, the gauge reads 1 again
// and both transitions are logged.
func TestUsageCache_TrialAfterBackoffClosesCircuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		f := newCacheFixture(t)
		f.cache.failWith(errCacheDown)
		f.openCircuit(t)
		f.cache.failWith(nil)

		f.expectTrialAfter(t, time.Second)
		assert.Equal(t, 1.0, f.up())
		calls := f.cache.calls.Load()
		assert.Equal(t, []string{"used_metric"}, f.export(t, "unused_metric", "used_metric"))
		assert.Greater(t, f.cache.calls.Load(), calls)

		assert.Equal(t, []map[string]any{
			{"level": "WARN", "msg": "ingester.cache.circuit_opened", "err": "cache down", "retry_in": float64(time.Second)},
			{"level": "INFO", "msg": "ingester.cache.circuit_closed"},
		}, cacheCircuitLogs(t, logs))
	})
}

// TestUsageCache_CanceledCallNeitherCountsNorResets verifies a cache call
// whose request is canceled during the call, failing with an error unrelated
// to the cancellation, leaves the consecutive failure count as it was.
func TestUsageCache_CanceledCallNeitherCountsNorResets(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "other error", err: errCacheDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCacheFixture(t)
				f.failBelowThreshold(t)

				ctx, cancel := context.WithCancel(t.Context())
				f.cache.setAnswer(func(context.Context) error { cancel(); return tc.err })
				f.exportCtx(t, ctx, "unused_metric")
				cancel()
				f.expectCountUnchanged(t)
			})
		})
	}
}

// TestUsageCache_WrappedContextErrorNeitherCountsNorResets verifies a cache
// call that fails with an error wrapping context.Canceled while its request
// is live leaves the consecutive failure count as it was.
func TestUsageCache_WrappedContextErrorNeitherCountsNorResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.failBelowThreshold(t)

		f.cache.failWith(fmt.Errorf("read: %w", context.Canceled))
		f.export(t, "unused_metric")
		f.expectCountUnchanged(t)
	})
}

// TestUsageCache_ShortTimeoutNeitherCountsNorResets verifies a read or
// write-back that times out at a deadline cut below the cache operation
// timeout by the lookup's remaining time says nothing about the cache: a
// healthy cache slower than that cut never opens the circuit.
func TestUsageCache_ShortTimeoutNeitherCountsNorResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.ing.usage.timeout = 10 * minCacheTimeout // cuts each call to minCacheTimeout
		f.cache.setAnswer(func(ctx context.Context) error {
			select {
			case <-time.After(2 * minCacheTimeout):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		for range 2 * circuitFailureThreshold {
			assert.Equal(t, []string{"used_metric"}, f.export(t, "unused_metric", "used_metric"))
		}
		assert.Equal(t, 1.0, f.up())
		assert.Greater(t, f.cache.gets.Load(), int64(circuitFailureThreshold), "reads did not time out")
		assert.Greater(t, f.cache.sets.Load(), int64(circuitFailureThreshold), "write-backs did not time out")
	})
}

// TestUsageCache_ShortTimeoutCallStillCountsOtherOutcomes verifies a call run
// under a deadline cut below the cache operation timeout still counts when
// it fails with an error other than the timeout, and still resets the
// failure count when it succeeds, even if only after the deadline.
func TestUsageCache_ShortTimeoutCallStillCountsOtherOutcomes(t *testing.T) {
	t.Run("error counts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newCacheFixture(t)
			f.ing.usage.timeout = 10 * minCacheTimeout
			f.cache.failWith(errCacheDown)

			f.openCircuit(t)
		})
	})
	t.Run("success resets", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newCacheFixture(t)
			f.ing.usage.timeout = 10 * minCacheTimeout
			f.failBelowThreshold(t)

			f.cache.failWith(nil)
			f.cache.readTime = 2 * minCacheTimeout // answers after its deadline
			f.export(t, "unused_metric")
			f.cache.readTime = 0
			f.cache.failWith(errCacheDown)
			f.export(t, "unused_metric")
			assert.Equal(t, 1.0, f.up(), "a success did not reset the count")
		})
	})
}

// TestUsageCache_OpenDelays verifies the circuit's open delay doubles from
// 1s up to a 15s max, with each delay drawn at the most jitter allows (the
// whole backoff).
func TestUsageCache_OpenDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.cache.failWith(errCacheDown)
		f.openCircuit(t)

		for _, delay := range []time.Duration{1, 2, 4, 8, 15, 15} {
			f.expectTrialAfter(t, delay*time.Second)
		}
	})
}

// TestUsageCache_SkippedBelowTimeFloor verifies the cache read is skipped
// when the lookup has less than the minimum cache timeout left, and made
// when it has exactly that.
func TestUsageCache_SkippedBelowTimeFloor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		wantReads int64
	}{
		{name: "just below", timeout: minCacheTimeout - time.Nanosecond, wantReads: 0},
		{name: "at the floor", timeout: minCacheTimeout, wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCacheFixture(t)
				f.ing.usage.timeout = tc.timeout

				assert.Equal(t, []string{"used_metric"}, f.export(t, "unused_metric", "used_metric"))
				assert.Equal(t, tc.wantReads, f.cache.gets.Load())
			})
		})
	}
}

// TestUsageCache_WriteBackSkippedBelowTimeFloor verifies the write-back is
// skipped when the cache read left the lookup less than the minimum cache
// timeout, and made when it left exactly that.
func TestUsageCache_WriteBackSkippedBelowTimeFloor(t *testing.T) {
	const readTime = 3 * time.Millisecond
	for _, tc := range []struct {
		name       string
		timeout    time.Duration
		wantWrites int64
	}{
		{name: "just below", timeout: minCacheTimeout + readTime - time.Nanosecond, wantWrites: 0},
		{name: "at the floor", timeout: minCacheTimeout + readTime, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				f := newCacheFixture(t)
				f.ing.usage.timeout = tc.timeout
				f.cache.readTime = readTime
				setFailures := func() float64 {
					return metricValue(t, "ingester_metric_cache_errors_total", map[string]string{"operation": "set", "reason": "timeout"}) +
						metricValue(t, "ingester_metric_cache_errors_total", map[string]string{"operation": "set", "reason": "error"})
				}
				before := setFailures()

				f.export(t, "unused_metric")
				assert.Equal(t, int64(1), f.cache.gets.Load())
				assert.Equal(t, tc.wantWrites, f.cache.sets.Load())
				assert.Equal(t, before, setFailures())
				assert.NotContains(t, logs.String(), "ingester.cache.set.")
			})
		})
	}
}

// TestUsageCache_GaugePresentOnlyWithCache verifies ingester_cache_up has no
// series without a cache, reads 1 once one is set and is removed with it.
func TestUsageCache_GaugePresentOnlyWithCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing, err := NewOtlpIngester(&config.Config{}, &unusedStore{})
		require.NoError(t, err)
		present := func() bool { return metricSeriesExists(t, "ingester_cache_up", map[string]string{}) }
		assert.False(t, present())

		ing.SetMetricCache(&fakeUsageCache{})
		assert.True(t, present())
		assert.Equal(t, 1.0, metricValue(t, "ingester_cache_up", map[string]string{}))

		ing.SetMetricCache(nil)
		assert.False(t, present())
	})
}

// TestUsageCache_SetMetricCacheClosesCircuit verifies replacing the cache
// gives it a closed circuit: it is called at once and the gauge reads 1.
func TestUsageCache_SetMetricCacheClosesCircuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFixture(t)
		f.cache.failWith(errCacheDown)
		f.openCircuit(t)

		fresh := &fakeUsageCache{}
		f.ing.SetMetricCache(fresh)
		assert.Equal(t, 1.0, f.up())

		f.export(t, "unused_metric")
		assert.Equal(t, int64(1), fresh.gets.Load())
	})
}

// cacheFixture is an ingester over a fake cache and a database that reports
// every name starting with "unused_" unused, forwarding to a recording
// exporter. The circuit's open delay is its whole backoff.
type cacheFixture struct {
	t        *testing.T
	store    *unusedStore
	ing      *OtlpIngester
	cache    *fakeUsageCache
	exporter *recordingExporter
}

func newCacheFixture(t *testing.T) *cacheFixture {
	t.Helper()
	store := &unusedStore{}
	ing, err := NewOtlpIngester(&config.Config{}, store)
	require.NoError(t, err)
	f := &cacheFixture{t: t, store: store, ing: ing, cache: &fakeUsageCache{}, exporter: &recordingExporter{}}
	ing.SetMetricCache(f.cache)
	ing.usage.breaker.backoff.randInt64N = mostJitter
	ing.SetExporter(f.exporter)
	return f
}

func (f *cacheFixture) up() float64 {
	return metricValue(f.t, "ingester_cache_up", map[string]string{})
}

// export sends a request with a gauge per name and returns the names
// forwarded downstream.
func (f *cacheFixture) export(t *testing.T, names ...string) []string {
	t.Helper()
	return f.exportCtx(t, t.Context(), names...)
}

func (f *cacheFixture) exportCtx(t *testing.T, ctx context.Context, names ...string) []string {
	t.Helper()
	metrics := make([]*metricsv1pb.Metric, 0, len(names))
	for _, n := range names {
		metrics = append(metrics, &metricsv1pb.Metric{
			Name: n,
			Data: &metricsv1pb.Metric_Gauge{Gauge: &metricsv1pb.Gauge{DataPoints: []*metricsv1pb.NumberDataPoint{{}}}},
		})
	}
	_, _ = f.ing.Export(ctx, metricsRequest(metrics...))
	return f.exporter.last()
}

// openCircuit exports until the circuit opens, checking each request is
// forwarded as the database resolves it.
func (f *cacheFixture) openCircuit(t *testing.T) {
	t.Helper()
	for i := 0; f.up() == 1; i++ {
		require.Less(t, i, 10, "circuit never opened")
		assert.Equal(t, []string{"used_metric"}, f.export(t, "unused_metric", "used_metric"))
	}
}

// expectTrialAfter checks the open circuit refuses the cache until delay has
// elapsed, then lets a trial call through.
func (f *cacheFixture) expectTrialAfter(t *testing.T, delay time.Duration) {
	t.Helper()
	calls := f.cache.calls.Load()
	time.Sleep(delay - time.Nanosecond)
	f.export(t, "unused_metric")
	require.Equal(t, calls, f.cache.calls.Load(), "called before the delay")
	time.Sleep(time.Nanosecond)
	f.export(t, "unused_metric")
	require.Greater(t, f.cache.calls.Load(), calls, "no trial after the delay")
}

// failBelowThreshold fails reads, without write-backs, one fewer than opens
// the circuit.
func (f *cacheFixture) failBelowThreshold(t *testing.T) {
	t.Helper()
	f.store.noRecords = true
	f.cache.failWith(errCacheDown)
	for range circuitFailureThreshold - 1 {
		f.export(t, "unused_metric")
	}
}

// expectCountUnchanged checks the circuit is closed and one more failed read
// opens it: the failure count stands at one below the threshold.
func (f *cacheFixture) expectCountUnchanged(t *testing.T) {
	t.Helper()
	assert.Equal(t, 1.0, f.up(), "a call counted")
	f.cache.failWith(errCacheDown)
	f.export(t, "unused_metric")
	assert.Zero(t, f.up(), "a call reset the count")
}

// fakeUsageCache answers reads with a miss per name and writes with success,
// unless setAnswer or failWith scripts another answer for both. A read first
// takes readTime.
type fakeUsageCache struct {
	scriptedDependency // reads and writes
	readTime           time.Duration
	gets, sets         atomic.Int64
}

func (c *fakeUsageCache) GetStates(ctx context.Context, names []string) (map[string]MetricUsageState, error) {
	c.gets.Add(1)
	time.Sleep(c.readTime)
	if err := c.respond(ctx); err != nil {
		return nil, err
	}
	states := make(map[string]MetricUsageState, len(names))
	for _, n := range names {
		states[n] = StateUnknown
	}
	return states, nil
}

func (c *fakeUsageCache) SetStates(ctx context.Context, _ map[string]MetricUsageState) error {
	c.sets.Add(1)
	return c.respond(ctx)
}

func (c *fakeUsageCache) Close() error { return nil }

// unusedStore reports every name starting with "unused_" unused and any other
// used, or knows no name when noRecords is set.
type unusedStore struct {
	fakeStore
	noRecords bool
}

func (s *unusedStore) GetSeriesMetadataByNames(_ context.Context, names []string, _ string) ([]models.MetricMetadata, error) {
	if s.noRecords {
		return nil, nil
	}
	metas := make([]models.MetricMetadata, 0, len(names))
	for _, n := range names {
		metas = append(metas, models.MetricMetadata{Name: n, IsUnused: strings.HasPrefix(n, "unused_")})
	}
	return metas, nil
}

// recordingExporter records the metric names of the last request it got.
type recordingExporter struct {
	mu    sync.Mutex
	names []string
}

func (e *recordingExporter) Export(_ context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	var names []string
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				names = append(names, m.Name)
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.names = names
	return nil
}

func (e *recordingExporter) last() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.names)
}

func (e *recordingExporter) Close() error { return nil }

// cacheCircuitLogs returns the cache circuit's log records in logs.
func cacheCircuitLogs(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range strings.Lines(logs.String()) {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if msg, _ := record["msg"].(string); strings.HasPrefix(msg, "ingester.cache.circuit_") {
			records = append(records, record)
		}
	}
	return records
}
