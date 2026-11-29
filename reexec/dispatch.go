package reexec

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// Exec executes the entrypoint registered under name and publishes its
// terminal [Result].
//
// Exec is the child-side counterpart of [Lifecycle.Start]: it runs the
// entrypoint in the calling goroutine, so the result never reports a child PID
// or exit status. The request is committed before the entrypoint runs and its
// result is published exactly once.
//
// A request for a name that was already accepted returns the published result
// unchanged instead of running the entrypoint again. A repeated request
// therefore observes the same outcome, and a failed execution cannot be
// silently retried under the same name.
//
// A request for an unregistered or invalid name, or one made after the
// Lifecycle has been closed, is rejected without running anything and without
// replacing [Lifecycle.LastResult].
//
// If the entrypoint panics, Exec publishes a failed result carrying a
// [PanicError] and then re-raises the panic, so the terminal state is
// observable even though the caller exits by panicking.
func (l *Lifecycle) Exec(ctx context.Context, name string) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	base, err := normalizeName(name)
	if err != nil {
		return Result{Name: name, State: StateFailed, Err: err}, err
	}

	e, cached, err := l.commitExec(base)
	if err != nil {
		return Result{Name: base, State: stateForRejection(err), Err: err}, err
	}
	if cached {
		res := e.result()
		return res, res.Err
	}

	res, panicked := runEntrypoint(ctx, e)
	e.publish(res)
	if panicked != nil {
		// The terminal result is already published; re-raise so the caller
		// still observes the panic.
		panic(panicked.value)
	}
	// Return the published result, not the pre-publication copy: publish adds
	// the resolved name and generation and coerces the state.
	published := e.result()
	return published, published.Err
}

// commitExec resolves base and reserves an execution for it in one critical
// section. If an execution for base was already accepted, cached is true and
// the existing execution is returned.
func (l *Lifecycle) commitExec(base string) (e *execution, cached bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil, false, ErrClosed
	}
	if existing, ok := l.requests[base]; ok {
		return existing, true, nil
	}
	ep, ok := l.entries[base]
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrNotRegistered, base)
	}

	e = newExecution(l, ep.name, ep.gen, ep.run)
	l.requests[base] = e
	l.inflight[e] = struct{}{}
	l.wg.Add(1)
	return e, false, nil
}

// runEntrypoint invokes the execution's entrypoint with panic protection. It
// returns the terminal result to publish and, if the entrypoint panicked, the
// value to re-raise after publication.
func runEntrypoint(ctx context.Context, e *execution) (res Result, panicked *panicValue) {
	defer func() {
		if v := recover(); v != nil {
			panicked = &panicValue{value: v}
			res = Result{State: StateFailed, Err: &PanicError{Name: e.name, Value: v}}
		}
	}()

	if e.run == nil {
		// Defensive: a committed execution always has a function. Report it
		// rather than dereference nil.
		return Result{State: StateFailed, Err: fmt.Errorf("%w: %q", ErrNilEntrypoint, e.name)}, nil
	}
	runErr := e.run(ctx)
	return Result{State: stateForError(ctx, runErr), Err: runErr}, nil
}

// stateForError maps an entrypoint error to a terminal state. A context that
// ended makes the outcome a cancellation even if the entrypoint returned a
// different error.
func stateForError(ctx context.Context, err error) State {
	switch {
	case err == nil:
		return StateSucceeded
	case ctx != nil && ctx.Err() != nil:
		return StateCanceled
	default:
		return StateFailed
	}
}

// stateForRejection maps a rejection error to a terminal state.
func stateForRejection(err error) State {
	if errors.Is(err, ErrClosed) {
		return StateClosed
	}
	return StateFailed
}

// Dispatch checks whether the current process was invoked under a registered
// name (based on filepath.Base(os.Args[0])).
//
// If a matching entrypoint is found, it is executed and Dispatch reports a
// match with ok. If ok is false, err is always nil. If ok is true, err is the
// entrypoint's return value.
//
// In the ok=true case, the caller should stop normal main execution (typically
// by returning from main or calling os.Exit).
func (l *Lifecycle) Dispatch(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(os.Args) == 0 {
		return false, nil
	}

	res, err := l.Exec(ctx, os.Args[0])
	switch {
	case errors.Is(err, ErrNotRegistered), errors.Is(err, ErrInvalidName):
		// Not invoked as a registered entrypoint; this is a normal no-match.
		return false, nil
	case err != nil:
		return true, err
	default:
		return true, res.Err
	}
}
