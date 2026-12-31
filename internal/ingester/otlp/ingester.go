package otlp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1pb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

const (
	rpcMethod  = "Export"
	rpcService = "opentelemetry.proto.collector.metrics.v1.MetricsService"
	rpcOkCode  = "OK"

	defaultCatalogBufferSize       = 10000
	defaultCatalogFlushInterval    = 30 * time.Second
	defaultCatalogSeenTTL          = time.Hour
	defaultGracefulShutdownTimeout = 30 * time.Second
	defaultDownstreamTimeout       = 5 * time.Second
)

type OtlpIngester struct {
	metricspb.UnimplementedMetricsServiceServer
	config *config.Config

	forwarder *forwarder
	usage     *usageFilter
	healthSrv *health.Server

	allowedJobs map[string]struct{}
	deniedJobs  map[string]struct{}

	catalog *catalogSync // nil: catalog sync disabled

	// inFlight counts Export calls still running, so shutdown can wait for
	// them after a forced gRPC stop, which does not wait for handlers.
	inFlight sync.WaitGroup
}

// listenTCP opens the OTLP listener. Tests replace it to force listener and
// serve failures.
var listenTCP = net.Listen

func NewOtlpIngester(config *config.Config, store Store) (*OtlpIngester, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if store == nil {
		return nil, fmt.Errorf("store cannot be nil")
	}

	allowedJobs, deniedJobs := buildJobSets(config)

	exportTimeout := defaultDownstreamTimeout
	if config.Ingester.OTLP.DownstreamTimeout > 0 {
		exportTimeout = config.Ingester.OTLP.DownstreamTimeout
	}

	catalog := newCatalogSync(config, store)

	return &OtlpIngester{
		config:      config,
		forwarder:   &forwarder{timeout: exportTimeout},
		usage:       newUsageFilter(config, store),
		healthSrv:   health.NewServer(),
		allowedJobs: allowedJobs,
		deniedJobs:  deniedJobs,
		catalog:     catalog,
	}, nil
}

func buildJobSets(cfg *config.Config) (map[string]struct{}, map[string]struct{}) {
	toSet := func(xs []string) map[string]struct{} {
		if len(xs) == 0 {
			return nil
		}
		m := make(map[string]struct{}, len(xs))
		for _, s := range xs {
			if s == "" {
				continue
			}
			m[s] = struct{}{}
		}
		return m
	}
	return toSet(cfg.Ingester.AllowedJobs), toSet(cfg.Ingester.DeniedJobs)
}

// Run serves OTLP until ctx is done or the server fails. Every return goes
// through one shutdown path: stop the gRPC server (waiting for in-flight Export
// calls), stop the catalog flusher and wait for it to finish, flush the catalog,
// then close the downstream exporter, the usage cache and the catalog's seen
// cache. The flusher is not tied to ctx, so it keeps running while the gRPC
// server drains.
func (i *OtlpIngester) Run(ctx context.Context) (err error) {
	timeout := i.config.Ingester.GracefulShutdownTimeout
	if timeout <= 0 {
		timeout = defaultGracefulShutdownTimeout
	}

	flushCtx, stopFlusher := context.WithCancel(context.WithoutCancel(ctx))
	var (
		grpcServer  *grpc.Server
		flusherDone chan struct{}
		timedOut    bool
	)
	defer func() {
		if grpcServer != nil {
			shutdownDone := make(chan struct{})
			go func() {
				grpcServer.GracefulStop()
				close(shutdownDone)
			}()
			select {
			case <-shutdownDone:
			case <-time.After(timeout):
				grpcServer.Stop()
				// Stop cancels the RPCs' contexts but does not wait for their
				// handlers; wait so no Export is still writing when we flush and close.
				i.inFlight.Wait()
				timedOut = true
			}
		}
		stopFlusher()
		if flusherDone != nil {
			<-flusherDone
		}

		i.catalog.flushOnShutdown(timeout)

		i.forwarder.close()
		i.usage.close()
		i.catalog.close()
		if timedOut && err == nil {
			err = ctx.Err()
		}
	}()

	lis, err := listenTCP("tcp", i.config.Ingester.OTLP.ListenAddress)
	if err != nil {
		return err
	}

	exp, err := initDownstreamExporter(i.config)
	if err != nil {
		_ = lis.Close()
		return err
	}
	if exp != nil {
		i.forwarder.setExporter(exp)
		slog.InfoContext(ctx, "ingester.downstream.connected", "endpoint", i.config.Ingester.OTLP.DownstreamAddress)
	} else {
		slog.InfoContext(ctx, "ingester.downstream.disabled")
	}

	grpcServer = grpc.NewServer(grpcServerOptions(i.config)...)
	metricspb.RegisterMetricsServiceServer(grpcServer, i)
	healthpb.RegisterHealthServer(grpcServer, i.healthSrv)
	reflection.Register(grpcServer)

	slog.InfoContext(ctx, "ingester.starting", "address", i.config.Ingester.OTLP.ListenAddress)

	serveErrCh := make(chan error, 1)
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
			serveErrCh <- err
		}
		close(serveErrCh)
	}()

	i.healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)

	flusherDone = make(chan struct{})
	go func() {
		defer close(flusherDone)
		i.catalog.run(flushCtx)
	}()

	select {
	case <-ctx.Done():
		i.healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		if d := i.config.Ingester.DrainDelay; d > 0 {
			time.Sleep(d)
		}
		_ = lis.Close()
		return nil
	case serveErr := <-serveErrCh:
		if serveErr != nil && !errors.Is(serveErr, net.ErrClosed) {
			return serveErr
		}
		return nil
	}
}

func grpcServerOptions(cfg *config.Config) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(func() int {
			if cfg != nil && cfg.Ingester.OTLP.GRPCMaxRecvMsgSizeBytes > 0 {
				return cfg.Ingester.OTLP.GRPCMaxRecvMsgSizeBytes
			}
			return 10 * 1024 * 1024
		}()),
		grpc.MaxSendMsgSize(func() int {
			if cfg != nil && cfg.Ingester.OTLP.GRPCMaxSendMsgSizeBytes > 0 {
				return cfg.Ingester.OTLP.GRPCMaxSendMsgSizeBytes
			}
			return 10 * 1024 * 1024
		}()),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle:     5 * time.Minute,
			MaxConnectionAge:      0,
			MaxConnectionAgeGrace: 30 * time.Second,
			Time:                  2 * time.Minute,
			Timeout:               20 * time.Second,
		}),
	}
}

func logExportSuccess(ctx context.Context, downstreamEnabled, dryRun bool) {
	slog.DebugContext(ctx, "ingester.export.success",
		"rpc.method", rpcMethod,
		"downstream.enabled", downstreamEnabled,
		"dry_run", dryRun,
	)
}

func logExportFailure(ctx context.Context, err error, downstreamEnabled bool) {
	code := status.Code(err)
	switch {
	case errors.Is(err, context.Canceled) || code == codes.Canceled:
		slog.DebugContext(ctx, "ingester.export.canceled",
			"rpc.method", rpcMethod,
			"downstream.enabled", downstreamEnabled,
		)
		return
	case errors.Is(err, context.DeadlineExceeded) || code == codes.DeadlineExceeded:
		slog.InfoContext(ctx, "ingester.export.deadline_exceeded",
			"rpc.method", rpcMethod,
			"downstream.enabled", downstreamEnabled,
		)
		return
	default:
		slog.ErrorContext(ctx, "ingester.export.failure",
			"rpc.method", rpcMethod,
			"grpc.status_code", code.String(),
			"err", err,
			"downstream.enabled", downstreamEnabled,
		)
	}
}

func (i *OtlpIngester) Export(ctx context.Context, req *metricspb.ExportMetricsServiceRequest) (_ *metricspb.ExportMetricsServiceResponse, err error) {
	i.inFlight.Add(1)
	defer i.inFlight.Done()
	start := time.Now()
	rpcInFlight.Inc()
	defer func() {
		rpcInFlight.Dec()
		code := rpcOkCode
		if err != nil {
			code = status.Code(err).String()
		}
		labels := prometheus.Labels{
			"rpc.system":        rpcSystem,
			"rpc.service":       rpcService,
			"rpc.method":        rpcMethod,
			"network.transport": networkTransport,
			"code":              code,
		}
		rpcServerDurationSeconds.With(labels).Observe(time.Since(start).Seconds())
	}()

	metrics, seenDatapoints := collectNamesAndCounts(req)
	if seenDatapoints > 0 {
		receiverReceivedMetricPointsTotal.Add(float64(seenDatapoints))
	}

	if len(metrics) == 0 {
		return &metricspb.ExportMetricsServiceResponse{}, nil
	}

	i.catalog.add(ctx, metrics)

	unused := i.usage.unusedMetrics(ctx, metrics)
	slog.DebugContext(ctx, "ingester.unused_metrics.count", "count", len(unused))

	dryRun := i.config.Ingester.DryRun

	var droppedDatapoints int64

	if len(unused) > 0 {
		if dryRun {
			droppedDatapoints = countWouldDrop(req, unused, i.allowedJobs, i.deniedJobs)
		} else {
			droppedDatapoints = filterUnused(req, unused, i.allowedJobs, i.deniedJobs)
		}
		if droppedDatapoints > 0 {
			processorDroppedMetricPointsTotal.With(prometheus.Labels{"reason": "unused_metric"}).Add(float64(droppedDatapoints))
		}
	}

	if !i.forwarder.enabled() {
		logExportSuccess(ctx, false, dryRun)
		return &metricspb.ExportMetricsServiceResponse{}, nil
	}
	if err = i.forwarder.forward(ctx, req); err != nil {
		logExportFailure(ctx, err, true)
		return nil, err
	}
	logExportSuccess(ctx, true, dryRun)
	return &metricspb.ExportMetricsServiceResponse{}, nil
}

func (i *OtlpIngester) SetExporter(exp MetricsExporter) { i.forwarder.setExporter(exp) }

func (i *OtlpIngester) SetMetricCache(cache MetricUsageCache) {
	i.usage.setCache(cache)
}

// IsReady reports whether the ingester is ready to serve OTLP traffic.
// It delegates to the gRPC health server and returns true only when the
// health status for the empty service name ("") is SERVING.
func (i *OtlpIngester) IsReady(ctx context.Context) bool {
	if i == nil || i.healthSrv == nil {
		return false
	}

	resp, err := i.healthSrv.Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		slog.ErrorContext(ctx, "ingester.readiness.health_check_error", "err", err)
		return false
	}

	return resp.Status == healthpb.HealthCheckResponse_SERVING
}

// collectNamesAndCounts returns the metrics of req with a Prometheus name and
// the number of datapoints of all its metrics, named or not.
func collectNamesAndCounts(req *metricspb.ExportMetricsServiceRequest) ([]*metricsv1pb.Metric, int64) {
	var named []*metricsv1pb.Metric
	var datapoints int64
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				datapoints += int64(countMetricDatapoints(m))
				if prometheusMetricName(m) != "" {
					named = append(named, m)
				}
			}
		}
	}
	return named, datapoints
}

func resolveJob(res *resourcepb.Resource) string {
	if res == nil {
		receiverMissingJobTotal.Inc()
		return ""
	}
	job := AttrView(res.GetAttributes()).Get("job")
	if job == "" {
		job = AttrView(res.GetAttributes()).Get("service.name")
	}
	if job == "" {
		receiverMissingJobTotal.Inc()
	}
	return job
}

func isUnusedDropActive(job string, allowed, denied map[string]struct{}) bool {
	if len(allowed) > 0 {
		if _, ok := allowed[job]; !ok {
			return false
		}
	}
	if _, ok := denied[job]; ok {
		return false
	}
	return true
}

func shouldDropUnused(res *resourcepb.Resource, metricName string, unused, allowed, denied map[string]struct{}) bool {
	if _, unusedMetric := unused[metricName]; !unusedMetric {
		return false
	}
	return isUnusedDropActive(resolveJob(res), allowed, denied)
}

// countWouldDrop returns the datapoints filterUnused would drop from req.
func countWouldDrop(req *metricspb.ExportMetricsServiceRequest, unused, allowed, denied map[string]struct{}) int64 {
	var droppedDatapoints int64
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if name := prometheusMetricName(m); name != "" {
					if shouldDropUnused(rm.Resource, name, unused, allowed, denied) {
						droppedDatapoints += int64(countMetricDatapoints(m))
					}
				}
			}
		}
	}
	return droppedDatapoints
}

// filterUnused removes the unused metrics from req and returns the datapoints
// dropped.
func filterUnused(req *metricspb.ExportMetricsServiceRequest, unused, allowed, denied map[string]struct{}) int64 {
	cfg := FilterConfig{
		MetricKeep: func(ctx FilterContext) bool {
			return !shouldDropUnused(ctx.Resource, prometheusMetricName(ctx.Metric), unused, allowed, denied)
		},
	}
	return int64(FilterExport(req, cfg))
}

// FlushCatalog writes any metrics waiting for the catalog to the database.
func (i *OtlpIngester) FlushCatalog(ctx context.Context) {
	i.catalog.flush(ctx)
}

func RegisterOTLPFlags(flagSet *flag.FlagSet) {
	flagSet.StringVar(&config.DefaultConfig.Ingester.OTLP.ListenAddress, "otlp-listen-address", ":4317", "The address the metrics ingester should listen on.")
	flagSet.StringVar(&config.DefaultConfig.Ingester.OTLP.DownstreamAddress, "otlp-downstream-address", "", "Optional downstream OTLP gRPC address to forward filtered metrics")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.GRPCMaxRecvMsgSizeBytes, "otlp-max-recv-bytes", config.DefaultConfig.Ingester.OTLP.GRPCMaxRecvMsgSizeBytes, "Max gRPC receive message size for OTLP server (bytes)")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.GRPCMaxSendMsgSizeBytes, "otlp-max-send-bytes", config.DefaultConfig.Ingester.OTLP.GRPCMaxSendMsgSizeBytes, "Max gRPC send message size for OTLP server (bytes)")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.DownstreamGRPCMaxRecvMsgSizeBytes, "otlp-downstream-max-recv-bytes", config.DefaultConfig.Ingester.OTLP.DownstreamGRPCMaxRecvMsgSizeBytes, "Max gRPC receive message size for downstream OTLP client (bytes)")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.DownstreamGRPCMaxSendMsgSizeBytes, "otlp-downstream-max-send-bytes", config.DefaultConfig.Ingester.OTLP.DownstreamGRPCMaxSendMsgSizeBytes, "Max gRPC send message size for downstream OTLP client (bytes)")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamTimeout, "otlp-downstream-timeout", config.DefaultConfig.Ingester.OTLP.DownstreamTimeout, "Timeout for each forward to the downstream OTLP endpoint, covering every retry attempt and backoff wait, shortened when the incoming request's deadline leaves less time. 0 or negative uses the default.")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.DownstreamRetryMaxAttempts, "otlp-downstream-retry-max-attempts", config.DefaultConfig.Ingester.OTLP.DownstreamRetryMaxAttempts, "Downstream OTLP retry max attempts, the first included: 2 to 5, higher values are capped at 5; fewer are made when -otlp-downstream-timeout expires first")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamRetryInitialBackoff, "otlp-downstream-retry-initial-backoff", config.DefaultConfig.Ingester.OTLP.DownstreamRetryInitialBackoff, "Downstream OTLP retry initial backoff (duration)")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamRetryMaxBackoff, "otlp-downstream-retry-max-backoff", config.DefaultConfig.Ingester.OTLP.DownstreamRetryMaxBackoff, "Downstream OTLP retry max backoff (duration)")
	flagSet.Float64Var(&config.DefaultConfig.Ingester.OTLP.DownstreamRetryBackoffMultiplier, "otlp-downstream-retry-backoff-multiplier", config.DefaultConfig.Ingester.OTLP.DownstreamRetryBackoffMultiplier, "Downstream OTLP retry backoff multiplier")
	flagSet.Func("otlp-downstream-retry-codes", "Comma-separated gRPC status codes to retry (e.g., UNAVAILABLE,RESOURCE_EXHAUSTED)", func(v string) error {
		if v == "" {
			config.DefaultConfig.Ingester.OTLP.DownstreamRetryCodes = nil
			return nil
		}
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		config.DefaultConfig.Ingester.OTLP.DownstreamRetryCodes = out
		return nil
	})
	flagSet.StringVar(&config.DefaultConfig.Ingester.OTLP.BalancerName, "otlp-balancer-name", "", "gRPC load balancer name for downstream OTLP client (e.g., round_robin). If empty, defaults to pick_first")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamConnectMinTimeout, "otlp-downstream-connect-min-timeout", config.DefaultConfig.Ingester.OTLP.DownstreamConnectMinTimeout, "Minimum connect timeout for downstream OTLP client dial attempts")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamConnectBaseDelay, "otlp-downstream-connect-base-delay", config.DefaultConfig.Ingester.OTLP.DownstreamConnectBaseDelay, "Base delay for downstream OTLP client dial backoff")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.DownstreamConnectMaxDelay, "otlp-downstream-connect-max-delay", config.DefaultConfig.Ingester.OTLP.DownstreamConnectMaxDelay, "Max delay for downstream OTLP client dial backoff")
	flagSet.Float64Var(&config.DefaultConfig.Ingester.OTLP.DownstreamConnectBackoffMultiplier, "otlp-downstream-connect-backoff-multiplier", config.DefaultConfig.Ingester.OTLP.DownstreamConnectBackoffMultiplier, "Multiplier applied to downstream OTLP client dial backoff")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.OTLP.LookupTimeout, "otlp-lookup-timeout", config.DefaultConfig.Ingester.OTLP.LookupTimeout, "Time limit for looking up a request's metric usage in the cache and database, shortened to leave 1s of the incoming request's deadline for forwarding downstream. 0 or negative uses the default.")
	flagSet.IntVar(&config.DefaultConfig.Ingester.OTLP.LookupChunkSize, "otlp-lookup-chunk-size", config.DefaultConfig.Ingester.OTLP.LookupChunkSize, "Batch size for database lookups when checking metric usage (default 500, SQLite max 999)")
	flagSet.BoolVar(&config.DefaultConfig.Ingester.Redis.Enabled, "ingester-cache-enabled", config.DefaultConfig.Ingester.Redis.Enabled, "Enable metric usage caching")
	flagSet.StringVar(&config.DefaultConfig.Ingester.Redis.Addr, "ingester-cache-addr", config.DefaultConfig.Ingester.Redis.Addr, "Cache server address (host:port)")
	flagSet.StringVar(&config.DefaultConfig.Ingester.Redis.Username, "ingester-cache-username", config.DefaultConfig.Ingester.Redis.Username, "Cache username (optional)")
	flagSet.StringVar(&config.DefaultConfig.Ingester.Redis.Password, "ingester-cache-password", config.DefaultConfig.Ingester.Redis.Password, "Cache password (optional)")
	flagSet.IntVar(&config.DefaultConfig.Ingester.Redis.DB, "ingester-cache-db", config.DefaultConfig.Ingester.Redis.DB, "Cache database number")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.Redis.UsedTTL, "ingester-cache-used-ttl", config.DefaultConfig.Ingester.Redis.UsedTTL, "TTL for caching 'used' metric states")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.Redis.UnusedTTL, "ingester-cache-unused-ttl", config.DefaultConfig.Ingester.Redis.UnusedTTL, "TTL for caching 'unused' metric states")
	flagSet.BoolVar(&config.DefaultConfig.Ingester.Redis.UsedOnly, "ingester-cache-used-only", config.DefaultConfig.Ingester.Redis.UsedOnly, "Only cache 'used' states, never cache 'unused' states")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.Redis.OperationTimeout, "ingester-cache-operation-timeout", config.DefaultConfig.Ingester.Redis.OperationTimeout, "Timeout for cache get/set operations, capped at a tenth of the time the usage lookup has left; the cache is skipped when less than 5ms is left")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.Redis.DialTimeout, "ingester-cache-dial-timeout", config.DefaultConfig.Ingester.Redis.DialTimeout, "TCP dial timeout for Redis connections")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.Redis.ConnWriteTimeout, "ingester-cache-conn-write-timeout", config.DefaultConfig.Ingester.Redis.ConnWriteTimeout, "Read/write timeout for Redis connections")
	flagSet.IntVar(&config.DefaultConfig.Ingester.Redis.BatchSize, "ingester-cache-batch-size", config.DefaultConfig.Ingester.Redis.BatchSize, "Max commands per DoMulti batch")
	flagSet.BoolVar(&config.DefaultConfig.Ingester.CatalogSync.Enabled, "ingester-catalog-sync-enabled", config.DefaultConfig.Ingester.CatalogSync.Enabled, "Enable catalog population from OTLP traffic (disable inventory.metadata_sync_enabled on API server when using this)")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.CatalogSync.FlushInterval, "ingester-catalog-sync-flush-interval", config.DefaultConfig.Ingester.CatalogSync.FlushInterval, "How often to flush buffered metrics to the catalog DB")
	flagSet.IntVar(&config.DefaultConfig.Ingester.CatalogSync.BufferSize, "ingester-catalog-sync-buffer-size", config.DefaultConfig.Ingester.CatalogSync.BufferSize, "Maximum number of unique metrics to buffer before dropping (per flush interval)")
	flagSet.DurationVar(&config.DefaultConfig.Ingester.CatalogSync.SeenTTL, "ingester-catalog-sync-seen-ttl", config.DefaultConfig.Ingester.CatalogSync.SeenTTL, "How long a metric is suppressed from re-flushing after first write (reduces duplicate DB upserts)")
}
