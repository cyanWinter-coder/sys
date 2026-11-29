package reexec

// State is the lifecycle state of an entrypoint execution or of a re-executed
// child process.
//
// A State is either in progress ([StateRunning]) or terminal. Once a terminal
// state has been published it is never changed again: a later cancellation, a
// stale callback, or a repeated request observes the published state instead of
// overwriting it.
type State uint8

const (
	// StateIdle is the state of a request that has not been committed yet.
	StateIdle State = iota
	// StateRunning means the entrypoint or child process is executing and has
	// not reached a terminal state.
	StateRunning
	// StateSucceeded means the entrypoint returned nil, or the child exited
	// normally with status 0 without being canceled or stopped.
	StateSucceeded
	// StateFailed means the entrypoint returned an error or panicked, the child
	// failed to start, exited with a non-zero status, or was terminated by a
	// signal it did not receive from this package. The cause, when there is
	// one, is reported through the accompanying error.
	StateFailed
	// StateCanceled means the request's context was done before the operation
	// reached another terminal state.
	StateCanceled
	// StateStopped means a child process was terminated by [Process.Stop] or by
	// [Lifecycle.Close].
	StateStopped
	// StateClosed means the request was rejected because the [Lifecycle] had
	// already been closed.
	StateClosed
)

// Terminal reports whether s is a final state. A terminal state is published
// once and is not modified afterwards.
func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCanceled, StateStopped, StateClosed:
		return true
	default:
		return false
	}
}

// String implements [fmt.Stringer].
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateRunning:
		return "running"
	case StateSucceeded:
		return "succeeded"
	case StateFailed:
		return "failed"
	case StateCanceled:
		return "canceled"
	case StateStopped:
		return "stopped"
	case StateClosed:
		return "closed"
	default:
		return "unknown"
	}
}
