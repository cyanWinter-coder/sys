package reexec

import (
	"context"
	"fmt"
)

// Registration is a batch of entrypoints staged against one registry
// generation and installed atomically by [Registration.Commit].
//
// Staging validates every entry — including duplicates within the batch and
// against the committed registry — without changing any state, so a rejected
// [Registration.Add] leaves the batch as it was and the caller can correct the
// entry and retry, or commit the entries staged so far. Once committed, a
// Registration is immutable.
//
// A Registration is not safe for concurrent use.
type Registration struct {
	l   *Lifecycle
	gen uint64

	staged    []Entry
	seen      map[string]struct{}
	committed bool
	commitErr error
}

// NewRegistration starts a new registration batch against the current
// generation of l and returns it. A batch created before l is closed reports
// [ErrClosed] from Add and Commit once l has been closed.
func (l *Lifecycle) NewRegistration() *Registration {
	l.mu.Lock()
	gen := l.gen
	l.mu.Unlock()
	return &Registration{l: l, gen: gen, seen: make(map[string]struct{})}
}

// Add stages an entrypoint. It reports:
//
//   - [ErrInvalidName] if the name is empty or has a path component;
//   - [ErrNilEntrypoint] if the entrypoint is nil;
//   - [ErrAlreadyRegistered] if the name is staged in this batch or already
//     installed in the registry;
//   - [ErrClosed] if the Lifecycle has been closed;
//   - [ErrRegistrationCommitted] if this batch has already been committed.
//
// Add never changes committed state, and a rejected entry is not staged.
func (r *Registration) Add(name string, entrypoint func(context.Context) error) error {
	if r.committed {
		return fmt.Errorf("%w: %q", ErrRegistrationCommitted, name)
	}
	if err := validateEntrypoint(name, entrypoint); err != nil {
		return err
	}
	if _, ok := r.seen[name]; ok {
		return fmt.Errorf("%w: %q appears more than once in the batch", ErrAlreadyRegistered, name)
	}

	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if r.l.closed {
		return fmt.Errorf("%w: %q", ErrClosed, name)
	}
	if r.gen != r.l.gen {
		// Another batch committed after this one was staged. Refuse to add to
		// it rather than let a stale batch grow and be applied later.
		return fmt.Errorf("%w: staged at generation %d, current generation %d", ErrStaleGeneration, r.gen, r.l.gen)
	}
	if _, exists := r.l.entries[name]; exists {
		return fmt.Errorf("%w: %q", ErrAlreadyRegistered, name)
	}

	r.seen[name] = struct{}{}
	r.staged = append(r.staged, Entry{Name: name, Entrypoint: entrypoint})
	return nil
}

// AddEntry is a convenience wrapper around [Registration.Add].
func (r *Registration) AddEntry(entry Entry) error {
	return r.Add(entry.Name, entry.Entrypoint)
}

// Len returns the number of entries staged so far.
func (r *Registration) Len() int { return len(r.staged) }

// Generation returns the registry generation this batch was staged against.
func (r *Registration) Generation() uint64 { return r.gen }

// Commit installs every staged entry in one critical section and advances the
// registry generation by one.
//
// Commit reports an error without installing anything if:
//
//   - the Lifecycle has been closed ([ErrClosed]);
//   - a newer registration was committed after this batch was staged
//     ([ErrStaleGeneration]);
//   - a staged name was registered in the meantime ([ErrAlreadyRegistered]).
//
// Committing an empty batch is a no-op that reports nil. Committing the same
// Registration again returns the result of its first Commit, so a repeated
// commit neither installs anything twice nor reports a different outcome.
func (r *Registration) Commit() error {
	if r.committed {
		return r.commitErr
	}

	r.l.mu.Lock()
	defer r.l.mu.Unlock()

	err := r.commitLocked()
	r.committed = true
	r.commitErr = err
	return err
}

// commitLocked performs the commit. The caller must hold r.l.mu.
func (r *Registration) commitLocked() error {
	l := r.l
	if l.closed {
		return fmt.Errorf("%w: %q", ErrClosed, "registration")
	}
	if r.gen != l.gen {
		return fmt.Errorf("%w: staged at generation %d, current generation %d", ErrStaleGeneration, r.gen, l.gen)
	}
	// A name may have been registered by another batch after this one was
	// staged; reject the batch instead of overwriting that entrypoint.
	for _, e := range r.staged {
		if _, exists := l.entries[e.Name]; exists {
			return fmt.Errorf("%w: %q", ErrAlreadyRegistered, e.Name)
		}
	}

	if len(r.staged) == 0 {
		return nil
	}
	l.gen++
	for _, e := range r.staged {
		l.entries[e.Name] = entrypoint{name: e.Name, run: e.Entrypoint, gen: l.gen}
	}
	return nil
}
