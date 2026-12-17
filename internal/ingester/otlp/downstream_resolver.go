package otlp

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/resolver"
)

// minRefreshInterval is the shortest refresh interval that takes effect: grpc's
// DNS resolver looks up at most once every 30 seconds.
const minRefreshInterval = 30 * time.Second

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
// A failed re-resolve leaves the last good address list in place.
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

// reportingClientConn records each resolution the channel accepts.
type reportingClientConn struct {
	resolver.ClientConn
}

func (c reportingClientConn) UpdateState(s resolver.State) error {
	err := c.ClientConn.UpdateState(s)
	if err != nil {
		return err
	}
	backends := len(s.Endpoints)
	if backends == 0 {
		backends = len(s.Addresses)
	}
	downstreamResolvedBackends.Set(float64(backends))
	downstreamLastRefreshTimestampSeconds.Set(float64(time.Now().Unix()))
	return nil
}
