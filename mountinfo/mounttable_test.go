package mountinfo

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeSource is a deterministic MountTableReader: it returns scripted
// results per attempt and records how each attempt's token evolved, so tests
// can assert retries use fresh tokens and cancelled tokens never revive.
type fakeSource struct {
	mu        sync.Mutex
	results   []sourceResult
	calls     int
	tokenSeen []*CommitToken
}

type sourceResult struct {
	entries []*Info
	err     error
}

func (f *fakeSource) read(token *CommitToken, filter FilterFunc) ([]*Info, error) {
	f.mu.Lock()
	idx := f.calls
	f.calls++
	f.tokenSeen = append(f.tokenSeen, token)
	res := f.results[idx%len(f.results)]
	f.mu.Unlock()

	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}
	if res.err != nil {
		if token != nil {
			token.Invalidate(res.err)
		}
		return nil, res.err
	}
	return res.entries, nil
}

func newFakeTable(t *testing.T, results []sourceResult, cfg MountTableConfig) (*MountTable, *fakeSource) {
	t.Helper()
	src := &fakeSource{results: results}
	cfg.Reader = src.read
	mt := NewMountTable(&cfg)
	t.Cleanup(func() { mt.Close() })
	return mt, src
}

func TestMountTableRefreshCommitsSnapshot(t *testing.T) {
	want := []*Info{{ID: 1, Mountpoint: "/a"}, {ID: 2, Mountpoint: "/b"}}
	mt, src := newFakeTable(t, []sourceResult{{entries: want}}, MountTableConfig{})

	got, err := mt.Refresh()
	if err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(got))
	}
	if src.calls != 1 {
		t.Fatalf("expected 1 source call, got %d", src.calls)
	}
	if mt.LastReason() != nil {
		t.Fatalf("clean refresh should clear reason, got %v", mt.LastReason())
	}

	// Snapshot returns an independent copy.
	snap := mt.Snapshot()
	snap[0].Mountpoint = "/mutated"
	if mt.Snapshot()[0].Mountpoint != "/a" {
		t.Fatal("Snapshot must return a copy, not the retained slice")
	}
}

func TestMountTableRollbackKeepsPreviousSnapshotAndReason(t *testing.T) {
	good := []*Info{{ID: 1, Mountpoint: "/good"}}
	boom := errors.New("escaped path undecodable")

	mt, src := newFakeTable(t,
		[]sourceResult{
			{entries: good},
			{err: boom},
			{err: boom},
		},
		MountTableConfig{MaxRetries: 1})

	if _, err := mt.Refresh(); err != nil {
		t.Fatalf("initial refresh failed: %v", err)
	}

	// Second refresh fails on both attempts: previous snapshot is retained
	// and the reason is observable.
	got, err := mt.Refresh()
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if len(got) != 1 || got[0].Mountpoint != "/good" {
		t.Fatalf("rollback should serve previous snapshot, got %+v", got)
	}
	if !errors.Is(mt.LastReason(), boom) {
		t.Fatalf("LastReason = %v, want %v", mt.LastReason(), boom)
	}
	if len(mt.Snapshot()) != 1 {
		t.Fatal("retained snapshot must survive a failed refresh")
	}
	if src.calls != 3 {
		t.Fatalf("expected 3 source calls (1 ok + 2 failed), got %d", src.calls)
	}
}

func TestMountTableRetryUsesFreshToken(t *testing.T) {
	good := []*Info{{ID: 1, Mountpoint: "/recovered"}}
	transient := errors.New("transient inconsistency")

	mt, src := newFakeTable(t,
		[]sourceResult{
			{err: transient},
			{entries: good},
		},
		MountTableConfig{MaxRetries: 2})

	got, err := mt.Refresh()
	if err != nil {
		t.Fatalf("retry should eventually succeed: %v", err)
	}
	if len(got) != 1 || got[0].Mountpoint != "/recovered" {
		t.Fatalf("unexpected committed entries: %+v", got)
	}
	if src.calls != 2 {
		t.Fatalf("expected 2 attempts, got %d", src.calls)
	}
	if src.tokenSeen[0] == src.tokenSeen[1] {
		t.Fatal("each attempt must get a distinct commit token")
	}
	if src.tokenSeen[0].Valid() {
		t.Fatal("the failed attempt's token must stay invalid forever")
	}
	if !src.tokenSeen[1].Valid() {
		t.Fatal("the successful attempt's token should have been valid at commit")
	}
}

func TestMountTableCancelledTokenCannotBeReactivated(t *testing.T) {
	var captured *CommitToken
	blocker := func(token *CommitToken, _ FilterFunc) ([]*Info, error) {
		captured = token
		token.Invalidate(errors.New("cancelled"))
		return nil, token.Reason()
	}
	cfg := MountTableConfig{MaxRetries: 1, Reader: blocker}
	mt := NewMountTable(&cfg)
	t.Cleanup(func() { mt.Close() })

	if _, err := mt.Refresh(); err == nil {
		t.Fatal("a fully cancelled refresh should report an error")
	}
	first := captured
	if first.Valid() {
		t.Fatal("cancelled token must be invalid")
	}

	// No path may re-arm the same token.
	first.Invalidate(errors.New("late"))
	if first.Valid() {
		t.Fatal("re-invalidating must never reactivate a token")
	}
}

func TestMountTableLateResponseRejected(t *testing.T) {
	// A source that returns a result even though its token was invalidated
	// externally must have that result refused at commit time.
	cheating := func(token *CommitToken, _ FilterFunc) ([]*Info, error) {
		token.Invalidate(errors.New("rolled back"))
		// Deliberately ignore the invalidation and hand back entries.
		return []*Info{{ID: 99, Mountpoint: "/late"}}, nil
	}
	cfg := MountTableConfig{Reader: cheating}
	mt := NewMountTable(&cfg)
	t.Cleanup(func() { mt.Close() })

	got, err := mt.Refresh()
	if err == nil {
		t.Fatal("a late result under an invalid token must not commit cleanly")
	}
	if got != nil {
		t.Fatalf("no snapshot should be published, got %+v", got)
	}
	if mt.Snapshot() != nil {
		t.Fatal("retained snapshot must remain empty after a rejected late write")
	}
}

func TestMountTableCloseIdempotent(t *testing.T) {
	mt, _ := newFakeTable(t,
		[]sourceResult{{entries: []*Info{{ID: 1}}}}, MountTableConfig{})

	if _, err := mt.Refresh(); err != nil {
		t.Fatal(err)
	}
	if err := mt.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	// Repeated and concurrent closes must be safe.
	if err := mt.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = mt.Close()
		}()
	}
	wg.Wait()

	if !mt.Closed() {
		t.Fatal("Closed should report true after Close")
	}
	if _, err := mt.Refresh(); !errors.Is(err, ErrCommitTokenInvalid) {
		t.Fatalf("refresh after close = %v, want %v", err, ErrCommitTokenInvalid)
	}
	// The last committed snapshot stays readable after Close.
	if snap := mt.Snapshot(); len(snap) != 1 || snap[0].ID != 1 {
		t.Fatalf("snapshot should survive Close, got %+v", snap)
	}
}

func TestMountTableTimeoutInvalidatesAndCleansTimer(t *testing.T) {
	release := make(chan struct{})
	slow := func(token *CommitToken, _ FilterFunc) ([]*Info, error) {
		// Mimic a blocked read that only checks the token after the timer
		// fires.
		select {
		case <-release:
		case <-token.Done():
		}
		if !token.Valid() {
			return nil, token.Reason()
		}
		return []*Info{{ID: 1}}, nil
	}
	cfg := MountTableConfig{
		Reader:     slow,
		Timeout:    20 * time.Millisecond,
		MaxRetries: 1,
	}
	mt := NewMountTable(&cfg)

	_, err := mt.Refresh()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if mt.Snapshot() != nil {
		t.Fatal("a timed-out refresh must not publish a snapshot")
	}

	// No goroutine/timer should linger: a second refresh with a fast source
	// and a long timeout completes normally, proving prior timers stopped.
	close(release)
	mt.cfg.Reader = func(_ *CommitToken, _ FilterFunc) ([]*Info, error) {
		return []*Info{{ID: 2, Mountpoint: "/ok"}}, nil
	}
	got, err := mt.Refresh()
	if err != nil {
		t.Fatalf("recovery refresh failed: %v", err)
	}
	if got[0].Mountpoint != "/ok" {
		t.Fatalf("unexpected recovery entries: %+v", got)
	}
	mt.Close()

	// Give any stray timer a chance to fire; nothing should panic or mutate
	// state.
	time.Sleep(40 * time.Millisecond)
}

func TestMountTableZeroConfigNeedsNoExtraState(t *testing.T) {
	// The zero-value config path must work and a MountTable built without a
	// refresh holds no snapshot and no reason.
	mt := NewMountTable(nil)
	t.Cleanup(func() { mt.Close() })
	if mt.Snapshot() != nil {
		t.Fatal("a fresh MountTable should have no snapshot")
	}
	if mt.LastReason() != nil {
		t.Fatal("a fresh MountTable should have no rollback reason")
	}
	if mt.Closed() {
		t.Fatal("a fresh MountTable should not be closed")
	}
}
