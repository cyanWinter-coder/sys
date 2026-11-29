package signal

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"
)

var (
	// ErrRegistryClosed is returned by a [Registry] once it has been closed.
	// A closed registry accepts no new work and has released every
	// registration it owned.
	ErrRegistryClosed = errors.New("signal: registry is closed")

	// ErrWaiterClosed is matched by errors returned when a channel that has
	// already been settled (stopped or closed) is registered again. The
	// original subscription is returned alongside the error so a retry can
	// still inspect the result of the first request.
	ErrWaiterClosed = errors.New("signal: waiter is already closed")

	// ErrWaiterConflict is matched by errors returned when a channel is
	// registered again for a different set of signal names. The original
	// subscription is returned alongside the error.
	ErrWaiterConflict = errors.New("signal: waiter is registered for different signals")

	// ErrInvalidWaiter is returned for a nil subscriber channel.
	ErrInvalidWaiter = errors.New("signal: invalid waiter channel")

	// ErrNoSignals is returned when a registration request names no signals.
	// Use [Registry.RegisterAll] to subscribe to every signal.
	ErrNoSignals = errors.New("signal: no signals requested")

	// ErrInvalidSignalTable is returned when a nil table is published.
	ErrInvalidSignalTable = errors.New("signal: invalid signal table")
)

// Subscription is the immutable result of one committed registration. It
// records the channel (waiter) together with the table version and the
// resolved signals that were used to register it.
//
// The zero value is not a subscription; use [Subscription.Valid] to tell
// them apart. All accessor methods return copies, so a Subscription cannot
// be used to change the registry.
type Subscription struct {
	channel chan os.Signal
	version uint64
	all     bool
	names   []string
	signals []syscall.Signal
}

// Channel returns the subscriber channel. It returns nil for the zero
// value.
func (s Subscription) Channel() chan os.Signal {
	return s.channel
}

// Version returns the version of the [SignalTable] that was used to
// resolve this subscription. Translation performed with that same version
// yields the same signal numbers.
func (s Subscription) Version() uint64 {
	return s.version
}

// All reports whether the subscription was created with
// [Registry.RegisterAll]. A subscription to all signals has no names and
// no explicit signal list.
func (s Subscription) All() bool {
	return s.all
}

// Names returns the canonical signal names of the request, in request
// order. The returned slice is a copy. It is nil for the zero value and
// for [Registry.RegisterAll].
func (s Subscription) Names() []string {
	return cloneStrings(s.names)
}

// Signals returns the resolved signal numbers, in request order, including
// aliases that share a number. The returned slice is a copy. It is nil for
// the zero value and for [Registry.RegisterAll].
func (s Subscription) Signals() []syscall.Signal {
	return cloneSignals(s.signals)
}

// Valid reports whether s is a committed subscription rather than the zero
// value.
func (s Subscription) Valid() bool {
	return s.channel != nil
}

// String implements fmt.Stringer.
func (s Subscription) String() string {
	if !s.Valid() {
		return "signal.Subscription{}"
	}
	if s.all {
		return fmt.Sprintf("signal.Subscription{all signals, version %d}", s.version)
	}
	return fmt.Sprintf("signal.Subscription{%v, version %d}", s.names, s.version)
}

type registryEntry struct {
	sub   Subscription
	order uint64
}

// Registry resolves signal names to signal numbers and registers channels
// (waiters) for them as a single transaction.
//
// A registration request is resolved in full against one immutable
// [SignalTable] version before anything is registered. If any requested
// name is unknown, or appears more than once, the request is rejected and
// nothing has been registered; the registry keeps exactly the state it had
// before the request. Only after every name resolved successfully is the
// registration committed, and only committed subscriptions are visible
// through [Registry.Subscriptions].
//
// A Registry is ready to use after [NewRegistry]; its zero value is also
// usable and behaves like a registry with no table until one is published.
// A Registry is safe for concurrent use, and a nil *Registry rejects all
// mutating operations as closed.
type Registry struct {
	mu    sync.Mutex
	table *SignalTable

	active  map[chan os.Signal]*registryEntry
	settled map[chan os.Signal]Subscription
	order   uint64

	closed bool
}

// ensureInit initializes the maps of a zero-value Registry. It must be
// called with r.mu held and after the closed check, so a closed registry
// never grows new state.
func (r *Registry) ensureInit() {
	if r.active == nil {
		r.active = make(map[chan os.Signal]*registryEntry)
	}
	if r.settled == nil {
		r.settled = make(map[chan os.Signal]Subscription)
	}
}

// NewRegistry returns a registry that resolves names using table. The table
// may be nil, in which case the registry behaves as if it held an empty
// table until [Registry.SetTable] publishes one.
func NewRegistry(table *SignalTable) *Registry {
	return &Registry{
		table:   table,
		active:  make(map[chan os.Signal]*registryEntry),
		settled: make(map[chan os.Signal]Subscription),
	}
}

// Table returns the currently published table. The returned table is
// immutable. It is nil when no table has been published.
func (r *Registry) Table() *SignalTable {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.table
}

// SetTable atomically publishes t for subsequent registrations. Existing
// subscriptions are not changed: each one keeps the signals it resolved
// when it was committed, together with its version.
//
// Publication is all-or-nothing: concurrent registrations observe either
// the previous table or t, never a mixture, and a registration that is
// already in progress commits against exactly one of them. Publishing a
// nil table returns [ErrInvalidSignalTable] and leaves the current table in
// effect; publishing a table that is already current is a no-op. Publishing
// on a closed registry returns [ErrRegistryClosed].
func (r *Registry) SetTable(t *SignalTable) error {
	if t == nil {
		return ErrInvalidSignalTable
	}
	if r == nil {
		return ErrRegistryClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRegistryClosed
	}
	if r.table == t {
		return nil
	}
	r.table = t
	return nil
}

// Register resolves names and subscribes sigc to the resulting signals as
// one transaction.
//
// The names are resolved with the same rules as [ParseSignal] against a
// single table version. Every name is checked before the channel is
// touched: an unknown name or a name repeated within the request (after
// canonicalization, so "HUP" and "sighup" count as the same name) rejects
// the whole request with an error matching [ErrUnknownSignal] or
// [ErrDuplicateSignal], and no signal is registered. Aliases that map
// different names to the same signal number, such as ABRT and IOT on
// Linux, are allowed.
//
// On success the registration is committed atomically and a Subscription
// carrying the resolved signals and the table version is returned.
//
// Repeated requests are settled once. Re-registering the same channel with
// the same set of canonical names returns the original Subscription and a
// nil error, without registering twice. Re-registering it with a different
// set returns the original Subscription and an error matching
// [ErrWaiterConflict]. Re-registering a channel that has already been
// stopped or closed returns the original Subscription and an error
// matching [ErrWaiterClosed]; a settled waiter is never resurrected.
//
// A nil channel is rejected with [ErrInvalidWaiter], and an empty name
// list with [ErrNoSignals]. Registering on a closed registry returns
// [ErrRegistryClosed].
func (r *Registry) Register(sigc chan os.Signal, names ...string) (Subscription, error) {
	if sigc == nil {
		return Subscription{}, ErrInvalidWaiter
	}
	if len(names) == 0 {
		return Subscription{}, ErrNoSignals
	}
	if r == nil {
		return Subscription{}, ErrRegistryClosed
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Subscription{}, ErrRegistryClosed
	}
	r.ensureInit()

	// Resolve while holding the lock: this pins the exact table version
	// used for both the signal numbers and the subscription, so a
	// concurrent SetTable can never produce a subscription that names one
	// version but carries another version's numbers. Nothing is registered
	// until every name has resolved.
	resolved, canonical, err := r.table.resolveAll(names)
	if err != nil {
		return Subscription{}, err
	}

	if entry, ok := r.active[sigc]; ok {
		if sameNameSet(entry.sub.names, canonical) {
			return entry.sub, nil
		}
		return entry.sub, fmt.Errorf("%w: have %v, requested %v", ErrWaiterConflict, entry.sub.names, canonical)
	}
	if sub, ok := r.settled[sigc]; ok {
		return sub, fmt.Errorf("%w: %v", ErrWaiterClosed, sub.names)
	}

	// Commit point. signal.Notify and the map update cannot fail; after
	// them the request is visible as one complete subscription.
	signal.Notify(sigc, signalArgs(resolved)...)
	r.order++
	sub := Subscription{
		channel: sigc,
		version: r.table.Version(),
		names:   canonical,
		signals: resolved,
	}
	r.active[sigc] = &registryEntry{sub: sub, order: r.order}
	return sub, nil
}

// RegisterAll subscribes sigc to every signal the platform can deliver. It
// is the explicit form of calling [os/signal.Notify] without a signal
// list, and is used by [CatchAll] on platforms whose signal table is
// empty.
//
// Repeated requests follow the same rules as [Registry.Register]: an
// identical request returns the original Subscription, and a channel
// already used for a named registration is rejected with
// [ErrWaiterConflict]. The subscription records the version of the table
// that was current at commit time.
func (r *Registry) RegisterAll(sigc chan os.Signal) (Subscription, error) {
	if sigc == nil {
		return Subscription{}, ErrInvalidWaiter
	}
	if r == nil {
		return Subscription{}, ErrRegistryClosed
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Subscription{}, ErrRegistryClosed
	}
	r.ensureInit()

	if entry, ok := r.active[sigc]; ok {
		if entry.sub.all {
			return entry.sub, nil
		}
		return entry.sub, fmt.Errorf("%w: have %v, requested all signals", ErrWaiterConflict, entry.sub.names)
	}
	if sub, ok := r.settled[sigc]; ok {
		return sub, fmt.Errorf("%w: all signals", ErrWaiterClosed)
	}

	version := uint64(0)
	if r.table != nil {
		version = r.table.Version()
	}
	// Commit point.
	signal.Notify(sigc)
	r.order++
	sub := Subscription{channel: sigc, version: version, all: true}
	r.active[sigc] = &registryEntry{sub: sub, order: r.order}
	return sub, nil
}

// Unregister stops relaying signals to sigc and closes the channel.
//
// The stop is settled exactly once. The registry records the channel as
// settled under its lock, so concurrent or repeated calls observe the
// original result and never close the channel twice; signal.Stop and
// close are then performed outside the lock, because Stop may wait for
// in-flight deliveries and must not stall unrelated registrations.
//
// A channel that was never registered is still stopped and closed, which
// preserves the behavior of [StopCatch] for arbitrary channels; the
// returned Subscription is then the zero value.
func (r *Registry) Unregister(sigc chan os.Signal) (Subscription, bool) {
	if r == nil {
		return Subscription{}, false
	}
	r.mu.Lock()
	r.ensureInit()
	if sub, ok := r.settled[sigc]; ok {
		r.mu.Unlock()
		return sub, false
	}

	sub := Subscription{}
	if entry, ok := r.active[sigc]; ok {
		sub = entry.sub
		delete(r.active, sigc)
	}
	r.settled[sigc] = sub
	r.mu.Unlock()

	// signal.Stop guarantees no further sends to sigc once it returns;
	// only then is it safe to close the channel.
	signal.Stop(sigc)
	close(sigc)
	return sub, true
}

// Close stops relaying signals to every subscription, closes all waiter
// channels, and cuts off all new work. Registrations committed before the
// call are released deterministically before Close returns.
//
// Close is idempotent: once it has run, further calls return nil, and
// Register, RegisterAll and SetTable return [ErrRegistryClosed]. Reading
// [Registry.Table] and previously returned Subscriptions remains valid.
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.ensureInit()

	entries := make([]*registryEntry, 0, len(r.active))
	for ch, entry := range r.active {
		entries = append(entries, entry)
		r.settled[ch] = entry.sub
	}
	r.active = nil
	r.mu.Unlock()

	// Release in commit order so observable behavior does not depend on
	// map iteration order.
	sort.Slice(entries, func(i, j int) bool { return entries[i].order < entries[j].order })
	for _, entry := range entries {
		ch := entry.sub.channel
		signal.Stop(ch)
		close(ch)
	}
	return nil
}

// Subscriptions returns the committed subscriptions in commit order. The
// result is a snapshot: a subscription that is unregistered afterwards is
// still present in a snapshot taken before the removal, and the returned
// values remain valid.
func (r *Registry) Subscriptions() []Subscription {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := make([]*registryEntry, 0, len(r.active))
	for _, entry := range r.active {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].order < entries[j].order })
	out := make([]Subscription, len(entries))
	for i, entry := range entries {
		out[i] = entry.sub
	}
	return out
}

// Closed reports whether Close has been called. A nil registry reports
// true.
func (r *Registry) Closed() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// sameNameSet reports whether two canonical-name lists contain the same
// names, ignoring order. Requests with duplicate names are rejected before
// this is called, so lengths can be compared directly.
func sameNameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := cloneStrings(a)
	bs := cloneStrings(b)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// resolveAll resolves names against this table and returns both the signal
// numbers and their canonical names, in request order. Duplicate canonical
// names are reported without resolving the duplicate occurrence.
func (t *SignalTable) resolveAll(names []string) ([]syscall.Signal, []string, error) {
	resolved := make([]syscall.Signal, 0, len(names))
	canonical := make([]string, 0, len(names))
	seen := make(map[string]int, len(names))
	var errs errorList
	for i, raw := range names {
		name := canonicalSignalName(raw)
		if first, ok := seen[name]; ok {
			errs = append(errs, &DuplicateSignalError{Name: name, Index: i, FirstIndex: first})
			continue
		}
		seen[name] = i

		sig, err := t.Parse(raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if sig <= 0 {
			errs = append(errs, fmt.Errorf("%w: %q resolves to non-positive signal %d", ErrInvalidSignalName, raw, sig))
			continue
		}
		resolved = append(resolved, sig)
		canonical = append(canonical, name)
	}
	if len(errs) > 0 {
		return nil, nil, errs
	}
	return resolved, canonical, nil
}

// signalArgs converts resolved signal numbers into the values that
// os/signal accepts.
func signalArgs(signals []syscall.Signal) []os.Signal {
	out := make([]os.Signal, len(signals))
	for i, sig := range signals {
		out[i] = sig
	}
	return out
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneSignals(in []syscall.Signal) []syscall.Signal {
	if len(in) == 0 {
		return nil
	}
	out := make([]syscall.Signal, len(in))
	copy(out, in)
	return out
}
