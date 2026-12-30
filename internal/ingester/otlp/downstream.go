package otlp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"

	"github.com/nicolastakashi/prom-analytics-proxy/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	_ "google.golang.org/grpc/balancer/roundrobin"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

var (
	rpcClientDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "ingester_rpc_client_duration_seconds",
			Help:    "Duration of RPC client calls in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"rpc.system", "rpc.service", "rpc.method", "network.transport", "code"},
	)

	canonicalClientLabels = prometheus.Labels{
		"rpc.system":        rpcSystem,
		"rpc.service":       rpcService,
		"rpc.method":        rpcMethod,
		"network.transport": networkTransport,
		"code":              "OK",
	}
)

func init() {
	rpcClientDurationSeconds.With(canonicalClientLabels).Observe(0)
}

type MetricsExporter interface {
	Export(ctx context.Context, req *metricspb.ExportMetricsServiceRequest) error
	Close() error
}

type otlpExporter struct {
	client metricspb.MetricsServiceClient
	conn   *grpc.ClientConn
}

type RetryPolicy struct {
	MaxAttempts          int
	InitialBackoff       time.Duration
	MaxBackoff           time.Duration
	BackoffMultiplier    float64
	RetryableStatusCodes []string
}

type ExporterOptions struct {
	Retry               RetryPolicy
	MaxSendMsgSizeBytes int
	MaxRecvMsgSizeBytes int
	BalancerName        string
	ConnectMinTimeout   time.Duration
	ConnectBaseDelay    time.Duration
	ConnectMaxDelay     time.Duration
	ConnectMultiplier   float64
	// RefreshInterval is how often a DNS target is re-resolved; 0 re-resolves
	// only when a connection fails. A DNS target takes 0 or at least 30s, other
	// targets ignore it, and a negative value is invalid.
	RefreshInterval time.Duration

	// dialOptions are appended to the client's dial options.
	dialOptions []grpc.DialOption
}

func defaultExporterOptions() ExporterOptions {
	return ExporterOptions{
		Retry:               RetryPolicy{MaxAttempts: 2, InitialBackoff: 250 * time.Millisecond, MaxBackoff: 1 * time.Second, BackoffMultiplier: 1.6, RetryableStatusCodes: []string{"UNAVAILABLE"}},
		MaxSendMsgSizeBytes: 10 * 1024 * 1024,
		MaxRecvMsgSizeBytes: 10 * 1024 * 1024,
		ConnectMinTimeout:   500 * time.Millisecond,
		ConnectBaseDelay:    250 * time.Millisecond,
		ConnectMaxDelay:     5 * time.Second,
		ConnectMultiplier:   1.6,
	}
}

type grpcServiceConfigJSON struct {
	LoadBalancingConfig []map[string]interface{} `json:"loadBalancingConfig,omitempty"`
	MethodConfig        []grpcMethodConfigJSON   `json:"methodConfig"`
}
type grpcMethodConfigJSON struct {
	Name        []grpcNameJSON      `json:"name"`
	RetryPolicy grpcRetryPolicyJSON `json:"retryPolicy"`
}
type grpcNameJSON struct {
	Service string `json:"service"`
	Method  string `json:"method"`
}
type grpcRetryPolicyJSON struct {
	MaxAttempts          int      `json:"maxAttempts"`
	InitialBackoff       string   `json:"initialBackoff"`
	MaxBackoff           string   `json:"maxBackoff"`
	BackoffMultiplier    float64  `json:"backoffMultiplier"`
	RetryableStatusCodes []string `json:"retryableStatusCodes"`
}

func buildServiceConfigJSON(o ExporterOptions) (string, error) {
	sec := func(d time.Duration) string {
		return strconv.FormatFloat(float64(d)/float64(time.Second), 'f', -1, 64) + "s"
	}
	cfg := grpcServiceConfigJSON{
		MethodConfig: []grpcMethodConfigJSON{{
			Name:        []grpcNameJSON{{Service: "opentelemetry.proto.collector.metrics.v1.MetricsService", Method: "Export"}},
			RetryPolicy: grpcRetryPolicyJSON{MaxAttempts: o.Retry.MaxAttempts, InitialBackoff: sec(o.Retry.InitialBackoff), MaxBackoff: sec(o.Retry.MaxBackoff), BackoffMultiplier: o.Retry.BackoffMultiplier, RetryableStatusCodes: o.Retry.RetryableStatusCodes},
		}},
	}
	// Add load balancing config if balancer name is specified
	if o.BalancerName == "round_robin" {
		cfg.LoadBalancingConfig = []map[string]interface{}{
			{"round_robin": map[string]interface{}{}},
		}
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// mergeExporterOptions overlays the non-zero fields of opts on the defaults.
func mergeExporterOptions(opts *ExporterOptions) ExporterOptions {
	o := defaultExporterOptions()
	if opts != nil {
		o.dialOptions = opts.dialOptions
		if opts.MaxSendMsgSizeBytes > 0 {
			o.MaxSendMsgSizeBytes = opts.MaxSendMsgSizeBytes
		}
		if opts.MaxRecvMsgSizeBytes > 0 {
			o.MaxRecvMsgSizeBytes = opts.MaxRecvMsgSizeBytes
		}
		if opts.Retry.MaxAttempts > 0 {
			o.Retry.MaxAttempts = opts.Retry.MaxAttempts
		}
		if opts.Retry.InitialBackoff > 0 {
			o.Retry.InitialBackoff = opts.Retry.InitialBackoff
		}
		if opts.Retry.MaxBackoff > 0 {
			o.Retry.MaxBackoff = opts.Retry.MaxBackoff
		}
		if opts.Retry.BackoffMultiplier > 0 {
			o.Retry.BackoffMultiplier = opts.Retry.BackoffMultiplier
		}
		if len(opts.Retry.RetryableStatusCodes) > 0 {
			o.Retry.RetryableStatusCodes = opts.Retry.RetryableStatusCodes
		}
		if opts.BalancerName != "" {
			o.BalancerName = opts.BalancerName
		}
		if opts.ConnectMinTimeout > 0 {
			o.ConnectMinTimeout = opts.ConnectMinTimeout
		}
		if opts.ConnectBaseDelay > 0 {
			o.ConnectBaseDelay = opts.ConnectBaseDelay
		}
		if opts.ConnectMaxDelay > 0 {
			o.ConnectMaxDelay = opts.ConnectMaxDelay
		}
		if opts.ConnectMultiplier > 0 {
			o.ConnectMultiplier = opts.ConnectMultiplier
		}
		o.RefreshInterval = opts.RefreshInterval
	}
	return o
}

func NewOTLPExporter(endpoint string, opts *ExporterOptions) (MetricsExporter, error) {
	o := mergeExporterOptions(opts)
	errRefreshInterval := fmt.Errorf("downstream refresh interval %s must be 0 or at least %s", o.RefreshInterval, minRefreshInterval)
	if o.RefreshInterval < 0 {
		return nil, errRefreshInterval
	}
	serviceConfig, err := buildServiceConfigJSON(o)
	if err != nil {
		return nil, err
	}
	connectParams := grpc.ConnectParams{
		MinConnectTimeout: o.ConnectMinTimeout,
		Backoff: backoff.Config{
			BaseDelay:  o.ConnectBaseDelay,
			Multiplier: o.ConnectMultiplier,
			Jitter:     0.2,
			MaxDelay:   o.ConnectMaxDelay,
		},
	}
	dialOptions := append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(serviceConfig),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallSendMsgSize(o.MaxSendMsgSizeBytes),
			// grpc-go only retries requests that fit its replay buffer (256 KiB
			// by default); size it to the send limit so large batches still retry.
			// The limit is per RPC, and grpc-go buffers each request even with
			// retries disabled, for transparent retries, so every concurrent
			// forward can hold up to the send limit in memory.
			// MaxRetryRPCBufferSize is experimental in grpc-go: an upgrade can
			// change or remove it. TestForwarder_UnavailableAttemptsFollowRetryPolicy
			// catches it no longer taking effect.
			grpc.MaxRetryRPCBufferSize(o.MaxSendMsgSizeBytes),
			grpc.MaxCallRecvMsgSize(o.MaxRecvMsgSizeBytes),
		),
		grpc.WithConnectParams(connectParams),
		grpc.WithStatsHandler(retryCounter{}),
	}, o.dialOptions...)
	if o.RefreshInterval > 0 {
		dialOptions = append(dialOptions, grpc.WithResolvers(pollingDNSBuilder{dns: resolver.Get("dns"), interval: o.RefreshInterval}))
	}
	conn, err := grpc.NewClient(endpoint, dialOptions...)
	if err != nil {
		return nil, err
	}
	// The target's scheme is known only once the client has parsed it; an
	// endpoint without one defaults to dns.
	if o.RefreshInterval > 0 && o.RefreshInterval < minRefreshInterval && strings.HasPrefix(conn.CanonicalTarget(), "dns:") {
		_ = conn.Close()
		return nil, errRefreshInterval
	}
	return &otlpExporter{client: metricspb.NewMetricsServiceClient(conn), conn: conn}, nil
}

func (e *otlpExporter) Export(ctx context.Context, req *metricspb.ExportMetricsServiceRequest) error {
	start := time.Now()
	_, err := e.client.Export(context.WithValue(ctx, attemptsKey{}, new(atomic.Int32)), req)
	code := "OK"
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
	rpcClientDurationSeconds.With(labels).Observe(time.Since(start).Seconds())
	return err
}

func (e *otlpExporter) Close() error {
	return e.conn.Close()
}

// attemptsKey keys the number of attempts an Export call has ended.
type attemptsKey struct{}

// transparentKey keys whether an attempt is a transparent retry.
type transparentKey struct{}

// retryCounter counts in ingester_exporter_retries_total every attempt of an
// Export call after its first, made by the gRPC retry policy. It counts
// attempts as they end: grpc-go begins, and discards unended, an extra attempt
// when a retry follows a failure to create the stream. Transparent retries,
// which grpc-go makes on its own for a request that never reached the server,
// are not counted, except one made when stream creation fails, which grpc-go
// reports like a policy retry.
type retryCounter struct{}

func (retryCounter) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	if _, ok := ctx.Value(attemptsKey{}).(*atomic.Int32); !ok {
		return ctx
	}
	return context.WithValue(ctx, transparentKey{}, new(atomic.Bool))
}

func (retryCounter) HandleRPC(ctx context.Context, s stats.RPCStats) {
	transparent, ok := ctx.Value(transparentKey{}).(*atomic.Bool)
	if !ok {
		return
	}
	switch s := s.(type) {
	case *stats.Begin:
		transparent.Store(s.IsTransparentRetryAttempt)
	case *stats.End:
		if n := ctx.Value(attemptsKey{}).(*atomic.Int32); !transparent.Load() && n.Add(1) > 1 {
			exporterRetriesTotal.Inc()
		}
	}
}

func (retryCounter) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (retryCounter) HandleConn(context.Context, stats.ConnStats) {}

// forwarder sends requests to the downstream endpoint under a timeout that
// covers the whole forward: every attempt of the exporter's gRPC retry policy
// and every backoff wait between them. A forwarder without an exporter has no
// downstream.
type forwarder struct {
	exporter MetricsExporter
	timeout  time.Duration
}

func (f *forwarder) enabled() bool { return f.exporter != nil }

// setExporter replaces the exporter; nil leaves no downstream.
func (f *forwarder) setExporter(exp MetricsExporter) { f.exporter = exp }

// forward sends req downstream and returns nil, or the error that ended the send.
func (f *forwarder) forward(ctx context.Context, req *metricspb.ExportMetricsServiceRequest) error {
	tout := computeExportTimeout(ctx, f.timeout)
	fctx, cancel := context.WithTimeout(ctx, tout)
	defer cancel()

	return f.exporter.Export(fctx, req)
}

// close closes the exporter, if any.
func (f *forwarder) close() {
	if f.exporter != nil {
		_ = f.exporter.Close()
	}
}

func initDownstreamExporter(cfg *config.Config) (MetricsExporter, error) {
	downstreamEndpoint := cfg.Ingester.OTLP.DownstreamAddress
	if downstreamEndpoint == "" {
		return nil, nil
	}
	opts := downstreamExporterOptions(cfg)
	return NewOTLPExporter(downstreamEndpoint, &opts)
}

// downstreamExporterOptions maps the downstream settings in cfg to exporter options.
func downstreamExporterOptions(cfg *config.Config) ExporterOptions {
	return ExporterOptions{
		MaxSendMsgSizeBytes: cfg.Ingester.OTLP.DownstreamGRPCMaxSendMsgSizeBytes,
		MaxRecvMsgSizeBytes: cfg.Ingester.OTLP.DownstreamGRPCMaxRecvMsgSizeBytes,
		BalancerName:        cfg.Ingester.OTLP.BalancerName,
		Retry: RetryPolicy{
			MaxAttempts:          cfg.Ingester.OTLP.DownstreamRetryMaxAttempts,
			InitialBackoff:       cfg.Ingester.OTLP.DownstreamRetryInitialBackoff,
			MaxBackoff:           cfg.Ingester.OTLP.DownstreamRetryMaxBackoff,
			BackoffMultiplier:    cfg.Ingester.OTLP.DownstreamRetryBackoffMultiplier,
			RetryableStatusCodes: cfg.Ingester.OTLP.DownstreamRetryCodes,
		},
		ConnectMinTimeout: cfg.Ingester.OTLP.DownstreamConnectMinTimeout,
		ConnectBaseDelay:  cfg.Ingester.OTLP.DownstreamConnectBaseDelay,
		ConnectMaxDelay:   cfg.Ingester.OTLP.DownstreamConnectMaxDelay,
		ConnectMultiplier: cfg.Ingester.OTLP.DownstreamConnectBackoffMultiplier,
		RefreshInterval:   cfg.Ingester.OTLP.DownstreamRefreshInterval,
	}
}

func computeExportTimeout(ctx context.Context, base time.Duration) time.Duration {
	tout := base
	if deadline, ok := ctx.Deadline(); ok {
		if d := time.Until(deadline); d > 0 && d < tout {
			tout = d - 50*time.Millisecond
			if tout <= 0 {
				tout = 50 * time.Millisecond
			}
		}
	}
	return tout
}
