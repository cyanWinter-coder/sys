//go:build !windows

package mount

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// rollbackFakes replaces the package-level rollback helpers and restores
// them when the test finishes.
type rollbackFakes struct {
	unmounted []string
	removed   []string
	unmountFn func(target string) error
	removeFn  func(dir string) error
}

func useRollbackFakes(t *testing.T) *rollbackFakes {
	t.Helper()

	f := &rollbackFakes{}
	origUnmount, origRemove := rollbackUnmount, rollbackRemove

	f.unmountFn = func(target string) error {
		f.unmounted = append(f.unmounted, target)
		return nil
	}
	f.removeFn = func(dir string) error {
		f.removed = append(f.removed, dir)
		return nil
	}
	rollbackUnmount = func(target string) error {
		return f.unmountFn(target)
	}
	rollbackRemove = func(dir string) error {
		return f.removeFn(dir)
	}

	t.Cleanup(func() {
		rollbackUnmount = origUnmount
		rollbackRemove = origRemove
	})
	return f
}

func TestTransactionRecordMount(t *testing.T) {
	tx := NewTransaction()
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback of an empty transaction should succeed, got %v", err)
	}

	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b"})
	tx.RecordMount(MountAction{Target: "/mnt/c", CreatedDir: "/mnt/c"})

	got := tx.actions
	want := []MountAction{
		{Target: "/mnt/a", CreatedDir: "/mnt/a"},
		{Target: "/mnt/b"},
		{Target: "/mnt/c", CreatedDir: "/mnt/c"},
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d recorded actions, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("action %d: expected %+v, got %+v", i, want[i], got[i])
		}
	}
}

func TestRollbackReverseOrder(t *testing.T) {
	f := useRollbackFakes(t)
	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b", CreatedDir: "/mnt/b"})
	tx.RecordMount(MountAction{Target: "/mnt/c", CreatedDir: "/mnt/c"})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("unexpected rollback error: %v", err)
	}

	wantUnmounted := []string{"/mnt/c", "/mnt/b", "/mnt/a"}
	if len(f.unmounted) != len(wantUnmounted) {
		t.Fatalf("expected %d unmounts, got %d: %v", len(wantUnmounted), len(f.unmounted), f.unmounted)
	}
	for i, want := range wantUnmounted {
		if f.unmounted[i] != want {
			t.Errorf("unmount %d: expected %q, got %q (full order: %v)", i, want, f.unmounted[i], f.unmounted)
		}
	}

	// Directories are removed after their unmount succeeds, in the same
	// reverse order.
	if len(f.removed) != len(wantUnmounted) {
		t.Fatalf("expected %d directory removals, got %d: %v", len(wantUnmounted), len(f.removed), f.removed)
	}
	for i, want := range wantUnmounted {
		if f.removed[i] != want {
			t.Errorf("remove %d: expected %q, got %q (full order: %v)", i, want, f.removed[i], f.removed)
		}
	}
}

func TestRollbackOnlyRecordedSteps(t *testing.T) {
	f := useRollbackFakes(t)
	tx := NewTransaction()
	// Only the first step completed; the second failed to mount and must
	// never be recorded, so rollback touches only the first one.
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("unexpected rollback error: %v", err)
	}
	if len(f.unmounted) != 1 || f.unmounted[0] != "/mnt/a" {
		t.Fatalf("expected only /mnt/a to be unmounted, got %v", f.unmounted)
	}
	if len(f.removed) != 1 || f.removed[0] != "/mnt/a" {
		t.Fatalf("expected only /mnt/a to be removed, got %v", f.removed)
	}
}

func TestRollbackContinuesAfterUnmountFailure(t *testing.T) {
	f := useRollbackFakes(t)

	errB := errors.New("simulated EBUSY on b")
	f.unmountFn = func(target string) error {
		f.unmounted = append(f.unmounted, target)
		if target == "/mnt/b" {
			return errB
		}
		return nil
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b", CreatedDir: "/mnt/b"})
	tx.RecordMount(MountAction{Target: "/mnt/c", CreatedDir: "/mnt/c"})

	err := tx.Rollback()
	if err == nil {
		t.Fatal("expected a rollback error, got nil")
	}

	// All three steps were attempted despite the middle one failing.
	wantUnmounted := []string{"/mnt/c", "/mnt/b", "/mnt/a"}
	if len(f.unmounted) != len(wantUnmounted) {
		t.Fatalf("expected all targets to be attempted (%v), got %v", wantUnmounted, f.unmounted)
	}
	for i, want := range wantUnmounted {
		if f.unmounted[i] != want {
			t.Errorf("unmount %d: expected %q, got %q", i, want, f.unmounted[i])
		}
	}

	// The directory of the failed step is preserved as diagnostic
	// evidence; the directories of the successful steps are removed.
	wantRemoved := []string{"/mnt/c", "/mnt/a"}
	if len(f.removed) != len(wantRemoved) {
		t.Fatalf("expected %v to be removed, got %v", wantRemoved, f.removed)
	}
	for i, want := range wantRemoved {
		if f.removed[i] != want {
			t.Errorf("remove %d: expected %q, got %q", i, want, f.removed[i])
		}
	}

	var rbErr *RollbackError
	if !errors.As(err, &rbErr) {
		t.Fatalf("expected *RollbackError, got %T", err)
	}
	if len(rbErr.errs) != 1 {
		t.Fatalf("expected exactly one aggregated error, got %d: %v", len(rbErr.errs), rbErr.errs)
	}
	if !errors.Is(err, errB) {
		t.Fatalf("expected aggregated error to wrap %v, got %v", errB, err)
	}
	if !errors.Is(rbErr, errB) {
		t.Fatalf("expected RollbackError.Is to find %v", errB)
	}
}

func TestRollbackIdempotent(t *testing.T) {
	f := useRollbackFakes(t)

	// Everything has already disappeared: repeated rollback must report
	// success, matching the production helpers which swallow
	// "not mounted"/"not exist".
	f.unmountFn = func(target string) error {
		f.unmounted = append(f.unmounted, target)
		return nil
	}
	f.removeFn = func(dir string) error {
		f.removed = append(f.removed, dir)
		return nil
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b", CreatedDir: "/mnt/b"})

	for i := 0; i < 3; i++ {
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback call %d failed: %v", i+1, err)
		}
	}
	if len(f.unmounted) != 6 {
		t.Fatalf("expected 6 unmount attempts over 3 rollbacks (2 per call), got %d", len(f.unmounted))
	}
	if len(f.removed) != 6 {
		t.Fatalf("expected 6 remove attempts over 3 rollbacks, got %d", len(f.removed))
	}
}

func TestRollbackRemoveFailureAggregatedAndKeepsGoing(t *testing.T) {
	f := useRollbackFakes(t)

	errRemoveB := fmt.Errorf("remove b: %w", os.ErrPermission)
	f.removeFn = func(dir string) error {
		f.removed = append(f.removed, dir)
		if dir == "/mnt/b" {
			return errRemoveB
		}
		return nil
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b", CreatedDir: "/mnt/b"})
	tx.RecordMount(MountAction{Target: "/mnt/c", CreatedDir: "/mnt/c"})

	err := tx.Rollback()
	if err == nil {
		t.Fatal("expected a rollback error, got nil")
	}
	// All unmounts succeeded before any removal was attempted.
	if len(f.unmounted) != 3 {
		t.Fatalf("expected 3 unmounts, got %d: %v", len(f.unmounted), f.unmounted)
	}
	if len(f.removed) != 3 {
		t.Fatalf("expected all 3 removals to be attempted, got %v", f.removed)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected aggregated error to wrap os.ErrPermission, got %v", err)
	}

	var rbErr *RollbackError
	if !errors.As(err, &rbErr) || len(rbErr.errs) != 1 {
		t.Fatalf("expected one aggregated error, got %v", err)
	}
}

func TestRollbackMultipleFailuresAggregated(t *testing.T) {
	f := useRollbackFakes(t)

	errUnmountB := errors.New("unmount b failed")
	errRemoveC := errors.New("remove c failed")
	f.unmountFn = func(target string) error {
		f.unmounted = append(f.unmounted, target)
		if target == "/mnt/b" {
			return errUnmountB
		}
		return nil
	}
	f.removeFn = func(dir string) error {
		f.removed = append(f.removed, dir)
		if dir == "/mnt/c" {
			return errRemoveC
		}
		return nil
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})
	tx.RecordMount(MountAction{Target: "/mnt/b", CreatedDir: "/mnt/b"})
	tx.RecordMount(MountAction{Target: "/mnt/c", CreatedDir: "/mnt/c"})

	err := tx.Rollback()
	var rbErr *RollbackError
	if !errors.As(err, &rbErr) {
		t.Fatalf("expected *RollbackError, got %T: %v", err, err)
	}
	if len(rbErr.errs) != 2 {
		t.Fatalf("expected 2 aggregated errors, got %d: %v", len(rbErr.errs), rbErr.errs)
	}
	if !errors.Is(err, errUnmountB) || !errors.Is(err, errRemoveC) {
		t.Fatalf("expected both failures to be discoverable, got %v", err)
	}

	// Steps keep being processed after the first failure: /mnt/a is still
	// unmounted and removed even though /mnt/b failed.
	last := f.unmounted[len(f.unmounted)-1]
	if last != "/mnt/a" {
		t.Fatalf("expected rollback to reach /mnt/a, last unmount was %q", last)
	}
}

func TestRollbackUnmountMissingMountPointIsSuccess(t *testing.T) {
	f := useRollbackFakes(t)

	// Simulate a mount point that has already disappeared: unmount fails
	// with ENOENT (as the real helper does for a removed directory).
	f.unmountFn = func(target string) error {
		f.unmounted = append(f.unmounted, target)
		return os.ErrNotExist
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/gone", CreatedDir: "/mnt/gone"})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("a vanished mount point must be treated as cleaned up, got %v", err)
	}
	if len(f.unmounted) != 1 {
		t.Fatalf("expected one unmount attempt, got %d", len(f.unmounted))
	}
	// The unmount is considered successful, so the created directory is
	// still removed.
	if len(f.removed) != 1 || f.removed[0] != "/mnt/gone" {
		t.Fatalf("expected the created directory to be removed, got %v", f.removed)
	}
}

func TestRollbackWithoutCreatedDir(t *testing.T) {
	f := useRollbackFakes(t)
	tx := NewTransaction()
	// A pre-existing mount point: only the unmount happens, nothing is
	// removed.
	tx.RecordMount(MountAction{Target: "/existing/mnt"})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("unexpected rollback error: %v", err)
	}
	if len(f.unmounted) != 1 || f.unmounted[0] != "/existing/mnt" {
		t.Fatalf("expected /existing/mnt to be unmounted, got %v", f.unmounted)
	}
	if len(f.removed) != 0 {
		t.Fatalf("expected no directory removal, got %v", f.removed)
	}
}

func TestRollbackNilTransaction(t *testing.T) {
	var tx *Transaction
	if err := tx.Rollback(); err != nil {
		t.Fatalf("nil transaction rollback should be a no-op, got %v", err)
	}
}

func TestRollbackRemoveMissingDirectoryIsSuccess(t *testing.T) {
	// Exercises the production rollbackRemove directly, without fakes.
	if err := rollbackRemove(t.TempDir() + "/already-gone"); err != nil {
		t.Fatalf("removing a missing directory should succeed, got %v", err)
	}
}

func TestRollbackUnmountMissingPathIsSuccess(t *testing.T) {
	// Exercises the production Unmount helper without fakes (and without
	// root): the mount point does not exist, so unmount fails with ENOENT,
	// which Rollback must treat as already cleaned up.
	missing := t.TempDir() + "/no-such-mount"
	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: missing, CreatedDir: missing})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("a vanished mount point must be treated as cleaned up, got %v", err)
	}
}

func TestRollbackErrorMessage(t *testing.T) {
	f := useRollbackFakes(t)
	sentinel := errors.New("boom")
	f.unmountFn = func(string) error { return sentinel }

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: "/mnt/a", CreatedDir: "/mnt/a"})

	err := tx.Rollback()
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"mount rollback failed", "/mnt/a", "boom"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message %q does not contain %q", msg, want)
		}
	}
}
