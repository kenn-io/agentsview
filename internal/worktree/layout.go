package worktree

import (
	"iter"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// PathLayoutKind classifies a recognized ephemeral worktree path layout.
type PathLayoutKind int

const (
	PathLayoutNone PathLayoutKind = iota
	// PathLayoutNested marks a worktree nested inside its parent repository
	// (<repo>/.claude/worktrees/<leaf>, <repo>/.worktrees/<leaf>).
	PathLayoutNested
	// PathLayoutContainer marks a worktree inside a per-repo sibling container
	// (such as .roborev/ci-worktrees/<repo>/<leaf> or <repo>.worktrees/<leaf>).
	PathLayoutContainer
	// PathLayoutOpaque marks an ephemeral worktree with no parent or shared
	// sibling container on disk (such as .codex/worktrees/<hash>/<repo>).
	PathLayoutOpaque
	// PathLayoutBarrier marks a temporary worktree directory that stops
	// ancestor Git discovery without sibling recovery
	// (bare .roborev/ci-worktrees/roborev-ci-<job>-<id>).
	PathLayoutBarrier
)

// PathLayoutMatch describes the deepest recognized ephemeral worktree layout
// matched by a path. All path fields use canonical slash separators.
type PathLayoutMatch struct {
	Kind         PathLayoutKind
	Root         string
	RepoRoot     string
	MarkerDir    string
	ContainerDir string
	Leaf         string
}

// NativeRoot converts Root to native OS path separators.
func (m PathLayoutMatch) NativeRoot() string {
	if m.Root == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(m.Root))
}

// NativeRepoRoot converts RepoRoot to native OS path separators.
func (m PathLayoutMatch) NativeRepoRoot() string {
	if m.RepoRoot == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(m.RepoRoot))
}

// NativeContainerDir converts ContainerDir to native OS path separators.
func (m PathLayoutMatch) NativeContainerDir() string {
	if m.ContainerDir == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(m.ContainerDir))
}

// MatchKnownLayout returns the deepest recognized ephemeral worktree layout
// matching rawPath, using canonical slash normalization.
func MatchKnownLayout(rawPath string) PathLayoutMatch {
	return matchKnownLayout(rawPath, true)
}

// MatchToolLayout returns the deepest tool-specific ephemeral worktree layout
// matching rawPath, excluding generic hosting-style paths such as
// worktrees/github.com/<owner>/<repo>/<leaf>.
func MatchToolLayout(rawPath string) PathLayoutMatch {
	return matchKnownLayout(rawPath, false)
}

func matchKnownLayout(rawPath string, includeGenericHost bool) PathLayoutMatch {
	p := NormalizePath(rawPath)
	if p == "" {
		return PathLayoutMatch{}
	}
	var best PathLayoutMatch
	consider := func(c PathLayoutMatch) {
		if len(c.Root) > len(best.Root) {
			best = c
		}
	}
	validSeg := func(s string) bool {
		return s != "" && s != "." && s != ".."
	}

	for _, relMarker := range []string{".claude/worktrees", ".worktrees"} {
		marker := "/" + relMarker + "/"
		for before, after := range slashMarkerSplits(p, marker) {
			if before == "" {
				continue
			}
			leaf, _, _ := strings.Cut(after, "/")
			if !validSeg(leaf) {
				continue
			}
			consider(PathLayoutMatch{
				Kind:      PathLayoutNested,
				Root:      before + marker + leaf,
				RepoRoot:  before,
				MarkerDir: relMarker,
				Leaf:      leaf,
			})
		}
	}

	for _, relMarker := range []string{
		".roborev/ci-worktrees",
		".superset/worktrees",
		"conductor/workspaces",
		".t3/worktrees",
		".t3code/worktrees",
	} {
		marker := "/" + relMarker + "/"
		for before, after := range slashMarkerSplits(p, marker) {
			repo, rest, hasLeaf := strings.Cut(after, "/")
			if !validSeg(repo) {
				continue
			}
			if relMarker == ".roborev/ci-worktrees" && parser.IsRoborevCIWorktreeLeaf(repo) {
				consider(PathLayoutMatch{
					Kind: PathLayoutBarrier,
					Root: before + marker + repo,
					Leaf: repo,
				})
				continue
			}
			if !hasLeaf {
				continue
			}
			leaf, _, _ := strings.Cut(rest, "/")
			if !validSeg(leaf) {
				continue
			}
			containerDir := before + marker + repo
			consider(PathLayoutMatch{
				Kind:         PathLayoutContainer,
				Root:         containerDir + "/" + leaf,
				ContainerDir: containerDir,
				Leaf:         leaf,
			})
		}
	}

	parts := strings.Split(p, "/")
	for i, part := range parts {
		if !strings.HasSuffix(part, ".worktrees") || part == ".worktrees" || i+1 >= len(parts) {
			continue
		}
		leaf := parts[i+1]
		if !validSeg(leaf) {
			continue
		}
		container := strings.Join(parts[:i+1], "/")
		if container == "" {
			continue
		}
		consider(PathLayoutMatch{
			Kind:         PathLayoutContainer,
			Root:         container + "/" + leaf,
			ContainerDir: container,
			Leaf:         leaf,
		})
	}

	codexMarker := "/.codex/worktrees/"
	for before, after := range slashMarkerSplits(p, codexMarker) {
		hash, rest, hasRepo := strings.Cut(after, "/")
		if !hasRepo || !validSeg(hash) {
			continue
		}
		repo, _, _ := strings.Cut(rest, "/")
		if !validSeg(repo) {
			continue
		}
		consider(PathLayoutMatch{
			Kind: PathLayoutOpaque,
			Root: before + codexMarker + hash + "/" + repo,
			Leaf: repo,
		})
	}

	if includeGenericHost {
		for _, relMarker := range []string{
			"worktrees/github/github.com",
			"worktrees/github.com",
		} {
			marker := "/" + relMarker + "/"
			for before, after := range slashMarkerSplits(p, marker) {
				seg := strings.Split(after, "/")
				if len(seg) >= 3 && validSeg(seg[0]) && validSeg(seg[1]) && validSeg(seg[2]) {
					consider(PathLayoutMatch{
						Kind: PathLayoutOpaque,
						Root: before + marker + seg[0] + "/" + seg[1] + "/" + seg[2],
						Leaf: seg[2],
					})
				}
			}
		}
	}

	return best
}

func slashMarkerSplits(p, marker string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for offset := 0; offset < len(p); {
			idx := strings.Index(p[offset:], marker)
			if idx < 0 {
				return
			}
			pos := offset + idx
			offset = pos + 1
			if !yield(p[:pos], p[pos+len(marker):]) {
				return
			}
		}
	}
}

// PathWithinRoot reports whether path equals root or lies beneath root,
// using canonical slash normalization.
func PathWithinRoot(path, root string) bool {
	p := NormalizePath(path)
	r := NormalizePath(root)
	if p == "" || r == "" {
		return false
	}
	if p == r {
		return true
	}
	return strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/")
}
