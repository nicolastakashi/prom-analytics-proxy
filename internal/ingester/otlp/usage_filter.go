package otlp

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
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

// errCacheUnavailable is returned for a cache call refused because the
// cache circuit is open. No cache call is made.
var errCacheUnavailable = errors.New("cache unavailable")

// usageFilter determines which metrics are unused, from the cache, then the
// database, failing open. It holds the cache (nil: none) and its circuit
// breaker, the store, the lookup chunk size, the cache operation timeout and
// the lookup timeout.
//
// The breaker opens after circuitFailureThreshold consecutive cache calls
// fail or time out; while open, the cache is not called and its names go to
// the database.
type usageFilter struct {
	cache            MetricUsageCache
	breaker          *circuitBreaker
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
		f.setCache(cache)
		slog.Info("ingester.cache.enabled", "addr", cfg.Ingester.Redis.Addr, "used_ttl", cfg.Ingester.Redis.UsedTTL, "unused_ttl", cfg.Ingester.Redis.UnusedTTL, "used_only", cfg.Ingester.Redis.UsedOnly)
	} else {
		f.setCache(nil) // no cache: ingester_cache_up has no series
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

// setCache replaces the cache, with a closed circuit; nil disables it.
// ingester_cache_up is reported only while there is a cache.
func (f *usageFilter) setCache(cache MetricUsageCache) {
	f.cache = cache
	if cache == nil {
		f.breaker = nil
		ingesterCacheUp.Reset()
		return
	}
	f.breaker = newCacheBreaker()
	ingesterCacheUp.WithLabelValues().Set(1)
}

// newCacheBreaker returns a closed circuit breaker for cache calls that
// reports its state in ingester_cache_up and the log.
func newCacheBreaker() *circuitBreaker {
	return newCircuitBreaker(breakerConfig{
		classify:  classifyCacheCall,
		errOpen:   errCacheUnavailable,
		threshold: circuitFailureThreshold,
		backoff:   &retryBackoff{initial: retryInitial, max: retryMax, randInt64N: rand.Int64N},
		onOpen: func(ctx context.Context, err error, retryIn time.Duration) {
			ingesterCacheUp.WithLabelValues().Set(0)
			slog.WarnContext(ctx, "ingester.cache.circuit_opened", "err", err, "retry_in", retryIn)
		},
		onClose: func(ctx context.Context) {
			ingesterCacheUp.WithLabelValues().Set(1)
			slog.InfoContext(ctx, "ingester.cache.circuit_closed")
		},
	})
}

// shortTimeoutError marks a cache call error caused by a timeout cut below
// the cache operation timeout to fit the request's remaining time.
type shortTimeoutError struct{ error }

func (e shortTimeoutError) Unwrap() error { return e.error }

// markShortTimeout returns err marked as shortTimeoutError when the call, run
// under ctx with timeout, ended at a deadline shorter than the cache
// operation timeout.
func (f *usageFilter) markShortTimeout(ctx context.Context, timeout time.Duration, err error) error {
	if err != nil && timeout < f.operationTimeout && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return shortTimeoutError{err}
	}
	return err
}

// classifyCacheCall returns what a cache call that returned err under ctx
// says about the cache: any failure other than the caller giving up or a
// shortTimeoutError counts against it.
func classifyCacheCall(ctx context.Context, err error) callOutcome {
	switch {
	case err == nil:
		return outcomeAnswered
	case errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled):
		return outcomeCanceled
	case errors.As(err, &shortTimeoutError{}):
		return outcomeCanceled
	default:
		return outcomeFailed
	}
}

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
// time the usage lookup's ctx has left (the cap is at least minCacheTimeout),
// and whether the cache may be called: false when ctx has less than
// minCacheTimeout left. Requires a ctx with a deadline; without one it
// returns false.
func (f *usageFilter) cacheTimeout(ctx context.Context) (time.Duration, bool) {
	deadline, _ := ctx.Deadline()
	left := time.Until(deadline)
	if left < minCacheTimeout {
		return 0, false
	}
	return min(f.operationTimeout, max(left/10, minCacheTimeout)), true
}

// writeBack writes states read from the database back to the cache
// (best-effort). It does nothing while the cache circuit is open, once ctx
// is done or when it has less than minCacheTimeout left.
func (f *usageFilter) writeBack(ctx context.Context, cacheWriteBack map[string]MetricUsageState) {
	if f.cache == nil || len(cacheWriteBack) == 0 {
		return
	}
	cacheTimeout, ok := f.cacheTimeout(ctx)
	if !ok {
		return
	}
	cacheCtx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()

	err := f.breaker.Do(cacheCtx, func(ctx context.Context) error {
		start := time.Now()
		defer func() { ingesterMetricCacheWriteSeconds.Observe(time.Since(start).Seconds()) }()
		return f.markShortTimeout(ctx, cacheTimeout, f.cache.SetStates(ctx, cacheWriteBack))
	})
	if err != nil && !errors.Is(err, errCacheUnavailable) {
		recordCacheFailure(cacheCtx, cacheSet, err, cacheTimeout)
	}
}
