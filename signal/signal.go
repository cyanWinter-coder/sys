// Package signal provides helper functions for dealing with signals across
// various operating systems.
//
// # Versioned signal tables and waiters
//
// The package-level functions ([ParseSignal], [ValidSignalForPlatform],
// [CatchAll], [StopCatch]) read and update process-wide state. To make that
// state consistent, all of them go through a [Registry] holding an
// immutable, versioned [SignalTable]: a name is translated and a waiter
// registered against the same complete table version, so the two can never
// disagree about what a name refers to.
//
// [NewSignalTable] captures a mapping from names to signal numbers, and
// [Registry.SetTable] publishes it atomically. [Registry.Register] resolves
// every requested name first and only then registers the waiter, so a
// request containing an unknown or repeated name registers nothing and
// leaves the previous state untouched. [Registry.Unregister] and
// [Registry.Close] settle each waiter exactly once: repeated stops return
// the original result instead of stopping, or closing, the channel again.
//
// The per-platform [SignalMap] values remain available for compatibility,
// but they are only the source from which the process-wide table is
// snapshotted on first use. To change the mapping at run time, call
// [SetSignalMap] instead of assigning into [SignalMap]: that republishes
// both translation and waiter registration from one version. Direct writes
// to [SignalMap] after first use are not observed by the package-level
// functions.
package signal

import (
	"os"
	"sort"
	"sync"
	"syscall"
)

// The process-wide registry backing the package-level functions. Its table
// is created once from a snapshot of the platform [SignalMap], so every
// translation and every waiter observes one version of the mapping.
var (
	defaultOnce     sync.Once
	defaultRegistry *Registry
)

func initDefaultRegistry() *Registry {
	defaultOnce.Do(func() {
		// SignalMap is a plain map maintained for compatibility. Build a
		// table from a deterministic copy, skipping entries that cannot be
		// represented (non-positive numbers, empty names) and duplicate
		// canonical names, rather than failing startup for a package that
		// previously accepted them lazily.
		keys := make([]string, 0, len(SignalMap))
		for name := range SignalMap {
			keys = append(keys, name)
		}
		sort.Strings(keys)

		copied := make(map[string]syscall.Signal, len(keys))
		seen := make(map[string]struct{}, len(keys))
		for _, name := range keys {
			sig := SignalMap[name]
			canonical := canonicalSignalName(name)
			if canonical == "" || sig <= 0 {
				continue
			}
			if _, ok := seen[canonical]; ok {
				continue
			}
			seen[canonical] = struct{}{}
			copied[canonical] = sig
		}
		table, err := NewSignalTable(copied)
		if err != nil {
			// NewSignalTable only rejects entries this loop has already
			// filtered; treat an unexpected failure as an empty table
			// rather than leaving a half-built registry behind.
			table, _ = NewSignalTable(nil)
		}
		defaultRegistry = NewRegistry(table)
	})
	return defaultRegistry
}

// DefaultRegistry returns the process-wide [Registry] used by the
// package-level functions. It is created on first use from a snapshot of
// [SignalMap] and is never closed by this package.
func DefaultRegistry() *Registry {
	return initDefaultRegistry()
}

// DefaultTable returns the [SignalTable] currently backing the
// package-level functions.
func DefaultTable() *SignalTable {
	return initDefaultRegistry().Table()
}

// SetSignalMap replaces the process-wide signal table with the contents of
// signals and returns the new table.
//
// Unlike assigning to [SignalMap], the replacement is atomic: concurrent
// callers observe either the whole old table or the whole new one, never a
// mix. Entries that cannot be represented (an empty name, a non-positive
// number, or two names canonicalizing to the same name) are rejected before
// anything is published and the error is returned; the previous table then
// stays in effect and is returned alongside the error.
//
// SetSignalMap also updates [SignalMap] to a copy of the accepted entries,
// so code that still reads the map directly sees the same data.
func SetSignalMap(signals map[string]syscall.Signal) (*SignalTable, error) {
	table, err := NewSignalTable(signals)
	if err != nil {
		return DefaultTable(), err
	}
	reg := initDefaultRegistry()
	if err := reg.SetTable(table); err != nil {
		return reg.Table(), err
	}
	replaceSignalMap(table)
	return table, nil
}

// replaceSignalMap rewrites SignalMap from table so the compatibility map
// matches the table that was just published.
func replaceSignalMap(table *SignalTable) {
	next := make(map[string]syscall.Signal, len(table.names))
	for _, name := range table.names {
		next[name] = table.byName[name]
	}
	SignalMap = next
}

// CatchAll catches all signals and relays them to the specified channel.
// SIGURG is ignored, as it is used by the Go runtime for internal purposes
// (see https://github.com/golang/go/issues/24543).
//
// Registration is transactional: the channel is subscribed with one call
// after the complete signal set has been resolved against the current
// table. Calling CatchAll again with the same channel is a no-op and keeps
// the same subscription; see [Registry.Register].
func CatchAll(sigc chan os.Signal) {
	reg := initDefaultRegistry()
	table := reg.Table()
	if table == nil || len(table.names) == 0 {
		// No usable table (for example on an unsupported platform): fall
		// back to subscribing to everything, which is what
		// signal.Notify with no signals does.
		_, _ = reg.RegisterAll(sigc)
		return
	}

	names := make([]string, 0, len(table.names))
	for _, name := range table.names {
		if name == "URG" {
			continue
		}
		names = append(names, name)
	}
	// Register commits only after every name resolved. It cannot fail for
	// a well-formed table; a repeated or already-settled channel is left
	// as it is, which is the idempotent behavior callers expect.
	_, _ = reg.Register(sigc, names...)
}

// StopCatch stops catching the signals and closes the specified channel.
//
// The stop is settled exactly once. Calling StopCatch again for the same
// channel returns without stopping or closing it a second time, so a
// duplicated stop cannot panic by closing an already closed channel.
func StopCatch(sigc chan os.Signal) {
	initDefaultRegistry().Unregister(sigc)
}

// ParseSignal translates a string to a valid syscall signal.
// It returns an error if the signal map doesn't include the given signal.
//
// A translation is performed against a single table version, so it always
// agrees with the waiters registered by [CatchAll].
func ParseSignal(rawSignal string) (syscall.Signal, error) {
	return DefaultTable().Parse(rawSignal)
}

// ValidSignalForPlatform returns true if a signal is valid on the platform.
func ValidSignalForPlatform(sig syscall.Signal) bool {
	return DefaultTable().Valid(sig)
}
