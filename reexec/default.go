package reexec

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// The package-level API is backed by one process-wide [Lifecycle]. Legacy
// callers use Register/RegisterContext/Init directly; callers that need
// explicit terminal states use [Default] and its methods.
var (
	defaultOnce sync.Once
	defaultLife *Lifecycle
)

// Default returns the process-wide Lifecycle that backs [Register],
// [RegisterContext], [Init], and [Dispatch].
//
// Entries registered through the package-level functions are installed in it,
// so the package-level and instance APIs observe the same committed entrypoints
// and the same executions.
func Default() *Lifecycle {
	defaultOnce.Do(func() {
		defaultLife = NewLifecycle()
	})
	return defaultLife
}

// Register associates name with an entrypoint function to be executed when the
// current binary is invoked with argv[0] equal to name.
//
// Register is not safe for concurrent use; entrypoints must be registered
// during program initialization, before calling [Dispatch] or [Init]. It panics
// if name contains a path component or is already registered. The registration
// is committed atomically, so a panic leaves the previously registered
// entrypoint in place.
func Register(name string, entrypoint func()) {
	RegisterContext(name, func(context.Context) error {
		entrypoint()
		return nil
	})
}

// RegisterContext is like [Register] but the entrypoint receives a context and
// reports success or failure by returning an error.
//
// RegisterContext is not safe for concurrent use; entrypoints must be
// registered during program initialization, before calling [Dispatch] or [Init].
// It panics if name contains a path component, if entrypoint is nil, or if the
// name is already registered.
func RegisterContext(name string, entrypoint func(context.Context) error) {
	if err := Default().Register(name, entrypoint); err != nil {
		mustRegisterPanic(name, err)
	}
}

// mustRegisterPanic raises the panic the package-level API has always raised
// for an invalid or duplicate registration, preserving the exact messages.
func mustRegisterPanic(name string, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, ErrInvalidName):
		panic(fmt.Sprintf("reexec func does not expect a path component: %q", name))
	case errors.Is(err, ErrAlreadyRegistered):
		panic(fmt.Sprintf("reexec func already registered under name %q", name))
	default:
		panic(err)
	}
}

// RegisterEntrypoint installs entrypoint under name in the process-wide
// [Default] Lifecycle, reporting errors instead of panicking.
//
// See [Lifecycle.Register] and [Registration] for the full registration rules.
// On error no state is changed.
func RegisterEntrypoint(name string, entrypoint func(context.Context) error) error {
	return Default().Register(name, entrypoint)
}

// RegisterAll atomically installs a batch of entrypoints in the process-wide
// [Default] Lifecycle.
//
// Every entry, including duplicates within the batch, is validated before any
// of them is installed, so on error the registry is left exactly as it was.
func RegisterAll(entries ...Entry) error {
	return Default().RegisterAll(entries...)
}

// Resolve resolves name to its installed entrypoint in the process-wide
// [Default] Lifecycle. See [Lifecycle.Resolve].
func Resolve(name string) (Entrypoint, error) {
	return Default().Resolve(name)
}

// Generation returns the registry generation of the process-wide [Default]
// Lifecycle. See [Lifecycle.Generation].
func Generation() uint64 {
	return Default().Generation()
}
