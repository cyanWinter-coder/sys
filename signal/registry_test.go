package signal

import (
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// TestSignalTableLookupIsCanonical verifies that a table stores canonical
// names, so lookups with or without the "SIG" prefix and in any case all
// resolve to the same number.
func TestSignalTableLookupIsCanonical(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}

	for _, name := range []string{"HUP", "hup", "SIGHUP", "sighup", "SigHup"} {
		got, ok := table.Lookup(name)
		if !ok || got != syscall.SIGHUP {
			t.Errorf("Lookup(%q) = %v, %v; want %v, true", name, got, ok, syscall.SIGHUP)
		}
	}
	if _, ok := table.Lookup("SIG"); ok {
		t.Error(`Lookup("SIG") unexpectedly succeeded`)
	}
	if _, ok := table.Lookup(""); ok {
		t.Error(`Lookup("") unexpectedly succeeded`)
	}
}

// TestSignalTableImmutable verifies that mutating the source map after
// construction does not change the table, and that returned slices are
// copies.
func TestSignalTableImmutable(t *testing.T) {
	source := map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	}
	table, err := NewSignalTable(source)
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	version := table.Version()
	if version == 0 {
		t.Fatal("expected a non-zero version")
	}

	source["HUP"] = syscall.SIGKILL
	source["KILL"] = syscall.SIGKILL

	if got, _ := table.Lookup("HUP"); got != syscall.SIGHUP {
		t.Errorf("table changed through source map: HUP = %v", got)
	}
	if _, ok := table.Lookup("KILL"); ok {
		t.Error("table gained an entry added to the source map after construction")
	}
	if table.Version() != version {
		t.Errorf("version changed from %d to %d", version, table.Version())
	}

	names := table.Names()
	if len(names) != 2 {
		t.Fatalf("Names() = %v, want 2 entries", names)
	}
	names[0] = "MUTATED"
	if got := table.Names(); got[0] == "MUTATED" {
		t.Error("Names() returned an alias into table state")
	}
	signals := table.Signals()
	signals[0] = syscall.Signal(0)
	if table.Signals()[0] == syscall.Signal(0) {
		t.Error("Signals() returned an alias into table state")
	}
}

// TestSignalTableRejectsInvalid verifies that a table with unrepresentable
// entries is not created, which is what lets callers keep their previous
// complete state.
func TestSignalTableRejectsInvalid(t *testing.T) {
	cases := []struct {
		name    string
		signals map[string]syscall.Signal
		want    error
	}{
		{
			name:    "duplicate after normalization",
			signals: map[string]syscall.Signal{"HUP": syscall.SIGHUP, "SIGHUP": syscall.SIGHUP},
			want:    ErrDuplicateSignal,
		},
		{
			name:    "duplicate differing in case",
			signals: map[string]syscall.Signal{"hup": syscall.SIGHUP, "HUP": syscall.SIGHUP},
			want:    ErrDuplicateSignal,
		},
		{
			name:    "empty name",
			signals: map[string]syscall.Signal{"SIG": syscall.SIGHUP},
			want:    ErrInvalidSignalName,
		},
		{
			name:    "zero signal",
			signals: map[string]syscall.Signal{"ZERO": 0},
			want:    ErrInvalidSignalName,
		},
		{
			name:    "negative signal",
			signals: map[string]syscall.Signal{"NEG": -1},
			want:    ErrInvalidSignalName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewSignalTable(tc.signals); !errors.Is(err, tc.want) {
				t.Errorf("NewSignalTable error = %v, want errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

// TestSignalTableAliasesShareNumber verifies that two distinct names bound
// to one number are accepted; aliases exist on every supported platform.
func TestSignalTableAliasesShareNumber(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"ABRT": syscall.SIGABRT,
		"IOT":  syscall.SIGABRT,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	if names := table.Names(); len(names) != 2 {
		t.Fatalf("Names() = %v, want both aliases", names)
	}
	if signals := table.Signals(); len(signals) != 1 || signals[0] != syscall.SIGABRT {
		t.Errorf("Signals() = %v, want one distinct number", signals)
	}
}

// TestParseUnknownErrorTextPreserved verifies that the historical error text
// is unchanged while the new sentinel allows inspection.
func TestParseUnknownErrorTextPreserved(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}

	for _, raw := range []string{"NOPE", "0", "SIG"} {
		_, err := table.Parse(raw)
		if err == nil {
			t.Fatalf("Parse(%q) unexpectedly succeeded", raw)
		}
		want := "invalid signal: " + raw
		if err.Error() != want {
			t.Errorf("Parse(%q) error = %q, want %q", raw, err.Error(), want)
		}
		if !errors.Is(err, ErrUnknownSignal) {
			t.Errorf("Parse(%q) error does not match ErrUnknownSignal", raw)
		}
	}

	if got, err := table.Parse("42"); err != nil || got != 42 {
		t.Errorf("Parse(\"42\") = %v, %v; want 42, nil", got, err)
	}
}

// TestNewSignalTableVersionsIncrease verifies that successful constructions
// are ordered, so a registry can tell a newer publication from a stale one.
func TestNewSignalTableVersionsIncrease(t *testing.T) {
	first, err := NewSignalTable(nil)
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	second, err := NewSignalTable(nil)
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	if second.Version() <= first.Version() {
		t.Errorf("versions not increasing: %d then %d", first.Version(), second.Version())
	}
}

// TestResolveAllAllOrNothing verifies that a request with unknown or
// repeated names yields no partial resolution and reports every problem.
func TestResolveAllAllOrNothing(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}

	if got, err := table.ResolveAll([]string{"hup", "SIGTERM"}); err != nil {
		t.Fatalf("ResolveAll: %v", err)
	} else if len(got) != 2 || got[0] != syscall.SIGHUP || got[1] != syscall.SIGTERM {
		t.Errorf("ResolveAll = %v, want [%v %v]", got, syscall.SIGHUP, syscall.SIGTERM)
	}

	got, err := table.ResolveAll([]string{"HUP", "NOPE1", "SIGHUP", "NOPE2"})
	if got != nil {
		t.Errorf("ResolveAll returned %v alongside an error", got)
	}
	if !errors.Is(err, ErrUnknownSignal) || !errors.Is(err, ErrDuplicateSignal) {
		t.Fatalf("ResolveAll error = %v, want both sentinels", err)
	}
	var dup *DuplicateSignalError
	if !errors.As(err, &dup) {
		t.Fatalf("ResolveAll error does not expose *DuplicateSignalError: %v", err)
	}
	if dup.Name != "HUP" || dup.Index != 2 || dup.FirstIndex != 0 {
		t.Errorf("DuplicateSignalError = %+v, want name HUP indexes 2 and 0", dup)
	}
	// Both unknown names are reported, not just the first.
	if n := strings.Count(err.Error(), "invalid signal: NOPE"); n != 2 {
		t.Errorf("error text reports %d unknown entries, want 2: %v", n, err)
	}
}

// TestRegistryRegisterIsTransactional verifies that a failed registration
// leaves the registry exactly as it was: no partial subscription, and the
// last complete state is still served.
func TestRegistryRegisterIsTransactional(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(table)

	good := make(chan os.Signal, 1)
	defer reg.Unregister(good)
	sub, err := reg.Register(good, "HUP")
	if err != nil {
		t.Fatalf("Register(valid): %v", err)
	}
	if sub.Version() != table.Version() {
		t.Errorf("subscription version = %d, table version = %d", sub.Version(), table.Version())
	}

	bad := make(chan os.Signal, 1)
	for _, names := range [][]string{
		{"HUP", "NOPE"},
		{"HUP", "SIGHUP"},
		{"NOPE1", "NOPE2"},
	} {
		if _, err := reg.Register(bad, names...); err == nil {
			t.Fatalf("Register(%v) unexpectedly succeeded", names)
		}
		if got := reg.Subscriptions(); len(got) != 1 || got[0].Channel() != good {
			t.Fatalf("after failed Register(%v), subscriptions = %v", names, got)
		}
	}

	// A later valid request on the same channel still works and is not
	// rejected as a closed waiter.
	sub2, err := reg.Register(bad, "TERM")
	if err != nil {
		t.Fatalf("Register after failures: %v", err)
	}
	if got := sub2.Signals(); len(got) != 1 || got[0] != syscall.SIGTERM {
		t.Errorf("Signals() = %v, want [%v]", got, syscall.SIGTERM)
	}
}

// TestRegistryRepeatedRegisterSettlesOnce verifies that a repeated request
// with the same names returns the original result and does not register
// twice, while a conflicting request is refused.
func TestRegistryRepeatedRegisterSettlesOnce(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(table)

	ch := make(chan os.Signal, 1)
	defer reg.Unregister(ch)
	first, err := reg.Register(ch, "HUP", "TERM")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Same set, different order and spelling.
	second, err := reg.Register(ch, "sigterm", "hup")
	if err != nil {
		t.Fatalf("repeated Register: %v", err)
	}
	if second.Version() != first.Version() || second.Channel() != first.Channel() {
		t.Errorf("repeated Register returned a different subscription: %+v vs %+v", second, first)
	}
	if got := reg.Subscriptions(); len(got) != 1 {
		t.Errorf("repeated Register created %d subscriptions, want 1", len(got))
	}

	conflict, err := reg.Register(ch, "HUP")
	if !errors.Is(err, ErrWaiterConflict) {
		t.Fatalf("conflicting Register error = %v, want ErrWaiterConflict", err)
	}
	if conflict.Version() != first.Version() {
		t.Error("conflicting Register did not return the original subscription")
	}
	if got := reg.Subscriptions(); len(got) != 1 || !sameNameSet(got[0].Names(), first.Names()) {
		t.Errorf("conflicting Register changed the registry: %v", got)
	}
}

// TestRegistryUnregisterSettlesOnce verifies that stopping a waiter is
// idempotent, closes the channel once, and keeps returning the original
// result on later attempts.
func TestRegistryUnregisterSettlesOnce(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(table)

	ch := make(chan os.Signal, 1)
	sub, err := reg.Register(ch, "HUP")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	got, closed := reg.Unregister(ch)
	if !closed {
		t.Fatal("first Unregister reported no stop")
	}
	if got.Version() != sub.Version() || got.Channel() != ch {
		t.Error("first Unregister did not return the original subscription")
	}
	if _, ok := <-ch; ok {
		t.Error("channel still open after Unregister")
	}

	for i := 0; i < 3; i++ {
		got, closed := reg.Unregister(ch)
		if closed {
			t.Fatalf("Unregister #%d tried to settle again", i+2)
		}
		if got.Version() != sub.Version() {
			t.Fatalf("Unregister #%d lost the original result", i+2)
		}
	}

	// Retrying registration after settlement reports the original result
	// and does not resurrect the closed waiter.
	again, err := reg.Register(ch, "HUP")
	if !errors.Is(err, ErrWaiterClosed) {
		t.Fatalf("Register after Unregister error = %v, want ErrWaiterClosed", err)
	}
	if again.Version() != sub.Version() {
		t.Error("Register after Unregister did not return the original subscription")
	}
	if got := reg.Subscriptions(); len(got) != 0 {
		t.Errorf("settled waiter was resurrected: %v", got)
	}
}

// TestRegistryCloseCutsOffWork verifies that Close releases every
// registration exactly once and rejects all new work afterwards.
func TestRegistryCloseCutsOffWork(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{
		"HUP":  syscall.SIGHUP,
		"TERM": syscall.SIGTERM,
	})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(table)

	chans := []chan os.Signal{make(chan os.Signal, 1), make(chan os.Signal, 4)}
	for i, ch := range chans {
		if _, err := reg.Register(ch, []string{"HUP", "TERM"}[i]); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	if err := reg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for i, ch := range chans {
		if _, ok := <-ch; ok {
			t.Errorf("channel %d still open after Close", i)
		}
	}
	if !reg.Closed() {
		t.Error("Closed() = false after Close")
	}
	if err := reg.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}

	if _, err := reg.Register(make(chan os.Signal, 1), "HUP"); !errors.Is(err, ErrRegistryClosed) {
		t.Errorf("Register after Close = %v, want ErrRegistryClosed", err)
	}
	if _, err := reg.RegisterAll(make(chan os.Signal, 1)); !errors.Is(err, ErrRegistryClosed) {
		t.Errorf("RegisterAll after Close = %v, want ErrRegistryClosed", err)
	}
	newTable, err := NewSignalTable(map[string]syscall.Signal{"KILL": syscall.SIGKILL})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	if err := reg.SetTable(newTable); !errors.Is(err, ErrRegistryClosed) {
		t.Errorf("SetTable after Close = %v, want ErrRegistryClosed", err)
	}
	if got := reg.Table(); got != table {
		t.Error("Close replaced the published table")
	}
}

// TestRegistrySetTableKeepsCommittedSubscriptions verifies that publishing a
// new table does not rewrite existing subscriptions: each one keeps the
// version and numbers it committed with.
func TestRegistrySetTableKeepsCommittedSubscriptions(t *testing.T) {
	oldTable, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(oldTable)

	ch := make(chan os.Signal, 1)
	defer reg.Unregister(ch)
	sub, err := reg.Register(ch, "HUP")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	newTable, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGTERM})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	if err := reg.SetTable(newTable); err != nil {
		t.Fatalf("SetTable: %v", err)
	}
	if got := reg.Table(); got != newTable {
		t.Fatal("SetTable did not publish the new table")
	}
	if sub.Version() != oldTable.Version() {
		t.Error("existing subscription changed version after SetTable")
	}
	if got := sub.Signals(); len(got) != 1 || got[0] != syscall.SIGHUP {
		t.Errorf("existing subscription changed numbers after SetTable: %v", got)
	}
	if sig, err := newTable.Parse("HUP"); err != nil || sig != syscall.SIGTERM {
		t.Errorf("new table does not translate its own mapping: %v, %v", sig, err)
	}
	if err := reg.SetTable(nil); !errors.Is(err, ErrInvalidSignalTable) {
		t.Errorf("SetTable(nil) = %v, want ErrInvalidSignalTable", err)
	}
	if got := reg.Table(); got != newTable {
		t.Error("failed SetTable changed the published table")
	}
}

// TestRegistryInvalidWaiter verifies the argument errors are reported
// without touching registry state.
func TestRegistryInvalidWaiter(t *testing.T) {
	reg := NewRegistry(nil)
	if _, err := reg.Register(nil, "HUP"); !errors.Is(err, ErrInvalidWaiter) {
		t.Errorf("Register(nil) = %v, want ErrInvalidWaiter", err)
	}
	if _, err := reg.Register(make(chan os.Signal, 1)); !errors.Is(err, ErrNoSignals) {
		t.Errorf("Register() = %v, want ErrNoSignals", err)
	}
	if _, err := reg.RegisterAll(nil); !errors.Is(err, ErrInvalidWaiter) {
		t.Errorf("RegisterAll(nil) = %v, want ErrInvalidWaiter", err)
	}
	if got := reg.Subscriptions(); len(got) != 0 {
		t.Errorf("invalid requests created subscriptions: %v", got)
	}
}

// TestRegistryConcurrentRegisterAndClose verifies that concurrent work
// either commits before the shutdown or is rejected, and that every
// committed channel is released exactly once.
func TestRegistryConcurrentRegisterAndClose(t *testing.T) {
	table, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	reg := NewRegistry(table)

	const workers = 32
	var wg sync.WaitGroup
	chans := make([]chan os.Signal, workers)
	for i := 0; i < workers; i++ {
		chans[i] = make(chan os.Signal, 1)
		wg.Add(1)
		go func(ch chan os.Signal) {
			defer wg.Done()
			// Either the registration commits before Close, or it is
			// rejected; neither outcome may be partial.
			_, _ = reg.Register(ch, "HUP")
		}(chans[i])
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = reg.Close()
	}()
	wg.Wait()

	committed := 0
	for _, ch := range chans {
		sub, open := reg.Unregister(ch) // settle any not released by Close
		_ = sub
		if open {
			committed++
		}
		if _, ok := <-ch; ok {
			t.Error("channel left open after Close and Unregister")
		}
	}
	if got := reg.Subscriptions(); len(got) != 0 {
		t.Errorf("registry still holds %d subscriptions after Close", len(got))
	}
	_ = committed
}

// TestZeroValueRegistry verifies the zero value is usable and starts with
// no table, no subscriptions, and no closed state.
func TestZeroValueRegistry(t *testing.T) {
	var reg Registry
	if reg.Closed() {
		t.Fatal("zero-value registry reports closed")
	}
	if got := reg.Table(); got != nil {
		t.Errorf("zero-value registry table = %v, want nil", got)
	}
	if got := reg.Subscriptions(); len(got) != 0 {
		t.Errorf("zero-value registry subscriptions = %v", got)
	}

	// With no table, no name resolves: the request is rejected and nothing
	// is registered.
	ch := make(chan os.Signal, 1)
	if _, err := reg.Register(ch, "HUP"); !errors.Is(err, ErrUnknownSignal) {
		t.Fatalf("Register on empty registry = %v, want ErrUnknownSignal", err)
	}
	if got := reg.Subscriptions(); len(got) != 0 {
		t.Errorf("failed request registered something: %v", got)
	}

	table, err := NewSignalTable(map[string]syscall.Signal{"HUP": syscall.SIGHUP})
	if err != nil {
		t.Fatalf("NewSignalTable: %v", err)
	}
	if err := reg.SetTable(table); err != nil {
		t.Fatalf("SetTable: %v", err)
	}
	if _, err := reg.Register(ch, "HUP"); err != nil {
		t.Fatalf("Register after SetTable: %v", err)
	}
	if err := reg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := <-ch; ok {
		t.Error("channel left open after Close")
	}
}

// TestPackageCatchAllStopCatchIdempotent verifies the package-level stop is
// settled once: repeated StopCatch calls do not panic or double-close, and
// a retried CatchAll on a settled channel is refused without resurrecting
// it.
func TestPackageCatchAllStopCatchIdempotent(t *testing.T) {
	if len(DefaultTable().Names()) == 0 {
		t.Skip("no signals available on this platform")
	}

	ch := make(chan os.Signal, 1)
	CatchAll(ch)
	sub := DefaultRegistry().Subscriptions()
	if len(sub) != 1 || sub[0].Channel() != ch {
		t.Fatalf("CatchAll did not commit exactly one subscription: %v", sub)
	}

	StopCatch(ch)
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after StopCatch")
	}
	// Must not panic on a second close.
	StopCatch(ch)
	StopCatch(ch)

	// CatchAll again must not resurrect the settled waiter.
	CatchAll(ch)
	if got := DefaultRegistry().Subscriptions(); len(got) != 0 {
		t.Errorf("CatchAll resurrected a settled waiter: %v", got)
	}
}
