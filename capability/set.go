// Copyright 2026 The Capability Authors.
// Copyright 2013 Suryandaru Triandana <syndtr@gmail.com>
// All rights reserved.
//
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package capability

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

// maxCap is the highest capability which can be represented by the kernel
// capability ABI v3 (two 32-bit words per set).
const maxCap = Cap(63)

// ErrInvalidCap is returned when a capability value is outside the range
// representable by the kernel capability ABI (0..[maxCap]).
var ErrInvalidCap = errors.New("invalid capability")

// ErrEmptySet is returned when an empty or whitespace-only string is parsed
// as a capability set.
var ErrEmptySet = errors.New("empty capability set")

// nameToCap maps canonical capability names (as returned by [Cap.String])
// to their [Cap] values. It is the inverse of [Cap.String] for known
// capabilities.
var nameToCap = func() map[string]Cap {
	m := make(map[string]Cap, len(list()))
	for _, c := range list() {
		m[c.String()] = c
	}
	return m
}()

// knownCaps is the set of capabilities this package has names for. Other,
// representable bits (future capabilities added by newer kernels) are
// tracked as unknown rather than being mistaken for granted, named ones.
var knownCaps = func() map[Cap]struct{} {
	m := make(map[Cap]struct{}, len(list()))
	for _, c := range list() {
		m[c] = struct{}{}
	}
	return m
}()

// isKnown reports whether c is a capability known to this package.
func isKnown(c Cap) bool {
	_, ok := knownCaps[c]
	return ok
}

// Set is an unordered set of capabilities, backed by the two 32-bit words
// of the kernel capability ABI v3. It can hold every currently defined
// capability bit as well as future, yet unknown bits (up to [maxCap]);
// unknown bits are never treated as known/granted capabilities.
//
// The zero value is an empty set, ready to use.
type Set struct {
	lo, hi uint32
}

// NewSet creates a [Set] from the given capabilities. It returns an error
// instead of a partially populated set if any value is out of the
// representable range or if the same capability is listed more than once.
func NewSet(caps ...Cap) (Set, error) {
	var s Set
	for _, c := range caps {
		if c < 0 || c > maxCap {
			return Set{}, fmt.Errorf("%w: %d", ErrInvalidCap, c)
		}
		if s.Get(c) {
			return Set{}, fmt.Errorf("duplicate capability: %s", c)
		}
		s.set(c)
	}
	return s, nil
}

// Get reports whether c is present in the set. Values outside the
// representable range are never considered present.
func (s Set) Get(c Cap) bool {
	if c < 0 || c > maxCap {
		return false
	}
	if c < 32 {
		return s.lo&(1<<uint(c)) != 0
	}
	return s.hi&(1<<uint(c-32)) != 0
}

// set adds c without validation; callers must ensure 0 <= c <= [maxCap].
func (s *Set) set(c Cap) {
	if c < 32 {
		s.lo |= 1 << uint(c)
	} else {
		s.hi |= 1 << uint(c-32)
	}
}

// Add adds c to the set. It returns an error wrapping [ErrInvalidCap] if c
// is outside the representable range, or an error if c is already present.
func (s *Set) Add(c Cap) error {
	if c < 0 || c > maxCap {
		return fmt.Errorf("%w: %d", ErrInvalidCap, c)
	}
	if s.Get(c) {
		return fmt.Errorf("duplicate capability: %s", c)
	}
	s.set(c)
	return nil
}

// Delete removes c from the set. It returns an error wrapping
// [ErrInvalidCap] if c is outside the representable range; removing a
// capability the set does not contain is not an error.
func (s *Set) Delete(c Cap) error {
	if c < 0 || c > maxCap {
		return fmt.Errorf("%w: %d", ErrInvalidCap, c)
	}
	if c < 32 {
		s.lo &^= 1 << uint(c)
	} else {
		s.hi &^= 1 << uint(c-32)
	}
	return nil
}

// Empty reports whether the set contains no capabilities.
func (s Set) Empty() bool {
	return s.lo == 0 && s.hi == 0
}

// Len returns the number of capabilities in the set, including unknown bits.
func (s Set) Len() int {
	return bits.OnesCount32(s.lo) + bits.OnesCount32(s.hi)
}

// List returns the capabilities in the set in canonical (ascending numeric)
// order. Unknown bits are returned as their numeric [Cap] value, and so are
// indistinguishable from known ones to the caller other than by name; use
// [Set.Known] to get only capabilities this package recognizes.
func (s Set) List() []Cap {
	caps := make([]Cap, 0, s.Len())
	for i := Cap(0); i <= maxCap; i++ {
		if s.Get(i) {
			caps = append(caps, i)
		}
	}
	return caps
}

// Known returns the subset of capabilities in s that are known to this
// package, in canonical (ascending numeric) order. Unknown bits are
// excluded rather than reported under a made-up identity.
func (s Set) Known() []Cap {
	return slices.DeleteFunc(s.List(), func(c Cap) bool {
		return !isKnown(c)
	})
}

// Equal reports whether s and other contain exactly the same bits,
// including unknown bits.
func (s Set) Equal(other Set) bool {
	return s.lo == other.lo && s.hi == other.hi
}

// Contains reports whether all capabilities in other are present in s.
func (s Set) Contains(other Set) bool {
	return s.lo&other.lo == other.lo && s.hi&other.hi == other.hi
}

// SubsetOf reports whether every capability in s is present in other.
// It is the reverse of [Set.Contains].
func (s Set) SubsetOf(other Set) bool {
	return other.Contains(s)
}

// Overlaps reports whether s and other share at least one capability.
func (s Set) Overlaps(other Set) bool {
	return s.lo&other.lo != 0 || s.hi&other.hi != 0
}

// SetComparison describes how two capability sets relate to each other.
// For unequal sets exactly one of [SetSubset] or [SetSuperset] is set (or
// neither, when they only partially overlap); equal sets carry
// [SetEqual] together with both [SetSubset] and [SetSuperset]. Any of
// these is combined with [SetIntersects] when the sets share a bit, or
// with [SetDisjoint] when they share none (two empty sets are both equal
// and disjoint).
type SetComparison uint8

const (
	// SetEqual means the two sets contain exactly the same bits.
	SetEqual SetComparison = 1 << iota
	// SetSubset means every bit of the first set is in the second.
	SetSubset
	// SetSuperset means every bit of the second set is in the first.
	SetSuperset
	// SetIntersects means the two sets share at least one bit.
	SetIntersects
	// SetDisjoint means the two sets share no bit.
	SetDisjoint
)

// String renders the comparison as a "+"-joined list of flag names,
// in a fixed order independent of the compared sets.
func (c SetComparison) String() string {
	if c == 0 {
		return "incomparable"
	}
	names := make([]string, 0, 4)
	for _, f := range []struct {
		bit  SetComparison
		name string
	}{
		{SetEqual, "equal"},
		{SetSubset, "subset"},
		{SetSuperset, "superset"},
		{SetIntersects, "intersects"},
		{SetDisjoint, "disjoint"},
	} {
		if c&f.bit != 0 {
			names = append(names, f.name)
		}
	}
	return strings.Join(names, "+")
}

// compareSets returns the relationship between a and b. Both arguments are
// compared on their raw bits, so unknown bits are handled exactly like
// known ones and can never widen a grant.
func compareSets(a, b Set) SetComparison {
	var c SetComparison
	switch {
	case a.Equal(b):
		c = SetEqual | SetSubset | SetSuperset
	case a.SubsetOf(b):
		c = SetSubset
	case b.SubsetOf(a):
		c = SetSuperset
	}
	if a.Overlaps(b) {
		c |= SetIntersects
	} else {
		c |= SetDisjoint
	}
	return c
}

// Compare reports how s relates to other, using the same normalized bit
// representation as [Set.Equal] and [Set.Contains]. Unknown bits
// participate in the comparison and can therefore never widen a grant.
func (s Set) Compare(other Set) SetComparison {
	return compareSets(s, other)
}

// String renders the set in canonical order (ascending capability number),
// joining capability names with ", ". Known capabilities use their Linux
// names and unknown bits use the "cap_<number>" form, so no bit is silently
// dropped and [ParseSet] recovers an equal [Set]. An empty set formats as
// the empty string.
func (s Set) String() string {
	names := make([]string, 0, s.Len())
	for _, c := range s.List() {
		names = append(names, c.String())
	}
	return strings.Join(names, ", ")
}

// ParseCap parses a single capability specification. Accepted forms are:
//   - a Linux capability name, with ("cap_chown") or without ("chown")
//     the "cap_" prefix;
//   - a decimal capability number ("0"), optionally prefixed ("cap_0");
//   - a hexadecimal ("0x1f") or octal ("0o7") number.
//
// An unknown number within the representable range is accepted and returned
// as its numeric [Cap] value (its name renders as "cap_<number>"); a value
// outside the range returns an error wrapping [ErrInvalidCap].
func ParseCap(s string) (Cap, error) {
	if s == "" {
		return 0, fmt.Errorf("%w: empty name", ErrInvalidCap)
	}
	// Numeric forms, including the prefixed "cap_42" one. Validate the
	// unsigned value against maxCap *before* converting to the signed Cap
	// type, so huge inputs cannot wrap around the range check.
	parseNum := func(text string) (Cap, bool) {
		n, err := strconv.ParseUint(text, 0, 64)
		if err != nil || n > uint64(maxCap) {
			return 0, false
		}
		return Cap(n), true
	}
	if c, ok := parseNum(s); ok {
		return c, nil
	}
	name := strings.TrimPrefix(s, "cap_")
	if c, ok := parseNum(name); ok {
		return c, nil
	}
	// A numeric-looking value that failed the range check (rather than a
	// name) reports the out-of-range number explicitly.
	if _, err := strconv.ParseUint(name, 0, 64); err == nil {
		return 0, fmt.Errorf("%w: %s", ErrInvalidCap, s)
	}
	if c, ok := nameToCap[name]; ok {
		return c, nil
	}
	return 0, fmt.Errorf("%w: %q", ErrInvalidCap, s)
}

// ParseSet parses a comma-separated list of capability specifications (see
// [ParseCap]) into a [Set].
//
// An empty or whitespace-only string returns an error wrapping
// [ErrEmptySet]. Duplicate entries, unknown names, and values outside the
// representable range return an error wrapping [ErrInvalidCap], and no
// partially built set is returned.
func ParseSet(s string) (Set, error) {
	if strings.TrimSpace(s) == "" {
		return Set{}, ErrEmptySet
	}

	var set Set
	for idx, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return Set{}, fmt.Errorf("%w: empty entry at position %d", ErrInvalidCap, idx)
		}
		c, err := ParseCap(item)
		if err != nil {
			return Set{}, fmt.Errorf("entry at position %d: %w", idx, err)
		}
		if set.Get(c) {
			return Set{}, fmt.Errorf("%w: duplicate capability %q at position %d", ErrInvalidCap, item, idx)
		}
		set.set(c)
	}
	return set, nil
}
