package reexec_test

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/sys/reexec"
)

// requireUnix skips a test that relies on POSIX signals and wait statuses.
func requireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skipf("%s: POSIX wait statuses are not available", runtime.GOOS)
	}
}

// newChildLifecycle returns a Lifecycle with the subprocess entrypoints
// installed. Start resolves args[0] in the Lifecycle it is called on, so a
// local Lifecycle needs the same registrations as the process-wide default.
func newChildLifecycle(t *testing.T) *reexec.Lifecycle {
	t.Helper()
	l := reexec.NewLifecycle()
	if err := l.RegisterAll(childEntrypoints()...); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	return l
}

func TestStartRejectsUnknownName(t *testing.T) {
	l := newChildLifecycle(t)
	_, err := l.Start(context.Background(), reexec.Options{}, "lifecycle-definitely-not-registered")
	if !errors.Is(err, reexec.ErrNotRegistered) {
		t.Fatalf("got %v, want ErrNotRegistered", err)
	}
	_, err = l.Start(context.Background(), reexec.Options{})
	if !errors.Is(err, reexec.ErrNotRegistered) {
		t.Fatalf("empty args: got %v, want ErrNotRegistered", err)
	}
	if l.LastResult() != nil {
		t.Error("a rejected Start replaced the last result")
	}
}

func TestRunExitStatus(t *testing.T) {
	l := newChildLifecycle(t)
	res := runChild(t, l, reexec.Options{}, testReExecExitCode)

	if res.Err != nil {
		t.Fatalf("unexpected error: %v (result: %v)", res.Err, res)
	}
	if !res.Started {
		t.Fatal("child was not reported as started")
	}
	if res.Signal != nil {
		t.Fatalf("child unexpectedly reported as signaled: %v", res.Signal)
	}
	if res.ExitCode != testReExecExitCodeValue || res.ExitStatus() != testReExecExitCodeValue {
		t.Errorf("got exit code %d / status %d, want %d", res.ExitCode, res.ExitStatus(), testReExecExitCodeValue)
	}
	if res.State != reexec.StateFailed {
		t.Errorf("state = %v, want failed for a non-zero exit", res.State)
	}
	if res.Success() {
		t.Error("Success() = true for a non-zero exit")
	}
	if !strings.Contains(res.Name, testReExecExitCode) {
		t.Errorf("result name = %q, want %q", res.Name, testReExecExitCode)
	}
}

func TestRunSuccess(t *testing.T) {
	l := newChildLifecycle(t)
	res := runChild(t, l, reexec.Options{}, testReExec2)

	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if res.State != reexec.StateSucceeded || !res.Success() {
		t.Errorf("state = %v, want succeeded", res.State)
	}
	if res.ExitStatus() != 0 {
		t.Errorf("exit status = %d, want 0", res.ExitStatus())
	}
	if last := l.LastResult(); last == nil || !last.Success() {
		t.Errorf("LastResult() = %v, want the successful result", last)
	}
}

func TestRunSignalStatus(t *testing.T) {
	requireUnix(t)
	l := newChildLifecycle(t)
	res := runChild(t, l, reexec.Options{TerminationTimeout: 5 * time.Second}, testReExecSignal)

	if !res.Started {
		t.Fatalf("child was not reported as started: %v", res)
	}
	if res.Signal != selfTerminateSignal {
		t.Fatalf("got signal %v, want %v", res.Signal, selfTerminateSignal)
	}
	if res.ExitCode != -1 || res.ExitStatus() != -1 {
		t.Errorf("got exit code %d, want -1 for a signaled child", res.ExitCode)
	}
	if res.Err != nil {
		t.Errorf("unexpected error for a self-signaled child: %v", res.Err)
	}
	if res.State != reexec.StateFailed {
		t.Errorf("state = %v, want failed", res.State)
	}
}

func TestRunCancelTerminatesChild(t *testing.T) {
	l := newChildLifecycle(t)
	ctx, cancel := context.WithCancel(context.Background())
	p, err := l.Start(ctx, reexec.Options{TerminationTimeout: 5 * time.Second}, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	cancel()

	res := p.Wait()
	if !res.Started {
		t.Fatalf("child was not reported as started: %v", res)
	}
	if !res.Canceled {
		t.Errorf("Canceled = false, want true (result: %v)", res)
	}
	if res.State != reexec.StateCanceled {
		t.Errorf("state = %v, want canceled", res.State)
	}
	if !errors.Is(res.Err, context.Canceled) {
		t.Errorf("Err = %v, want context.Canceled", res.Err)
	}
}

func TestRunCancelIsTerminalOnce(t *testing.T) {
	l := newChildLifecycle(t)
	ctx, cancel := context.WithCancel(context.Background())
	p, err := l.Start(ctx, reexec.Options{TerminationTimeout: 5 * time.Second}, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	cancel()
	first := p.Wait()

	// Canceling again (and calling Wait again) must not change the result.
	cancel()
	second := p.Wait()
	if first != second {
		t.Errorf("repeated Wait changed the result:\n%+v\n%+v", first, second)
	}
}

func TestRunForceKillsIgnoredTermination(t *testing.T) {
	requireUnix(t)
	l := newChildLifecycle(t)

	// The child ignores SIGTERM, so cancellation must escalate to SIGKILL after
	// the grace period rather than waiting forever.
	ctx, cancel := context.WithCancel(context.Background())
	p, err := l.Start(ctx, reexec.Options{TerminationTimeout: 200 * time.Millisecond}, testReExecIgnoreTerm)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	time.Sleep(300 * time.Millisecond)
	cancel()

	done := make(chan reexec.Result, 1)
	go func() { done <- p.Wait() }()
	select {
	case res := <-done:
		if res.Signal != killSignal {
			t.Errorf("got signal %v, want %v", res.Signal, killSignal)
		}
		if !errors.Is(res.Err, reexec.ErrTerminated) {
			t.Errorf("Err = %v, want ErrTerminated after the grace period expired", res.Err)
		}
		if !errors.Is(res.Err, context.Canceled) {
			t.Errorf("Err = %v, want it to also report the cancellation", res.Err)
		}
		if res.State != reexec.StateCanceled {
			t.Errorf("state = %v, want canceled", res.State)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bounded termination did not complete")
	}
}

func TestPublishesOneResult(t *testing.T) {
	l := newChildLifecycle(t)
	p, err := l.Start(context.Background(), reexec.Options{}, testReExecExitCode)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	first := p.Wait()
	select {
	case <-p.Done():
	default:
		t.Fatal("Done was not closed after Wait returned")
	}

	const readers = 8
	results := make(chan reexec.Result, readers)
	for range readers {
		go func() { results <- p.Wait() }()
	}
	for range readers {
		got := <-results
		if got != first {
			t.Errorf("concurrent Wait returned %+v, want %+v", got, first)
		}
	}
}

func TestStartRequestIDIsIdempotent(t *testing.T) {
	l := newChildLifecycle(t)
	opts := reexec.Options{RequestID: testName(t, "request")}

	first, err := l.Start(context.Background(), opts, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	second, err := l.Start(context.Background(), opts, testReExecWait)
	if err != nil {
		t.Fatalf("repeated Start: %v", err)
	}
	if first != second {
		t.Fatalf("repeated Start returned a different Process: %p then %p", first, second)
	}
	if first.Pid() != second.Pid() {
		t.Errorf("repeated Start started a second child: pids %d and %d", first.Pid(), second.Pid())
	}

	if err := first.Stop(); err != nil {
		t.Errorf("Stop: %v", err)
	}
	// A repeated Start after the child exited returns the same Process and the
	// same terminal result.
	third, err := l.Start(context.Background(), opts, testReExecWait)
	if err != nil {
		t.Fatalf("Start after exit: %v", err)
	}
	if third != first {
		t.Error("Start after exit returned a different Process")
	}
	if got, want := third.Wait(), first.Wait(); got != want {
		t.Errorf("result changed after a repeated Start: %+v vs %+v", got, want)
	}
}

func TestStopIsIdempotentAndConcurrent(t *testing.T) {
	l := newChildLifecycle(t)
	p, err := l.Start(context.Background(), reexec.Options{TerminationTimeout: 5 * time.Second}, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	errs := make(chan error, 4)
	for range 4 {
		go func() { errs <- p.Stop() }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Errorf("Stop: %v", err)
		}
	}

	res := p.Wait()
	if !res.Started {
		t.Fatalf("child was not reported as started: %v", res)
	}
	if !res.Stopped {
		t.Errorf("Stopped = false, want true (result: %v)", res)
	}
	if res.State != reexec.StateStopped {
		t.Errorf("state = %v, want stopped", res.State)
	}

	// Stop after the child is gone must be a no-op.
	if err := p.Stop(); err != nil {
		t.Errorf("second Stop: %v", err)
	}
}

func TestStopAfterNaturalExitKeepsResult(t *testing.T) {
	l := newChildLifecycle(t)
	p, err := l.Start(context.Background(), reexec.Options{}, testReExecExitCode)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	natural := p.Wait()
	// Stop after the child already exited must not relabel the outcome as
	// stopped.
	if err := p.Stop(); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if got := p.Wait(); got != natural {
		t.Errorf("Stop overwrote the natural result: %+v vs %+v", got, natural)
	}
	if natural.Stopped {
		t.Error("naturally exited child reported as stopped")
	}
}

func TestStopSuccessKeepsSucceeded(t *testing.T) {
	l := newChildLifecycle(t)
	p, err := l.Start(context.Background(), reexec.Options{}, testReExec2)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait for the child to finish, then close the Lifecycle. A child that
	// completed successfully on its own must not be relabeled as stopped by
	// shutdown, and its success stays the last usable result.
	if res := p.Wait(); !res.Success() {
		t.Fatalf("child did not succeed: %+v", res)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if last := l.LastResult(); last == nil || !last.Success() {
		t.Errorf("LastResult() = %v, want the successful result", last)
	}
}

func TestCloseWaitsForInFlightStart(t *testing.T) {
	requireUnix(t)
	l := newChildLifecycle(t)
	// The child ignores SIGTERM, so Close must wait for the grace period and
	// the escalation to kill before it can return; that proves Close does not
	// return while the child is still running.
	const grace = 300 * time.Millisecond
	p, err := l.Start(context.Background(), reexec.Options{TerminationTimeout: grace}, testReExecIgnoreTerm)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	if err := l.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed < grace/2 {
		t.Errorf("Close returned after %v, before the child could be terminated (grace %v)", elapsed, grace)
	}

	// Close must have reaped the child before returning: Wait must not block.
	select {
	case <-p.Done():
	default:
		t.Fatal("Close returned before the child's result was published")
	}
	res := p.Wait()
	if !res.Stopped || res.State != reexec.StateStopped {
		t.Errorf("child terminated by Close is not reported as stopped: %+v", res)
	}
}

func TestCloseTerminatesRunningChild(t *testing.T) {
	l := newChildLifecycle(t)
	p, err := l.Start(context.Background(), reexec.Options{TerminationTimeout: 5 * time.Second}, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	start := time.Now()
	if err := l.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Close took %v, expected bounded termination", elapsed)
	}
	res := p.Wait()
	if !res.Stopped {
		t.Errorf("Stopped = false for a child terminated by Close: %+v", res)
	}
}

func TestStartConfigureCannotRemoveCancel(t *testing.T) {
	l := newChildLifecycle(t)
	ctx, cancel := context.WithCancel(context.Background())
	p, err := l.Start(ctx, reexec.Options{
		TerminationTimeout: 5 * time.Second,
		Configure: func(cmd *exec.Cmd) {
			cmd.Cancel = nil
			cmd.WaitDelay = 0
		},
	}, testReExecWait)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case res := <-waitResult(p):
		if !res.Canceled {
			t.Errorf("Canceled = false; Configure removed the termination contract: %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation did not terminate the child")
	}
}

// waitResult returns a channel that receives p's terminal result, so a test can
// select on it with a timeout.
func waitResult(p *reexec.Process) <-chan reexec.Result {
	ch := make(chan reexec.Result, 1)
	go func() { ch <- p.Wait() }()
	return ch
}

// runChild starts a child and returns its terminal result.
func runChild(t *testing.T, l *reexec.Lifecycle, opts reexec.Options, args ...string) reexec.Result {
	t.Helper()
	p, err := l.Start(context.Background(), opts, args...)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return p.Wait()
}

func TestStartWithoutRequestIDStartsIndependentChild(t *testing.T) {
	l := newChildLifecycle(t)
	first, err := l.Start(context.Background(), reexec.Options{}, testReExec2)
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	second, err := l.Start(context.Background(), reexec.Options{}, testReExec2)
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if first == second {
		t.Fatal("two Starts without a RequestID returned the same Process")
	}
	if first.Pid() == second.Pid() {
		t.Errorf("two Starts without a RequestID used the same PID %d", first.Pid())
	}
	firstRes, secondRes := first.Wait(), second.Wait()
	if !firstRes.Success() || !secondRes.Success() {
		t.Error("independent children did not both succeed")
	}
}
