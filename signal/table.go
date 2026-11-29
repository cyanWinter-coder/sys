package signal

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

var (
	// ErrUnknownSignal is matched by errors returned when a signal name is
	// not present in the signal table. Errors that match it have the same
	// "invalid signal: <name>" text as errors from [ParseSignal].
	ErrUnknownSignal = errors.New("unknown signal")

	// ErrDuplicateSignal is matched by errors returned when the same
	// (canonical) signal name occurs more than once in one request or in
	// one signal table.
	ErrDuplicateSignal = errors.New("duplicate signal")

	// ErrInvalidSignalName is matched by errors returned when a signal
	// table cannot represent an entry, for example an empty name or a
	// non-positive signal number.
	ErrInvalidSignalName = errors.New("invalid signal name")
)

// tableVersion is the process-wide source of [SignalTable] versions. A
// version is assigned only after a table has been fully validated, so a
// failed update never consumes one.
var tableVersion uint64

func nextTableVersion() uint64 {
	return atomic.AddUint64(&tableVersion, 1)
}

// canonicalSignalName normalizes a signal name the same way ParseSignal
// always has: upper case, with one leading "SIG" removed. [SignalTable]
// stores only canonical names, so a table and a translation lookup can
// never disagree about what a name refers to.
func canonicalSignalName(raw string) string {
	return strings.TrimPrefix(strings.ToUpper(raw), "SIG")
}

// UnknownSignalError reports a signal name that the table does not know.
// Its Error text is exactly "invalid signal: <name>", matching the
// historical error returned by [ParseSignal]; use errors.Is with
// [ErrUnknownSignal] to detect it.
type UnknownSignalError struct {
	// Name is the name as it was supplied by the caller.
	Name string
}

// Error implements the error interface.
func (e *UnknownSignalError) Error() string {
	if e == nil {
		return "invalid signal: "
	}
	return "invalid signal: " + e.Name
}

// Unwrap allows errors.Is(err, ErrUnknownSignal).
func (e *UnknownSignalError) Unwrap() error {
	return ErrUnknownSignal
}

// DuplicateSignalError reports a signal name that was requested more than
// once. Index is the position of the repeated name and FirstIndex is the
// position where it first appeared, both zero based.
type DuplicateSignalError struct {
	// Name is the canonical signal name that was repeated.
	Name string
	// Index is the position of the repeated occurrence.
	Index int
	// FirstIndex is the position of the first occurrence.
	FirstIndex int
}

// Error implements the error interface.
func (e *DuplicateSignalError) Error() string {
	if e == nil {
		return "duplicate signal"
	}
	return fmt.Sprintf("duplicate signal: %s (entries %d and %d)", e.Name, e.FirstIndex, e.Index)
}

// Unwrap allows errors.Is(err, ErrDuplicateSignal).
func (e *DuplicateSignalError) Unwrap() error {
	return ErrDuplicateSignal
}

// errorList aggregates independent validation errors. It implements Is and
// As itself in addition to Unwrap so inspection works on Go versions that
// predate multi-error unwrapping.
type errorList []error

func (l errorList) Error() string {
	switch len(l) {
	case 0:
		return ""
	case 1:
		return l[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d signal errors:", len(l))
	for _, err := range l {
		b.WriteString("\n\t")
		b.WriteString(err.Error())
	}
	return b.String()
}

func (l errorList) Is(target error) bool {
	for _, err := range l {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (l errorList) As(target any) bool {
	for _, err := range l {
		if errors.As(err, target) {
			return true
		}
	}
	return false
}

func (l errorList) Unwrap() []error {
	return []error(l)
}

// SignalTable is an immutable, versioned snapshot of a signal-name to
// signal-number mapping.
//
// A table owns private copies of everything it exposes: neither the map it
// was built from, nor any slice returned by its methods, can be used to
// change the table. Every operation on a table therefore observes the same
// complete state, which is what lets translation and waiter registration
// share one version instead of each caching a different answer.
//
// A nil *SignalTable behaves like an empty table with version zero.
type SignalTable struct {
	version  uint64
	byName   map[string]syscall.Signal
	bySignal map[syscall.Signal]struct{}
	names    []string // canonical, sorted
}

// NewSignalTable builds a new immutable [SignalTable] from signals and
// assigns it the next version. The keys may be written with or without a
// leading "SIG"; they are canonicalized, so two keys that differ only in
// case or in the "SIG" prefix are duplicates and are rejected.
//
// Non-positive signal numbers and names that are empty after
// canonicalization are rejected. Aliases that map different names to the
// same signal number (for example ABRT and IOT on Linux) are valid.
//
// On error no table is created, so callers that publish tables keep their
// previous complete state.
func NewSignalTable(signals map[string]syscall.Signal) (*SignalTable, error) {
	t := &SignalTable{
		byName:   make(map[string]syscall.Signal, len(signals)),
		bySignal: make(map[syscall.Signal]struct{}, len(signals)),
		names:    make([]string, 0, len(signals)),
	}
	for rawName, sig := range signals {
		name := canonicalSignalName(rawName)
		if name == "" {
			return nil, fmt.Errorf("%w: %q is empty after normalization", ErrInvalidSignalName, rawName)
		}
		if sig <= 0 {
			return nil, fmt.Errorf("%w: %q maps to non-positive signal %d", ErrInvalidSignalName, rawName, sig)
		}
		if _, ok := t.byName[name]; ok {
			return nil, fmt.Errorf("%w: %q normalizes to %q, which is already present", ErrDuplicateSignal, rawName, name)
		}
		t.byName[name] = sig
		t.bySignal[sig] = struct{}{}
		t.names = append(t.names, name)
	}
	sort.Strings(t.names)
	t.version = nextTableVersion()
	return t, nil
}

// Version returns the version assigned when the table was built. Versions
// are strictly increasing within a process, so a later version always
// describes a later complete publication.
func (t *SignalTable) Version() uint64 {
	if t == nil {
		return 0
	}
	return t.version
}

// Lookup resolves a signal name (with or without a leading "SIG", in any
// case) using this table only. Numeric strings are not resolved; use
// [SignalTable.Parse] for the full translation rules.
func (t *SignalTable) Lookup(rawName string) (syscall.Signal, bool) {
	if t == nil {
		return 0, false
	}
	sig, ok := t.byName[canonicalSignalName(rawName)]
	return sig, ok
}

// Parse translates raw into a signal number using this table only. It has
// the same rules and error semantics as the package-level [ParseSignal]:
// numeric input is accepted as-is except for "0", names are matched after
// canonicalization, and an unknown name produces an error whose text is
// "invalid signal: <raw>".
func (t *SignalTable) Parse(raw string) (syscall.Signal, error) {
	if s, err := strconv.Atoi(raw); err == nil {
		if s == 0 {
			return -1, &UnknownSignalError{Name: raw}
		}
		return syscall.Signal(s), nil
	}
	if sig, ok := t.Lookup(raw); ok {
		return sig, nil
	}
	return -1, &UnknownSignalError{Name: raw}
}

// Valid reports whether sig is one of the signal numbers in this table.
func (t *SignalTable) Valid(sig syscall.Signal) bool {
	if t == nil {
		return false
	}
	_, ok := t.bySignal[sig]
	return ok
}

// Names returns the canonical signal names in sorted order. The returned
// slice is a copy and may be modified freely.
func (t *SignalTable) Names() []string {
	if t == nil || len(t.names) == 0 {
		return nil
	}
	out := make([]string, len(t.names))
	copy(out, t.names)
	return out
}

// Signals returns one signal number per distinct value in this table, in
// the order of [SignalTable.Names]. Aliases that share a number (for
// example ABRT and IOT) are represented once. The returned slice is a copy.
func (t *SignalTable) Signals() []syscall.Signal {
	if t == nil || len(t.names) == 0 {
		return nil
	}
	out := make([]syscall.Signal, 0, len(t.bySignal))
	seen := make(map[syscall.Signal]struct{}, len(t.bySignal))
	for _, name := range t.names {
		sig := t.byName[name]
		if _, ok := seen[sig]; ok {
			continue
		}
		seen[sig] = struct{}{}
		out = append(out, sig)
	}
	return out
}

// ResolveAll resolves every requested name against this table in one
// operation. It returns a signal number for each name, in request order.
//
// Resolution is all-or-nothing: if any name is unknown or any two names
// canonicalize to the same signal name, no slice is returned and the error
// reports every offending entry. Because nothing has been registered at
// this point, callers can safely abandon the request and keep their last
// complete state.
func (t *SignalTable) ResolveAll(names []string) ([]syscall.Signal, error) {
	signals, _, err := t.resolveAll(names)
	return signals, err
}
