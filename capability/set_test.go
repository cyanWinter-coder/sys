// Copyright 2026 The Capability Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package capability

import (
	"errors"
	"testing"
)

func TestParseCap(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Cap
	}{
		{"chown", CAP_CHOWN},
		{"cap_chown", CAP_CHOWN},
		{"sys_admin", CAP_SYS_ADMIN},
		{"cap_sys_admin", CAP_SYS_ADMIN},
		{"0", CAP_CHOWN},
		{"cap_0", CAP_CHOWN},
		{"40", CAP_CHECKPOINT_RESTORE},
		{"0x28", CAP_CHECKPOINT_RESTORE}, // 0x28 == 40
		{"0o50", Cap(40)},                // octal 0o50 == 40
		{"63", maxCap},                   // highest representable, unknown name
		{"cap_63", maxCap},
	} {
		got, err := ParseCap(tc.in)
		if err != nil {
			t.Errorf("ParseCap(%q): want %v, got error %v", tc.in, tc.want, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCap(%q): want %v, got %v", tc.in, tc.want, got)
		}
	}
}

func TestParseCapErrors(t *testing.T) {
	for _, in := range []string{
		"",
		"not_a_cap",
		"cap_not_a_cap",
		"64",  // one past the ABI range
		"100", // far past the ABI range
		"-1",  // negative
		"cap_64",
		"0x40",                     // 64
		"18446744073709551615",     // max uint64; must not wrap to a negative Cap
		"cap_18446744073709551615", // same, prefixed
		"99999999999999999999",     // beyond uint64
	} {
		got, err := ParseCap(in)
		if err == nil {
			t.Errorf("ParseCap(%q): want error, got %v", in, got)
			continue
		}
		if !errors.Is(err, ErrInvalidCap) {
			t.Errorf("ParseCap(%q): want error wrapping ErrInvalidCap, got %v", in, err)
		}
	}
}

func TestParseSet(t *testing.T) {
	s, err := ParseSet("chown, cap_kill, cap_42")
	if err != nil {
		t.Fatalf("ParseSet: %v", err)
	}
	want := []Cap{CAP_CHOWN, CAP_KILL, Cap(42)}
	if got := s.List(); len(got) != len(want) {
		t.Fatalf("List: want %v, got %v", want, got)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("List[%d]: want %v, got %v", i, want[i], got[i])
			}
		}
	}
	if !s.Get(Cap(42)) {
		t.Error("unknown bit 42 should be present in the parsed set")
	}
	if len(s.Known()) != 2 {
		t.Errorf("Known: want 2 known caps, got %v", s.Known())
	}
}

func TestParseSetErrors(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantErr error
	}{
		{"", ErrEmptySet},
		{"   ", ErrEmptySet},
		{",", ErrInvalidCap},
		{"chown,", ErrInvalidCap},
		{"chown,,kill", ErrInvalidCap},
		{"chown,chown", ErrInvalidCap}, // duplicate
		{"cap_0, 0", ErrInvalidCap},    // duplicate across spellings
		{"chown, 64", ErrInvalidCap},   // out of range
		{"bogus_name", ErrInvalidCap},
	} {
		s, err := ParseSet(tc.in)
		if err == nil {
			t.Errorf("ParseSet(%q): want error, got set %v", tc.in, s.List())
			continue
		}
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("ParseSet(%q): want error wrapping %v, got %v", tc.in, tc.wantErr, err)
		}
		if !s.Empty() {
			t.Errorf("ParseSet(%q) on error must not return a partial set, got %v", tc.in, s.List())
		}
	}
}

func TestNewSetErrors(t *testing.T) {
	if _, err := NewSet(CAP_CHOWN, Cap(64)); !errors.Is(err, ErrInvalidCap) {
		t.Errorf("NewSet out-of-range: want ErrInvalidCap, got %v", err)
	}
	if _, err := NewSet(CAP_KILL, CAP_KILL); err == nil {
		t.Error("NewSet duplicate: want error, got nil")
	}
}

func TestSetAddDelete(t *testing.T) {
	var s Set
	if err := s.Add(Cap(64)); !errors.Is(err, ErrInvalidCap) {
		t.Errorf("Add out-of-range: want ErrInvalidCap, got %v", err)
	}
	if err := s.Add(CAP_NET_RAW); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(CAP_NET_RAW); err == nil {
		t.Error("Add duplicate: want error, got nil")
	}
	if err := s.Delete(CAP_NET_RAW); err != nil {
		t.Fatal(err)
	}
	// Deleting an absent in-range cap is allowed.
	if err := s.Delete(CAP_NET_RAW); err != nil {
		t.Errorf("Delete absent cap: want nil, got %v", err)
	}
	if err := s.Delete(Cap(-1)); !errors.Is(err, ErrInvalidCap) {
		t.Errorf("Delete out-of-range: want ErrInvalidCap, got %v", err)
	}
}

func TestSetStringRoundTrip(t *testing.T) {
	// Out-of-order input must come out in canonical (ascending) order,
	// with unknown bits rendered by number.
	s, err := ParseSet("cap_42, kill, chown")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.String(), "chown, kill, cap_42"; got != want {
		t.Errorf("String: want %q, got %q", want, got)
	}
	// Round trip parses back to an equal set.
	back, err := ParseSet(s.String())
	if err != nil {
		t.Fatal(err)
	}
	if !back.Equal(s) {
		t.Errorf("round trip changed the set: %v != %v", back.List(), s.List())
	}

	// A set spanning both 32-bit words.
	s, err = NewSet(CAP_CHOWN, CAP_SETFCAP, Cap(32), maxCap)
	if err != nil {
		t.Fatal(err)
	}
	back, err = ParseSet(s.String())
	if err != nil {
		t.Fatal(err)
	}
	if !back.Equal(s) {
		t.Errorf("two-word round trip changed the set: %q -> %q", s, back)
	}

	var empty Set
	if empty.String() != "" {
		t.Errorf("empty set String: want %q, got %q", "", empty.String())
	}
}

func TestCapStringUnknown(t *testing.T) {
	// Unknown bits keep a unique, parseable name instead of "unknown".
	if got, want := Cap(42).String(), "cap_42"; got != want {
		t.Errorf("Cap(42).String: want %q, got %q", want, got)
	}
	if got := CAP_SYS_ADMIN.String(); got != "sys_admin" {
		t.Errorf("known cap String: want %q, got %q", "sys_admin", got)
	}
	c, err := ParseCap(Cap(42).String())
	if err != nil || c != Cap(42) {
		t.Errorf("unknown cap name is not parseable: got %v, %v", c, err)
	}
}

func TestSetComparison(t *testing.T) {
	a, _ := ParseSet("chown, kill, cap_42")
	b, _ := ParseSet("chown, kill")

	if c := a.Compare(b); c&SetSuperset == 0 || c&SetIntersects == 0 || c&SetEqual != 0 {
		t.Errorf("a vs b: want superset+intersects, got %s", c)
	}
	if c := b.Compare(a); c&SetSubset == 0 || c&SetIntersects == 0 {
		t.Errorf("b vs a: want subset+intersects, got %s", c)
	}
	if c := a.Compare(a); c != SetEqual|SetSubset|SetSuperset|SetIntersects {
		t.Errorf("a vs a: want equal+subset+superset+intersects, got %s", c)
	}

	disjoint, _ := ParseSet("net_raw")
	if c := a.Compare(disjoint); c != SetDisjoint {
		t.Errorf("disjoint sets: want disjoint, got %s", c)
	}

	// Unknown bits participate: an extra unknown bit prevents equality
	// and can never be treated as already granted.
	withUnknown, _ := ParseSet("chown, kill, cap_63")
	withoutUnknown, _ := ParseSet("chown, kill")
	if withUnknown.Equal(withoutUnknown) {
		t.Error("sets differing only by an unknown bit must not compare equal")
	}
	if withoutUnknown.Contains(withUnknown) {
		t.Error("a set without the unknown bit must not contain one that has it")
	}
}

// TestCompareSetOrderingAndFormat makes sure comparison and formatting use
// the same canonical ordering as parsing.
func TestCanonicalOrdering(t *testing.T) {
	inputs := []string{
		"cap_63, cap_0, sys_admin, cap_42, net_raw",
		"cap_0, net_raw, cap_42, sys_admin, cap_63",
	}
	var prev string
	for i, in := range inputs {
		s, err := ParseSet(in)
		if err != nil {
			t.Fatal(err)
		}
		got := s.String()
		if i > 0 && got != prev {
			t.Errorf("canonical form differs for equivalent inputs: %q vs %q", prev, got)
		}
		prev = got
	}
	if want := "chown, net_raw, sys_admin, cap_42, cap_63"; prev != want {
		t.Errorf("canonical String: want %q, got %q", want, prev)
	}
	s, err := NewSet(Cap(0), CAP_SYS_ADMIN, Cap(42), maxCap)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.String(), "chown, sys_admin, cap_42, cap_63"; got != want {
		t.Errorf("canonical String: want %q, got %q", want, got)
	}
}

func TestSetContains(t *testing.T) {
	full, _ := NewSet(CAP_CHOWN, CAP_KILL, Cap(42))
	part, _ := NewSet(CAP_CHOWN, Cap(42))
	if !full.Contains(part) {
		t.Error("full should contain part")
	}
	if part.Contains(full) {
		t.Error("part should not contain full")
	}
	if !part.SubsetOf(full) {
		t.Error("part.SubsetOf(full) should be true")
	}
}

func TestSetLen(t *testing.T) {
	s, _ := ParseSet("chown, kill, cap_42, cap_63")
	if s.Len() != 4 {
		t.Errorf("Len: want 4, got %d", s.Len())
	}
	var empty Set
	if empty.Len() != 0 {
		t.Errorf("empty Len: want 0, got %d", empty.Len())
	}
}

func TestSetComparisonString(t *testing.T) {
	c := SetEqual | SetSubset | SetSuperset | SetIntersects
	if got, want := c.String(), "equal+subset+superset+intersects"; got != want {
		t.Errorf("SetComparison.String: want %q, got %q", want, got)
	}
	if got := SetComparison(0).String(); got != "incomparable" {
		t.Errorf("zero comparison: want incomparable, got %q", got)
	}
}

func TestSetGetOutOfRange(t *testing.T) {
	var s Set
	for _, c := range []Cap{-1, 64, 100} {
		if s.Get(c) {
			t.Errorf("Get(%d): out-of-range cap must never be present", c)
		}
	}
}

func TestListKnownStable(t *testing.T) {
	known := ListKnown()
	if len(known) == 0 || known[0] != CAP_CHOWN || known[len(known)-1] != CAP_CHECKPOINT_RESTORE {
		t.Errorf("ListKnown changed shape: %v", known)
	}
	for i := 1; i < len(known); i++ {
		if known[i] <= known[i-1] {
			t.Errorf("ListKnown not strictly ascending at %d: %v", i, known)
		}
	}
}

func TestExampleRoundTripStable(t *testing.T) {
	// Repeated parse/format must converge on the first canonical form.
	in := "cap_42, sys_admin, chown, cap_42"
	if _, err := ParseSet(in); err == nil {
		t.Fatal("duplicate input should be rejected")
	}
	in = "cap_42, sys_admin, chown"
	s, err := ParseSet(in)
	if err != nil {
		t.Fatal(err)
	}
	first := s.String()
	for range 5 {
		s, err = ParseSet(s.String())
		if err != nil {
			t.Fatal(err)
		}
		if s.String() != first {
			t.Fatalf("round trip not stable: %q changed to %q", first, s.String())
		}
	}
}
