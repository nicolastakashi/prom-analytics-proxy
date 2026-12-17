package otlp

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	"github.com/stretchr/testify/require"
)

// dialRecorder is a dialer that records each attempt's start time and the time
// left to its deadline, then fails or, if stall, blocks until the deadline.
type dialRecorder struct {
	stall bool

	mu       sync.Mutex
	starts   []time.Time
	deadline []time.Duration
}

func (d *dialRecorder) dial(ctx context.Context, _ string) (net.Conn, error) {
	d.mu.Lock()
	d.starts = append(d.starts, time.Now())
	if dl, ok := ctx.Deadline(); ok {
		d.deadline = append(d.deadline, time.Until(dl))
	}
	d.mu.Unlock()
	if d.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, &net.OpError{Op: "dial", Err: net.UnknownNetworkError("refused")}
}

// drive exports every 10ms for d inside the bubble so grpc keeps reconnecting.
func (d *dialRecorder) drive(t *testing.T, opts ExporterOptions, span time.Duration) {
	t.Helper()
	opts.dialOptions = []grpc.DialOption{grpc.WithContextDialer(d.dial)}
	exp, err := NewOTLPExporter("passthrough:///backend", &opts)
	require.NoError(t, err)
	closeConnOnCleanup(t, exp)
	exportEvery(exp, 10*time.Millisecond, span, 5*time.Millisecond)
}

func (d *dialRecorder) deadlines() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Duration(nil), d.deadline...)
}

func (d *dialRecorder) gaps() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	var gaps []time.Duration
	for i := 1; i < len(d.starts); i++ {
		gaps = append(gaps, d.starts[i].Sub(d.starts[i-1]))
	}
	return gaps
}

// Connect backoff settings reach grpc: the delay before each reconnect grows by
// the multiplier from the base delay and stops at the max delay, within grpc's 20% jitter.
func TestNewOTLPExporter_ConnectBackoffFollowsConfiguredDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &dialRecorder{}
		d.drive(t, ExporterOptions{ConnectBaseDelay: 50 * time.Millisecond, ConnectMultiplier: 3, ConnectMaxDelay: 200 * time.Millisecond}, 2*time.Second)
		gaps := d.gaps()
		require.GreaterOrEqual(t, len(gaps), 3)
		require.InDelta(t, 50*time.Millisecond, gaps[0], float64(15*time.Millisecond))
		require.InDelta(t, 150*time.Millisecond, gaps[1], float64(40*time.Millisecond))
		require.InDelta(t, 200*time.Millisecond, gaps[2], float64(50*time.Millisecond))
	})
}

// A connect attempt is given the configured minimum timeout, even when the
// backoff is shorter.
func TestNewOTLPExporter_ConnectAttemptGetsConfiguredMinTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &dialRecorder{stall: true}
		d.drive(t, ExporterOptions{ConnectMinTimeout: 300 * time.Millisecond, ConnectBaseDelay: 50 * time.Millisecond}, 100*time.Millisecond)
		deadlines := d.deadlines()
		require.NotEmpty(t, deadlines)
		require.Equal(t, 300*time.Millisecond, deadlines[0])
	})
}
