package reexec

import (
	"fmt"
	"os"
)

// Result is the immutable, terminal outcome of one entrypoint execution or of
// one re-executed child process.
//
// A Result is published exactly once, when the operation reaches a terminal
// [State]. It is never modified afterwards, so a repeated request, a late
// cancellation, or a callback that fires after the operation already finished
// observes the published value instead of changing it.
//
// A non-zero child exit status is not an error: it is reported through
// ExitCode so the real status is preserved. Err is reserved for failures that
// prevented the operation from producing a status of its own (a failed start,
// a cancellation, or an entrypoint error).
type Result struct {
	// Name is the base name the entrypoint was resolved under.
	Name string
	// Generation is the registry generation the entrypoint belonged to when
	// the request was committed. It is zero for a rejected request.
	Generation uint64
	// State is the terminal state of the operation. A published Result never
	// carries [StateIdle] or [StateRunning].
	State State
	// Started reports whether a child process was started.
	Started bool
	// PID is the child's process ID, or 0 if it never started.
	PID int
	// ExitCode is the child's exit status as reported by the OS, or -1 when
	// the child was terminated by a signal or never started.
	ExitCode int
	// Signal is the signal that terminated the child, or nil if it exited
	// normally or never started.
	Signal os.Signal
	// Canceled reports that the operation ended because its context was done.
	Canceled bool
	// Stopped reports that a child process was terminated by [Process.Stop] or
	// by [Lifecycle.Close].
	Stopped bool
	// Err is the terminal error, if any. For a child that ran and exited with
	// a non-zero status or was terminated by a signal, Err is nil and the
	// status is carried by ExitCode and Signal instead.
	Err error
}

// Success reports whether the operation completed successfully: an entrypoint
// returned nil, or a child started and exited with status 0 without being
// canceled or stopped.
func (r *Result) Success() bool {
	return r != nil && r.State == StateSucceeded
}

// Terminal reports whether r holds a terminal state. It is false for a nil
// Result and for an unpublished result.
func (r *Result) Terminal() bool {
	return r != nil && r.State.Terminal()
}

// ExitStatus returns the child's exit code, or -1 if it was terminated by a
// signal or never started. It mirrors [os.ProcessState.ExitCode].
func (r *Result) ExitStatus() int {
	if r == nil || !r.Started || r.Signal != nil {
		return -1
	}
	return r.ExitCode
}

// String returns a compact description of the result.
func (r *Result) String() string {
	if r == nil {
		return "reexec: <nil>"
	}
	switch {
	case r.Signal != nil:
		return fmt.Sprintf("reexec: %q: pid %d: %s: %v", r.Name, r.PID, r.State, r.Signal)
	case !r.Started:
		if r.Err != nil {
			return fmt.Sprintf("reexec: %q: %s: %v", r.Name, r.State, r.Err)
		}
		return fmt.Sprintf("reexec: %q: %s", r.Name, r.State)
	default:
		return fmt.Sprintf("reexec: %q: pid %d: %s: exit status %d", r.Name, r.PID, r.State, r.ExitCode)
	}
}

// PanicError reports that a registered entrypoint panicked.
//
// The panic value is preserved and, if it is an error, [PanicError.Unwrap]
// exposes it so the original cause can be inspected with [errors.Is] and
// [errors.As]. The panic itself is not swallowed: after the terminal result has
// been published, it is re-raised to the caller.
type PanicError struct {
	// Name is the entrypoint that panicked.
	Name string
	// Value is the value passed to panic.
	Value any
}

// Error implements the error interface.
func (e *PanicError) Error() string {
	return fmt.Sprintf("reexec: entrypoint %q panicked: %v", e.Name, e.Value)
}

// Unwrap returns the panic value if it is an error.
func (e *PanicError) Unwrap() error {
	if err, ok := e.Value.(error); ok {
		return err
	}
	return nil
}
