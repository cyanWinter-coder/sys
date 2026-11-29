//go:build linux

package mountinfo

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

const goodMountinfo = `15 1 0:3 / /proc rw,nosuid,nodev,noexec,relatime shared:5 - proc proc rw
16 15 0:14 / /sys rw,nosuid,nodev,noexec,relatime shared:6 - sysfs sysfs rw
17 1 0:5 / /dev rw,nosuid shared:2 - devtmpfs devtmpfs rw
`

func TestSingleCommitAllOrNothing(t *testing.T) {
	// A malformed line in the middle of the table must not return the
	// entries parsed before it: read -> parse -> filter commits once.
	bad := goodMountinfo + "this line does not have enough fields\n"
	entries, err := GetMountsFromReader(bytes.NewBufferString(bad), nil)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
	if entries != nil {
		t.Fatalf("expected no partial result, got %d entries", len(entries))
	}
}

func TestInvalidPathEscapeRollsBack(t *testing.T) {
	cases := []struct {
		name  string
		entry string
	}{
		{"truncated escape in mountpoint", `251 1 0:1 / /mnt/point\04 rw - ext4 /dev/sda1 rw`},
		{"non-octal digit in escape", `251 1 0:1 / /mnt/point\04x rw - ext4 /dev/sda1 rw`},
		{"bare backslash", `251 1 0:1 / /mnt/point\ rw - ext4 /dev/sda1 rw`},
		{"bad escape in source", `251 1 0:1 / /mnt/point rw - ext4 /dev/sda\1 rw`},
		{"bad escape in root", `251 1 0:1 /root\2 /mnt/point rw - ext4 /dev/sda1 rw`},
		{"bad escape in fstype", `251 1 0:1 / /mnt/point rw - ext\40 /dev/sda1 rw`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			entries, err := GetMountsFromReader(bytes.NewBufferString(tc.entry), nil)
			if !errors.Is(err, ErrInvalidPathEscape) {
				t.Fatalf("err = %v, want ErrInvalidPathEscape", err)
			}
			if entries != nil {
				t.Fatalf("rolled-back read must return nil entries, got %d", len(entries))
			}
		})
	}
}

func TestValidEscapesStillAccepted(t *testing.T) {
	// Escapes that decode to space/tab/newline/backslash must keep working.
	entry := `251 1 0:1 /a\040b /mnt/p\011oint rw - ext4 /dev/sda\1341 rw,data\012x`
	entries, err := GetMountsFromReader(bytes.NewBufferString(entry), nil)
	if err != nil {
		t.Fatalf("valid escapes should parse: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	got := entries[0]
	if got.Root != "/a b" || got.Mountpoint != "/mnt/p\toint" || got.Source != "/dev/sda\\1" {
		t.Fatalf("unescaping mismatch: %+v", got)
	}
}

func TestMountOrderCycleRollsBack(t *testing.T) {
	// 10 -> 11 -> 12 -> 10 forms a parent chain with no root.
	cyclic := strings.Join([]string{
		`10 11 0:1 / /a rw - ext4 /dev/sda1 rw`,
		`11 12 0:2 / /b rw - ext4 /dev/sda2 rw`,
		`12 10 0:3 / /c rw - ext4 /dev/sda3 rw`,
	}, "\n") + "\n"

	entries, err := GetMountsFromReader(bytes.NewBufferString(cyclic), nil)
	if !errors.Is(err, ErrMountOrderInconsistent) {
		t.Fatalf("err = %v, want ErrMountOrderInconsistent", err)
	}
	if entries != nil {
		t.Fatalf("cyclic table must not commit, got %d entries", len(entries))
	}
}

func TestMountOrderToleratesDanglingRootAndReuse(t *testing.T) {
	// A single dangling root (parent 1 absent) and a reused mount ID are
	// both properties of real kernel tables and must be accepted.
	table := strings.Join([]string{
		`15 1 0:3 / /proc rw - proc proc rw`,      // parent 1 not in table: root
		`31 15 0:5 / /a rw - tmpfs tmpfs rw`,      // ID 31 ...
		`31 15 0:6 / /b rw - cifs //srv/share rw`, // ... reused after umount
		`16 15 0:7 / /c rw - sysfs sysfs rw`,      // parent appears later-ish, still resolvable
	}, "\n") + "\n"

	entries, err := GetMountsFromReader(bytes.NewBufferString(table), nil)
	if err != nil {
		t.Fatalf("dangling root and reused ID should be accepted: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(entries))
	}
}

func TestInvalidatedTokenBlocksWriteBack(t *testing.T) {
	token := NewCommitToken()
	ctx := ContextWithCommitToken(context.Background(), token)

	// Invalidate before parsing even starts: nothing can be committed.
	token.Invalidate(errors.New("cancelled upstream"))
	entries, err := GetMountsFromReaderContext(ctx, bytes.NewBufferString(goodMountinfo), nil)
	if !errors.Is(err, ErrCommitTokenInvalid) && err == nil {
		t.Fatalf("expected invalidation error, got %v", err)
	}
	if entries != nil {
		t.Fatalf("invalidated token must block write-back, got %d entries", len(entries))
	}
}

func TestLateFilterResponseIsIdempotent(t *testing.T) {
	token := NewCommitToken()
	ctx := ContextWithCommitToken(context.Background(), token)

	var sawInvalid bool
	filter := func(*Info) (skip, stop bool) {
		if !token.Valid() {
			sawInvalid = true
		}
		return false, false
	}

	// Invalidate from inside the very first filter invocation: the parser
	// must abort and never stage the remaining entries.
	invoked := 0
	racingFilter := func(info *Info) (bool, bool) {
		invoked++
		if invoked == 1 {
			token.Invalidate(errors.New("rolled back mid-scan"))
		}
		return filter(info)
	}

	entries, err := GetMountsFromReaderContext(ctx, bytes.NewBufferString(goodMountinfo), racingFilter)
	if err == nil {
		t.Fatal("expected an error after mid-scan invalidation")
	}
	if entries != nil {
		t.Fatalf("late/racing results must not be written back, got %d", len(entries))
	}
	if !sawInvalid {
		t.Fatal("a subsequent filter call should observe the invalid token")
	}
	if token.Valid() {
		t.Fatal("cancelled token must never be reactivated")
	}
}

func TestFilterSeesSharedToken(t *testing.T) {
	token := NewCommitToken()
	ctx := ContextWithCommitToken(context.Background(), token)

	var observed *CommitToken
	filter := func(*Info) (bool, bool) {
		observed = TokenFromContext(ctx)
		return true, false
	}
	if _, err := GetMountsFromReaderContext(ctx, bytes.NewBufferString(goodMountinfo), filter); err != nil {
		t.Fatal(err)
	}
	if observed != token {
		t.Fatal("filter should observe the same commit token as the parser")
	}
}
