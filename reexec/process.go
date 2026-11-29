package reexec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

// DefaultTerminationTimeout bounds how long a canceled or stopped child may run
// before it is killed. It is used when [Options.TerminationTimeout] is zero.
const DefaultTerminationTimeout = 5 * time.Second

// ErrTerminated is reported when a child had to be killed because it did not
// exit within its termination grace period.
var ErrTerminated = errors.New("reexec: child terminated")

// Options configures [Lifecycle.Start].
type Options struct {
	// TerminationTimeout bounds the grace period granted to a child that is
	// canceled or stopped before it is killed. Zero means
	// [DefaultTerminationTimeout].
	TerminationTimeout time.Duration

	// RequestID, if non-empty, makes Start idempotent for this Lifecycle: a
	// repeated Start with the same RequestID returns the same [Process] instead
	// of starting a second child, even after the first one has exited.
	RequestID string

	// Configure, if non-nil, is called with the command after it is built but
	// before it is started. It may set further fields such as Dir or Env. The
	// cancellation fields (Cancel and WaitDelay) are applied afterwards so the
	// termination contract cannot be removed by Configure.
	Configure func(*exec.Cmd)
}

// Process is a started re-exec child. Its terminal [Result] is published
// exactly once, and [Process.Wait] may be called any number of times from any
// goroutine.
//
// A Process is safe for concurrent use.
type Process struct {
	cmd *exec.Cmd
	e   *execution

	stopOne sync.Once
}

// Start launches a re-exec of the current binary using args and begins
// collecting its terminal result.
//
// args[0] is resolved before the child is started. A name that is not
// registered, or that does not reduce to a unique base name, is rejected with
// an error wrapping [ErrNotRegistered] or [ErrInvalidName] without starting a
// process and without replacing [Lifecycle.LastResult]. This prevents a missing
// or duplicate registration from silently running the wrong handler.
//
// ctx controls cancellation: when it is done, the child is asked to terminate
// and, if it has not exited within the grace period, is killed. A canceled
// child is still waited for, so it is reaped before the result is published.
//
// If opts.RequestID is non-empty, a repeated Start with the same RequestID
// returns the existing Process; the args and ctx of the repeated call are
// ignored. A Start whose child failed to start is not memoized, so it can be
// retried. Without a RequestID each call starts an independent child.
func (l *Lifecycle) Start(ctx context.Context, opts Options, args ...string) (*Process, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("%w: no command arguments", ErrNotRegistered)
	}

	base, err := normalizeName(args[0])
	if err != nil {
		return nil, err
	}

	grace := opts.TerminationTimeout
	if grace == 0 {
		grace = DefaultTerminationTimeout
	}

	runCtx, cancel := context.WithCancel(ctx)
	e, cached, err := l.commitProcess(base, opts.RequestID, runCtx, cancel)
	if err != nil {
		cancel()
		return nil, err
	}
	if cached {
		// The reservation owns the context it created; release ours. Wait until
		// the original request has produced a process or failed to start one,
		// so a repeated request observes the same outcome.
		cancel()
		<-e.startReady
		if e.startErr != nil {
			return nil, e.startErr
		}
		return e.process, nil
	}

	cmd := CommandContext(runCtx, args...)
	if opts.Configure != nil {
		opts.Configure(cmd)
	}
	// Install the termination contract after Configure so a callback cannot
	// leave the child running past cancellation by clearing Cancel.
	cmd.Cancel = func() error {
		return terminateProcess(cmd.Process)
	}
	cmd.WaitDelay = grace

	if startErr := cmd.Start(); startErr != nil {
		startErr = fmt.Errorf("reexec: starting %q: %w", args[0], startErr)
		cancel()
		l.failStart(e, opts.RequestID, startErr)
		return nil, startErr
	}

	p := &Process{
		cmd: cmd,
		e:   e,
	}
	e.process = p
	close(e.startReady)

	go p.wait()
	return p, nil
}

// commitProcess resolves base and reserves a parent-side execution for it in
// one critical section. A RequestID that was already started returns the
// existing execution. ctx and cancel are stored on a new execution so
// [Lifecycle.Close] can terminate the child it observes as in flight.
func (l *Lifecycle) commitProcess(base, requestID string, ctx context.Context, cancel context.CancelFunc) (e *execution, cached bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil, false, ErrClosed
	}
	if requestID != "" {
		if existing, ok := l.processRequests[requestID]; ok {
			return existing, true, nil
		}
	}
	ep, ok := l.entries[base]
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrNotRegistered, base)
	}

	e = newExecution(l, ep.name, ep.gen, nil)
	e.ctx = ctx
	e.cancel = cancel
	l.inflight[e] = struct{}{}
	l.wg.Add(1)
	if requestID != "" {
		l.processRequests[requestID] = e
	}
	return e, false, nil
}

// failStart records a failed start so a concurrent repeated request observes
// the same error, and removes the reservation so the RequestID can be retried.
func (l *Lifecycle) failStart(e *execution, requestID string, err error) {
	e.startErr = err
	close(e.startReady)
	e.publish(Result{State: StateFailed, Err: err})
	l.mu.Lock()
	if requestID != "" {
		delete(l.processRequests, requestID)
	}
	l.mu.Unlock()
}

// Done returns a channel that is closed when the terminal result has been
// published.
func (p *Process) Done() <-chan struct{} { return p.e.done }

// Wait blocks until the child has exited and its result is published, then
// returns it. Repeated and concurrent calls return the same value.
func (p *Process) Wait() Result { return p.e.result() }

// Result returns the published terminal result, blocking until it is available.
func (p *Process) Result() Result { return p.Wait() }

// Pid returns the child's process ID, or 0 if it never started.
func (p *Process) Pid() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Stop asks the child to terminate and waits until it has exited and its
// result is published, killing it if it does not exit within the termination
// grace period. It is safe to call more than once and after the child has
// already exited.
func (p *Process) Stop() error {
	p.stopOne.Do(func() {
		p.e.stopRequested.Store(true)
		if p.e.cancel != nil {
			p.e.cancel()
		}
	})
	<-p.e.done
	return nil
}

// wait is the only goroutine that calls cmd.Wait. It publishes the result
// exactly once.
func (p *Process) wait() {
	waitErr := p.cmd.Wait()
	p.e.publish(p.newResult(waitErr))
}

// newResult converts the command's wait error into a terminal result.
//
// The terminal cause is derived from the context and from the signals this
// package sends, not from the shape of waitErr: exec reports a child killed by
// Cancel as "signal: terminated" without wrapping the context error, and
// reports a WaitDelay kill as "signal: killed".
func (p *Process) newResult(waitErr error) Result {
	res := Result{Started: true, ExitCode: -1}
	if ps := p.cmd.ProcessState; ps != nil {
		res.PID = ps.Pid()
		res.ExitCode = ps.ExitCode()
		if sig, ok := processSignal(ps); ok {
			res.Signal = sig
		}
	} else if p.cmd.Process != nil {
		res.PID = p.cmd.Process.Pid
	}

	stopped := p.e.stopRequested.Load()
	ctx := p.e.ctx
	canceled := ctx != nil && ctx.Err() != nil

	// A child that was terminated by a signal is reported with StateFailed and
	// keeps its real signal; a non-zero exit status is likewise not an API
	// error. The cases below only decide the terminal state and Err.
	switch {
	case stopped && !naturalSuccess(waitErr, res, canceled):
		// Stop or Close requested termination. That is the terminal cause even
		// if the context was canceled at the same time. A child that completed
		// successfully on its own before the termination arrived keeps its
		// normal outcome instead of being relabeled.
		res.State, res.Stopped = StateStopped, true
	case canceled:
		res.State, res.Canceled = StateCanceled, true
		res.Err = ctx.Err()
		// The grace period expired before the child honored Cancel, so it was
		// killed. Report that in addition to the cancellation.
		if res.Signal != nil && isKillSignal(res.Signal) {
			res.Err = errors.Join(ctx.Err(), ErrTerminated)
		}
	case errors.Is(waitErr, exec.ErrWaitDelay):
		// The child exited, but its output pipes had to be force-closed. The
		// child's own status is preserved; only the state reflects the failure.
		res.State = StateFailed
		res.Err = waitErr
	case waitErr == nil:
		if res.Signal != nil {
			// The child terminated itself with a signal.
			res.State = StateFailed
		} else {
			res.State = StateSucceeded
		}
	default:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			// A non-zero exit or a signal is reported through ExitCode and
			// Signal, not as an API error.
			res.State = StateFailed
		} else {
			res.State = StateFailed
			res.Err = waitErr
		}
	}
	return res
}

// naturalSuccess reports whether a child completed successfully on its own, so
// a termination request that raced with its exit must not relabel the outcome
// as stopped or canceled.
func naturalSuccess(waitErr error, res Result, canceled bool) bool {
	return waitErr == nil && res.Signal == nil && !canceled && !errors.Is(waitErr, exec.ErrWaitDelay)
}
