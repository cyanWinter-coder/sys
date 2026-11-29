//go:build !windows

package mount

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// MountAction describes a single mount operation recorded by a
// [Transaction]. It captures everything [Transaction.Rollback] needs to
// undo the operation: the mount point to unmount and, if the transaction
// created a directory for it, that directory.
type MountAction struct {
	// Target is the mount point to unmount during rollback.
	Target string

	// CreatedDir is the directory created for this mount. It is removed
	// only after Target has been unmounted successfully, and is left in
	// place when the unmount fails so the problem can be diagnosed. It is
	// empty when the mount point already existed and was not created by
	// the caller.
	CreatedDir string
}

// Transaction keeps track of the mount operations that completed
// successfully, so that they can be undone in reverse order when a later
// operation fails.
//
// A Transaction is not safe for concurrent use.
//
// Typical usage:
//
//	tx := mount.NewTransaction()
//	defer func() {
//		if err := tx.Rollback(); err != nil {
//			logrus.Errorf("rolling back mounts: %v", err)
//		}
//	}()
//	for _, step := range steps {
//		dir, err := os.MkdirTemp(base, "mnt")
//		if err != nil {
//			return err
//		}
//		if err := mount.Mount(step.source, dir, step.fsType, step.options); err != nil {
//			// The mount did not complete, so it is not recorded; the
//			// directory it would have used is cleaned up separately.
//			_ = os.Remove(dir)
//			return err
//		}
//		// Record only after Mount succeeded: rollback must never touch a
//		// step that was not actually completed.
//		tx.RecordMount(mount.MountAction{Target: dir, CreatedDir: dir})
//	}
type Transaction struct {
	actions []MountAction
}

// NewTransaction returns an empty mount [Transaction].
func NewTransaction() *Transaction {
	return &Transaction{}
}

// RecordMount records a successfully completed mount so that it is
// unmounted by [Transaction.Rollback]. It must be called only after the
// corresponding [Mount] call returned without error: recording a step
// whose mount failed would make rollback try to undo something that was
// never mounted.
//
// Set [MountAction.CreatedDir] when a directory was created for the
// mount, and leave it empty when the mount point already existed.
// Recorded actions are retained for the lifetime of the Transaction, so a
// [Transaction.Rollback] that partially failed can be retried.
func (t *Transaction) RecordMount(action MountAction) {
	t.actions = append(t.actions, action)
}

// Rollback undoes every recorded mount in reverse order. Each step is
// cleaned up independently: a failing unmount does not prevent the other
// steps from being cleaned up, and all failures are collected and
// returned together as a [RollbackError].
//
// A mount point that has already disappeared is treated as cleaned up,
// which makes repeated Rollback calls idempotent. A directory recorded as
// created for a mount is removed only after its unmount succeeded; on
// unmount failure the directory is kept in place as diagnostic evidence.
//
// A nil *Transaction is treated as an empty one and Rollback is a no-op.
func (t *Transaction) Rollback() error {
	if t == nil {
		return nil
	}

	var errs []error
	for i := len(t.actions) - 1; i >= 0; i-- {
		action := t.actions[i]

		err := rollbackUnmount(action.Target)
		switch {
		case err == nil, errors.Is(err, os.ErrNotExist):
			// The mount was undone, or its mount point has already
			// disappeared: either way the target is cleaned up.
		default:
			errs = append(errs, fmt.Errorf("unmount %q: %w", action.Target, err))
			// Keep the created directory in place so the failure can be
			// diagnosed, and continue cleaning up the remaining steps.
			continue
		}

		if action.CreatedDir == "" {
			continue
		}
		if err := rollbackRemove(action.CreatedDir); err != nil {
			errs = append(errs, fmt.Errorf("remove directory %q: %w", action.CreatedDir, err))
		}
	}

	if len(errs) == 0 {
		return nil
	}
	return &RollbackError{errs: errs}
}

// rollbackUnmount unmounts a rollback target. It is a package-level
// variable so tests can inject a fake; production code uses [Unmount],
// which already treats a target that is not mounted (EINVAL) as success.
// A mount point that has disappeared altogether (ENOENT) is normalized
// to success by [Transaction.Rollback].
var rollbackUnmount = Unmount

// rollbackRemove removes a directory created for a mount, treating a
// directory that has already disappeared as success so that repeated
// rollbacks are idempotent. It is a package-level variable so tests can
// inject a fake.
var rollbackRemove = func(dir string) error {
	err := os.Remove(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RollbackError aggregates the errors encountered while rolling back a
// [Transaction]. Every failed cleanup step contributes one error; steps
// that succeed, including mount points or directories that had already
// disappeared, do not contribute any.
type RollbackError struct {
	errs []error
}

// Error implements the error interface.
func (e *RollbackError) Error() string {
	if e == nil || len(e.errs) == 0 {
		return "mount rollback failed"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "mount rollback failed with %d error(s):", len(e.errs))
	for _, err := range e.errs {
		fmt.Fprintf(&b, "\n\t%s", err)
	}
	return b.String()
}

// Unwrap returns the collected cleanup errors so [errors.Is] and
// [errors.As] can inspect every individual failure.
func (e *RollbackError) Unwrap() []error {
	return e.errs
}

// Is reports whether any of the collected cleanup errors matches target.
// It is provided in addition to [RollbackError.Unwrap] so error inspection
// keeps working on Go versions older than 1.20, which do not consult
// Unwrap methods returning a slice.
func (e *RollbackError) Is(target error) bool {
	for _, err := range e.errs {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// As finds the first collected cleanup error matching target and assigns
// it to target, following the same rules as [errors.As]. It is provided
// in addition to [RollbackError.Unwrap] so error inspection keeps working
// on Go versions older than 1.20.
func (e *RollbackError) As(target any) bool {
	for _, err := range e.errs {
		if errors.As(err, target) {
			return true
		}
	}
	return false
}
