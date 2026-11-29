package mountinfo

import (
	"errors"
	"sync"
)

// ErrCommitTokenInvalid is returned when a result produced under a mount
// table read is committed after the read's commit token has been
// invalidated (e.g. by a cancellation, a timeout, a rollback, or after the
// owner was closed). Such results must never be written back, because they
// no longer correspond to a committed mount table snapshot.
var ErrCommitTokenInvalid = errors.New("mountinfo: commit token is no longer valid")

// CommitToken is a validity token shared, for the duration of one mount
// table read, by the mount table parser and the filters running on its
// behalf (see TokenFromContext).
//
// A token starts its life valid and can be invalidated at most once; the
// state never flips back. A task whose token was invalidated (cancelled or
// superseded by a rollback) can therefore never be reactivated, and any
// late result it produces is rejected at the write-back gate instead of
// being committed.
//
// The zero value is not usable; create tokens with NewCommitToken. Reads
// that do not need cancellation (the common GetMounts/GetMountsFromReader
// calls) allocate no token at all.
type CommitToken struct {
	done   chan struct{}
	reason error
	once   sync.Once
}

// NewCommitToken returns a new, initially valid commit token.
func NewCommitToken() *CommitToken {
	return &CommitToken{done: make(chan struct{})}
}

// Invalidate marks the token invalid and records the observable reason.
// It is idempotent: retries and duplicate cancellations keep the first
// recorded reason and never flip the state back. A nil reason is replaced
// by ErrCommitTokenInvalid.
func (t *CommitToken) Invalidate(reason error) {
	if reason == nil {
		reason = ErrCommitTokenInvalid
	}
	t.once.Do(func() {
		t.reason = reason
		close(t.done)
	})
}

// Valid reports whether results produced under this token may still be
// committed.
func (t *CommitToken) Valid() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// Done returns a channel that is closed when the token is invalidated.
func (t *CommitToken) Done() <-chan struct{} {
	return t.done
}

// Reason returns the reason recorded at invalidation, or nil while the
// token is still valid.
func (t *CommitToken) Reason() error {
	return t.reason
}

// snapshot is an immutable point-in-time view of a parsed mount table. It is
// retained by a MountTable and replaced (never mutated) on a clean commit,
// so a rollback always has the previous valid table to fall back to.
type snapshot struct {
	entries []*Info
}

func newSnapshot(entries []*Info) *snapshot {
	return &snapshot{entries: entries}
}

// clone returns a deep copy of the snapshot, so handing entries out (or
// staging a retry) can never mutate the retained snapshot.
func (s *snapshot) clone() *snapshot {
	if s == nil {
		return nil
	}
	entries := make([]*Info, len(s.entries))
	for i, e := range s.entries {
		cp := *e
		entries[i] = &cp
	}
	return &snapshot{entries: entries}
}
