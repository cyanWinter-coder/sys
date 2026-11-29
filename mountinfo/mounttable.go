package mountinfo

import (
	"context"
	"sync"
	"time"
)

// MountTableReader is the source a MountTable reads the raw mount table
// from. It receives the attempt's commit token (which may be nil) and the
// token-aware filter, and must obey the single-commit contract: once the
// token is invalidated it must not write results back. A production
// implementation normally leaves this nil and uses the platform default
// source; it exists mainly to inject deterministic sources in tests.
type MountTableReader func(token *CommitToken, filter FilterFunc) ([]*Info, error)

// timerHandle abstracts a one-shot timer so every timer created by a refresh
// attempt has a matching stop, including on platforms without a real
// deadline source.
type timerHandle interface {
	stop()
}

// startTimer fires fn once after d. The returned handle's stop is always
// safe to call and must be invoked when the owning attempt ends.
func startTimer(d time.Duration, fn func()) timerHandle {
	t := time.AfterFunc(d, fn)
	return realTimer{t}
}

type realTimer struct{ t *time.Timer }

func (r realTimer) stop() {
	if r.t != nil {
		r.t.Stop()
	}
}

// noopTimer is returned when no timeout is configured so callers can
// unconditionally call stop.
type noopTimer struct{}

func (noopTimer) stop() {}

// MountTableConfig configures a MountTable. The zero value is valid and
// keeps the historical behavior exactly: read on demand from the
// platform's default source, no background work, no retries.
type MountTableConfig struct {
	// Filter, when non-nil, is applied to every parsed entry. It must be
	// deterministic: the same filter is reused on refresh and retry so the
	// retained snapshot and a refreshed one stay comparable.
	Filter FilterFunc

	// Reader overrides the platform's default mount table source. It is
	// mainly intended for tests. When nil, the platform mount table is used.
	Reader MountTableReader

	// MaxRetries is the number of additional attempts made when a read has
	// to be rolled back because of an invalid escape or inconsistent mount
	// order. Zero means a single attempt (no retry), matching the legacy
	// one-shot behavior. Each attempt uses a brand new commit token; a
	// cancelled attempt is never reactivated.
	MaxRetries int

	// Timeout, when positive, bounds a single refresh attempt. A timer is
	// created per attempt and always stopped when the attempt ends, so no
	// timer outlives a refresh or Close. Zero means no timeout.
	Timeout time.Duration
}

// MountTable maintains the last known good snapshot of a mount table and
// makes read -> parse -> filter a single-commit, retryable operation.
//
// On a successful refresh the whole parsed table is committed atomically.
// On failure (I/O error, undecodable escaped path, or inconsistent mount
// order) the transaction rolls back to the previous valid snapshot, records
// the reason (observable through Refresh and LastReason), and retries with a
// fresh commit token. If every attempt fails, the previous snapshot continues
// to be served rather than exposing a partial or torn table.
//
// A MountTable does not start any goroutine by itself. The zero value is not
// usable; construct one with NewMountTable.
type MountTable struct {
	cfg MountTableConfig

	mu       sync.RWMutex
	snapshot *snapshot // last known good snapshot; nil until first success
	reason   error     // reason of the most recent rollback, if any
	closed   bool

	closeOnce sync.Once
	done      chan struct{}
}

// NewMountTable creates a MountTable with the given configuration. A nil
// config yields the legacy, stateless-on-the-normal-path behavior with no
// retries, no timeout and no background activity.
func NewMountTable(cfg *MountTableConfig) *MountTable {
	mt := &MountTable{done: make(chan struct{})}
	if cfg != nil {
		mt.cfg = *cfg
	}
	return mt
}

// Snapshot returns the last successfully committed mount table. It returns
// nil before the first successful Refresh (and stays nil only then). The
// returned slice is a copy and safe for the caller to retain; MountTable
// never mutates it.
func (mt *MountTable) Snapshot() []*Info {
	mt.mu.RLock()
	defer mt.mu.RUnlock()
	return snapshotEntries(mt.snapshot)
}

// LastReason returns the reason of the most recent rollback, or nil if the
// last refresh committed cleanly. It is the observable explanation for why a
// refresh fell back to the previous snapshot.
func (mt *MountTable) LastReason() error {
	mt.mu.RLock()
	defer mt.mu.RUnlock()
	return mt.reason
}

// Closed reports whether Close has been called.
func (mt *MountTable) Closed() bool {
	select {
	case <-mt.done:
		return true
	default:
		return false
	}
}

// Close releases the MountTable. It is idempotent: it is safe to call
// concurrently and any number of times. After Close, Refresh fails with
// ErrCommitTokenInvalid, Snapshot keeps returning the last committed table,
// and every timer or temporary object owned by an in-flight attempt is
// terminated.
func (mt *MountTable) Close() error {
	mt.closeOnce.Do(func() {
		close(mt.done)
		mt.mu.Lock()
		mt.closed = true
		// Keep the last committed snapshot so reads after Close still see a
		// consistent table; only future refreshes are refused. Callers that
		// hold a copy from Snapshot are unaffected regardless because it is
		// deep-copied.
		mt.mu.Unlock()
	})
	return nil
}

// Refresh re-reads the mount table as one transaction and, on success,
// atomically replaces the retained snapshot.
//
// If the read fails or has to be rolled back (an undecodable escaped path or
// an inconsistent mount order), Refresh retries up to MaxRetries times with
// a brand new commit token each time. The failed attempt's token is
// invalidated forever, so its late results can never be written back. When
// all attempts fail, the previous valid snapshot is kept and served, and the
// last reason is returned (also available via LastReason).
//
// On a clean commit the returned slice is the new snapshot. After a rollback
// the returned slice is the previous, still valid snapshot (nil on the first
// failed refresh).
//
// This is platform-independent: the actual table source is the platform's
// parseMountTableWithToken, or the configured custom Reader.
func (mt *MountTable) Refresh() ([]*Info, error) {
	if mt.Closed() {
		return nil, ErrCommitTokenInvalid
	}

	// Serialize refreshes so two concurrent attempts can never interleave
	// their tokens or snapshots. Reads via Snapshot only take the RLock.
	mt.mu.Lock()
	defer mt.mu.Unlock()

	if mt.closed {
		return nil, ErrCommitTokenInvalid
	}

	previous := mt.snapshot
	var lastErr error

	for attempt := 0; attempt <= mt.cfg.MaxRetries; attempt++ {
		if mt.closed {
			mt.reason = ErrCommitTokenInvalid
			return snapshotEntries(previous), ErrCommitTokenInvalid
		}

		// Each attempt gets its own one-shot token. A rolled-back attempt
		// is never reactivated: the next iteration allocates a fresh token,
		// and the old one stays invalid forever.
		token := NewCommitToken()
		ctx, cancel := context.WithCancel(ContextWithCommitToken(context.Background(), token))

		// A timer, when configured, is owned by this attempt alone and is
		// always stopped before the attempt returns, so no timer (or its
		// closure) outlives the refresh or Close.
		timer := timerHandle(noopTimer{})
		if mt.cfg.Timeout > 0 {
			timer = startTimer(mt.cfg.Timeout, func() {
				token.Invalidate(context.DeadlineExceeded)
				cancel()
			})
		}

		entries, err := mt.readOnce(ctx, token)

		timer.stop()
		cancel()

		// Write-back gate: even if the source ignores an invalidation and
		// hands back entries, a result produced under an invalid (cancelled
		// or timed-out) token is never committed. This makes late responses
		// idempotent and impossible to reactivate.
		if err == nil && !token.Valid() {
			err = token.Reason()
			entries = nil
		}

		if err == nil {
			// Atomic single commit: replace the previous snapshot rather
			// than mutating it.
			mt.snapshot = newSnapshot(entries)
			mt.reason = nil
			return entries, nil
		}

		lastErr = err
		// Record the observable reason and guarantee the failed attempt
		// cannot be reactivated or write back a late result.
		token.Invalidate(err)
		mt.reason = err
	}

	// Every attempt failed: keep serving the last known good snapshot and
	// explain the rollback through the returned error and LastReason.
	return snapshotEntries(previous), lastErr
}

// readOnce performs a single token-guarded read. It never mutates the
// retained snapshot; on any error it returns without writing back.
func (mt *MountTable) readOnce(ctx context.Context, token *CommitToken) ([]*Info, error) {
	filter := bindFilter(ctx, mt.cfg.Filter)

	if mt.cfg.Reader != nil {
		// A custom source (typically a fake reader in tests). It receives
		// the token-aware filter and must obey the same single-commit
		// contract; the token is also passed for direct observation.
		return mt.cfg.Reader(token, filter)
	}
	return parseMountTableWithToken(token, filter)
}

func snapshotEntries(s *snapshot) []*Info {
	if s == nil {
		return nil
	}
	return s.clone().entries
}
