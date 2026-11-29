//go:build !unix

package reexec_test

import "os"

// signalSelf terminates the current process. Platforms without POSIX signals
// use os.Exit, which produces the same non-zero-exit outcome for the parent.
func signalSelf() error {
	os.Exit(1)
	return nil
}

// ignoreTerminationSignal is a no-op on platforms that have no SIGTERM to
// ignore.
func ignoreTerminationSignal() {}
