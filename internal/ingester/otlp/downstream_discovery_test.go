package otlp

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/stretchr/testify/require"
)

const discoveryEndpoint = "dns:///backends.test.:4317"

// fakeDNS is an in-memory DNS server answering A queries with the current
// address set, reached through net.Resolver.Dial.
type fakeDNS struct {
	mu      sync.Mutex
	addrs   []string
	aLookup atomic.Int64
}

func (d *fakeDNS) set(ips ...string) {
	d.mu.Lock()
	d.addrs = ips
	d.mu.Unlock()
}

func (d *fakeDNS) dial(context.Context, string, string) (net.Conn, error) {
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

// discoveryEnv is a downstream client on a DNS name backed by two backends:
// first at 10.0.0.1 and second at 10.0.0.2.
type discoveryEnv struct {
	dns           *fakeDNS
	first, second *scriptedBackend
	exp           MetricsExporter
}

// Not parallel: points net.DefaultResolver, which grpc's DNS resolver uses, at the fake DNS.
// Must run inside a synctest bubble.
func newDiscoveryEnv(t *testing.T, balancer string, initial ...string) *discoveryEnv {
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

	exp, err := NewOTLPExporter(discoveryEndpoint, &ExporterOptions{
		BalancerName: balancer,
		dialOptions: []grpc.DialOption{dialBufconnBy(func(addr string) (*bufconn.Listener, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			b, ok := backends[host]
			if !ok {
				return nil, &net.OpError{Op: "dial", Err: net.UnknownNetworkError("no such backend")}
			}
			return b.lis, nil
		})},
	})
	require.NoError(t, err)
	closeConnOnCleanup(t, exp)
	return &discoveryEnv{dns: dns, first: first, second: second, exp: exp}
}

// send exports once a second for d.
func (e *discoveryEnv) send(d time.Duration) {
	exportEvery(e.exp, time.Second, d, time.Second)
}

// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_BothBackendsInDNSAtStartShareTraffic(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, "round_robin", "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)
		require.Positive(t, e.first.calls.Load())
		require.Positive(t, e.second.calls.Load())
	})
}

// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_NewBackendGetsNoTrafficWhileConnectionsStayUp(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, "round_robin", "10.0.0.1")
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
// interval since the previous lookup.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_LostConnectionTriggersReResolution(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, "round_robin", "10.0.0.1")
		e.send(10 * time.Second)
		e.dns.set("10.0.0.1", "10.0.0.2")
		e.first.srv.Stop()
		e.send(time.Minute)
		require.Positive(t, e.second.calls.Load())
		require.Greater(t, e.dns.aLookup.Load(), int64(1))
	})
}

// Without a balancer name, traffic goes to the first resolved backend only.
// Not parallel: swaps net.DefaultResolver (process-wide) and runs in a synctest bubble.
func TestDownstreamDiscovery_NoBalancerSendsToFirstBackendOnly(t *testing.T) {
	prewarmResolverConfig()
	synctest.Test(t, func(t *testing.T) {
		e := newDiscoveryEnv(t, "", "10.0.0.1", "10.0.0.2")
		e.send(10 * time.Second)
		require.Positive(t, e.first.calls.Load())
		require.Zero(t, e.second.calls.Load())
	})
}
