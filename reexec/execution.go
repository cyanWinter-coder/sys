package reexec

import (
	"context"
	"sync"
	"sync/atomic"
)

// execution is the lifecycle of one accepted request. It is created when the
// request is committed and publishes exactly one terminal [Result].
//
// Publication is single-shot: the first call to publish records the result and
// closes done; every later call — including one made by a cancellation, a
// timeout, or a callback that fires after the operation already ended — is
// ignored. Readers therefore never observe a partially updated or overwritten
// result.
type execution struct {
	l    *Lifecycle
	name string
	gen  uint64
	// run is the entrypoint of a child-side request. It is nil for a
	// parent-side request, whose result is produced by *Process.
	run func(context.Context) error

	// ctx is the context the request runs under. For a parent-side request it
	// is the context the child command is started with.
	ctx context.Context
	// cancel terminates the request. It is set under Lifecycle.mu when the
	// request is committed, before the child is started, so Close can always
	// terminate a request it observes as in flight.
	cancel context.CancelFunc

	// startReady is closed once a parent-side request has either produced a
	// process or failed to start one. startErr records the latter. A repeated
	// request waits on startReady so it observes the same outcome.
	startReady chan struct{}
	startErr   error
	process    *Process

	// stopRequested is set before a request is terminated on request of Stop or
	// [Lifecycle.Close], so the terminal result is reported as stopped rather
	// than as an unrelated cancellation.
	stopRequested atomic.Bool

	once sync.Once
	done chan struct{}
	res  Result
}

func newExecution(l *Lifecycle, name string, gen uint64, run func(context.Context) error) *execution {
	return &execution{
		l:          l,
		name:       name,
		gen:        gen,
		run:        run,
		startReady: make(chan struct{}),
		done:       make(chan struct{}),
	}
}

// Done returns a channel that is closed when the terminal result has been
// published.
func (e *execution) Done() <-chan struct{} { return e.done }

// result returns the published terminal Result, blocking until it is
// available. Repeated calls return the identical value.
func (e *execution) result() Result {
	<-e.done
	return e.res
}

// publish records res as the terminal result, exactly once.
//
// A result whose state is not terminal is coerced to [StateFailed], so a
// published result always describes a final outcome. Only a successful result
// becomes the Lifecycle's last usable result; the in-flight registration is
// always completed so [Lifecycle.Close] can observe it.
func (e *execution) publish(res Result) {
	e.once.Do(func() {
		res.Name = e.name
		res.Generation = e.gen
		if !res.State.Terminal() {
			res.State = StateFailed
		}
		e.res = res
		close(e.done)
		if e.l != nil {
			if res.State == StateSucceeded {
				e.l.recordLast(res)
			}
			e.l.complete(e)
		}
	})
}

// panicValue carries a recovered panic value through deferred result
// publication to the re-panic in [Lifecycle.Exec].
type panicValue struct{ value any }
