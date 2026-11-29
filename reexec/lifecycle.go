package reexec

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
)

// entrypoint is one installed registration.
type entrypoint struct {
	name string
	run  func(context.Context) error
	gen  uint64
}

// Entrypoint is a resolved, installed entrypoint. The zero value is invalid;
// obtain one with [Lifecycle.Resolve].
type Entrypoint struct {
	name string
	run  func(context.Context) error
	gen  uint64
}

// Name returns the base name the entrypoint was registered under.
func (e Entrypoint) Name() string { return e.name }

// Generation returns the registry generation the entrypoint was committed in.
func (e Entrypoint) Generation() uint64 { return e.gen }

// Valid reports whether e refers to an installed entrypoint.
func (e Entrypoint) Valid() bool { return e.run != nil }

// Run executes the entrypoint with ctx and returns its result.
//
// Run on the zero Entrypoint returns an error wrapping [ErrNotRegistered], and
// on an entrypoint registered with a nil function an error wrapping
// [ErrNilEntrypoint]. Run does not apply the single-flight or publish-once
// rules of [Lifecycle]; use [Lifecycle.Exec] or [Lifecycle.Dispatch] for that.
func (e Entrypoint) Run(ctx context.Context) error {
	if e.name == "" {
		return fmt.Errorf("%w: zero Entrypoint", ErrNotRegistered)
	}
	if e.run == nil {
		return fmt.Errorf("%w: %q", ErrNilEntrypoint, e.name)
	}
	return e.run(ctx)
}

// Entry is a single name/entrypoint pair for [RegisterAll] and
// [Registration.AddEntry].
type Entry struct {
	// Name is the entrypoint name; it must be a base name without a path
	// component.
	Name string
	// Entrypoint is the function to run. It must not be nil.
	Entrypoint func(context.Context) error
}

// normalizeName reduces name to the base name used as the registry key. It
// reports [ErrInvalidName] for a name without a usable base name.
func normalizeName(name string) (string, error) {
	base := filepath.Base(name)
	if name == "" || base == "" || base == "." || base == string(filepath.Separator) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return base, nil
}

// validateEntrypoint reports an invalid name or a nil entrypoint.
func validateEntrypoint(name string, entrypoint func(context.Context) error) error {
	if name == "" || filepath.Base(name) != name {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	if entrypoint == nil {
		return fmt.Errorf("%w: %q", ErrNilEntrypoint, name)
	}
	return nil
}

// Lifecycle owns a committed set of entrypoints together with the executions
// started from them. It implements the register → exec → init pipeline with a
// single commit point and one published terminal [Result] per request.
//
// # Registration
//
// Entrypoints are staged on a [Registration] and installed atomically by
// [Registration.Commit]. A duplicate or invalid entry, or a batch staged
// against an older generation, is rejected without changing any committed
// state. A duplicate registration therefore never replaces the entrypoint that
// is already usable.
//
// # Execution
//
// [Lifecycle.Exec] (child side, typically called from init via
// [Lifecycle.Dispatch]) and [Lifecycle.Start] (parent side, which builds the
// platform re-exec command) resolve the name and reserve the request in one
// critical section. Either both happen or neither leaves state behind. Each
// request publishes exactly one terminal result; a late cancellation, a
// repeated request, or a callback from an older generation observes the
// published result instead of changing it. Once a request for a name has been
// accepted, a later request for the same name returns the same result instead
// of running the entrypoint or starting a second child.
//
// # Shutdown
//
// [Lifecycle.Close] rejects new requests, terminates child processes that are
// still running, waits until every accepted request has published its result,
// and is safe to call repeatedly.
//
// A Lifecycle is safe for concurrent use. The zero value is not usable; create
// values with [NewLifecycle].
type Lifecycle struct {
	mu      sync.Mutex
	gen     uint64
	entries map[string]entrypoint
	// requests memoizes child-side executions by name, so a repeated Exec
	// observes the same Result.
	requests map[string]*execution
	// processRequests memoizes parent-side executions by Options.RequestID, so
	// a repeated Start observes the same Process.
	processRequests map[string]*execution
	// inflight holds executions that have not published a result yet.
	inflight map[*execution]struct{}
	// last is the most recent successful result.
	last    Result
	hasLast bool
	closed  bool

	// wg counts accepted requests. Close waits for it to reach zero. Add is
	// called with mu held and after checking closed, and Wait is called only
	// after closed has been set, so Wait cannot race with Add.
	wg sync.WaitGroup

	closeOnce sync.Once
	shutdown  chan struct{}
}

// NewLifecycle returns an empty, open Lifecycle.
func NewLifecycle() *Lifecycle {
	return &Lifecycle{
		entries:         make(map[string]entrypoint),
		requests:        make(map[string]*execution),
		processRequests: make(map[string]*execution),
		inflight:        make(map[*execution]struct{}),
		shutdown:        make(chan struct{}),
	}
}

// Generation returns the current registry generation. It starts at zero and is
// incremented by every successful commit.
func (l *Lifecycle) Generation() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gen
}

// Closed reports whether [Lifecycle.Close] has been called. It becomes true as
// soon as Close starts, before in-flight requests have finished.
func (l *Lifecycle) Closed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Resolve resolves name to its installed entrypoint.
//
// Only the base name of name is considered, so argv[0] values such as
// "/usr/bin/worker" resolve the entrypoint registered as "worker". Resolve is a
// read-only query and remains available after the Lifecycle has been closed.
func (l *Lifecycle) Resolve(name string) (Entrypoint, error) {
	base, err := normalizeName(name)
	if err != nil {
		return Entrypoint{}, err
	}

	l.mu.Lock()
	ep, ok := l.entries[base]
	l.mu.Unlock()
	if !ok {
		return Entrypoint{}, fmt.Errorf("%w: %q", ErrNotRegistered, base)
	}
	return Entrypoint(ep), nil
}

// Register stages a single entrypoint and commits it immediately. It is a
// convenience wrapper around [Lifecycle.NewRegistration] and
// [Registration.Commit]; on error no state is changed.
func (l *Lifecycle) Register(name string, entrypoint func(context.Context) error) error {
	reg := l.NewRegistration()
	if err := reg.Add(name, entrypoint); err != nil {
		return err
	}
	return reg.Commit()
}

// RegisterAll installs a batch of entrypoints atomically. It is a convenience
// wrapper around [Lifecycle.NewRegistration] and [Registration.Commit]: every
// entry, including duplicates within the batch, is validated before any of them
// is installed, so on error the Lifecycle is left exactly as it was.
func (l *Lifecycle) RegisterAll(entries ...Entry) error {
	reg := l.NewRegistration()
	for _, entry := range entries {
		if err := reg.AddEntry(entry); err != nil {
			return err
		}
	}
	return reg.Commit()
}

// complete removes e from the in-flight set and releases the Close wait. It
// must be called exactly once for every accepted request, after the terminal
// result has been published.
func (l *Lifecycle) complete(e *execution) {
	l.mu.Lock()
	delete(l.inflight, e)
	l.mu.Unlock()
	l.wg.Done()
}

// recordLast stores a successful result as the most recent usable one. A
// failed or rejected request never replaces it.
func (l *Lifecycle) recordLast(res Result) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hasLast && res.Generation < l.last.Generation {
		return
	}
	l.last = res
	l.hasLast = true
}

// LastResult returns the most recent successful result published by this
// Lifecycle, or nil if no request has succeeded yet.
//
// A rejected request — one refused because the Lifecycle is closed, the name is
// not registered or invalid, or the child failed to start — does not replace
// the last result, nor does a failed or canceled execution. A caller can
// therefore keep using the most recent usable result after a duplicate
// registration or a failed exec.
func (l *Lifecycle) LastResult() *Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.hasLast {
		return nil
	}
	res := l.last
	return &res
}

// Close shuts the Lifecycle down. It rejects new requests, terminates child
// processes that are still running, and waits until every accepted request has
// published its terminal result.
//
// Close is idempotent: subsequent calls return the same value and do not wait
// again. It is safe to call concurrently, and it is safe to call on an empty
// Lifecycle.
//
// A synchronous [Lifecycle.Exec] cannot be canceled by Close; its entrypoint
// must return for Close to make progress. Use [Lifecycle.CloseContext] to bound
// the wait.
func (l *Lifecycle) Close() error {
	return l.CloseContext(context.Background())
}

// CloseContext is like [Lifecycle.Close], but stops waiting when ctx is done
// and returns ctx's error while the shutdown completes in the background.
func (l *Lifecycle) CloseContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		for e := range l.inflight {
			e.stopRequested.Store(true)
			if e.cancel != nil {
				e.cancel()
			}
		}
		l.mu.Unlock()

		go func() {
			l.wg.Wait()
			l.mu.Lock()
			// Release the request caches; committed entrypoints and the last
			// usable result stay available for inspection after shutdown.
			l.requests = make(map[string]*execution)
			l.processRequests = make(map[string]*execution)
			l.inflight = make(map[*execution]struct{})
			l.mu.Unlock()
			close(l.shutdown)
		}()
	})

	// Give a shutdown that has already completed priority over a context that
	// is also done, so a repeated call observes the first call's outcome.
	select {
	case <-l.shutdown:
		return nil
	default:
	}

	select {
	case <-l.shutdown:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
