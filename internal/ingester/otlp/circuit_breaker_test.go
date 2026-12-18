package otlp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errBreakerOpen = errors.New("breaker open")
	errDown        = errors.New("down")  // classified as failed
	errOther       = errors.New("other") // classified as answered
)

// classifyTest classifies nil and errOther as answered, errDown as failed,
// and context.Canceled as canceled.
func classifyTest(_ context.Context, err error) callOutcome {
	switch {
	case errors.Is(err, errDown):
		return outcomeFailed
	case errors.Is(err, context.Canceled):
		return outcomeCanceled
	default:
		return outcomeAnswered
	}
}

// breakerEvent is a call of a breaker hook.
type breakerEvent struct {
	err     error // opened: the error of the call that opened the circuit
	retryIn time.Duration
	closed  bool
	ctxVal  any // the value of ctxKey in the hook's ctx
}

type ctxKey struct{}

// scriptedDependency is a dependency whose calls return what setAnswer
// scripts, counting those that reach it.
type scriptedDependency struct {
	calls atomic.Int64 // calls that reached the dependency

	scriptMu sync.Mutex
	answer   func(ctx context.Context) error
}

// setAnswer makes later calls return answer(ctx); nil: succeed.
func (d *scriptedDependency) setAnswer(answer func(ctx context.Context) error) {
	d.scriptMu.Lock()
	defer d.scriptMu.Unlock()
	d.answer = answer
}

// failWith makes later calls fail with err; nil: succeed.
func (d *scriptedDependency) failWith(err error) {
	d.setAnswer(func(context.Context) error { return err })
}

func (d *scriptedDependency) respond(ctx context.Context) error {
	d.calls.Add(1)
	d.scriptMu.Lock()
	answer := d.answer
	d.scriptMu.Unlock()
	if answer == nil {
		return nil
	}
	return answer(ctx)
}

// breakerFixture is a circuitBreaker with a threshold of 3 and a backoff
// doubling from 1s to 8s, over a fake dependency.
type breakerFixture struct {
	scriptedDependency
	breaker *circuitBreaker

	inHook  atomic.Int64 // hooks running now
	maxHook atomic.Int64 // most hooks seen running at once

	mu       sync.Mutex
	events   []breakerEvent
	openGate chan struct{} // if set, onOpen blocks until it is closed
}

func sec(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// mostJitter draws the whole backoff as the delay.
func mostJitter(n int64) int64 { return n - 1 }

func newBreakerFixture(randInt64N func(int64) int64) *breakerFixture {
	f := &breakerFixture{}
	f.breaker = newCircuitBreaker(breakerConfig{
		classify:  classifyTest,
		errOpen:   errBreakerOpen,
		threshold: 3,
		backoff:   &retryBackoff{initial: time.Second, max: 8 * time.Second, randInt64N: randInt64N},
		onOpen: func(ctx context.Context, err error, retryIn time.Duration) {
			f.enterHook()
			defer f.inHook.Add(-1)
			f.record(breakerEvent{err: err, retryIn: retryIn, ctxVal: ctx.Value(ctxKey{})})
			f.mu.Lock()
			gate := f.openGate
			f.mu.Unlock()
			if gate != nil {
				<-gate
			}
		},
		onClose: func(ctx context.Context) {
			f.enterHook()
			defer f.inHook.Add(-1)
			f.record(breakerEvent{closed: true, ctxVal: ctx.Value(ctxKey{})})
		},
	})
	return f
}

func (f *breakerFixture) enterHook() {
	n := f.inHook.Add(1)
	for m := f.maxHook.Load(); n > m && !f.maxHook.CompareAndSwap(m, n); m = f.maxHook.Load() {
	}
}

// blockOpenHook makes onOpen block until the returned func is called.
func (f *breakerFixture) blockOpenHook() (release func()) {
	gate := make(chan struct{})
	f.mu.Lock()
	f.openGate = gate
	f.mu.Unlock()
	return func() { close(gate) }
}

func (f *breakerFixture) record(e breakerEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *breakerFixture) recorded() []breakerEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]breakerEvent(nil), f.events...)
}

func (f *breakerFixture) do(ctx context.Context) error {
	return f.breaker.Do(ctx, f.respond)
}

// open opens the closed circuit with three failures.
func (f *breakerFixture) open(t *testing.T) {
	t.Helper()
	f.failWith(errDown)
	for range 3 {
		require.ErrorIs(t, f.do(t.Context()), errDown)
	}
	require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)
}

// trialAt asserts the open circuit refuses calls until delay has elapsed and
// lets one reach the dependency at delay, and returns its error.
func (f *breakerFixture) trialAt(t *testing.T, delay time.Duration, msgAndArgs ...any) error {
	t.Helper()
	calls := f.calls.Load()
	time.Sleep(delay - time.Nanosecond)
	require.ErrorIs(t, f.do(t.Context()), errBreakerOpen, msgAndArgs...)
	require.Equal(t, calls, f.calls.Load(), msgAndArgs...)
	time.Sleep(time.Nanosecond)
	err := f.do(t.Context())
	require.Equal(t, calls+1, f.calls.Load(), msgAndArgs...)
	return err
}

// hold makes the dependency hold its calls until answered.
func (f *breakerFixture) hold() *heldCalls {
	h := &heldCalls{results: make(chan error, 16)}
	f.setAnswer(func(context.Context) error {
		answer := make(chan error, 1)
		h.mu.Lock()
		h.answers = append(h.answers, answer)
		h.mu.Unlock()
		return <-answer
	})
	return h
}

// heldCalls holds every call that reaches a fixture until answered.
type heldCalls struct {
	mu      sync.Mutex
	answers []chan error // one per call, in the order calls reach the dependency
	results chan error
}

// start makes a call in the background and waits until it is held.
func (h *heldCalls) start(t *testing.T, f *breakerFixture) {
	go func() { h.results <- f.do(t.Context()) }()
	synctest.Wait()
}

// answer finishes the i-th held call with err and returns what its caller got.
func (h *heldCalls) answer(t *testing.T, i int, err error) error {
	h.mu.Lock()
	require.Less(t, i, len(h.answers), "call %d is not held", i)
	ch := h.answers[i]
	h.mu.Unlock()
	ch <- err
	return <-h.results
}

// TestCircuitBreaker_OpensAfterConsecutiveFailures verifies the circuit opens
// on the third consecutive failed call, which returns its own error, and
// later calls fail at once with the open error without reaching the
// dependency.
func TestCircuitBreaker_OpensAfterConsecutiveFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		f.failWith(errDown)

		for i := range 3 {
			err := f.do(t.Context())
			require.ErrorIs(t, err, errDown, "call %d", i+1)
			require.NotErrorIs(t, err, errBreakerOpen, "call %d", i+1)
		}
		assert.Equal(t, int64(3), f.calls.Load())
		assert.Equal(t, []breakerEvent{{err: errDown, retryIn: time.Second}}, f.recorded())

		require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)
		assert.Equal(t, int64(3), f.calls.Load())
	})
}

// TestCircuitBreaker_AnsweredCallResetsFailures verifies a call the
// dependency answered, successfully or not, resets the consecutive failure
// count.
func TestCircuitBreaker_AnsweredCallResetsFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "answered error", err: errOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBreakerFixture(mostJitter)
				for i, err := range []error{tc.err, errDown, errDown, tc.err, errDown, errDown, tc.err} {
					f.failWith(err)
					got := f.do(t.Context())
					if err == nil {
						require.NoError(t, got, "call %d", i+1)
					} else {
						require.ErrorIs(t, got, err, "call %d", i+1)
					}
				}
				assert.Equal(t, int64(7), f.calls.Load())
				assert.Empty(t, f.recorded())
			})
		})
	}
}

// TestCircuitBreaker_CanceledCallNeitherCountsNorResets verifies a call
// classified as canceled leaves the consecutive failure count as it was.
func TestCircuitBreaker_CanceledCallNeitherCountsNorResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		for i, err := range []error{
			context.Canceled, context.Canceled, context.Canceled,
			errDown, errDown,
			context.Canceled,
			errDown,
		} {
			f.failWith(err)
			require.ErrorIs(t, f.do(t.Context()), err, "call %d", i+1)
		}
		assert.Equal(t, int64(7), f.calls.Load())

		require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)
		assert.Equal(t, int64(7), f.calls.Load())
	})
}

// TestCircuitBreaker_TrialAfterDelay verifies an open circuit lets one trial
// call through once its delay has elapsed: a failed trial reopens it with the
// backoff doubled up to its cap, jittered between half the backoff and all of
// it, and a successful one closes it, resetting the failure count and the
// backoff.
func TestCircuitBreaker_TrialAfterDelay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		randInt64N func(int64) int64
		want       []time.Duration
	}{
		{name: "least jitter", randInt64N: func(int64) int64 { return 0 },
			want: []time.Duration{sec(0.5), sec(1), sec(2), sec(4), sec(4)}},
		{name: "most jitter", randInt64N: mostJitter,
			want: []time.Duration{sec(1), sec(2), sec(4), sec(8), sec(8)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBreakerFixture(tc.randInt64N)
				f.open(t)

				for i, delay := range tc.want {
					require.ErrorIs(t, f.trialAt(t, delay, "trial %d", i+1), errDown, "trial %d", i+1)
				}
				var retryIns []time.Duration
				for _, e := range f.recorded() {
					require.False(t, e.closed)
					retryIns = append(retryIns, e.retryIn)
				}
				assert.Equal(t, append(tc.want[:len(tc.want):len(tc.want)], tc.want[len(tc.want)-1]), retryIns)

				f.failWith(nil)
				time.Sleep(tc.want[len(tc.want)-1])
				require.NoError(t, f.do(t.Context()))

				f.open(t)
				require.ErrorIs(t, f.trialAt(t, tc.want[0], "after closing"), errDown)
			})
		})
	}
}

// TestCircuitBreaker_AnsweredTrialCloses verifies a trial the dependency
// answered, successfully or not, closes the circuit and resets the failure
// count.
func TestCircuitBreaker_AnsweredTrialCloses(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "answered error", err: errOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBreakerFixture(mostJitter)
				f.open(t)

				f.failWith(tc.err)
				err := f.trialAt(t, time.Second, "trial")
				if tc.err == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.err)
				}
				events := f.recorded()
				require.Len(t, events, 2)
				assert.True(t, events[1].closed)

				f.failWith(errDown)
				for i := range 2 {
					require.ErrorIs(t, f.do(t.Context()), errDown, "call %d after the trial", i+1)
				}
			})
		})
	}
}

// TestCircuitBreaker_RefusesCallsDuringTrial verifies calls made while a
// trial is in progress fail at once with the open error, and reach the
// dependency again once the trial succeeds.
func TestCircuitBreaker_RefusesCallsDuringTrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		f.open(t)
		time.Sleep(time.Second)

		release := make(chan struct{})
		f.setAnswer(func(context.Context) error {
			<-release
			return nil
		})
		trial := make(chan error, 1)
		go func() { trial <- f.do(t.Context()) }()
		synctest.Wait()

		require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)
		assert.Equal(t, int64(4), f.calls.Load())
		assert.Len(t, f.recorded(), 1)

		close(release)
		require.NoError(t, <-trial)
		assert.Len(t, f.recorded(), 2)
		require.NoError(t, f.do(t.Context()))
		assert.Equal(t, int64(5), f.calls.Load())
	})
}

// TestCircuitBreaker_CanceledTrial verifies a trial classified as canceled
// leaves the circuit open with the same backoff, the next call being the
// trial.
func TestCircuitBreaker_CanceledTrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		f.open(t)
		time.Sleep(time.Second)

		f.failWith(context.Canceled)
		require.ErrorIs(t, f.do(t.Context()), context.Canceled)
		assert.Len(t, f.recorded(), 1)

		f.failWith(errDown)
		require.ErrorIs(t, f.do(t.Context()), errDown)
		assert.Equal(t, int64(5), f.calls.Load())
		require.ErrorIs(t, f.trialAt(t, 2*time.Second, "after the canceled trial"), errDown)
	})
}

// TestCircuitBreaker_IgnoresCallsAdmittedBeforeOpening verifies calls
// admitted while the circuit was closed and finishing after it opened change
// neither its state nor its backoff.
func TestCircuitBreaker_IgnoresCallsAdmittedBeforeOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)

		held := f.hold()
		for range 5 {
			held.start(t, f)
		}
		for i := range 3 {
			require.ErrorIs(t, held.answer(t, i, errDown), errDown)
		}
		require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)

		time.Sleep(time.Second)
		held.start(t, f)
		require.ErrorIs(t, held.answer(t, 5, errDown), errDown, "trial")
		for i := 3; i < 5; i++ {
			require.ErrorIs(t, held.answer(t, i, errDown), errDown)
		}

		f.failWith(errDown)
		require.ErrorIs(t, f.trialAt(t, 2*time.Second, "after the late failures"), errDown)
		var retryIns []time.Duration
		for _, e := range f.recorded() {
			retryIns = append(retryIns, e.retryIn)
		}
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, retryIns)
	})
}

// TestCircuitBreaker_IgnoresCallsAdmittedBeforeClosing verifies calls
// admitted before the circuit opened and failing after a trial has closed it
// do not count toward opening it again.
func TestCircuitBreaker_IgnoresCallsAdmittedBeforeClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)

		held := f.hold()
		for range 5 {
			held.start(t, f)
		}
		for i := range 3 {
			require.ErrorIs(t, held.answer(t, i, errDown), errDown)
		}

		time.Sleep(time.Second)
		held.start(t, f)
		require.NoError(t, held.answer(t, 5, nil), "trial")
		for i := 3; i < 5; i++ {
			require.ErrorIs(t, held.answer(t, i, errDown), errDown)
		}

		f.failWith(errDown)
		for i := range 2 {
			require.ErrorIs(t, f.do(t.Context()), errDown, "call %d after", i+1)
		}
		assert.Len(t, f.recorded(), 2, "opened and closed once")
	})
}

// TestCircuitBreaker_RefusesDoneContextWithoutCallingDependency verifies a
// call whose ctx is done before it starts returns the ctx error without
// reaching the dependency, and neither counts toward opening the circuit nor
// spends the trial of an open one.
func TestCircuitBreaker_RefusesDoneContextWithoutCallingDependency(t *testing.T) {
	for _, tc := range []struct {
		name string
		done func(context.Context) (context.Context, context.CancelFunc)
		want error
	}{
		{name: "canceled", want: context.Canceled, done: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx, cancel
		}},
		{name: "deadline expired", want: context.DeadlineExceeded, done: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithDeadline(ctx, time.Now().Add(-time.Second))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newBreakerFixture(mostJitter)
				done, cancel := tc.done(t.Context())
				defer cancel()

				f.failWith(errDown)
				for i := range 3 {
					require.ErrorIs(t, f.do(done), tc.want, "closed, call %d", i+1)
				}
				assert.Zero(t, f.calls.Load())
				for i := range 2 {
					require.ErrorIs(t, f.do(t.Context()), errDown, "live call %d", i+1)
				}
				assert.Empty(t, f.recorded())

				require.ErrorIs(t, f.do(t.Context()), errDown)
				time.Sleep(time.Second)
				require.ErrorIs(t, f.do(done), tc.want, "open, trial due")
				assert.Equal(t, int64(3), f.calls.Load())

				f.failWith(nil)
				require.NoError(t, f.do(t.Context()), "the trial")
				assert.Equal(t, int64(4), f.calls.Load())
				assert.Len(t, f.recorded(), 2)
			})
		})
	}
}

// TestCircuitBreaker_HooksRunOutsideStateLock verifies a blocked hook does
// not block other calls: they are refused with the open error meanwhile.
func TestCircuitBreaker_HooksRunOutsideStateLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		release := f.blockOpenHook()
		f.failWith(errDown)
		opened := make(chan struct{})
		go func() {
			defer close(opened)
			for range 3 {
				_ = f.do(t.Context())
			}
		}()
		synctest.Wait()
		require.Len(t, f.recorded(), 1, "open hook is running")

		require.ErrorIs(t, f.do(t.Context()), errBreakerOpen)
		release()
		<-opened
	})
}

// TestCircuitBreaker_HooksRunOneAtATimeInTransitionOrder verifies a hook runs
// only after the hooks of earlier transitions have returned. It runs on the
// real clock: a call waiting for a hook's turn is not durably blocked.
func TestCircuitBreaker_HooksRunOneAtATimeInTransitionOrder(t *testing.T) {
	const settle = 50 * time.Millisecond
	f := newBreakerFixture(mostJitter)
	f.breaker.backoff.initial = time.Millisecond
	f.open(t)
	time.Sleep(settle)

	release := f.blockOpenHook()
	reopened := make(chan error, 1)
	go func() { reopened <- f.do(t.Context()) }() // the failed trial reopens
	require.Eventually(t, func() bool { return len(f.recorded()) == 2 }, time.Second, time.Millisecond, "reopen hook is running")

	time.Sleep(settle)
	f.failWith(nil)
	closed := make(chan error, 1)
	go func() { closed <- f.do(t.Context()) }() // the trial closes
	time.Sleep(settle)
	for _, e := range f.recorded() {
		require.False(t, e.closed, "close hook ran during the reopen hook")
	}

	release()
	require.ErrorIs(t, <-reopened, errDown)
	require.NoError(t, <-closed)
	events := f.recorded()
	require.Len(t, events, 3)
	assert.True(t, events[2].closed)
	assert.Equal(t, int64(1), f.maxHook.Load())
}

// TestCircuitBreaker_PassesCallerContext verifies fn and the hooks receive the
// ctx of the call that ran or caused the transition.
func TestCircuitBreaker_PassesCallerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		with := func(v string) context.Context { return context.WithValue(t.Context(), ctxKey{}, v) }
		var seen []any
		f.setAnswer(func(ctx context.Context) error {
			seen = append(seen, ctx.Value(ctxKey{}))
			return errDown
		})
		for _, v := range []string{"a", "b", "c"} {
			require.ErrorIs(t, f.do(with(v)), errDown)
		}
		assert.Equal(t, []any{"a", "b", "c"}, seen)

		f.failWith(nil)
		time.Sleep(time.Second)
		require.NoError(t, f.do(with("trial")))
		events := f.recorded()
		require.Len(t, events, 2)
		assert.Equal(t, "c", events[0].ctxVal)
		assert.Equal(t, "trial", events[1].ctxVal)
	})
}

// TestCircuitBreaker_WorksWithoutHooks verifies a breaker without hooks opens
// after the threshold, refuses calls, and lets a trial close it.
func TestCircuitBreaker_WorksWithoutHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBreakerFixture(mostJitter)
		f.breaker.onOpen, f.breaker.onClose = nil, nil
		f.open(t)
		require.ErrorIs(t, f.trialAt(t, time.Second, "failed trial"), errDown)

		f.failWith(nil)
		time.Sleep(2 * time.Second)
		require.NoError(t, f.do(t.Context()), "trial")
		require.NoError(t, f.do(t.Context()))
		assert.Empty(t, f.recorded())
	})
}
