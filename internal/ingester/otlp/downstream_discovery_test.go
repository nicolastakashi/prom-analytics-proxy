package otlp

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/stretchr/testify/require"
)

const discoveryEndpoint = "dns:///backends.test.:4317"

// fakeDNS is an in-memory DNS server answering A queries with the current
// address set, reached through net.Resolver.Dial. An empty set is a NODATA answer.
type fakeDNS struct {
	mu      sync.Mutex
	addrs   []string
	aLookup atomic.Int64
	// down makes every connection attempt fail; dials counts the attempts.
	down  atomic.Bool
	dials atomic.Int64
	// nxdomain makes every query answer that the name does not exist.
	nxdomain atomic.Bool
}

// set makes the name exist with ips as its addresses.
func (d *fakeDNS) set(ips ...string) {
	d.nxdomain.Store(false)
	d.mu.Lock()
	d.addrs = ips
	d.mu.Unlock()
}

func (d *fakeDNS) dial(context.Context, string, string) (net.Conn, error) {
	d.dials.Add(1)
	if d.down.Load() {
		return nil, &net.OpError{Op: "dial", Err: net.UnknownNetworkError("dns unreachable")}
	}
	client, server := net.Pipe()
	go d.serve(server)
	return client, nil
}

// serve answers length-prefixed queries, as DNS over a stream connection.
func (d *fakeDNS) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	for {
		var n [2]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return
		}
		buf := make([]byte, binary.BigEndian.Uint16(n[:]))
		if _, err := io.ReadFull(c, buf); err != nil {
			return
		}
		var req dnsmessage.Message
		if req.Unpack(buf) != nil || len(req.Questions) == 0 {
			return
		}
		q := req.Questions[0]
		resp := dnsmessage.Message{
			Header:    dnsmessage.Header{ID: req.ID, Response: true, Authoritative: true, RecursionAvailable: true},
			Questions: req.Questions,
		}
		if q.Type == dnsmessage.TypeA {
			d.aLookup.Add(1)
		}
		if d.nxdomain.Load() {
			resp.RCode = dnsmessage.RCodeNameError
		} else if q.Type == dnsmessage.TypeA {
			d.mu.Lock()
			for _, a := range d.addrs {
				resp.Answers = append(resp.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
					Body:   &dnsmessage.AResource{A: [4]byte(net.ParseIP(a).To4())},
				})
			}
			d.mu.Unlock()
		}
		out, err := resp.Pack()
		if err != nil {
			return
		}
		framed := binary.BigEndian.AppendUint16(nil, uint16(len(out)))
		if _, err := c.Write(append(framed, out...)); err != nil {
			return
		}
	}
}

// prewarmResolverConfig loads net's process-wide system DNS config outside any
// synctest bubble: it is created on first use, and a channel created inside one
// bubble cannot be used from another.
func prewarmResolverConfig() {
	r := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, net.UnknownNetworkError("prewarm")
	}}
	_, _ = r.LookupHost(context.Background(), "prewarm.test.")
}

// discoveryInterval is the refresh interval the discovery tests configure.
const discoveryInterval = time.Minute

// discoveryEnv is a downstream client on a DNS name backed by two backends:
// first at 10.0.0.1 and second at 10.0.0.2.
type discoveryEnv struct {
	dns           *fakeDNS
	first, second *scriptedBackend
	exp           MetricsExporter
}

// Not parallel: points net.DefaultResolver, which grpc's DNS resolver uses, at the fake DNS.
// Must run inside a synctest bubble.
func newDiscoveryEnv(t *testing.T, opts ExporterOptions, initial ...string) *discoveryEnv {
	t.Helper()
	dns := &fakeDNS{}
	origPreferGo, origDial := net.DefaultResolver.PreferGo, net.DefaultResolver.Dial
	net.DefaultResolver.PreferGo, net.DefaultResolver.Dial = true, dns.dial
	t.Cleanup(func() {
		net.DefaultResolver.PreferGo, net.DefaultResolver.Dial = origPreferGo, origDial
	})

	first, second := startScriptedBackend(t, ok), startScriptedBackend(t, ok)
	backends := map[string]*scriptedBackend{"10.0.0.1": first, "10.0.0.2": second}
	dns.set(initial...)

	opts.dialOptions = []grpc.DialOption{dialBufconnBy(func(addr string) (*bufconn.Listener, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		b, ok := backends[host]
		if !ok {
			return nil, &net.OpError{Op: "dial", Err: net.UnknownNetworkError("no such backend")}
		}
		return b.lis, nil
	})}
	exp, err := NewOTLPExporter(discoveryEndpoint, &opts)
	require.NoError(t, err)
	closeConnOnCleanup(t, exp)
	return &discoveryEnv{dns: dns, first: first, second: second, exp: exp}
}

// send exports once a second for d and returns how many exports failed.
func (e *discoveryEnv) send(d time.Duration) int {
	return exportEvery(e.exp, time.Second, d, time.Second)
}

// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_BothBackendsInDNSAtStartShareTraffic(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin"}, "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)
		require.Positive(t, e.first.calls.Load())
		require.Positive(t, e.second.calls.Load())
	})
}

// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_NewBackendGetsNoTrafficWhileConnectionsStayUp(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin"}, "10.0.0.1")
		e.send(10 * time.Second)
		require.Positive(t, e.first.calls.Load())
		require.EqualValues(t, 1, e.dns.aLookup.Load())

		// A second backend appears in DNS.
		e.dns.set("10.0.0.1", "10.0.0.2")
		e.send(time.Hour)

		require.Zero(t, e.second.calls.Load(), "new backend received traffic")
		require.EqualValues(t, 1, e.dns.aLookup.Load(), "client re-resolved")
	})
}

// A lost connection triggers re-resolution, held back until grpc's 30s minimum
// interval since the previous lookup, with a refresh interval set or not: it
// does not wait for the next periodic refresh.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_LostConnectionTriggersReResolution(t *testing.T) {
	for _, interval := range []time.Duration{0, 10 * time.Minute} {
		t.Run("interval="+interval.String(), func(t *testing.T) {
			prewarmResolverConfig()
			synctest.Test(t, func(t *testing.T) {
				e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: interval}, "10.0.0.1")
				e.send(10 * time.Second)
				e.dns.set("10.0.0.1", "10.0.0.2")
				e.first.srv.Stop()
				e.send(time.Minute)
				require.Positive(t, e.second.calls.Load())
				require.Greater(t, e.dns.aLookup.Load(), int64(1))
			})
		})
	}
}

// Without a balancer name, traffic goes to the first resolved backend only.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_NoBalancerSendsToFirstBackendOnly(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{}, "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)
		require.Positive(t, e.first.calls.Load())
		require.Zero(t, e.second.calls.Load())
	})
}

// A backend added to DNS receives traffic within the refresh interval, down to
// the shortest accepted one.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshGivesNewBackendTrafficWithinInterval(t *testing.T) {
	for _, interval := range []time.Duration{discoveryInterval, minRefreshInterval} {
		t.Run("interval="+interval.String(), func(t *testing.T) {
			prewarmResolverConfig()
			synctest.Test(t, func(t *testing.T) {
				e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: interval}, "10.0.0.1")
				e.send(10 * time.Second)
				require.Zero(t, e.second.calls.Load())

				e.dns.set("10.0.0.1", "10.0.0.2")
				e.send(interval)

				require.Positive(t, e.second.calls.Load(), "new backend received no traffic within the interval")
			})
		})
	}
}

// A backend removed from DNS stops receiving new traffic within the refresh
// interval; a request already running on it completes.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshStopsTrafficToRemovedBackendAndFinishesInFlight(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1", "10.0.0.2")
		var hold atomic.Bool
		entered, release := make(chan struct{}, 1), make(chan struct{})
		e.second.handler = func() (*metricspb.ExportMetricsServiceResponse, error) {
			if hold.Load() {
				entered <- struct{}{}
				<-release
			}
			return ok()
		}
		e.send(10 * time.Second)
		require.Positive(t, e.second.calls.Load())

		// Round robin sends one of two consecutive exports to the second backend, where it blocks.
		hold.Store(true)
		var inFlightErr error
		finished := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(func() {
			releaseOnce()
			<-finished
		})
		go func() {
			defer close(finished)
			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()
			var errs []error
			for range 2 {
				errs = append(errs, e.exp.Export(ctx, &metricspb.ExportMetricsServiceRequest{}))
			}
			inFlightErr = errors.Join(errs...)
		}()
		<-entered
		hold.Store(false)

		e.dns.set("10.0.0.1")
		e.send(discoveryInterval)
		settled := e.second.calls.Load()
		e.send(discoveryInterval)
		require.Equal(t, settled, e.second.calls.Load(), "removed backend kept receiving new traffic")

		releaseOnce()
		<-finished
		require.NoError(t, inFlightErr, "in-flight request on the removed backend failed")
	})
}

// After a scale-out, losing a known backend leaves the rest serving without failed exports.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshThenBackendLossKeepsRemainingBackendsServing(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1")
		e.send(10 * time.Second)
		e.dns.set("10.0.0.1", "10.0.0.2")
		e.send(discoveryInterval)
		before := e.second.calls.Load()
		require.Positive(t, before)

		e.first.srv.Stop()
		failed := e.send(discoveryInterval)

		require.Zero(t, failed)
		require.Greater(t, e.second.calls.Load(), before)
	})
}

// A backend that dies while still listed costs no failed exports, and is
// dropped once DNS stops listing it.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshDropsDeadListedBackendWithoutFailedExports(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)

		e.first.srv.Stop()
		failedListed := e.send(discoveryInterval)
		e.dns.set("10.0.0.2")
		failedDropped := e.send(discoveryInterval)

		require.Zero(t, failedListed)
		require.Zero(t, failedDropped)
		require.EqualValues(t, 1, metricValue(t, "ingester_downstream_resolved_backends", nil))
	})
}

// A failed re-resolve keeps the last good address list.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_FailedRefreshKeepsLastGoodBackends(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)
		dialsBefore := e.dns.dials.Load()
		firstBefore, secondBefore := e.first.calls.Load(), e.second.calls.Load()

		e.dns.down.Store(true)
		failed := e.send(3 * discoveryInterval)

		require.Greater(t, e.dns.dials.Load(), dialsBefore, "no re-resolve was attempted")
		require.Zero(t, failed)
		require.Greater(t, e.first.calls.Load(), firstBefore)
		require.Greater(t, e.second.calls.Load(), secondBefore)
	})
}

// A non-DNS target with a refresh interval connects as before and starts no polling resolver.
// Not parallel: runs in a synctest bubble and reads process-wide metrics.
func TestDownstreamDiscovery_RefreshIntervalLeavesNonDNSTargetUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startScriptedBackend(t, ok)
		resolved := metricValue(t, "ingester_downstream_resolved_backends", nil)
		refreshed := metricValue(t, "ingester_downstream_last_refresh_timestamp_seconds", nil)
		exp := exporterTo(t, b, &ExporterOptions{RefreshInterval: discoveryInterval})
		closeConnOnCleanup(t, exp)

		require.Zero(t, exportEvery(exp, time.Second, 2*discoveryInterval, time.Second))

		require.Positive(t, b.calls.Load())
		require.Equal(t, resolved, metricValue(t, "ingester_downstream_resolved_backends", nil))
		require.Equal(t, refreshed, metricValue(t, "ingester_downstream_last_refresh_timestamp_seconds", nil))
	})
}

// Without a balancer name, a backend added to DNS gets no traffic: pick_first
// stays on its working connection, whatever the refresh interval.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshWithoutBalancerKeepsTrafficOnFirstBackend(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{RefreshInterval: discoveryInterval}, "10.0.0.1")
		e.send(10 * time.Second)
		lookups := e.dns.aLookup.Load()

		e.dns.set("10.0.0.1", "10.0.0.2")
		e.send(2 * discoveryInterval)

		require.Greater(t, e.dns.aLookup.Load(), lookups, "name was not re-resolved")
		require.EqualValues(t, 2, metricValue(t, "ingester_downstream_resolved_backends", nil), "new backend was not resolved")
		require.Positive(t, e.first.calls.Load())
		require.Zero(t, e.second.calls.Load())
	})
}

// Each refresh that names a backend updates the resolved backend count and the last refresh time.
// Not parallel: swaps net.DefaultResolver (process-wide), reads process-wide metrics and runs in a synctest bubble.
func TestDownstreamDiscovery_RefreshReportsResolvedBackendsAndLastRefreshTime(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1")
		e.send(10 * time.Second)
		require.EqualValues(t, 1, metricValue(t, "ingester_downstream_resolved_backends", nil))
		first := metricValue(t, "ingester_downstream_last_refresh_timestamp_seconds", nil)
		require.NotZero(t, first)

		e.dns.set("10.0.0.1", "10.0.0.2")
		e.send(discoveryInterval)

		require.EqualValues(t, 2, metricValue(t, "ingester_downstream_resolved_backends", nil))
		last := metricValue(t, "ingester_downstream_last_refresh_timestamp_seconds", nil)
		require.GreaterOrEqual(t, last, first+float64(discoveryInterval/time.Second)-10)
		require.LessOrEqual(t, last, float64(time.Now().Unix()))
	})
}

// emptyAnswers are the DNS answers that name no backend.
var emptyAnswers = map[string]func(*fakeDNS){
	"NXDOMAIN": func(d *fakeDNS) { d.nxdomain.Store(true) },
	"NODATA":   func(d *fakeDNS) { d.set() },
}

// A re-resolve that names no backend keeps the last good ones and is not reported
// as a refresh; a later answer with addresses applies.
// Not parallel: swaps net.DefaultResolver (process-wide), reads process-wide metrics and runs in a synctest bubble.
func TestDownstreamDiscovery_EmptyRefreshKeepsLastGoodBackends(t *testing.T) {
	const lastRefresh = "ingester_downstream_last_refresh_timestamp_seconds"
	for name, answerEmpty := range emptyAnswers {
		t.Run(name, func(t *testing.T) {
			prewarmResolverConfig()
			synctest.Test(t, func(t *testing.T) {
				e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: discoveryInterval}, "10.0.0.1", "10.0.0.2")
				e.send(10 * time.Second)
				refreshed := metricValue(t, lastRefresh, nil)
				lookups := e.dns.aLookup.Load()
				firstBefore, secondBefore := e.first.calls.Load(), e.second.calls.Load()

				answerEmpty(e.dns)
				failed := e.send(3 * discoveryInterval)

				require.Greater(t, e.dns.aLookup.Load(), lookups+1, "empty answer was not retried")
				require.Zero(t, failed)
				require.Greater(t, e.first.calls.Load(), firstBefore)
				require.Greater(t, e.second.calls.Load(), secondBefore)
				require.EqualValues(t, 2, metricValue(t, "ingester_downstream_resolved_backends", nil))
				require.Equal(t, refreshed, metricValue(t, lastRefresh, nil))

				e.dns.set("10.0.0.2")
				failed = e.send(3 * discoveryInterval)
				settled := e.first.calls.Load()
				failed += e.send(discoveryInterval)

				require.Zero(t, failed)
				require.Equal(t, settled, e.first.calls.Load(), "recovered answer was not applied")
				require.EqualValues(t, 1, metricValue(t, "ingester_downstream_resolved_backends", nil))
				require.Greater(t, metricValue(t, lastRefresh, nil), refreshed)
			})
		})
	}
}

// While DNS has never named a backend, exports fail as unavailable rather than
// waiting out their deadline, and succeed once it names one.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_EmptyFirstAnswerFailsExportsUntilBackendsResolve(t *testing.T) {
	for name, answerEmpty := range emptyAnswers {
		for _, balancer := range []string{"", "round_robin"} {
			t.Run(name+"/balancer="+balancer, func(t *testing.T) {
				prewarmResolverConfig()
				synctest.Test(t, func(t *testing.T) {
					e := newDiscoveryEnv(t, ExporterOptions{BalancerName: balancer, RefreshInterval: discoveryInterval})
					answerEmpty(e.dns)

					for range 3 {
						err := export(e.exp, &metricspb.ExportMetricsServiceRequest{})
						require.Equal(t, codes.Unavailable, status.Code(err), "export error: %v", err)
						require.ErrorContains(t, err, "downstream DNS resolution returned no addresses")
						time.Sleep(discoveryInterval)
					}

					e.dns.set("10.0.0.1")
					e.send(3 * discoveryInterval)

					require.Zero(t, e.send(10*time.Second))
					require.Positive(t, e.first.calls.Load())
				})
			})
		}
	}
}

// An empty answer is retried with backoff, long before the next periodic refresh.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_EmptyAnswerIsRetriedBeforeNextRefresh(t *testing.T) {
	for name, answerEmpty := range emptyAnswers {
		t.Run(name, func(t *testing.T) {
			prewarmResolverConfig()
			synctest.Test(t, func(t *testing.T) {
				e := newDiscoveryEnv(t, ExporterOptions{BalancerName: "round_robin", RefreshInterval: time.Hour})
				answerEmpty(e.dns)
				e.send(10 * time.Second)

				e.dns.set("10.0.0.1")
				e.send(3 * time.Minute)

				require.Positive(t, e.first.calls.Load())
			})
		})
	}
}
