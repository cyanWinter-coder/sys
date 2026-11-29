// Copyright 2026 The Capability Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package capability

import (
	"errors"
	"testing"
)

// TestCapsV3SetCapabilities exercises the SetCapabilities implementation of
// capsV3, including unknown bits and parse failures.
func TestCapsV3SetCapabilities(t *testing.T) {
	var c capsV3
	var sc SetCapabilities = &c

	// Parse a set mixing known and unknown capabilities, out of order.
	if err := sc.ParseSet(PERMITTED, "cap_42, chown, kill"); err != nil {
		t.Fatalf("ParseSet: %v", err)
	}
	got := sc.SetOf(PERMITTED)
	if got.Len() != 3 || !got.Get(CAP_CHOWN) || !got.Get(CAP_KILL) || !got.Get(Cap(42)) {
		t.Fatalf("SetOf after ParseSet = %v", got.List())
	}
	// Other sets must be untouched.
	if !sc.SetOf(EFFECTIVE).Empty() || !sc.SetOf(BOUNDING).Empty() {
		t.Error("ParseSet modified a set it was not asked to")
	}

	// A failed parse must leave the existing state intact (no partial set).
	before := sc.SetOf(PERMITTED)
	if err := sc.ParseSet(PERMITTED, "chown, bogus"); err == nil {
		t.Error("ParseSet with an unknown name: want error, got nil")
	}
	if !sc.SetOf(PERMITTED).Equal(before) {
		t.Error("failed ParseSet must not change existing state")
	}
	if err := sc.ParseSet(PERMITTED, "chown, 64"); !errors.Is(err, ErrInvalidCap) {
		t.Errorf("ParseSet out-of-range: want ErrInvalidCap, got %v", err)
	}
	if !sc.SetOf(PERMITTED).Equal(before) {
		t.Error("out-of-range ParseSet must not change existing state")
	}

	// Compare uses the normalized representation.
	want, err := ParseSet("chown, kill, cap_42")
	if err != nil {
		t.Fatal(err)
	}
	if cmp := sc.CompareSet(PERMITTED, want); cmp&SetEqual == 0 {
		t.Errorf("CompareSet: want equal, got %s", cmp)
	}
	strict, _ := ParseSet("chown, kill")
	if cmp := sc.CompareSet(PERMITTED, strict); cmp&SetSuperset == 0 {
		t.Errorf("CompareSet: want superset, got %s", cmp)
	}

	// Round trip through the legacy stringer keeps unknown bits.
	if s := sc.StringCap(PERMITTED); s != "chown, kill, cap_42" {
		t.Errorf("StringCap: want %q, got %q", "chown, kill, cap_42", s)
	}
}

func TestCapIndex(t *testing.T) {
	for _, tc := range []struct {
		c        Cap
		wantWord uint
		wantBit  uint
		ok       bool
	}{
		{CAP_CHOWN, 0, 0, true},
		{Cap(31), 0, 31, true},
		{Cap(32), 1, 0, true},
		{maxCap, 1, 31, true},
		{-1, 0, 0, false},
		{64, 0, 0, false},
		{100, 0, 0, false},
	} {
		word, bit, ok := capIndex(tc.c)
		if ok != tc.ok || (ok && (word != tc.wantWord || bit != tc.wantBit)) {
			t.Errorf("capIndex(%d) = (%d, %d, %v), want (%d, %d, %v)",
				tc.c, word, bit, ok, tc.wantWord, tc.wantBit, tc.ok)
		}
	}
}

func TestCapsV3SetsTwoWords(t *testing.T) {
	var c capsV3
	var sc SetCapabilities = &c

	// A valid set spanning both 32-bit words round-trips exactly.
	s, err := NewSet(CAP_CHOWN, CAP_SETFCAP, Cap(32), maxCap)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Sets(BOUNDING, s); err != nil {
		t.Fatalf("Sets: %v", err)
	}
	if !sc.SetOf(BOUNDING).Equal(s) {
		t.Errorf("Sets/SetOf round trip mismatch: %v", sc.SetOf(BOUNDING).List())
	}
}

// TestCapsV3OutOfRangeIndex guards against the historical word-index
// overflow: a Cap value outside 0..63 must not wrap into a valid word and
// report or set an unrelated bit.
func TestCapsV3OutOfRangeIndex(t *testing.T) {
	var c capsV3
	c.Fill(CAPS | BOUNDS | AMBS)

	for _, bad := range []Cap{-1, 64, 65, 100, 1 << 31} {
		for _, which := range []CapType{EFFECTIVE, PERMITTED, INHERITABLE, BOUNDING, AMBIENT} {
			if c.Get(which, bad) {
				t.Errorf("Get(%s, %d): out-of-range cap must be absent", which, bad)
			}
			// Set/Unset must not panic and must not move any bit.
			before := c.SetOf(which)
			c.Set(which, bad)
			c.Unset(which, bad)
			if !c.SetOf(which).Equal(before) {
				t.Errorf("Set/Unset(%s, %d) changed state", which, bad)
			}
		}
	}
}

func TestCapsFileSetCapabilities(t *testing.T) {
	c := &capsFile{}
	c.data.version = 2
	var sc SetCapabilities = c

	s, err := ParseSet("chown, cap_42, cap_63")
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Sets(PERMITTED, s); err != nil {
		t.Fatalf("Sets: %v", err)
	}
	if !sc.SetOf(PERMITTED).Equal(s) {
		t.Errorf("file Sets/SetOf round trip mismatch: %v", sc.SetOf(PERMITTED).List())
	}
	// EFFECTIVE/INHERITABLE stay empty, and unknown bits survive StringCap.
	if !sc.SetOf(EFFECTIVE).Empty() {
		t.Error("EFFECTIVE should be empty")
	}
	if got, want := sc.StringCap(PERMITTED), "chown, cap_42, cap_63"; got != want {
		t.Errorf("StringCap: want %q, got %q", want, got)
	}

	// Failed parse leaves state untouched.
	before := sc.SetOf(PERMITTED)
	if err := sc.ParseSet(PERMITTED, "chown, duplicate, chown"); err == nil {
		t.Error("ParseSet duplicate: want error")
	}
	if !sc.SetOf(PERMITTED).Equal(before) {
		t.Error("failed ParseSet changed file capability state")
	}
}

func TestCapsFileV1IgnoresHighWord(t *testing.T) {
	c := &capsFile{}
	c.data.version = 1
	// High-word capabilities cannot be represented in a v1 xattr.
	c.Set(PERMITTED, CAP_CHOWN, Cap(32), maxCap)
	if c.Get(PERMITTED, Cap(32)) || c.Get(PERMITTED, maxCap) {
		t.Error("v1 xattr must not store high-word capabilities")
	}
	if !c.Get(PERMITTED, CAP_CHOWN) {
		t.Error("v1 xattr should still store low-word capabilities")
	}
}

// TestInterfaceSatisfaction proves both concrete types implement the
// extended interface while still satisfying the legacy one.
func TestInterfaceSatisfaction(t *testing.T) {
	var _ Capabilities = (*capsV3)(nil)
	var _ Capabilities = (*capsFile)(nil)
	var _ SetCapabilities = (*capsV3)(nil)
	var _ SetCapabilities = (*capsFile)(nil)
}
