//go:build unix

package reexec_test

import (
	"os"
	"os/signal"
	"syscall"
)

// selfTerminateSignal is the signal a test child sends to itself to exercise
// the signal-death path.
var selfTerminateSignal = syscall.SIGTERM

// killSignal is the unconditional kill signal the package escalates to.
var killSignal = syscall.SIGKILL

// signalSelf terminates the current process with selfTerminateSignal.
func signalSelf() error {
	return syscall.Kill(os.Getpid(), selfTerminateSignal)
}

// ignoreTerminationSignal makes the current process ignore SIGTERM so a test
// can observe the escalation to kill.
func ignoreTerminationSignal() {
	signal.Ignore(syscall.SIGTERM)
}
