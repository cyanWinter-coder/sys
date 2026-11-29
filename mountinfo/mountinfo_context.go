package mountinfo

import "context"

// commitTokenKey carries a CommitToken through the context handed to
// token-aware filters. It is an unexported, unique type so callers can never
// collide with their own context keys.
type commitTokenKey struct{}

// ContextWithCommitToken returns a copy of ctx carrying token, so the mount
// table parser and every filter invoked for the same read share one commit
// token. Filters retrieve it with TokenFromContext.
func ContextWithCommitToken(ctx context.Context, token *CommitToken) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, commitTokenKey{}, token)
}

// TokenFromContext returns the CommitToken bound to ctx, or nil if the
// context carries none. A filter uses the token to check whether the read
// it belongs to is still committable before doing expensive work or writing
// anything back.
func TokenFromContext(ctx context.Context) *CommitToken {
	if ctx == nil {
		return nil
	}
	token, _ := ctx.Value(commitTokenKey{}).(*CommitToken)
	return token
}

// bindFilter wraps filter with the transaction's commit token: the filter
// only runs while the token is valid, and if it (or work it spawned)
// observes invalidation, its result is treated as skipped. This guarantees a
// result can never be written back once its token is invalid. A nil filter
// and a nil token pass through unchanged.
func bindFilter(ctx context.Context, filter FilterFunc) FilterFunc {
	if filter == nil {
		return nil
	}
	token := TokenFromContext(ctx)
	if token == nil {
		return filter
	}
	return func(info *Info) (skip, stop bool) {
		if !token.Valid() {
			// The read was cancelled or rolled back; never accept a
			// result produced on its behalf.
			return true, false
		}
		skip, stop = filter(info)
		if !token.Valid() {
			return true, stop
		}
		return skip, stop
	}
}
