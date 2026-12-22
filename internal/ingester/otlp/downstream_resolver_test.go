package otlp

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/resolver"
)

// fakeInnerResolver stands in for grpc's DNS resolver under pollingDNSBuilder.
type fakeInnerResolver struct {
	resolves atomic.Int64
	closes   atomic.Int64
	// gate, when set, blocks ResolveNow until it is closed.
	gate chan struct{}
}

func (f *fakeInnerResolver) ResolveNow(resolver.ResolveNowOptions) {
	f.resolves.Add(1)
	if f.gate != nil {
		<-f.gate
	}
}

func (f *fakeInnerResolver) Close() { f.closes.Add(1) }

type fakeInnerBuilder struct{ inner *fakeInnerResolver }

func (b fakeInnerBuilder) Scheme() string { return "dns" }

func (b fakeInnerBuilder) Build(resolver.Target, resolver.ClientConn, resolver.BuildOptions) (resolver.Resolver, error) {
	return b.inner, nil
}

type failingInnerBuilder struct{ err error }

func (failingInnerBuilder) Scheme() string { return "dns" }

func (b failingInnerBuilder) Build(resolver.Target, resolver.ClientConn, resolver.BuildOptions) (resolver.Resolver, error) {
	return nil, b.err
}

// buildPolling builds a pollingResolver over inner and stops its poll goroutine on cleanup.
func buildPolling(t *testing.T, inner *fakeInnerResolver, interval time.Duration) *pollingResolver {
	t.Helper()
	r, err := pollingDNSBuilder{dns: fakeInnerBuilder{inner: inner}, interval: interval}.Build(resolver.Target{}, nil, resolver.BuildOptions{})
	require.NoError(t, err)
	p, ok := r.(*pollingResolver)
	require.True(t, ok)
	t.Cleanup(func() {
		if inner.gate != nil {
			select {
			case <-inner.gate:
			default:
				close(inner.gate)
			}
		}
		p.cancel()
		<-p.done
	})
	return p
}

// Close closes the inner resolver exactly once.
func TestPollingResolver_CloseClosesInnerResolverOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &fakeInnerResolver{}
		p := buildPolling(t, inner, time.Minute)

		p.Close()

		require.EqualValues(t, 1, inner.closes.Load())
	})
}

// Close stops the periodic re-resolution.
func TestPollingResolver_CloseStopsReResolving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &fakeInnerResolver{}
		p := buildPolling(t, inner, time.Minute)
		time.Sleep(3*time.Minute + time.Second)
		require.EqualValues(t, 3, inner.resolves.Load())

		p.Close()
		time.Sleep(10 * time.Minute)

		require.EqualValues(t, 3, inner.resolves.Load())
	})
}

// Close returns only once an in-flight re-resolution has finished, and closes
// the inner resolver after it.
func TestPollingResolver_CloseWaitsForInFlightReResolution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &fakeInnerResolver{gate: make(chan struct{})}
		p := buildPolling(t, inner, time.Minute)
		time.Sleep(time.Minute + time.Second)
		require.EqualValues(t, 1, inner.resolves.Load())

		var closed atomic.Bool
		var wg sync.WaitGroup
		wg.Go(func() {
			p.Close()
			closed.Store(true)
		})
		synctest.Wait()
		require.False(t, closed.Load(), "Close returned while a re-resolution was in flight")
		require.Zero(t, inner.closes.Load(), "inner resolver closed while a re-resolution was in flight")

		close(inner.gate)
		wg.Wait()

		require.True(t, closed.Load())
		require.EqualValues(t, 1, inner.closes.Load())
	})
}

// fakeClientConn is a resolver.ClientConn whose UpdateState returns err.
type fakeClientConn struct {
	resolver.ClientConn
	err error
}

func (c fakeClientConn) UpdateState(resolver.State) error { return c.err }

// A state the channel rejects is returned and leaves the metrics untouched.
// Not parallel: reads and writes process-wide metrics.
func TestReportingClientConn_RejectedStateIsReturnedAndNotReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lastRefresh = "ingester_downstream_last_refresh_timestamp_seconds"
		accepted := reportingClientConn{ClientConn: fakeClientConn{}}
		require.NoError(t, accepted.UpdateState(resolver.State{Addresses: make([]resolver.Address, 1)}))
		require.EqualValues(t, 1, metricValue(t, "ingester_downstream_resolved_backends", nil))
		before := metricValue(t, lastRefresh, nil)
		require.NotZero(t, before)

		time.Sleep(time.Minute)
		rejection := errors.New("bad state")
		rejected := reportingClientConn{ClientConn: fakeClientConn{err: rejection}}
		err := rejected.UpdateState(resolver.State{Addresses: make([]resolver.Address, 7)})

		require.ErrorIs(t, err, rejection)
		require.EqualValues(t, 1, metricValue(t, "ingester_downstream_resolved_backends", nil))
		require.Equal(t, before, metricValue(t, lastRefresh, nil))
	})
}

// A failing inner DNS build is returned with no resolver.
func TestPollingDNSBuilder_BuildReturnsInnerError(t *testing.T) {
	buildErr := errors.New("bad target")
	r, err := pollingDNSBuilder{dns: failingInnerBuilder{err: buildErr}, interval: time.Minute}.Build(resolver.Target{}, nil, resolver.BuildOptions{})

	require.ErrorIs(t, err, buildErr)
	require.Nil(t, r)
}

// The downstream metrics are exposed with these exact help strings.
func TestDownstreamMetrics_HelpStrings(t *testing.T) {
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	help := map[string]string{}
	for _, mf := range mfs {
		help[mf.GetName()] = mf.GetHelp()
	}

	require.Equal(t, "Number of downstream backend addresses in the last successful DNS resolution; reported only for a DNS address with the refresh interval set", help["ingester_downstream_resolved_backends"])
	require.Equal(t, "Unix time of the last successful DNS resolution of the downstream address; reported only for a DNS address with the refresh interval set", help["ingester_downstream_last_refresh_timestamp_seconds"])
}
