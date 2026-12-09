// Package worktree defines worktree mapping rules shared by TOML and the archive.
package worktree

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
)

const (
	LayoutExplicit         = "explicit"
	LayoutRepoDotWorktrees = "repo_dot_worktrees"
	LayoutPattern          = "pattern"
)

// RepoPlaceholder marks the path segment text that names the project.
const RepoPlaceholder = "{repo}"

// repoDotWorktreesPattern is the pattern equivalent of LayoutRepoDotWorktrees.
const repoDotWorktreesPattern = "{repo}.worktrees/*"

// Rule maps a path prefix to a fixed project name or to a project derived
// from the directories below the prefix.
type Rule struct {
	PathPrefix string `toml:"path_prefix"`
	Layout     string `toml:"layout"`
	Project    string `toml:"project"`
	Pattern    string `toml:"pattern"`
}

// Normalize validates a rule and returns its canonical form. A rule with a
// pattern and no layout uses LayoutPattern.
func (r Rule) Normalize() (Rule, error) {
	r.PathPrefix = NormalizePath(r.PathPrefix)
	if r.PathPrefix == "" || r.PathPrefix == "." {
		return Rule{}, errors.New("path_prefix is required")
	}
	r.Layout = strings.TrimSpace(r.Layout)
	r.Project = strings.TrimSpace(r.Project)
	r.Pattern = strings.TrimSpace(r.Pattern)
	if r.Layout == "" {
		r.Layout = LayoutExplicit
		if r.Pattern != "" {
			r.Layout = LayoutPattern
		}
	}
	switch r.Layout {
	case LayoutExplicit:
		if r.Project == "" {
			return Rule{}, errors.New("project is required")
		}
		r.Project = parser.NormalizeName(r.Project)
	case LayoutRepoDotWorktrees, LayoutPattern:
		if r.Project != "" {
			return Rule{}, fmt.Errorf("project must be empty for %s", r.Layout)
		}
	default:
		return Rule{}, fmt.Errorf("layout must be %s, %s, or %s",
			LayoutExplicit, LayoutRepoDotWorktrees, LayoutPattern)
	}
	if r.Layout != LayoutPattern {
		if r.Pattern != "" {
			return Rule{}, fmt.Errorf("pattern is only allowed for the %s layout", LayoutPattern)
		}
		return r, nil
	}
	pattern, err := NormalizePattern(r.Pattern)
	if err != nil {
		return Rule{}, err
	}
	r.Pattern = pattern
	return r, nil
}

// IsDynamicLayout reports whether a layout derives the project from the path.
func IsDynamicLayout(layout string) bool {
	return layout == LayoutRepoDotWorktrees || layout == LayoutPattern
}

// NormalizePattern validates a pattern relative to a rule's path prefix.
// Segments are separated by "/". Exactly one segment contains {repo}, which
// captures the project name. "*" matches one or more characters within a
// segment. Every other character is literal.
func NormalizePattern(pattern string) (string, error) {
	pattern = strings.Trim(strings.ReplaceAll(strings.TrimSpace(pattern), `\`, "/"), "/")
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	if strings.Count(pattern, RepoPlaceholder) != 1 {
		return "", fmt.Errorf("pattern must contain %s exactly once", RepoPlaceholder)
	}
	for segment := range strings.SplitSeq(pattern, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("pattern %q has an empty, . or .. segment", pattern)
		}
	}
	if strings.ContainsAny(strings.Replace(pattern, RepoPlaceholder, "", 1), "{}") {
		return "", fmt.Errorf("pattern %q: only %s may use braces", pattern, RepoPlaceholder)
	}
	// "*" matches within one folder, so "**" would not mean "any depth".
	if strings.Contains(pattern, "**") {
		return "", fmt.Errorf("pattern %q: ** is not supported; * already matches within one folder", pattern)
	}
	// Without a literal between them, the split between {repo} and a wildcard
	// would be arbitrary.
	if strings.Contains(pattern, "*"+RepoPlaceholder) || strings.Contains(pattern, RepoPlaceholder+"*") {
		return "", fmt.Errorf("pattern %q: separate %s from * with a literal character", pattern, RepoPlaceholder)
	}
	// With wildcards on both sides of {repo} in one folder, the first wildcard
	// would take as much as it can, so {repo} would not be the shortest match.
	for segment := range strings.SplitSeq(pattern, "/") {
		before, after, found := strings.Cut(segment, RepoPlaceholder)
		if found && strings.Contains(before, "*") && strings.Contains(after, "*") {
			return "", fmt.Errorf("pattern %q: use * on only one side of %s within a folder", pattern, RepoPlaceholder)
		}
	}
	return pattern, nil
}

var compiledPatterns sync.Map // pattern -> *regexp.Regexp

func compilePattern(pattern string) *regexp.Regexp {
	if re, ok := compiledPatterns.Load(pattern); ok {
		return re.(*regexp.Regexp)
	}
	var b strings.Builder
	b.WriteString("^")
	before, after, _ := strings.Cut(pattern, RepoPlaceholder)
	writeGlob(&b, before)
	// {repo} takes the shortest match, so "{repo}.*" splits at the first dot.
	b.WriteString("([^/]+?)")
	writeGlob(&b, after)
	b.WriteString("(?:/|$)")
	re := regexp.MustCompile(b.String())
	compiledPatterns.Store(pattern, re)
	return re
}

func writeGlob(b *strings.Builder, glob string) {
	for i, part := range strings.Split(glob, "*") {
		if i > 0 {
			b.WriteString("[^/]+")
		}
		b.WriteString(regexp.QuoteMeta(part))
	}
}

// ResolveProject returns the project a dynamic rule derives for cwd. The
// caller has already checked that cwd is below the prefix. A cwd matches when
// its leading directories under the prefix match the pattern; deeper
// directories inside the worktree match too.
func ResolveProject(prefix, layout, pattern, cwd string) (string, bool) {
	project, _, ok := ResolveProjectRoot(prefix, layout, pattern, cwd)
	return project, ok
}

// ResolveProjectRoot returns the derived project and the normalized matched
// worktree root directory for a dynamic rule matching cwd.
func ResolveProjectRoot(prefix, layout, pattern, cwd string) (string, string, bool) {
	switch layout {
	case LayoutRepoDotWorktrees:
		pattern = repoDotWorktreesPattern
	case LayoutPattern:
	default:
		return "", "", false
	}
	if pattern == "" {
		return "", "", false
	}
	prefix = NormalizePath(prefix)
	cwd = NormalizePath(cwd)
	base := strings.TrimSuffix(prefix, "/")
	rel, below := strings.CutPrefix(cwd, base+"/")
	if !below || rel == "" {
		return "", "", false
	}
	match := compilePattern(pattern).FindStringSubmatch(rel)
	if match == nil {
		return "", "", false
	}
	repo := strings.TrimSpace(match[1])
	if repo == "" {
		return "", "", false
	}
	matchedRel := strings.TrimSuffix(match[0], "/")
	return parser.NormalizeName(repo), base + "/" + matchedRel, true
}

// NormalizePath cleans recorded paths lexically, including drive and UNC roots
// from Windows sessions on other operating systems.
func NormalizePath(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, `\`, "/"))
	if value == "" {
		return ""
	}
	// Keep the volume outside path.Clean: only its rooted suffix can
	// consume "..", so a parent reference can never leave that volume.
	drive := value[0] | 0x20 // Match ASCII drive letters in either case.
	if len(value) >= 3 && drive >= 'a' && drive <= 'z' && value[1] == ':' && value[2] == '/' {
		return value[:2] + path.Clean(value[2:])
	}
	if unc, ok := strings.CutPrefix(value, "//"); ok {
		host, rest, _ := strings.Cut(unc, "/")
		share, subpath, _ := strings.Cut(strings.TrimLeft(rest, "/"), "/")
		if validUNCComponent(host) && validUNCComponent(share) {
			return "//" + host + "/" + share + path.Clean("/"+subpath)
		}
	}
	return path.Clean(value)
}

func validUNCComponent(value string) bool {
	return value != "" && value != "." && value != ".."
}
