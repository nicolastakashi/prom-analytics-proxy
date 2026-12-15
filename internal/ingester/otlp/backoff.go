package otlp

import "time"

const (
	retryInitial = time.Second
	retryMax     = 15 * time.Second
)

// retryBackoff is a capped exponential delay with equal jitter.
type retryBackoff struct {
	initial, max time.Duration
	randInt64N   func(n int64) int64 // jitter source: [0, n)
}

// delay returns a delay with equal jitter over cur: between half of it and
// all of it.
func (b *retryBackoff) delay(cur time.Duration) time.Duration {
	return cur/2 + time.Duration(b.randInt64N(int64(cur/2)+1))
}

// next returns the backoff after cur: doubled, up to max.
func (b *retryBackoff) next(cur time.Duration) time.Duration {
	return min(2*cur, b.max)
}
