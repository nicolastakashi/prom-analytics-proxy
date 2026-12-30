package otlp

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/resolver"
)

// minRefreshInterval is the shortest refresh interval that takes effect on a DNS
// target: after a successful lookup, grpc's DNS resolver waits at least 30
// seconds before the next.
const minRefreshInterval = 30 * time.Second

// errEmptyResolution is a DNS answer that names no backend (NXDOMAIN or NODATA),
// which grpc's DNS resolver passes on as a successful resolution.
var errEmptyResolution = errors.New("downstream DNS resolution returned no addresses")

var (
	downstreamResolvedBackends = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "ingester_downstream_resolved_backends",
			Help: "Number of downstream backend addresses in the last successful DNS resolution; reported only for a DNS address with the refresh interval set",
		},
	)
	downstreamLastRefreshTimestampSeconds = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "ingester_downstream_last_refresh_timestamp_seconds",
			Help: "Unix time of the last successful DNS resolution of the downstream address; reported only for a DNS address with the refresh interval set",
		},
	)
)

// pollingDNSBuilder builds grpc's DNS resolver, asking it to re-resolve every
// interval and reporting each resolution it applies to the downstream metrics.
// A re-resolve that fails or names no backend leaves the last good address list
// in place.
type pollingDNSBuilder struct {
	dns      resolver.Builder
	interval time.Duration
}

func (pollingDNSBuilder) Scheme() string { return "dns" }

func (b pollingDNSBuilder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	inner, err := b.dns.Build(target, reportingClientConn{ClientConn: cc}, opts)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &pollingResolver{Resolver: inner, cancel: cancel, done: make(chan struct{})}
	go p.poll(ctx, b.interval)
	return p, nil
}

type pollingResolver struct {
	resolver.Resolver
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *pollingResolver) poll(ctx context.Context, interval time.Duration) {
	defer close(p.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.ResolveNow(resolver.ResolveNowOptions{})
		}
	}
}

func (p *pollingResolver) Close() {
	p.cancel()
	<-p.done
	p.Resolver.Close()
}

// reportingClientConn records each resolution the channel accepts. A state with
// no backend never reaches the channel: it is reported as a resolver error, and
// returned as one so that the DNS resolver retries with backoff.
type reportingClientConn struct {
	resolver.ClientConn
}

func (c reportingClientConn) UpdateState(s resolver.State) error {
	backends := len(s.Endpoints)
	if backends == 0 {
		backends = len(s.Addresses)
	}
	if backends == 0 {
		c.ReportError(errEmptyResolution)
		return errEmptyResolution
	}
	if err := c.ClientConn.UpdateState(s); err != nil {
		return err
	}
	downstreamResolvedBackends.Set(float64(backends))
	downstreamLastRefreshTimestampSeconds.Set(float64(time.Now().Unix()))
	return nil
}
