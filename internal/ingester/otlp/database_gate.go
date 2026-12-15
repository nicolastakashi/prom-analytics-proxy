package otlp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/api/models"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/db"
)

const (
	databaseRetryInitial = time.Second
	databaseRetryMax     = 15 * time.Second

	// circuitFailureThreshold is the number of consecutive failed calls that
	// opens the circuit.
	circuitFailureThreshold = 3
)

// errDatabaseUnavailable is returned by a DatabaseGate's store calls until it
// has connected, and while its circuit is open. No database call is made.
var errDatabaseUnavailable = errors.New("database unavailable")

// DatabaseGate is a Store that connects to the database in the background.
// Until connected, its calls fail at once with errDatabaseUnavailable; after,
// they go through a circuitBreaker that opens after circuitFailureThreshold
// consecutive calls find the database unreachable or time out; while open, it
// fails calls with errDatabaseUnavailable.
type DatabaseGate struct {
	connect  func(context.Context) (db.Provider, error)
	provider atomic.Pointer[db.Provider] // nil until connected
	backoff  *retryBackoff               // connection retry and circuit open delay
	breaker  *circuitBreaker
}

// NewDatabaseGate returns a gate that connects to the database with connect
// once Run starts.
func NewDatabaseGate(connect func(context.Context) (db.Provider, error)) *DatabaseGate {
	databaseUp.Set(0)
	bo := &retryBackoff{initial: databaseRetryInitial, max: databaseRetryMax, randInt64N: rand.Int64N}
	return &DatabaseGate{
		connect: connect,
		backoff: bo,
		breaker: newCircuitBreaker(breakerConfig{
			classify:  classifyCall,
			errOpen:   errDatabaseUnavailable,
			threshold: circuitFailureThreshold,
			backoff:   bo,
			onOpen: func(ctx context.Context, err error, retryIn time.Duration) {
				databaseUp.Set(0)
				slog.WarnContext(ctx, "ingester.database.circuit_opened", "err", err, "retry_in", retryIn)
			},
			onClose: func(ctx context.Context) {
				databaseUp.Set(1)
				slog.InfoContext(ctx, "ingester.database.circuit_closed")
			},
		}),
	}
}

// Run connects to the database, retrying connection failures
// (db.ErrDatabaseConnection) with capped exponential backoff, then waits
// until ctx is done. It returns any other error from connecting, such as a
// failed migration, and ctx.Err() once ctx is done.
func (g *DatabaseGate) Run(ctx context.Context) error {
	wait := g.backoff.initial
	for {
		p, err := g.connect(ctx)
		if err == nil {
			g.provider.Store(&p)
			databaseUp.Set(1)
			databaseConnectAttemptsTotal.WithLabelValues(resultSuccess).Inc()
			slog.InfoContext(ctx, "ingester.database.connected")
			<-ctx.Done()
			return ctx.Err()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		databaseConnectAttemptsTotal.WithLabelValues(resultFailure).Inc()
		if !errors.Is(err, db.ErrDatabaseConnection) {
			return fmt.Errorf("connect to database: %w", err)
		}

		delay := g.backoff.delay(wait)
		slog.WarnContext(ctx, "ingester.database.connect_failed", "err", err, "retry_in", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		wait = g.backoff.next(wait)
	}
}

// Close closes the database, if connected.
func (g *DatabaseGate) Close() error {
	if p := g.provider.Load(); p != nil {
		return (*p).Close()
	}
	return nil
}

func (g *DatabaseGate) GetSeriesMetadataByNames(ctx context.Context, names []string, job string) ([]models.MetricMetadata, error) {
	var metas []models.MetricMetadata
	err := g.call(ctx, func(p db.Provider) error {
		var err error
		metas, err = p.GetSeriesMetadataByNames(ctx, names, job)
		return err
	})
	return metas, err
}

func (g *DatabaseGate) UpsertMetricsCatalog(ctx context.Context, items []db.MetricCatalogItem) error {
	return g.call(ctx, func(p db.Provider) error { return p.UpsertMetricsCatalog(ctx, items) })
}

// call runs fn on the database if connected, through the circuit breaker.
func (g *DatabaseGate) call(ctx context.Context, fn func(db.Provider) error) error {
	p := g.provider.Load()
	if p == nil {
		return errDatabaseUnavailable
	}
	return g.breaker.Do(ctx, func(context.Context) error { return fn(*p) })
}

// classifyCall returns what a call that returned err under ctx says about
// the database: unreachable or timed out is a failure.
func classifyCall(ctx context.Context, err error) callOutcome {
	switch {
	case err == nil:
		return outcomeAnswered
	case errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled):
		return outcomeCanceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || db.IsUnreachable(err):
		return outcomeFailed
	default:
		return outcomeAnswered
	}
}
