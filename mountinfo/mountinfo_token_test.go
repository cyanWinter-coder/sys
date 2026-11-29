//go:build linux

package mountinfo

import (
	"context"
	"errors"
	"testing"
)

func TestCommitTokenInvalidateOnce(t *testing.T) {
	token := NewCommitToken()
	if !token.Valid() {
		t.Fatal("fresh token should be valid")
	}
	if token.Reason() != nil {
		t.Fatal("fresh token should have no reason")
	}

	errBoom := errors.New("boom")
	token.Invalidate(errBoom)
	if token.Valid() {
		t.Fatal("token should be invalid after Invalidate")
	}
	if !errors.Is(token.Reason(), errBoom) {
		t.Fatalf("reason = %v, want %v", token.Reason(), errBoom)
	}

	// Idempotent: a second invalidation with a different reason must not
	// change the recorded reason, and must never reactivate the token.
	token.Invalidate(errors.New("another reason"))
	if token.Valid() {
		t.Fatal("token must never become valid again")
	}
	if !errors.Is(token.Reason(), errBoom) {
		t.Fatalf("reason changed to %v, want first reason %v", token.Reason(), errBoom)
	}

	// A nil reason is replaced by the package sentinel.
	t2 := NewCommitToken()
	t2.Invalidate(nil)
	if !errors.Is(t2.Reason(), ErrCommitTokenInvalid) {
		t.Fatalf("nil reason should map to %v, got %v", ErrCommitTokenInvalid, t2.Reason())
	}
}

func TestCommitTokenDone(t *testing.T) {
	token := NewCommitToken()
	select {
	case <-token.Done():
		t.Fatal("Done should not be closed on a valid token")
	default:
	}
	token.Invalidate(errors.New("stop"))
	select {
	case <-token.Done():
	default:
		t.Fatal("Done should be closed after invalidation")
	}
}

func TestSnapshotCloneIsDeep(t *testing.T) {
	original := newSnapshot([]*Info{{ID: 1, Mountpoint: "/a"}})
	cp := original.clone()
	cp.entries[0].Mountpoint = "/mutated"
	if original.entries[0].Mountpoint != "/a" {
		t.Fatal("mutating a clone must not affect the original snapshot")
	}
	var nilSnap *snapshot
	if nilSnap.clone() != nil {
		t.Fatal("cloning a nil snapshot pointer should yield nil")
	}
}

func TestBindFilterRespectsToken(t *testing.T) {
	token := NewCommitToken()
	ctx := ContextWithCommitToken(context.Background(), token)
	if got := TokenFromContext(ctx); got != token {
		t.Fatal("TokenFromContext should return the bound token")
	}
	if TokenFromContext(nil) != nil {
		t.Fatal("nil context should yield nil token")
	}

	called := 0
	base := func(*Info) (bool, bool) {
		called++
		return false, false
	}
	bound := bindFilter(ctx, base)

	if skip, _ := bound(&Info{}); skip {
		t.Fatal("filter should run while token is valid")
	}
	if called != 1 {
		t.Fatalf("base filter called %d times, want 1", called)
	}

	token.Invalidate(errors.New("cancelled"))
	skip, stop := bound(&Info{})
	if !skip || stop {
		t.Fatalf("invalid token should force skip,keep-going, got skip=%v stop=%v", skip, stop)
	}
	if called != 1 {
		t.Fatal("base filter must not run after the token is invalidated")
	}

	// A nil filter and a context without a token pass through unchanged.
	if bindFilter(ctx, nil) != nil {
		t.Fatal("nil filter should stay nil")
	}
	if f := bindFilter(context.Background(), base); f == nil {
		t.Fatal("filter without a token context should pass through")
	}
}

func TestUnescapePathFieldStrict(t *testing.T) {
	// Plain fields are returned as-is.
	got, err := unescapePathField("/proc")
	if err != nil || got != "/proc" {
		t.Fatalf("plain field: got %q, %v", got, err)
	}

	// Valid escapes decode exactly like the loose unescape helper.
	decoded, err := unescapePathField(`/a\040b/\134c\011d`)
	if err != nil {
		t.Fatalf("valid escapes: %v", err)
	}
	if want := "/a b/\\c\td"; decoded != want {
		t.Fatalf("decoded = %q, want %q", decoded, want)
	}

	// Any malformed escape is an error rather than a silently kept sequence.
	for _, bad := range []string{`/a\04`, `/a\04x`, `/a\`, `/a\x`, `/a\222`} {
		if _, err := unescapePathField(bad); !errors.Is(err, ErrInvalidPathEscape) {
			t.Errorf("input %q: err = %v, want ErrInvalidPathEscape", bad, err)
		}
	}
}
