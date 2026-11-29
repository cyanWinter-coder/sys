package mountinfo

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Sentinel errors describing why a mount table transaction was rolled back
// to its previous valid snapshot. Callers can use errors.Is to inspect the
// reason recorded on the commit token.
var (
	// ErrInvalidPathEscape is returned when a mountinfo field that uses
	// backslash-octal escapes (root, mount point, filesystem type, mount
	// source) contains a backslash that does not start a valid \NNN escape
	// sequence. Such a field cannot be decoded consistently, so any filter
	// result derived from it is discarded instead of being committed.
	ErrInvalidPathEscape = fmt.Errorf("mountinfo: invalid backslash escape in path field")

	// ErrMountOrderInconsistent is returned when the parsed mount table
	// fails the mount-order integrity check: the parent links (field 2) of
	// the entries form a cycle, meaning no consistent mount tree can be
	// built. A single dangling root, whose parent is not part of the table,
	// is normal and never triggers this error.
	ErrMountOrderInconsistent = fmt.Errorf("mountinfo: mount order is inconsistent (cyclic parent chain)")
)

// GetMountsFromReader retrieves a list of mounts from the
// reader provided, with an optional filter applied (use nil
// for no filter). This can be useful in tests or benchmarks
// that provide fake mountinfo data, or when a source other
// than /proc/thread-self/mountinfo needs to be read from.
//
// The whole read -> parse -> filter cycle is a single transaction: entries
// are staged on a commit token, and only published when the entire table
// has been parsed and validated. If parsing fails, an escaped path field
// cannot be decoded, or the mount order is inconsistent, no partial result
// is ever returned.
//
// This function is Linux-specific.
func GetMountsFromReader(r io.Reader, filter FilterFunc) ([]*Info, error) {
	return getMountsFromReader(r, filter, nil)
}

// GetMountsFromReaderContext is GetMountsFromReader with an explicit commit
// token bound through ctx. Filters (or helper work they spawn) can retrieve
// the token with TokenFromContext and observe Invalidate; once the token is
// invalidated, the parser stops staging entries and the staged result is not
// written back, even if a filter finishes late.
//
// This function is Linux-specific.
func GetMountsFromReaderContext(ctx context.Context, r io.Reader, filter FilterFunc) ([]*Info, error) {
	token := TokenFromContext(ctx)
	return getMountsFromReader(r, filter, token)
}

func getMountsFromReader(r io.Reader, filter FilterFunc, token *CommitToken) ([]*Info, error) {
	// Single-commit semantics: entries are accumulated here and returned
	// only after the whole table has been parsed and validated. Any error or
	// token invalidation returns nil, so a partial table can never escape.
	s := bufio.NewScanner(r)
	out := []*Info{}
	// parentOf is built from every parsed entry (filtered or not) for the
	// mount-order check. It is allocated lazily, so a zero-entry read keeps
	// the same allocation profile as before.
	var parentOf map[int]int
	stop := false

	for s.Scan() {
		if token != nil && !token.Valid() {
			// Cancelled or rolled back upstream: stop and never write back.
			return nil, token.Reason()
		}

		/*
		   See http://man7.org/linux/man-pages/man5/proc.5.html

		   36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
		   (1)(2)(3)   (4)   (5)      (6)      (7)   (8) (9)   (10)         (11)

		   (1) mount ID:  unique identifier of the mount (may be reused after umount)
		   (2) parent ID:  ID of parent (or of self for the top of the mount tree)
		   (3) major:minor:  value of st_dev for files on filesystem
		   (4) root:  root of the mount within the filesystem
		   (5) mount point:  mount point relative to the process's root
		   (6) mount options:  per mount options
		   (7) optional fields:  zero or more fields of the form "tag[:value]"
		   (8) separator:  marks the end of the optional fields
		   (9) filesystem type:  name filesystem of the form "type[.subtype]"
		   (10) mount source:  filesystem specific information or "none"
		   (11) super options:  per super block options

		   In other words, we have:
		    * 6 mandatory fields	(1)..(6)
		    * 0 or more optional fields	(7)
		    * a separator field		(8)
		    * 3 mandatory fields	(9)..(11)
		*/
		info, err := parseMountinfoLine(s.Text())
		if err != nil {
			return nil, err
		}
		if parentOf == nil {
			parentOf = make(map[int]int)
		}
		// A mount ID may be reused; keep the first occurrence, exactly as
		// validateMountOrder documents.
		if _, seen := parentOf[info.ID]; !seen {
			parentOf[info.ID] = info.Parent
		}

		// Run the filter after parsing all fields. When a commit token is in
		// play, an invalidation before or after the filter suppresses the
		// write-back, so a late filter result can never be committed.
		if filter != nil {
			var skip bool
			skip, stop = filter(info)
			if token != nil && !token.Valid() {
				return nil, token.Reason()
			}
			if skip {
				continue
			}
		}

		out = append(out, info)
		if stop {
			break
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}
	if err := validateMountOrder(parentOf); err != nil {
		return nil, err
	}
	return out, nil
}

// parseMountinfoLine parses a single mountinfo line into an Info struct,
// validating the escaped path fields as it decodes them.
func parseMountinfoLine(text string) (*Info, error) {
	fields := strings.Split(text, " ")
	numFields := len(fields)
	if numFields < 10 {
		// should be at least 10 fields
		return nil, fmt.Errorf("parsing '%s' failed: not enough fields (%d)", text, numFields)
	}

	// separator field
	sepIdx := numFields - 4
	// In Linux <= 3.9 mounting a cifs with spaces in a share
	// name (like "//srv/My Docs") _may_ end up having a space
	// in the last field of mountinfo (like "unc=//serv/My Docs").
	// Since kernel 3.10-rc1, cifs option "unc=" is ignored,
	// so spaces should not appear.
	//
	// Check for a separator, and work around the spaces bug
	for fields[sepIdx] != "-" {
		sepIdx--
		if sepIdx == 5 {
			return nil, fmt.Errorf("parsing '%s' failed: missing - separator", text)
		}
	}

	major, minor, ok := strings.Cut(fields[2], ":")
	if !ok {
		return nil, fmt.Errorf("parsing '%s' failed: unexpected major:minor pair %s", text, fields[2])
	}

	// Fields (4), (5), (9) and (10) are path-like and escaped by the kernel.
	// Decode and validate them in one pass; a malformed escape aborts the
	// whole read instead of yielding a silently corrupted path.
	root, err := unescapePathField(fields[3])
	if err != nil {
		return nil, fmt.Errorf("parsing '%s' failed: %w", text, err)
	}
	mountpoint, err := unescapePathField(fields[4])
	if err != nil {
		return nil, fmt.Errorf("parsing '%s' failed: %w", text, err)
	}
	fsType, err := unescapePathField(fields[sepIdx+1])
	if err != nil {
		return nil, fmt.Errorf("parsing '%s' failed: %w", text, err)
	}
	source, err := unescapePathField(fields[sepIdx+2])
	if err != nil {
		return nil, fmt.Errorf("parsing '%s' failed: %w", text, err)
	}

	return &Info{
		ID:         toInt(fields[0]),
		Parent:     toInt(fields[1]),
		Major:      toInt(major),
		Minor:      toInt(minor),
		Root:       root,
		Mountpoint: mountpoint,
		Options:    fields[5],
		Optional:   strings.Join(fields[6:sepIdx], " "), // zero or more optional fields
		FSType:     fsType,
		Source:     source,
		VFSOptions: fields[sepIdx+3],
	}, nil
}

// unescapePathField decodes a raw mountinfo path field while validating its
// backslash escapes. Every backslash must begin a valid \NNN octal escape
// (a backslash followed by three octal digits 0..7, value at most 177).
// Any other backslash usage (truncated escape, non-octal digits, oversized
// value) makes the field undecodable and is reported as
// ErrInvalidPathEscape, because the loose unescape helper would otherwise
// keep the malformed sequence verbatim and filter results would diverge.
//
// Fields without a backslash are returned untouched, so the overwhelmingly
// common plain path costs nothing beyond a byte scan already done by the
// caller's field splitting.
func unescapePathField(raw string) (string, error) {
	if strings.IndexByte(raw, '\\') == -1 {
		return raw, nil
	}

	buf := make([]byte, len(raw))
	bufLen := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' {
			if i+3 >= len(raw) ||
				(raw[i+1] != '0' && raw[i+1] != '1') ||
				raw[i+2] < '0' || raw[i+2] > '7' ||
				raw[i+3] < '0' || raw[i+3] > '7' {
				return "", ErrInvalidPathEscape
			}
			c = (raw[i+1]-'0')<<6 | (raw[i+2]-'0')<<3 | (raw[i+3] - '0')
			i += 3
		}
		buf[bufLen] = c
		bufLen++
	}
	return string(buf[:bufLen]), nil
}

// validateMountOrder enforces the mount-tree invariant on the parsed table.
// parentOf maps each mount ID to its parent (first occurrence wins, because
// mount IDs may be reused). The table is not in topological order, so
// out-of-order parents are tolerated; what cannot happen in a consistent
// snapshot is a cycle in the parent chain. A parent ID absent from the table
// denotes a tree root and is allowed.
//
// The DFS color is encoded in-place in the single parentOf map (parent IDs
// are always non-negative): a non-negative value is an unvisited node
// holding its parent, grayNode marks a node on the current walk, blackNode a
// fully explored one. This keeps the check to one map and a stack instead of
// two maps, so a normal read only carries scratch state that is freed the
// moment the function returns.
func validateMountOrder(parentOf map[int]int) error {
	const (
		grayNode  = -1 // currently on the DFS stack
		blackNode = -2 // fully explored
	)

	type frame struct {
		id, parent int
	}
	for start := range parentOf {
		if parentOf[start] < 0 {
			continue // already explored (black) or being explored (gray)
		}
		stack := []frame{{id: start, parent: parentOf[start]}}
		parentOf[start] = grayNode
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			id, parent := top.id, top.parent

			if parent == id {
				// A self-parented namespace root: the chain ends here.
				parentOf[id] = blackNode
				stack = stack[:len(stack)-1]
				continue
			}
			color, ok := parentOf[parent]
			if !ok {
				// Parent is not part of the table: a tree root.
				parentOf[id] = blackNode
				stack = stack[:len(stack)-1]
				continue
			}
			switch {
			case color == grayNode:
				return ErrMountOrderInconsistent
			case color == blackNode:
				parentOf[id] = blackNode
				stack = stack[:len(stack)-1]
			default:
				// Parent is an unvisited (white) node carrying its parent.
				parentOf[parent] = grayNode
				stack = append(stack, frame{id: parent, parent: color})
			}
		}
	}
	return nil
}

var (
	haveProcThreadSelf     bool
	haveProcThreadSelfOnce sync.Once
)

func parseMountTable(filter FilterFunc) ([]*Info, error) {
	return parseMountTableWithToken(nil, filter)
}

// parseMountTableWithToken opens the process' mountinfo and runs the
// token-aware read pipeline against it. When token is non-nil and becomes
// invalid while the file is being opened or scanned, the attempt aborts
// without writing any staged entry back.
func parseMountTableWithToken(token *CommitToken, filter FilterFunc) (entries []*Info, err error) {
	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}

	haveProcThreadSelfOnce.Do(func() {
		_, err := os.Stat("/proc/thread-self/mountinfo")
		haveProcThreadSelf = err == nil
	})

	// We need to lock ourselves to the current OS thread in order to make sure
	// that the thread referenced by /proc/thread-self stays alive until we
	// finish parsing the file.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var f *os.File
	if haveProcThreadSelf {
		f, err = os.Open("/proc/thread-self/mountinfo")
	} else {
		// On pre-3.17 kernels (such as CentOS 7), we don't have
		// /proc/thread-self/ so we need to manually construct
		// /proc/self/task/<tid>/ as a fallback.
		f, err = os.Open("/proc/self/task/" + strconv.Itoa(unix.Gettid()) + "/mountinfo")
		if os.IsNotExist(err) {
			// If /proc/self/task/... failed, it means that our active pid
			// namespace doesn't match the pid namespace of the /proc mount. In
			// this case we just have to make do with /proc/self, since there
			// is no other way of figuring out our tid in a parent pid
			// namespace on pre-3.17 kernels.
			f, err = os.Open("/proc/self/mountinfo")
		}
	}
	if err != nil {
		if token != nil {
			token.Invalidate(err)
		}
		return nil, err
	}
	defer f.Close()

	if token != nil && !token.Valid() {
		return nil, token.Reason()
	}
	return getMountsFromReader(f, filter, token)
}

// PidMountInfo retrieves the list of mounts from a given process' mount
// namespace. Unless there is a need to get mounts from a mount namespace
// different from that of a calling process, use GetMounts.
//
// This function is Linux-specific.
//
// Deprecated: this will be removed before v1; use GetMountsFromReader with
// opened /proc/<pid>/mountinfo as an argument instead.
func PidMountInfo(pid int) ([]*Info, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return GetMountsFromReader(f, nil)
}

// Some characters in some mountinfo fields may be escaped using a backslash
// followed by a three octal digits of the character's ASCII code \NNN, where
// N is 0-7, for example:
//
//	space              -- as \040
//	tab (aka \t)       -- as \011
//	newline (aka \n)   -- as \012
//	backslash (aka \\) -- as \134
//	hash (aka #)       -- as \043
//
// This function converts all such escape sequences back to ASCII, and returns
// the unescaped string. Malformed sequences are left untouched on purpose;
// the parser uses unescapePathField instead, which rejects such fields so an
// undecodable entry aborts the read rather than yielding a corrupt path.
func unescape(path string) string {
	// Try to avoid copying.
	if strings.IndexByte(path, '\\') == -1 {
		return path
	}

	// The following code is UTF-8 transparent as it only looks for some
	// specific characters (backslash and 0..7) with values less than
	// utf8.RuneSelf, and everything else is passed through as is.
	buf := make([]byte, len(path))
	bufLen := 0
	for i := 0; i < len(path); i++ {
		c := path[i]
		// Look for \NNN, i.e. a backslash followed by three octal
		// digits. Maximum value is 177 (equals utf8.RuneSelf-1).
		if c == '\\' && i+3 < len(path) &&
			(path[i+1] == '0' || path[i+1] == '1') &&
			(path[i+2] >= '0' && path[i+2] <= '7') &&
			(path[i+3] >= '0' && path[i+3] <= '7') {
			// Convert from ASCII to numeric values.
			c1 := path[i+1] - '0'
			c2 := path[i+2] - '0'
			c3 := path[i+3] - '0'
			// Each octal digit is three bits, thus the shift value.
			c = c1<<6 | c2<<3 | c3
			// We read three extra bytes of input.
			i += 3
		}
		buf[bufLen] = c
		bufLen++
	}

	return string(buf[:bufLen])
}

// toInt converts a string to an int, and ignores any numbers parsing errors,
// as there should not be any.
func toInt(s string) int {
	i, _ := strconv.Atoi(s)
	return i
}
