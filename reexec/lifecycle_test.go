package reexec_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/sys/reexec"
)

// testName returns a name unique to the calling (sub)test and run, so tests
// that register entrypoints cannot collide with each other, with the
// package-level registry, or with a previous `go test -count=N` iteration.
func testName(t *testing.T, suffix string) string {
	t.Helper()
	return "lifecycle-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + strconv.FormatInt(registryRun.Add(1), 10) + "-" + suffix
}

var registryRun atomic.Int64

func TestStateTerminal(t *testing.T) {
	terminal := map[reexec.State]bool{
		reexec.StateIdle:      false,
		reexec.StateRunning:   false,
		reexec.StateSucceeded: true,
		reexec.StateFailed:    true,
		reexec.StateCanceled:  true,
		reexec.StateStopped:   true,
		reexec.StateClosed:    true,
	}
	for state, want := range terminal {
		if got := state.Terminal(); got != want {
			t.Errorf("%v.Terminal() = %v, want %v", state, got, want)
		}
	}
}

func TestRegistrationCommit(t *testing.T) {
	l := reexec.NewLifecycle()
	ran := false
	name := testName(t, "commit")

	reg := l.NewRegistration()
	if reg.Generation() != 0 {
		t.Errorf("new registration generation = %d, want 0", reg.Generation())
	}
	if err := reg.Add(name, func(context.Context) error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if reg.Len() != 1 {
		t.Errorf("Len() = %d, want 1", reg.Len())
	}
	if l.Generation() != 0 {
		t.Errorf("staging changed the generation to %d", l.Generation())
	}

	if err := reg.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if l.Generation() != 1 {
		t.Errorf("committed generation = %d, want 1", l.Generation())
	}
	if _, err := l.Resolve(name); err != nil {
		t.Errorf("Resolve after commit: %v", err)
	}

	// A repeated Commit must be a no-op that reports the same outcome.
	if err := reg.Commit(); err != nil {
		t.Errorf("second Commit: %v", err)
	}
	if l.Generation() != 1 {
		t.Errorf("second Commit advanced the generation to %d", l.Generation())
	}
	// Adding after a commit must be rejected.
	err := reg.Add(testName(t, "late"), func(context.Context) error { return nil })
	if !errors.Is(err, reexec.ErrRegistrationCommitted) {
		t.Errorf("Add after commit: got %v, want ErrRegistrationCommitted", err)
	}
	_ = ran
}

func TestRegistrationRejectsDuplicateWithoutReplacing(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "dup")

	var calls atomic.Int64
	original := func(context.Context) error {
		calls.Add(1)
		return nil
	}
	if err := l.Register(name, original); err != nil {
		t.Fatalf("Register: %v", err)
	}

	err := l.Register(name, func(context.Context) error { return errors.New("replacement") })
	if !errors.Is(err, reexec.ErrAlreadyRegistered) {
		t.Fatalf("duplicate Register: got %v, want ErrAlreadyRegistered", err)
	}

	// The original entrypoint must still be the installed one.
	if _, err := l.Exec(context.Background(), name); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("original entrypoint ran %d times, want 1", calls.Load())
	}
}

func TestRegistrationValidate(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "validate")

	tests := []struct {
		doc  string
		name string
		fn   func(context.Context) error
		want error
	}{
		{doc: "empty name", name: "", fn: func(context.Context) error { return nil }, want: reexec.ErrInvalidName},
		{doc: "path name", name: filepath.Join("a", "b"), fn: func(context.Context) error { return nil }, want: reexec.ErrInvalidName},
		{doc: "nil entrypoint", name: name, fn: nil, want: reexec.ErrNilEntrypoint},
	}
	for _, tc := range tests {
		t.Run(tc.doc, func(t *testing.T) {
			reg := l.NewRegistration()
			if err := reg.Add(tc.name, tc.fn); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if reg.Len() != 0 {
				t.Errorf("rejected entry was staged: Len() = %d", reg.Len())
			}
			if err := reg.Commit(); err != nil {
				t.Errorf("Commit of empty batch: %v", err)
			}
			if l.Generation() != 0 {
				t.Errorf("empty commit advanced the generation to %d", l.Generation())
			}
		})
	}
}

func TestRegistrationDuplicateWithinBatch(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "batch-dup")
	noop := func(context.Context) error { return nil }

	reg := l.NewRegistration()
	if err := reg.Add(name, noop); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := reg.Add(name, noop); !errors.Is(err, reexec.ErrAlreadyRegistered) {
		t.Fatalf("duplicate within batch: got %v, want ErrAlreadyRegistered", err)
	}
	if reg.Len() != 1 {
		t.Errorf("Len() = %d, want 1; the second Add must not change the batch", reg.Len())
	}
	if err := reg.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestRegistrationStaleGeneration(t *testing.T) {
	l := reexec.NewLifecycle()
	first := l.NewRegistration()
	second := l.NewRegistration()

	if err := first.Add(testName(t, "first"), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("first.Add: %v", err)
	}
	if err := first.Commit(); err != nil {
		t.Fatalf("first.Commit: %v", err)
	}

	// second was staged before first committed, so it is stale.
	err := second.Commit()
	if !errors.Is(err, reexec.ErrStaleGeneration) {
		t.Fatalf("stale Commit: got %v, want ErrStaleGeneration", err)
	}
	// The stale batch must not install anything.
	if l.Generation() != 1 {
		t.Errorf("stale commit advanced the generation to %d, want 1", l.Generation())
	}
}

func TestRegistrationStaleAdd(t *testing.T) {
	l := reexec.NewLifecycle()
	stale := l.NewRegistration()
	if err := l.Register(testName(t, "newer"), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("Register: %v", err)
	}
	err := stale.Add(testName(t, "late"), func(context.Context) error { return nil })
	if !errors.Is(err, reexec.ErrStaleGeneration) {
		t.Fatalf("stale Add: got %v, want ErrStaleGeneration", err)
	}
}

func TestExecPublishesTerminalResult(t *testing.T) {
	l := reexec.NewLifecycle()
	okName := testName(t, "ok")
	failName := testName(t, "fail")
	wantErr := errors.New("entrypoint failure")

	if err := l.Register(okName, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := l.Register(failName, func(context.Context) error { return wantErr }); err != nil {
		t.Fatal(err)
	}

	res, err := l.Exec(context.Background(), okName)
	if err != nil {
		t.Fatalf("Exec(%q): %v", okName, err)
	}
	if res.State != reexec.StateSucceeded || !res.Success() {
		t.Errorf("got state %v, want succeeded", res.State)
	}
	if res.Generation != 1 {
		t.Errorf("generation = %d, want 1", res.Generation)
	}

	res, err = l.Exec(context.Background(), failName)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Exec(%q): got %v, want %v", failName, err, wantErr)
	}
	if res.State != reexec.StateFailed {
		t.Errorf("got state %v, want failed", res.State)
	}
	if res.Success() {
		t.Error("Success() = true for a failed execution")
	}
}

func TestExecRejectsUnknownName(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "missing")

	res, err := l.Exec(context.Background(), name)
	if !errors.Is(err, reexec.ErrNotRegistered) {
		t.Fatalf("got %v, want ErrNotRegistered", err)
	}
	if res.State.Terminal() != true || res.State != reexec.StateFailed {
		t.Errorf("rejected result state = %v, want failed", res.State)
	}
	if l.LastResult() != nil {
		t.Error("a rejected request replaced the last result")
	}
}

func TestExecRepeatedRequestSameResult(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "repeat")

	var calls atomic.Int64
	if err := l.Register(name, func(context.Context) error {
		calls.Add(1)
		return errors.New("boom")
	}); err != nil {
		t.Fatal(err)
	}

	first, err1 := l.Exec(context.Background(), name)
	second, err2 := l.Exec(context.Background(), name)

	if calls.Load() != 1 {
		t.Errorf("entrypoint ran %d times, want 1", calls.Load())
	}
	if first.State != second.State || first.Generation != second.Generation || !errors.Is(first.Err, second.Err) {
		t.Errorf("repeated Exec returned a different result: %+v then %+v", first, second)
	}
	if !errors.Is(err1, err2) {
		t.Errorf("repeated Exec returned different errors: %v then %v", err1, err2)
	}
	// A repeated failure must not be retried, so the result stays failed.
	if second.State != reexec.StateFailed {
		t.Errorf("repeated result state = %v, want failed", second.State)
	}
}

func TestExecCancellationIsTerminal(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "canceled")
	started := make(chan struct{})
	release := make(chan struct{})

	if err := l.Register(name, func(ctx context.Context) error {
		close(started)
		<-release
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan ResultErr, 1)
	go func() {
		res, err := l.Exec(ctx, name)
		done <- ResultErr{res, err}
	}()

	<-started
	cancel()
	close(release)

	got := <-done
	if got.res.State != reexec.StateCanceled {
		t.Errorf("state = %v, want canceled", got.res.State)
	}
	if !errors.Is(got.err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", got.err)
	}
	// A second request must observe the same terminal state, not re-run.
	res, err := l.Exec(context.Background(), name)
	if res.State != reexec.StateCanceled || !errors.Is(err, context.Canceled) {
		t.Errorf("repeated Exec after cancel = (%v, %v), want canceled/context.Canceled", res.State, err)
	}
}

type ResultErr struct {
	res reexec.Result
	err error
}

func TestExecPanicPublishesFailedResult(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "panic")
	sentinel := errors.New("panic cause")

	if err := l.Register(name, func(context.Context) error {
		panic(sentinel)
	}); err != nil {
		t.Fatal(err)
	}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Exec did not re-raise the panic")
			}
		}()
		_, _ = l.Exec(context.Background(), name)
	}()

	// The terminal result must have been published before the panic escaped.
	res, err := l.Exec(context.Background(), name)
	if res.State != reexec.StateFailed {
		t.Errorf("state = %v, want failed", res.State)
	}
	var panicErr *reexec.PanicError
	if !errors.As(err, &panicErr) {
		t.Fatalf("err = %v, want *reexec.PanicError", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("PanicError did not preserve the cause: %v", err)
	}
	if panicErr.Name != name {
		t.Errorf("PanicError.Name = %q, want %q", panicErr.Name, name)
	}
}

func TestLastResultKeepsMostRecentSuccess(t *testing.T) {
	l := reexec.NewLifecycle()
	okName := testName(t, "ok")
	failName := testName(t, "fail")

	if err := l.Register(okName, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := l.Register(failName, func(context.Context) error { return errors.New("boom") }); err != nil {
		t.Fatal(err)
	}

	if res, err := l.Exec(context.Background(), okName); err != nil {
		t.Fatalf("Exec(%q): %v", okName, err)
	} else if !res.Success() {
		t.Fatalf("Exec(%q) did not succeed: %v", okName, res.State)
	}
	last := l.LastResult()
	if last == nil || !last.Success() {
		t.Fatalf("LastResult() = %v, want a successful result", last)
	}

	// A failed exec, a rejected exec, and a duplicate registration must not
	// replace the last usable result.
	_, _ = l.Exec(context.Background(), failName)
	_, _ = l.Exec(context.Background(), testName(t, "missing"))
	_ = l.Register(okName, func(context.Context) error { return nil })

	got := l.LastResult()
	if got == nil || !got.Success() || got.Name != okName {
		t.Errorf("LastResult() = %v, want the successful %q result", got, okName)
	}
}

func TestDispatchNoMatch(t *testing.T) {
	l := reexec.NewLifecycle()
	argv0 := os.Args[0]
	t.Cleanup(func() { os.Args[0] = argv0 })

	os.Args[0] = testName(t, "not-registered")
	ok, err := l.Dispatch(context.Background())
	if ok || err != nil {
		t.Errorf("Dispatch on an unregistered name = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestDispatchMatch(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "dispatch")
	argv0 := os.Args[0]
	t.Cleanup(func() { os.Args[0] = argv0 })

	var ran atomic.Bool
	if err := l.Register(name, func(context.Context) error {
		ran.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	os.Args[0] = name
	ok, err := l.Dispatch(context.Background())
	if !ok || err != nil {
		t.Fatalf("Dispatch = (%v, %v), want (true, nil)", ok, err)
	}
	if !ran.Load() {
		t.Error("matched entrypoint did not run")
	}
}

func TestCloseRejectsNewRequests(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "closed")
	if err := l.Register(name, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !l.Closed() {
		t.Error("Closed() = false after Close")
	}

	if _, err := l.Exec(context.Background(), name); !errors.Is(err, reexec.ErrClosed) {
		t.Errorf("Exec after Close: got %v, want ErrClosed", err)
	}
	if err := l.Register(testName(t, "late"), func(context.Context) error { return nil }); !errors.Is(err, reexec.ErrClosed) {
		t.Errorf("Register after Close: got %v, want ErrClosed", err)
	}
	if _, err := l.Start(context.Background(), reexec.Options{}, name); !errors.Is(err, reexec.ErrClosed) {
		t.Errorf("Start after Close: got %v, want ErrClosed", err)
	}
	// Read-only queries remain available.
	if _, err := l.Resolve(name); err != nil {
		t.Errorf("Resolve after Close: %v", err)
	}
}

func TestCloseIsIdempotentAndConcurrent(t *testing.T) {
	l := reexec.NewLifecycle()

	const callers = 8
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- l.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	}

	// Closing again, including with a canceled timeout, must not hang.
	if err := l.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.CloseContext(ctx); err != nil {
		t.Errorf("CloseContext on a closed Lifecycle: %v", err)
	}
}

func TestCloseWaitsForInFlightExec(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "inflight")
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})

	if err := l.Register(name, func(context.Context) error {
		close(started)
		<-release
		close(finished)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	go func() {
		_, _ = l.Exec(context.Background(), name)
	}()
	<-started

	closed := make(chan error, 1)
	go func() { closed <- l.Close() }()

	// Close must not return while the execution is still running.
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v before the in-flight exec finished", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the in-flight exec finished")
	}

	select {
	case <-finished:
	default:
		t.Error("in-flight exec did not finish")
	}
}

func TestCloseContextTimesOut(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "blocked")
	started := make(chan struct{})
	release := make(chan struct{})

	if err := l.Register(name, func(context.Context) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	go func() { _, _ = l.Exec(context.Background(), name) }()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := l.CloseContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("CloseContext = %v, want context.DeadlineExceeded", err)
	}

	// Once the blocked entrypoint returns, a subsequent Close completes.
	close(release)
	if err := l.Close(); err != nil {
		t.Errorf("Close after unblocking: %v", err)
	}
}

func TestCloseDoesNotOverwritePublishedResult(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "stale-callback")

	if err := l.Register(name, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	res, err := l.Exec(context.Background(), name)
	if err != nil || !res.Success() {
		t.Fatalf("Exec: (%v, %v)", res.State, err)
	}

	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// A request after Close must not change what the completed execution
	// published.
	if _, err := l.Exec(context.Background(), name); !errors.Is(err, reexec.ErrClosed) {
		t.Errorf("Exec after Close: got %v, want ErrClosed", err)
	}
	last := l.LastResult()
	if last == nil || !last.Success() {
		t.Errorf("LastResult() = %v, want the earlier success", last)
	}
}

func TestEntrypointGeneration(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "gen")
	if err := l.Register(name, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	ep, err := l.Resolve(name)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !ep.Valid() {
		t.Error("resolved entrypoint is not valid")
	}
	if ep.Generation() != 1 {
		t.Errorf("generation = %d, want 1", ep.Generation())
	}
	if err := ep.Run(context.Background()); err != nil {
		t.Errorf("Run: %v", err)
	}

	if err := (reexec.Entrypoint{}).Run(context.Background()); !errors.Is(err, reexec.ErrNotRegistered) {
		t.Errorf("zero Entrypoint.Run = %v, want ErrNotRegistered", err)
	}
}

func TestResultString(t *testing.T) {
	var nilRes *reexec.Result
	if got := nilRes.String(); !strings.Contains(got, "nil") {
		t.Errorf("nil Result.String() = %q", got)
	}
	res := reexec.Result{Name: "worker", Started: true, PID: 42, ExitCode: 3, State: reexec.StateFailed}
	if got := res.String(); !strings.Contains(got, "worker") || !strings.Contains(got, "42") {
		t.Errorf("Result.String() = %q", got)
	}
}

func TestExecNilContext(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "nil-ctx")
	if err := l.Register(name, func(ctx context.Context) error {
		if ctx == nil {
			return errors.New("nil context passed to entrypoint")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	//lint:ignore SA1012 a nil context is explicitly supported by Exec.
	res, err := l.Exec(nil, name) //nolint:staticcheck
	if err != nil {
		t.Fatalf("Exec(nil): %v", err)
	}
	if !res.Success() {
		t.Errorf("state = %v, want succeeded", res.State)
	}
}

func TestDefaultLifecycleShared(t *testing.T) {
	// The package-level Resolve and Default must observe the same entrypoints
	// as the package-level registration functions.
	name := testName(t, "default")
	if err := reexec.RegisterEntrypoint(name, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("RegisterEntrypoint: %v", err)
	}
	ep, err := reexec.Default().Resolve(name)
	if err != nil {
		t.Fatalf("Default().Resolve: %v", err)
	}
	if ep.Name() != name {
		t.Errorf("resolved name = %q, want %q", ep.Name(), name)
	}
	if _, err := reexec.Resolve(name); err != nil {
		t.Errorf("package Resolve: %v", err)
	}
}

func TestRegisterAllAtomic(t *testing.T) {
	noop := func(context.Context) error { return nil }
	first := testName(t, "all-first")
	blocked := testName(t, "all-blocked")
	if err := reexec.RegisterEntrypoint(blocked, noop); err != nil {
		t.Fatalf("RegisterEntrypoint: %v", err)
	}

	// The batch fails on its last element, so nothing (including the valid
	// prefix) may be installed.
	err := reexec.RegisterAll(
		reexec.Entry{Name: first, Entrypoint: noop},
		reexec.Entry{Name: blocked, Entrypoint: noop},
	)
	if !errors.Is(err, reexec.ErrAlreadyRegistered) {
		t.Fatalf("got %v, want ErrAlreadyRegistered", err)
	}
	if _, err := reexec.Resolve(first); !errors.Is(err, reexec.ErrNotRegistered) {
		t.Errorf("%q was installed despite a failed batch: %v", first, err)
	}
}

func TestResultCompares(t *testing.T) {
	// Result must stay comparable so published results can be compared.
	a := reexec.Result{Name: "x", State: reexec.StateSucceeded, ExitCode: 0}
	b := a
	if a != b {
		t.Error("identical Results compare unequal")
	}
	b.ExitCode = 1
	if a == b {
		t.Error("different Results compare equal")
	}
}

func ExampleLifecycle() {
	l := reexec.NewLifecycle()
	_ = l.Register("greet", func(context.Context) error {
		fmt.Println("hello from greet")
		return nil
	})

	res, err := l.Exec(context.Background(), "greet")
	fmt.Println(res.State, err)
	_ = l.Close()
	// Output:
	// hello from greet
	// succeeded <nil>
}

func TestDispatchAfterCloseReportsClosed(t *testing.T) {
	l := reexec.NewLifecycle()
	name := testName(t, "dispatch-closed")
	argv0 := os.Args[0]
	t.Cleanup(func() { os.Args[0] = argv0 })

	if err := l.Register(name, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The name matches, so Dispatch reports a match, but the request is
	// refused because the Lifecycle is closed.
	os.Args[0] = name
	ok, err := l.Dispatch(context.Background())
	if !ok {
		t.Error("Dispatch on a matching name returned ok=false")
	}
	if !errors.Is(err, reexec.ErrClosed) {
		t.Errorf("Dispatch after Close: got %v, want ErrClosed", err)
	}
}
