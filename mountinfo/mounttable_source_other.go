//go:build !linux

package mountinfo

// parseMountTableWithToken is the non-Linux counterpart of the Linux
// implementation: it guards the platform's parseMountTable with the commit
// token, so an invalidated (cancelled or rolled-back) attempt cannot return
// a result that would be written back.
func parseMountTableWithToken(token *CommitToken, filter FilterFunc) ([]*Info, error) {
	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}
	entries, err := parseMountTable(filter)
	if err != nil {
		if token != nil {
			token.Invalidate(err)
		}
		return nil, err
	}
	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}
	return entries, nil
}
