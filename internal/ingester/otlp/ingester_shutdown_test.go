package otlp

import (
	"context"
	"errors"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/nicolastakashi/prom-analytics-proxy/internal/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeRecordingUsageCache is a MetricUsageCache that records whether Close ran.
type closeRecordingUsageCache struct {
	closed bool
}

func (c *closeRecordingUsageCache) GetStates(context.Context, []string) (map[string]MetricUsageState, error) {
	return map[string]MetricUsageState{}, nil
}

func (c *closeRecordingUsageCache) SetStates(context.Context, map[string]MetricUsageState) error {
	return nil
}

func (c *closeRecordingUsageCache) Close() error {
	c.closed = true
	return nil
}

// TestRun_ListenFailureClosesUsageCache verifies that a listen failure, which
// happens after NewOtlpIngester has created the usage cache, still closes the
// usage cache so its Redis client is not leaked.
func TestRun_ListenFailureClosesUsageCache(t *testing.T) {
	cfg := &config.Config{}
	cfg.Ingester.OTLP.ListenAddress = "invalid-address"
	ing, err := NewOtlpIngester(cfg, &fakeStore{})
	require.NoError(t, err)

	usage := &closeRecordingUsageCache{}
	ing.SetMetricCache(usage)

	require.Error(t, ing.Run(context.Background()))
	assert.True(t, usage.closed)
}

// fakeListener is a net.Listener whose Accept fails with acceptErr and whose
// Close is recorded.
type fakeListener struct {
	acceptErr error
	mu        sync.Mutex
	closed    bool
	done      chan struct{}
	once      sync.Once
}

func newFakeListener(acceptErr error) *fakeListener {
	return &fakeListener{acceptErr: acceptErr, done: make(chan struct{})}
}

// Accept returns acceptErr, or blocks until Close when acceptErr is nil.
func (l *fakeListener) Accept() (net.Conn, error) {
	if l.acceptErr != nil {
		return nil, l.acceptErr
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *fakeListener) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *fakeListener) wasClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// useListener makes Run use l for its listener for the rest of the test.
func useListener(t *testing.T, l net.Listener) {
	t.Helper()
	orig := listenTCP
	listenTCP = func(string, string) (net.Listener, error) { return l, nil }
	t.Cleanup(func() { listenTCP = orig })
}

// TestRun_ServeErrorIsReturnedAndClosesResources verifies a serve failure is
// returned, not swallowed, and that the shutdown path still closes the usage
// and seen caches.
func TestRun_ServeErrorIsReturnedAndClosesResources(t *testing.T) {
	serveErr := errors.New("accept failed")
	lis := newFakeListener(serveErr)
	useListener(t, lis)

	seen := newFakeCatalogSeenCache()
	ing := newCatalogIngester(t, &fakeStore{}, seen)
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"
	usage := &closeRecordingUsageCache{}
	ing.SetMetricCache(usage)

	err := ing.Run(context.Background())
	require.ErrorIs(t, err, serveErr)
	assert.True(t, usage.closed)
	assert.True(t, seen.closed)
}

// TestRun_ExporterSetupFailureClosesListener verifies that when the downstream
// exporter cannot be created, Run returns the error and closes the listener it
// already opened.
func TestRun_ExporterSetupFailureClosesListener(t *testing.T) {
	lis := newFakeListener(nil)
	useListener(t, lis)

	ing := newCatalogIngester(t, &fakeStore{}, nil)
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"
	ing.config.Ingester.OTLP.DownstreamAddress = "127.0.0.1:1"
	// An infinite backoff multiplier cannot be encoded as the JSON service
	// config, so the exporter cannot be created.
	ing.config.Ingester.OTLP.DownstreamRetryBackoffMultiplier = math.Inf(1)

	require.Error(t, ing.Run(context.Background()))
	assert.True(t, lis.wasClosed())
}

// gatedStore blocks the first upsert until release is closed and records the
// largest number of upserts running at once.
type gatedStore struct {
	fakeStore
	mu         sync.Mutex
	active     int
	maxActive  int
	calls      int
	firstEntry chan struct{}
	release    chan struct{}
}

func (s *gatedStore) UpsertMetricsCatalog(ctx context.Context, items []db.MetricCatalogItem) error {
	s.mu.Lock()
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()

	if first {
		close(s.firstEntry)
		<-s.release
	}

	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	return s.fakeStore.UpsertMetricsCatalog(ctx, items)
}

// TestRun_ShutdownWaitsForPeriodicFlush verifies the shutdown flush does not
// run while a periodic flush is still writing: the flusher is stopped and
// waited for before the final flush starts.
func TestRun_ShutdownWaitsForPeriodicFlush(t *testing.T) {
	store := &gatedStore{firstEntry: make(chan struct{}), release: make(chan struct{})}
	seen := newFakeCatalogSeenCache()
	ing := newCatalogIngester(t, store, seen)
	ing.catalog.flushInterval = 10 * time.Millisecond
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"

	exportMetrics(t, ing, makeGauge("first_metric", "", ""))

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- ing.Run(ctx) }()

	// The periodic flush has started writing first_metric and is blocked.
	<-store.firstEntry
	// Queue another metric for the shutdown flush, then begin shutdown.
	exportMetrics(t, ing, makeGauge("second_metric", "", ""))
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(store.release)

	require.NoError(t, <-runDone)
	store.mu.Lock()
	defer store.mu.Unlock()
	assert.Equal(t, 1, store.maxActive, "shutdown flush overlapped the periodic flush")
}
