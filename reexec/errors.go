package reexec

import "errors"

// Errors reported by [Lifecycle], [Registration], and the package-level
// registration and execution helpers. They are sentinel errors; callers should
// test them with [errors.Is], as the returned errors add the offending name and
// other context.
var (
	// ErrClosed is reported when a registration or execution is attempted
	// after the [Lifecycle] has been closed. No state is changed when it is
	// returned.
	ErrClosed = errors.New("reexec: lifecycle closed")

	// ErrInvalidName is reported for an entrypoint name that is empty or that
	// contains a path component, so it cannot be selected uniquely from
	// argv[0].
	ErrInvalidName = errors.New("reexec: invalid entrypoint name")

	// ErrNilEntrypoint is reported when a nil entrypoint function is
	// registered or executed.
	ErrNilEntrypoint = errors.New("reexec: nil entrypoint")

	// ErrAlreadyRegistered is reported when an entrypoint name is registered
	// more than once. The previously registered entrypoint is kept, and the
	// rejected registration changes nothing.
	ErrAlreadyRegistered = errors.New("reexec: entrypoint already registered")

	// ErrNotRegistered is reported when no entrypoint is registered under the
	// requested name. Nothing is started or executed when it is returned.
	ErrNotRegistered = errors.New("reexec: entrypoint not registered")

	// ErrStaleGeneration is reported when a [Registration] staged against an
	// older registry generation is committed after a newer registration was
	// committed. The stale registration changes nothing, so a registration
	// prepared by a previous initialization cannot overwrite the state of the
	// current one.
	ErrStaleGeneration = errors.New("reexec: stale registration generation")

	// ErrRegistrationCommitted is reported when an entrypoint is added to a
	// [Registration] that has already been committed.
	ErrRegistrationCommitted = errors.New("reexec: registration already committed")
)
