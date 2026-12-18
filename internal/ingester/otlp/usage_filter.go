package otlp

import (
	"context"
	"log/slog"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	metricsv1pb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

const (
	defaultLookupChunkSize       = 500
	defaultCacheOperationTimeout = 200 * time.Millisecond
	defaultLookupTimeout         = 2500 * time.Millisecond
	minCacheTimeout              = 5 * time.Millisecond
	// forwardReserve is the time of the incoming request's deadline the usage
	// lookup leaves for forwarding downstream.
	forwardReserve = time.Second
)

// usageFilter determines which metrics are unused, from the cache, then the
// database, failing open. It holds the cache (nil: none), the store, the
// lookup chunk size, the cache operation timeout and the lookup timeout.
type usageFilter struct {
	cache            MetricUsageCache
	store            Store
	chunkSize        int
	operationTimeout time.Duration
	timeout          time.Duration
}

func newUsageFilter(cfg *config.Config, store Store) *usageFilter {
	f := &usageFilter{
		store:            store,
		chunkSize:        defaultLookupChunkSize,
		operationTimeout: defaultCacheOperationTimeout,
		timeout:          defaultLookupTimeout,
	}
	if cfg.Ingester.OTLP.LookupChunkSize > 0 {
		f.chunkSize = cfg.Ingester.OTLP.LookupChunkSize
	}
	if cfg.Ingester.Redis.OperationTimeout > 0 {
		f.operationTimeout = cfg.Ingester.Redis.OperationTimeout
	}
	if cfg.Ingester.OTLP.LookupTimeout > 0 {
		f.timeout = cfg.Ingester.OTLP.LookupTimeout
	}

	cache, err := NewRedisMetricUsageCache(cfg.Ingester.Redis)
	if err != nil {
		slog.Error("ingester.cache.init.failed", "err", err)
	}
	if cache != nil {
		f.cache = cache
		slog.Info("ingester.cache.enabled", "addr", cfg.Ingester.Redis.Addr, "used_ttl", cfg.Ingester.Redis.UsedTTL, "unused_ttl", cfg.Ingester.Redis.UnusedTTL, "used_only", cfg.Ingester.Redis.UsedOnly)
	}
	return f
}

// unusedMetrics returns the names among metrics confirmed unused. Metrics
// without a Prometheus name are skipped.
func (f *usageFilter) unusedMetrics(ctx context.Context, metrics []*metricsv1pb.Metric) map[string]struct{} {
	names := make(map[string]struct{})
	histogramBases := make(map[string]struct{})
	summaryBases := make(map[string]struct{})
	for _, m := range metrics {
		name := prometheusMetricName(m)
		if name == "" {
			continue
		}
		names[name] = struct{}{}
		switch m.Data.(type) {
		case *metricsv1pb.Metric_Histogram:
			histogramBases[name] = struct{}{}
			names[name+"_bucket"] = struct{}{}
			names[name+"_count"] = struct{}{}
			names[name+"_sum"] = struct{}{}
		case *metricsv1pb.Metric_Summary:
			summaryBases[name] = struct{}{}
			names[name+"_count"] = struct{}{}
			names[name+"_sum"] = struct{}{}
		}
	}
	l := &usageLookup{
		f:              f,
		histogramBases: histogramBases,
		summaryBases:   summaryBases,
		unusedSeries:   make(map[string]struct{}),
	}
	return l.resolve(ctx, names)
}

// setCache replaces the cache; nil disables it.
func (f *usageFilter) setCache(cache MetricUsageCache) { f.cache = cache }

// close closes the cache, if any.
func (f *usageFilter) close() {
	if f.cache != nil {
		_ = f.cache.Close()
	}
}

// lookupTimeout returns the lookup timeout, capped at the time ctx has left
// less forwardReserve; zero or negative when ctx has no more than that left.
func (f *usageFilter) lookupTimeout(ctx context.Context) time.Duration {
	timeout := f.timeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-forwardReserve)
	}
	return timeout
}

// cacheTimeout returns the cache operation timeout, capped at a tenth of the
// time the usage lookup's ctx has left; the cap is at least minCacheTimeout.
// Requires a ctx with a deadline; without one it returns minCacheTimeout.
func (f *usageFilter) cacheTimeout(ctx context.Context) time.Duration {
	deadline, _ := ctx.Deadline()
	return min(f.operationTimeout, max(time.Until(deadline)/10, minCacheTimeout))
}

// writeBack writes states read from the database back to the cache
// (best-effort).
func (f *usageFilter) writeBack(ctx context.Context, cacheWriteBack map[string]MetricUsageState) {
	if f.cache == nil || len(cacheWriteBack) == 0 {
		return
	}

	cacheTimeout := f.cacheTimeout(ctx)
	cacheCtx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()

	cacheWriteStart := time.Now()
	if err := f.cache.SetStates(cacheCtx, cacheWriteBack); err != nil {
		recordCacheFailure(cacheCtx, cacheSet, err, cacheTimeout)
	}
	ingesterMetricCacheWriteSeconds.Observe(time.Since(cacheWriteStart).Seconds())
}
