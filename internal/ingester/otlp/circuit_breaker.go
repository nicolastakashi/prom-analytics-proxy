package otlp

import (
	"context"
	"sync"
	"time"
)

// circuitFailureThreshold is the number of consecutive failed calls that
// opens a circuit.
const circuitFailureThreshold = 3

// callOutcome is what a finished call says about its dependency.
type callOutcome int

const (
	outcomeAnswered callOutcome = iota // the dependency answered
	outcomeFailed                      // unreachable or timed out
	outcomeCanceled                    // the caller gave up: says nothing
)

// breakerConfig configures a circuitBreaker.
type breakerConfig struct {
	// classify returns what a call that returned err under ctx says about the
	// dependency.
	classify func(ctx context.Context, err error) callOutcome
	// errOpen is returned by Do for a call refused because the circuit is
	// open.
	errOpen error
	// threshold is the number of consecutive failed calls that opens the
	// circuit.
	threshold int
	// backoff draws the delay before an open circuit admits a trial; the
	// circuit opens with backoff.initial.
	backoff *retryBackoff
	// onOpen runs each time the circuit opens or reopens, with the err of the
	// call that caused it and the delay before the next trial. onClose runs
	// each time it closes. Either may be nil. They run outside the breaker's
	// state lock, one at a time and in the order of the transitions: they must
	// not call Do.
	onOpen  func(ctx context.Context, err error, retryIn time.Duration)
	onClose func(ctx context.Context)
}

// circuitBreaker guards calls to a dependency.
//
// It opens after threshold consecutive calls fail; the call that opens it
// returns its own error. A call the dependency answered resets the count; one
// whose caller canceled it leaves the count as it was; one whose ctx is
// already done is refused with the ctx error, without reaching the
// dependency. While open, calls fail at once with errOpen, until a delay
// drawn from the backoff elapses: then a single trial call reaches the
// dependency. A trial the dependency answered closes the circuit; a failed
// one reopens it with the backoff doubled, up to its max; a canceled
// one leaves the next call as the trial. The outcome of a call admitted before
// the circuit last opened or closed is ignored.
type circuitBreaker struct {
	breakerConfig

	hookMu   sync.Mutex // orders onOpen and onClose calls
	mu       sync.Mutex
	failures int           // consecutive failed calls while closed; reset on closing
	open     bool          // circuit open
	trial    bool          // open, and a trial call is in progress
	retryAt  time.Time     // open: when the next call becomes the trial
	cur      time.Duration // open: backoff retryAt was drawn from
	epoch    int           // bumped whenever a closed circuit opens
}

func newCircuitBreaker(cfg breakerConfig) *circuitBreaker {
	return &circuitBreaker{breakerConfig: cfg}
}

// Do runs fn if the circuit admits it and records its outcome. A call whose
// ctx is done fails with its error before the circuit sees it: the
// dependency never saw it, so it spends neither the failure count nor the
// trial.
func (b *circuitBreaker) Do(ctx context.Context, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	epoch, trial, admitted := b.admit()
	if !admitted {
		return b.errOpen
	}
	err := fn(ctx)
	b.record(ctx, epoch, trial, err)
	return err
}

// admit reports whether the circuit lets a call through, the epoch it was
// admitted in, and whether the call is the trial of an open circuit. A trial
// is the only call admitted while open.
func (b *circuitBreaker) admit() (epoch int, trial, admitted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return b.epoch, false, true
	}
	if b.trial || time.Now().Before(b.retryAt) {
		return b.epoch, false, false
	}
	b.trial = true
	return b.epoch, true, true
}

// record updates the circuit with the outcome of a call admitted in epoch
// that returned err under ctx.
func (b *circuitBreaker) record(ctx context.Context, epoch int, trial bool, err error) {
	outcome := b.classify(ctx, err)
	b.mu.Lock()
	var notify func()
	switch {
	case epoch != b.epoch:
	case trial && outcome == outcomeAnswered:
		b.open, b.trial, b.failures = false, false, 0
		if b.onClose != nil {
			notify = func() { b.onClose(ctx) }
		}
	case trial && outcome == outcomeFailed:
		b.trial = false
		b.cur = b.backoff.next(b.cur)
		notify = b.openLocked(ctx, err)
	case trial:
		b.trial = false
	case outcome == outcomeAnswered:
		b.failures = 0
	case outcome == outcomeFailed:
		b.failures++
		if b.failures >= b.threshold {
			b.open = true
			b.epoch++
			b.cur = b.backoff.initial
			notify = b.openLocked(ctx, err)
		}
	}
	if notify == nil {
		b.mu.Unlock()
		return
	}
	// Taking hookMu before releasing mu keeps hooks in transition order
	// without holding mu while they run.
	b.hookMu.Lock()
	b.mu.Unlock()
	defer b.hookMu.Unlock()
	notify()
}

// openLocked sets when the open circuit admits its next trial, drawn from
// its backoff, and returns the report of the opening. b.mu must be held.
func (b *circuitBreaker) openLocked(ctx context.Context, err error) func() {
	delay := b.backoff.delay(b.cur)
	b.retryAt = time.Now().Add(delay)
	if b.onOpen == nil {
		return nil
	}
	return func() { b.onOpen(ctx, err, delay) }
}
