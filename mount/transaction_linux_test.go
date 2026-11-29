package mount

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/moby/sys/mountinfo"
)

// TestTransactionRollbackRealMounts exercises the full rollback path with
// real tmpfs mounts: when a later step fails, the previously completed
// steps must be unmounted in reverse order and their created directories
// removed.
func TestTransactionRollbackRealMounts(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("root required")
	}

	base := t.TempDir()
	tx := NewTransaction()

	const completedSteps = 2
	for i := 0; i < completedSteps; i++ {
		dir := filepath.Join(base, "mnt-"+string(rune('a'+i)))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Mount("tmpfs", dir, "tmpfs", ""); err != nil {
			t.Fatal(err)
		}
		tx.RecordMount(MountAction{Target: dir, CreatedDir: dir})
	}

	// Simulate the third step failing: its mount call errored, so it is
	// never recorded. The directory it would have used is cleaned up the
	// way a caller would clean up after a failed Mount.
	failedDir := filepath.Join(base, "mnt-c")
	if err := os.Mkdir(failedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(failedDir); err != nil {
		t.Fatal(err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}

	for i := 0; i < completedSteps; i++ {
		dir := filepath.Join(base, "mnt-"+string(rune('a'+i)))
		mounted, err := mountinfo.Mounted(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("checking mount %q: %v", dir, err)
		}
		if mounted {
			t.Errorf("mount %q was not unmounted", dir)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("created directory %q should have been removed, stat err: %v", dir, err)
		}
	}
}

// TestTransactionRollbackIdempotentRealMounts verifies that rolling back
// twice against real mounts is harmless.
func TestTransactionRollbackIdempotentRealMounts(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("root required")
	}

	base := t.TempDir()
	tx := NewTransaction()

	for i := 0; i < 2; i++ {
		dir := filepath.Join(base, "mnt-"+string(rune('a'+i)))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Mount("tmpfs", dir, "tmpfs", ""); err != nil {
			t.Fatal(err)
		}
		tx.RecordMount(MountAction{Target: dir, CreatedDir: dir})
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("first rollback failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("second rollback should be idempotent, got %v", err)
	}
}

// TestTransactionRollbackKeepsPreExistingMountPoint verifies that a mount
// point the transaction did not create is unmounted but its directory is
// left in place.
func TestTransactionRollbackKeepsPreExistingMountPoint(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("root required")
	}

	dir := t.TempDir()
	if err := Mount("tmpfs", dir, "tmpfs", ""); err != nil {
		t.Fatal(err)
	}

	tx := NewTransaction()
	tx.RecordMount(MountAction{Target: dir}) // no CreatedDir

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}

	mounted, err := mountinfo.Mounted(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mounted {
		t.Fatalf("mount %q was not unmounted", dir)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pre-existing directory should be kept, stat err: %v", err)
	}
}
