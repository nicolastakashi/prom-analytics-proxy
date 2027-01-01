package routes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/db"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type togglePingDBProvider struct {
	db.Provider
	mu     sync.Mutex
	pingFn func(ctx context.Context) error
}

func (p *togglePingDBProvider) Ping(ctx context.Context) error {
	p.mu.Lock()
	fn := p.pingFn
	p.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(ctx)
}

func (p *togglePingDBProvider) setPing(fn func(ctx context.Context) error) {
	p.mu.Lock()
	p.pingFn = fn
	p.mu.Unlock()
}

func newTestReadyzHandler(t *testing.T, provider db.Provider, timeout time.Duration) http.Handler {
	t.Helper()
	h, err := NewRoutes(
		WithDBProvider(provider),
		WithReadyzTimeout(timeout),
		WithHandlers(fstest.MapFS{}, prometheus.NewRegistry(), false),
	)
	require.NoError(t, err)
	return h
}

func TestReadyz_ReflectsDatabaseReachabilityAndRecovers(t *testing.T) {
	prov := &togglePingDBProvider{}
	h := newTestReadyzHandler(t, prov, 50*time.Millisecond)

	// Healthy DB -> 200 ok
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "ok", rec.Body.String())

	// Immediate DB failure -> 503 not ready
	prov.setPing(func(context.Context) error {
		return errors.New("connection refused")
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Hung DB -> bounded by readyz timeout and returns 503
	prov.setPing(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	elapsed := time.Since(start)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Less(t, elapsed, 500*time.Millisecond)

	// DB recovers without restart -> 200 ok again
	prov.setPing(nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "ok", rec.Body.String())

	// /livez remains 200 ok regardless of DB state
	prov.setPing(func(context.Context) error {
		return errors.New("down")
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "ok", rec.Body.String())
}

func TestReadyz_NilDBProviderReturnsServiceUnavailable(t *testing.T) {
	h := newTestReadyzHandler(t, nil, 50*time.Millisecond)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
