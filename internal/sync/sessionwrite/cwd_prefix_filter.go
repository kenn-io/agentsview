package sessionwrite

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// cwdPrefixFilter gates session ingestion on the session working
// directory. An empty filter allows everything. A non-empty filter
// allows only sessions whose cwd equals a configured prefix or lives
// underneath one; sessions without a recorded cwd are rejected
// because they cannot be attributed to any workspace.
//
// Prefixes and cwds are lexically cleaned before matching and the
// path boundary is the local OS separator. The filter only ever sees
// local paths (remote sync does not apply it), so local filesystem
// semantics are the correct ones: on POSIX a backslash is an ordinary
// filename character, not a boundary, and a cwd like "/a/b/../c" is
// resolved to "/a/c" rather than prefix-matching "/a/b".
type cwdPrefixFilter struct {
	Prefixes []string
}

// NewCwdPrefixFilter normalizes the configured prefixes: entries are
// trimmed, blank entries are dropped, and each remaining entry is
// cleaned with filepath.Clean so "/a/b/" and "/a/b" behave
// identically and ".." components cannot linger in a prefix.
func NewCwdPrefixFilter(prefixes []string) cwdPrefixFilter {
	normalized := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		normalized = append(normalized, filepath.Clean(p))
	}
	return cwdPrefixFilter{Prefixes: normalized}
}

func (f cwdPrefixFilter) Empty() bool {
	return len(f.Prefixes) == 0
}

// Allows reports whether a session with the given cwd may be
// ingested. Matching is path-boundary aware: prefix "/a/b" matches
// "/a/b" and "/a/b/c" but not "/a/bc".
func (f cwdPrefixFilter) Allows(cwd string) bool {
	if f.Empty() {
		return true
	}
	if cwd == "" {
		return false
	}
	for _, prefix := range f.Prefixes {
		rel, err := filepath.Rel(prefix, cwd)
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func applySourceCwdResolution(
	s *db.Session, resolution parser.SourceCwdResolution,
	storedCwd string, storedOK bool,
) {
	switch resolution.State {
	case parser.SourceCwdResolved:
		s.Cwd = resolution.Path
	case parser.SourceCwdNone, parser.SourceCwdAmbiguous,
		parser.SourceCwdRemote:
		s.Cwd = ""
	case parser.SourceCwdUnavailable:
		if storedOK && storedCwd != "" {
			s.Cwd = storedCwd
		}
	case parser.SourceCwdUnspecified:
		// This source does not override the parsed working directory.
	}
}
