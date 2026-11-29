package signal

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// TestSetSignalMapTransactional verifies that an invalid replacement is
// rejected without disturbing the last complete table, and that a valid one
// makes translation and waiter registration agree on the new version.
func TestSetSignalMapTransactional(t *testing.T) {
	saved := cloneSignalMap(SignalMap)
	t.Cleanup(func() { restoreSignalMap(t, saved) })

	base := map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	}
	if _, err := SetSignalMap(base); err != nil {
		t.Fatalf("SetSignalMap(valid): %v", err)
	}
	goodTable := DefaultTable()
	if sig, err := ParseSignal("HUP"); err != nil || sig != syscall.SIGHUP {
		t.Fatalf("ParseSignal(HUP) = %v, %v", sig, err)
	}

	// A table whose entries collide after canonicalization is rejected and
	// the previous version stays in effect.
	if _, err := SetSignalMap(map[string]syscall.Signal{
		"HUP":    syscall.SIGHUP,
		"SIGHUP": syscall.SIGTERM,
	}); !errors.Is(err, ErrDuplicateSignal) {
		t.Fatalf("SetSignalMap(duplicate) = %v, want ErrDuplicateSignal", err)
	}
	if got := DefaultTable(); got != goodTable {
		t.Error("failed SetSignalMap replaced the published table")
	}
	if sig, err := ParseSignal("TERM"); err != nil || sig != syscall.SIGTERM {
		t.Errorf("failed SetSignalMap disturbed translation: %v, %v", sig, err)
	}

	// Publishing a new table changes translation; a waiter registered
	// afterwards records that same version and those same numbers.
	newTable, err := SetSignalMap(map[string]syscall.Signal{"HUP": syscall.SIGKILL})
	if err != nil {
		t.Fatalf("SetSignalMap(new): %v", err)
	}
	if sig, err := ParseSignal("HUP"); err != nil || sig != syscall.SIGKILL {
		t.Fatalf("ParseSignal(HUP) after update = %v, %v; want %v", sig, err, syscall.SIGKILL)
	}

	ch := make(chan os.Signal, 1)
	sub, err := DefaultRegistry().Register(ch, "HUP")
	if err != nil {
		t.Fatalf("Register after update: %v", err)
	}
	defer DefaultRegistry().Unregister(ch)
	if sub.Version() != newTable.Version() {
		t.Errorf("subscription version = %d, table version = %d", sub.Version(), newTable.Version())
	}
	if got := sub.Signals(); len(got) != 1 || got[0] != syscall.SIGKILL {
		t.Errorf("subscription signals = %v, want [%v] from the same version", got, syscall.SIGKILL)
	}
	if !ValidSignalForPlatform(syscall.SIGKILL) {
		t.Error("ValidSignalForPlatform does not see the published table")
	}
	if ValidSignalForPlatform(syscall.SIGTERM) {
		t.Error("ValidSignalForPlatform still accepts a removed signal")
	}
}

// TestSetSignalMapVersionOrdering verifies every successful publication gets
// a strictly newer version than the table it replaced.
func TestSetSignalMapVersionOrdering(t *testing.T) {
	saved := cloneSignalMap(SignalMap)
	t.Cleanup(func() { restoreSignalMap(t, saved) })

	prev := DefaultTable()
	for i := 0; i < 3; i++ {
		table, err := SetSignalMap(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
		if err != nil {
			t.Fatalf("SetSignalMap: %v", err)
		}
		if prev != nil && table.Version() <= prev.Version() {
			t.Fatalf("version did not increase: %d -> %d", prev.Version(), table.Version())
		}
		prev = table
	}
}

// restoreSignalMap republishes saved through SetSignalMap so that SignalMap
// and the package-level table stay in agreement for the rest of the test
// binary.
func restoreSignalMap(t *testing.T, saved map[string]syscall.Signal) {
	t.Helper()
	if _, err := SetSignalMap(saved); err != nil {
		t.Fatalf("restoring signal map: %v", err)
	}
}

func cloneSignalMap(in map[string]syscall.Signal) map[string]syscall.Signal {
	out := make(map[string]syscall.Signal, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
