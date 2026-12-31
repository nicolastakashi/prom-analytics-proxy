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
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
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

// exporterCleanup is how long blockingExporter lingers after its ctx is done.
const exporterCleanup = 50 * time.Millisecond

// blockingExporter is a downstream exporter whose Export blocks until release
// is closed, then succeeds. When ctx is done first, it lingers for
// exporterCleanup before it returns ctx's error, so a shutdown that closes the
// exporter, or returns before Export has returned, is caught. Close records
// whether an Export was still running.
type blockingExporter struct {
	entered chan struct{} // closed when the first Export starts
	release chan struct{}
	once    sync.Once

	mu                sync.Mutex
	active            int
	closed            bool
	closedWhileActive bool
}

func newBlockingExporter() *blockingExporter {
	return &blockingExporter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (e *blockingExporter) Export(ctx context.Context, _ *colmetricspb.ExportMetricsServiceRequest) error {
	e.mu.Lock()
	e.active++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.active--
		e.mu.Unlock()
	}()
	e.once.Do(func() { close(e.entered) })

	select {
	case <-e.release:
		return nil
	case <-ctx.Done():
		time.Sleep(exporterCleanup)
		return ctx.Err()
	}
}

func (e *blockingExporter) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	if e.active > 0 {
		e.closedWhileActive = true
	}
	return nil
}

// failableListener is a real TCP listener whose Accept returns acceptErr once
// fail is closed. Connections already accepted stay open, so a serve failure
// can be tested while calls are in flight.
type failableListener struct {
	net.Listener
	fail      chan struct{}
	acceptErr error
}

type acceptResult struct {
	conn net.Conn
	err  error
}

func (l *failableListener) Accept() (net.Conn, error) {
	res := make(chan acceptResult, 1)
	go func() {
		conn, err := l.Listener.Accept()
		res <- acceptResult{conn, err}
	}()
	select {
	case r := <-res:
		return r.conn, r.err
	case <-l.fail:
		return nil, l.acceptErr
	}
}

// newRealListener makes Run use a real loopback listener, and returns it.
func newRealListener(t *testing.T, acceptErr error) *failableListener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	fl := &failableListener{Listener: l, fail: make(chan struct{}), acceptErr: acceptErr}
	useListener(t, fl)
	return fl
}

// exportOver sends one Export to addr over gRPC. The returned channel receives
// the call's error.
func exportOver(t *testing.T, addr string) <-chan error {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := colmetricspb.NewMetricsServiceClient(conn).Export(ctx, metricsRequest(makeGauge("in_flight_metric", "", "")))
		done <- err
	}()
	return done
}

func startRun(ctx context.Context, ing *OtlpIngester) <-chan error {
	done := make(chan error, 1)
	go func() { done <- ing.Run(ctx) }()
	return done
}

// waitRun returns the result of Run, failing the test if Run has not returned
// within 10 seconds.
func waitRun(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

// seenOrderStore records whether a catalog upsert ran after the seen cache was closed.
type seenOrderStore struct {
	fakeStore
	seen               *fakeCatalogSeenCache
	upsertedAfterClose bool
}

func (s *seenOrderStore) UpsertMetricsCatalog(ctx context.Context, items []db.MetricCatalogItem) error {
	if s.seen.closed {
		s.upsertedAfterClose = true
	}
	return s.fakeStore.UpsertMetricsCatalog(ctx, items)
}

// blockingStore's upserts block until ctx is done.
type blockingStore struct {
	fakeStore
}

func (s *blockingStore) UpsertMetricsCatalog(ctx context.Context, _ []db.MetricCatalogItem) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestRun_ServeErrorFlushesBufferedCatalog verifies a serve failure still
// flushes the catalog buffer before Run returns the error.
func TestRun_ServeErrorFlushesBufferedCatalog(t *testing.T) {
	serveErr := errors.New("accept failed")
	useListener(t, newFakeListener(serveErr))

	store := &fakeStore{}
	ing := newCatalogIngester(t, store, nil)
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"
	exportMetrics(t, ing, makeGauge("buffered_metric", "", ""))

	require.ErrorIs(t, ing.Run(context.Background()), serveErr)
	assert.Equal(t, [][]string{{"buffered_metric"}}, store.upsertedNames())
}

// TestRun_ServeErrorIsNotReplacedByStopTimeout verifies that when a serve
// failure leaves an Export in flight and the graceful stop times out, Run
// still returns the serve error, and the exporter is closed only after the
// Export has returned.
func TestRun_ServeErrorIsNotReplacedByStopTimeout(t *testing.T) {
	serveErr := errors.New("accept failed")
	lis := newRealListener(t, serveErr)

	exp := newBlockingExporter()
	ing := newCatalogIngester(t, &fakeStore{}, nil)
	ing.config.Ingester.DryRun = true
	ing.config.Ingester.GracefulShutdownTimeout = 100 * time.Millisecond
	ing.SetExporter(exp)
	// Keep the downstream timeout from ending the blocked Export before the test does.
	ing.forwarder.timeout = time.Minute

	runDone := startRun(context.Background(), ing)
	exportOver(t, lis.Addr().String())
	<-exp.entered
	close(lis.fail)

	require.ErrorIs(t, waitRun(t, runDone), serveErr)
	exp.mu.Lock()
	defer exp.mu.Unlock()
	assert.True(t, exp.closed)
	assert.False(t, exp.closedWhileActive, "exporter closed while an Export was running")
}

// TestRun_GracefulShutdownLetsInFlightExportFinish verifies that an Export in
// flight when shutdown starts is allowed to finish, and that the exporter and
// usage cache are closed after it has.
func TestRun_GracefulShutdownLetsInFlightExportFinish(t *testing.T) {
	lis := newRealListener(t, nil)

	exp := newBlockingExporter()
	usage := &closeRecordingUsageCache{}
	ing := newCatalogIngester(t, &fakeStore{}, nil)
	ing.config.Ingester.DryRun = true
	ing.config.Ingester.GracefulShutdownTimeout = 5 * time.Second
	ing.SetExporter(exp)
	// Keep the downstream timeout from ending the blocked Export before the test does.
	ing.forwarder.timeout = time.Minute
	ing.SetMetricCache(usage)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := startRun(ctx, ing)
	clientDone := exportOver(t, lis.Addr().String())
	<-exp.entered

	cancel()
	time.Sleep(50 * time.Millisecond)
	close(exp.release)

	require.NoError(t, <-clientDone, "in-flight Export was cut off")
	require.NoError(t, waitRun(t, runDone))
	exp.mu.Lock()
	defer exp.mu.Unlock()
	assert.True(t, exp.closed)
	assert.False(t, exp.closedWhileActive)
	assert.True(t, usage.closed)
}

// TestRun_StuckExportIsForcedAfterGracefulTimeout verifies that an Export that
// does not finish within the graceful timeout is cut off, that Run then returns
// ctx's error, and that the exporter is closed only after the Export has returned.
func TestRun_StuckExportIsForcedAfterGracefulTimeout(t *testing.T) {
	lis := newRealListener(t, nil)

	exp := newBlockingExporter()
	ing := newCatalogIngester(t, &fakeStore{}, nil)
	ing.config.Ingester.DryRun = true
	ing.config.Ingester.GracefulShutdownTimeout = 100 * time.Millisecond
	ing.SetExporter(exp)
	// Keep the downstream timeout from ending the blocked Export before the test does.
	ing.forwarder.timeout = time.Minute

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := startRun(ctx, ing)
	exportOver(t, lis.Addr().String())
	<-exp.entered

	cancel()
	require.ErrorIs(t, waitRun(t, runDone), context.Canceled)
	exp.mu.Lock()
	defer exp.mu.Unlock()
	assert.True(t, exp.closed)
	assert.False(t, exp.closedWhileActive, "exporter closed while an Export was running")
}

// TestRun_FlusherKeepsWritingWhileServerDrains verifies the catalog flusher is
// still running while the gRPC server drains an in-flight Export, so the
// buffered metric is written before the Export finishes.
func TestRun_FlusherKeepsWritingWhileServerDrains(t *testing.T) {
	lis := newRealListener(t, nil)

	store := &fakeStore{}
	exp := newBlockingExporter()
	ing := newCatalogIngester(t, store, nil)
	ing.catalog.flushInterval = 10 * time.Millisecond
	ing.config.Ingester.DryRun = true
	ing.config.Ingester.GracefulShutdownTimeout = 5 * time.Second
	ing.SetExporter(exp)
	// Keep the downstream timeout from ending the blocked Export before the test does.
	ing.forwarder.timeout = time.Minute

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := startRun(ctx, ing)
	clientDone := exportOver(t, lis.Addr().String())
	<-exp.entered

	// The Export queued its metric before it reached the exporter, and is still
	// running, so the server is draining. The flusher must write the metric now.
	cancel()
	require.Eventually(t, func() bool { return len(store.upsertedNames()) > 0 },
		5*time.Second, 5*time.Millisecond, "flusher did not write while the server drained")

	close(exp.release)
	require.NoError(t, <-clientDone)
	require.NoError(t, waitRun(t, runDone))
}

// TestRun_ShutdownFlushesBeforeClosingSeenCache verifies the shutdown flush
// writes the buffered metrics before the seen cache is closed.
func TestRun_ShutdownFlushesBeforeClosingSeenCache(t *testing.T) {
	seen := newFakeCatalogSeenCache()
	store := &seenOrderStore{seen: seen}
	ing := newCatalogIngester(t, store, seen)
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"
	exportMetrics(t, ing, makeGauge("shutdown_metric", "", ""))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, waitRun(t, startRun(ctx, ing)))

	assert.Equal(t, [][]string{{"shutdown_metric"}}, store.upsertedNames())
	assert.False(t, store.upsertedAfterClose, "shutdown flush ran after the seen cache was closed")
	assert.True(t, seen.closed)
}

// TestRun_ShutdownFlushIsBoundedByGracefulTimeout verifies that a shutdown
// flush whose database write never returns is cut off at the graceful timeout.
func TestRun_ShutdownFlushIsBoundedByGracefulTimeout(t *testing.T) {
	ing := newCatalogIngester(t, &blockingStore{}, nil)
	ing.config.Ingester.OTLP.ListenAddress = "127.0.0.1:0"
	ing.config.Ingester.GracefulShutdownTimeout = 100 * time.Millisecond
	exportMetrics(t, ing, makeGauge("stuck_metric", "", ""))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	require.NoError(t, waitRun(t, startRun(ctx, ing)))
	assert.Less(t, time.Since(start), 5*time.Second)
}
