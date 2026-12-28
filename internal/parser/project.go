package parser

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/sync/singleflight"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/kit/consolewindow"
)

// OsStat and OsLstat are indirected through vars so tests can intercept
// stat calls from the git-root walker. Production code always uses os.Stat
// and os.Lstat via these bindings.
var (
	OsStat  = os.Stat
	OsLstat = os.Lstat
)

// errRefusedGitEntry marks a .git entry whose symlink target the
// protected-path policy refuses. Callers stop at the boundary without
// following the link.
var errRefusedGitEntry = errors.New(
	"git entry target refused by protected-path policy",
)

// statGitEntry types a .git entry without following a refused symlink: it
// Lstats first, and only follows (via OsStat) when the entry is not a link
// or its link target passes the gitfile-target guard. A refused link
// returns errRefusedGitEntry; info is non-nil exactly when err is nil.
func statGitEntry(gitPath string) (os.FileInfo, error) {
	info, err := OsLstat(gitPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return info, nil
	}
	if !ProbeGitfileTarget(gitPath) {
		return nil, errRefusedGitEntry
	}
	return OsStat(gitPath)
}

// allowProtectedPathProbes lets metadata discovery read recorded paths
// inside macOS TCC-protected locations. It is package-level
// because parsers extract project names deep inside per-format code with no
// engine context to consult. The zero value refuses those probes, so a
// process that never opts in cannot raise a consent prompt from parsing.
var allowProtectedPathProbes atomic.Bool

type filesystemProjectDiscoveryKey struct{}

// WithoutFilesystemProjectDiscovery limits project and skill attribution to
// transcript metadata and lexical path rules. Bounded importers use it so
// captured paths never trigger local Git discovery or skill frontmatter reads.
func WithoutFilesystemProjectDiscovery(ctx context.Context) context.Context {
	return context.WithValue(ctx, filesystemProjectDiscoveryKey{}, true)
}

func filesystemProjectDiscoveryDisabled(ctx context.Context) bool {
	disabled, _ := ctx.Value(filesystemProjectDiscoveryKey{}).(bool)
	return disabled
}

// SetAllowProtectedPathProbes sets whether metadata discovery may read
// macOS TCC-protected locations for Git roots and skill names. Wired from the
// scan_protected_paths config option by the sync engine.
func SetAllowProtectedPathProbes(allow bool) {
	allowProtectedPathProbes.Store(allow)
}

// ProbeGitRootForCwd and ProbeGitfileTarget are indirected through vars so
// tests can force the guards' decisions without building a real protected
// home layout.
var (
	ProbeGitRootForCwd = defaultProbeGitRootForCwd
	ProbeGitfileTarget = defaultProbeMetadataPath
)

// classifyProbePath classifies cleaned for the local process: real GOOS,
// real home directory. An unresolvable home leaves the protected checks
// vacuous rather than guessing at protected roots.
func classifyProbePath(cleaned string) export.LocalPathProbeClass {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return export.ClassifyLocalPathProbe(
		runtime.GOOS, home, cleaned, allowProtectedPathProbes.Load(),
	)
}

// automountCwdProbeAllowed decides whether an automount-classified cwd may
// enter the git-root walk. Canonical spelling alone is not clearance:
// alternate spellings were never examined by the autofs machinery, an exact
// namespace root has no first-level entry the probe could have vetted, a
// network home under /home still carries the user's own guarded folders,
// and for autofs-managed prefixes the first-level probe must actually have
// resolved — checked here explicitly (memoized, shared with
// isForeignOSPath) rather than assumed from call ordering.
func automountCwdProbeAllowed(cleaned string) bool {
	if !export.IsCanonicalAutomountNamespacePath(runtime.GOOS, cleaned) {
		return false
	}
	if !allowProtectedPathProbes.Load() {
		if home, err := os.UserHomeDir(); err == nil &&
			export.IsProtectedUserDataPath(runtime.GOOS, home, cleaned) {
			return false
		}
	}
	sep := string(filepath.Separator)
	for _, prefix := range autofsPrefixes {
		if cleaned+sep == prefix {
			return false
		}
		if strings.HasPrefix(cleaned, prefix) {
			return autofsFirstLevelResolves(prefix, cleaned)
		}
	}
	// The namespace is not autofs-managed on this host, so statting it
	// wakes nothing.
	return true
}

// defaultProbeMetadataPath reports whether a recorded skill path or Git
// metadata target may be read. Unlike the cwd guard, automount namespaces
// are refused outright: these paths never pass isForeignOSPath's
// resolved-autofs probe, so reading one would wake automountd unvetted.
func defaultProbeMetadataPath(cleaned string) bool {
	switch classifyProbePath(cleaned) {
	case export.LocalPathProbeAutomountNamespace:
		return false
	case export.LocalPathProbeProtectedUserData:
		return allowProtectedPathProbes.Load()
	case export.LocalPathProbeSafe:
		return true
	}
	return true
}

// defaultProbeGitRootForCwd reports whether the git-root walk may touch
// cleaned on disk. The walk stats every ancestor, reads .git file contents,
// and lists sibling directories — all attributed to the app bundle on
// macOS, so a cwd inside a TCC-protected folder would raise a
// consent prompt during passive parsing. The opt-in only lifts the
// protected-folder restriction; automounter namespaces stay refused because
// probing them wakes automountd regardless of any consent. An unresolvable
// home directory leaves the protected checks vacuous rather than guessing.
func defaultProbeGitRootForCwd(cleaned string) bool {
	switch classifyProbePath(cleaned) {
	case export.LocalPathProbeAutomountNamespace:
		return automountCwdProbeAllowed(filepath.Clean(cleaned))
	case export.LocalPathProbeProtectedUserData:
		return allowProtectedPathProbes.Load()
	case export.LocalPathProbeSafe:
		return true
	}
	return true
}

var projectMarkers = []string{
	"code", "projects", "repos", "src", "work", "dev",
}

var ignoredSystemDirs = map[string]bool{
	"users": true, "home": true, "var": true,
	"tmp": true, "private": true,
}

// NormalizeName converts dashes to underscores for consistent
// project name formatting.
func NormalizeName(s string) string {
	return strings.ReplaceAll(s, "-", "_")
}

// GetProjectName converts an encoded Claude project directory name
// to a clean project name. Claude encodes paths like
// /Users/alice/code/my-app as -Users-alice-code-my-app.
func GetProjectName(dirName string) string {
	if dirName == "" {
		return ""
	}

	if !strings.HasPrefix(dirName, "-") {
		return NormalizeName(dirName)
	}

	parts := strings.Split(dirName, "-")

	// Strategy 1: find a known project parent directory marker
	for _, marker := range projectMarkers {
		for i, part := range parts {
			if strings.EqualFold(part, marker) && i+1 < len(parts) {
				result := strings.Join(parts[i+1:], "-")
				if result != "" {
					return NormalizeName(result)
				}
			}
		}
	}

	// Strategy 2: use last non-system-directory component
	for _, v := range slices.Backward(parts) {
		if p := v; p != "" && !ignoredSystemDirs[strings.ToLower(p)] {
			return NormalizeName(p)
		}
	}

	return NormalizeName(dirName)
}

// ExtractProjectFromCwd extracts a project name from a working
// directory path. If cwd is inside a git repository (including
// linked worktrees), this returns the repository root directory
// name. Otherwise it falls back to the last path component.
func ExtractProjectFromCwd(cwd string) string {
	return ExtractProjectFromCwdWithBranch(cwd, "")
}

// ExtractProjectFromCwdWithBranch extracts a canonical project
// name from cwd and optionally git branch metadata. Branch is
// used as a fallback heuristic when the original worktree path no
// longer exists on disk.
func ExtractProjectFromCwdWithBranch(
	cwd, gitBranch string,
) string {
	return extractProjectFromCwdWithBranch(cwd, gitBranch)
}

// ExtractProjectFromCwdWithBranchContext extracts a canonical project name
// from cwd and optionally git branch metadata. A context created by
// WithoutFilesystemProjectDiscovery skips local Git-root discovery.
func ExtractProjectFromCwdWithBranchContext(
	ctx context.Context, cwd, gitBranch string,
) string {
	return extractProjectFromCwdWithBranchPolicy(
		ctx, cwd, gitBranch, !filesystemProjectDiscoveryDisabled(ctx),
	)
}

func extractProjectFromCwdWithBranch(
	cwd, gitBranch string,
) string {
	return extractProjectFromCwdWithBranchPolicy(
		context.Background(), cwd, gitBranch, true,
	)
}

func extractProjectFromCwdWithBranchPolicy(
	ctx context.Context, cwd, gitBranch string, discoverFilesystem bool,
) string {
	if cwd == "" {
		return ""
	}
	winPath := LooksLikeWindowsPath(cwd)
	norm := cwd
	if winPath {
		norm = strings.ReplaceAll(cwd, "\\", "/")
	}
	cleaned := filepath.Clean(norm)
	anchoredProject := projectFromAnchoredWorktreeLayout(cleaned)

	// Skip the git-root walk when the cwd cannot resolve to a
	// real local filesystem location. On macOS a bulk walk under
	// an unbacked autofs prefix cascades through automountd into
	// opendirectoryd (/usr/libexec/od_user_homes), so we probe
	// the prefix once before walking.
	if discoverFilesystem && filepath.IsAbs(cleaned) &&
		!isForeignOSPath(cwd, cleaned, winPath) &&
		ProbeGitRootForCwd(cleaned) {
		rootResult := projectRootMemoFrom(ctx).root(cleaned, func() gitRootResult {
			root, linked := findGitRepoRootCtx(ctx, cleaned)
			return gitRootResult{root: root, linked: linked}
		})
		if root, linkedToRecordedPath := rootResult.root, rootResult.linked; root != "" &&
			(linkedToRecordedPath || anchoredProject == "") {
			name := filepath.Base(root)
			if isInvalidPathBase(name) {
				return ""
			}
			return NormalizeName(name)
		}
	}

	// Tool-anchored layouts own standalone repositories created inside their
	// branch directories. Only validated linked-worktree metadata may override
	// the lexical project with the canonical main checkout name.
	if anchoredProject != "" {
		return NormalizeName(anchoredProject)
	}

	// Generic hosting layouts are intentionally a fallback after live Git
	// metadata. Otherwise a normal repository containing a matching fixture
	// path would be attributed to the fixture's repository component.
	if p := projectFromWorktreeLayout(cleaned); p != "" {
		return NormalizeName(p)
	}

	name := filepath.Base(cleaned)
	if isInvalidPathBase(name) {
		return ""
	}
	name = trimBranchSuffix(name, gitBranch)
	if isInvalidPathBase(name) {
		return ""
	}
	return NormalizeName(name)
}

// worktreeLayout describes path fragments that identify worktree
// manager directory conventions. projectPart is the zero-based
// component after marker that contains the owning project name.
type worktreeLayout struct {
	marker              string
	projectPart         int
	minParts            int
	projectBeforeMarker bool
	roborevCIBareLayout bool
	gitFallbackOnly     bool
}

var worktreeLayouts []worktreeLayout

const roborevCIBareProject = "roborev_ci"

func init() {
	sep := string(filepath.Separator)
	worktreeLayouts = []worktreeLayout{
		// .superset/worktrees/$PROJECT/$BRANCH[/...]
		{marker: sep + ".superset" + sep + "worktrees" + sep, projectPart: 0, minParts: 2},
		// conductor/workspaces/$PROJECT/$BRANCH[/...]
		{marker: sep + "conductor" + sep + "workspaces" + sep, projectPart: 0, minParts: 2},
		// .../worktrees/github/github.com/$OWNER/$REPO/$WORKTREE[/...]
		{
			marker: sep + "worktrees" + sep + "github" + sep +
				"github.com" + sep,
			projectPart:     1,
			minParts:        3,
			gitFallbackOnly: true,
		},
		// .../worktrees/github.com/$OWNER/$REPO/$WORKTREE[/...]
		{
			marker:          sep + "worktrees" + sep + "github.com" + sep,
			projectPart:     1,
			minParts:        3,
			gitFallbackOnly: true,
		},
		// ~/.codex/worktrees/$WORKTREE_ID/$REPO[/...]
		{marker: sep + ".codex" + sep + "worktrees" + sep, projectPart: 1, minParts: 2},
		// $REPO/.claude/worktrees/$WORKTREE_ID[/...]
		{
			marker:   sep + ".claude" + sep + "worktrees" + sep,
			minParts: 1, projectBeforeMarker: true,
		},
		// roborev CI: ~/.roborev/ci-worktrees/$REPO/roborev-ci-<jobID>-<id>[/...].
		// roborev nests the ephemeral worktree under a repo-named parent so the
		// owning project survives the generated leaf name. Anchored to the
		// .roborev data dir (like the tool-anchored siblings above) so an
		// unrelated path that merely contains a "ci-worktrees" directory is not
		// matched.
		{
			marker:      sep + ".roborev" + sep + "ci-worktrees" + sep,
			projectPart: 0, minParts: 2, roborevCIBareLayout: true,
		},
	}
}

// projectFromWorktreeLayout detects known worktree manager
// directory layouts and extracts the project name component.
// Returns "" if the path does not match any known layout.
func projectFromWorktreeLayout(path string) string {
	return projectFromWorktreeLayouts(path, true)
}

func projectFromAnchoredWorktreeLayout(path string) string {
	return projectFromWorktreeLayouts(path, false)
}

func projectFromWorktreeLayouts(path string, includeGitFallbacks bool) string {
	for _, layout := range worktreeLayouts {
		if layout.gitFallbackOnly && !includeGitFallbacks {
			continue
		}
		before, rest, found := strings.Cut(path, layout.marker)
		if !found {
			continue
		}
		parts := strings.Split(rest, string(filepath.Separator))
		if layout.roborevCIBareLayout && isRoborevCIWorktreeLeaf(parts[0]) {
			return roborevCIBareProject
		}
		if len(parts) < layout.minParts {
			continue
		}
		if layout.projectBeforeMarker {
			project := filepath.Base(before)
			if isInvalidPathBase(project) || isInvalidPathBase(parts[0]) {
				continue
			}
			return project
		}
		project := parts[layout.projectPart]
		if isInvalidPathBase(project) {
			continue
		}
		return project
	}
	return ""
}

func isRoborevCIWorktreeLeaf(name string) bool {
	rest, ok := strings.CutPrefix(name, "roborev-ci-")
	if !ok {
		return false
	}
	job, id, ok := strings.Cut(rest, "-")
	if !ok || job == "" || id == "" {
		return false
	}
	return allASCIIDigits(job) && allASCIIDigits(id)
}

func allASCIIDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// autofsMountSource is indirected so tests can supply fixture
// output in lieu of running mount(8).
var autofsMountSource = runMountCommand

func runMountCommand(ctx context.Context) ([]byte, error) {
	return consolewindow.CommandContext(ctx, "/sbin/mount").Output()
}

// autofsPrefixes holds path prefixes that autofs is actively
// managing on this host, each with a trailing separator so
// strings.HasPrefix gives component-boundary matches. Populated
// at package init on darwin from the live mount table; other
// platforms leave it empty.
//
// Why we care: os.Stat into an autofs-managed prefix triggers
// automountd. For the default /home entry macOS resolves the map
// via /usr/libexec/od_user_homes, which asks opendirectoryd to
// enumerate every user record. Bulk remote-sync runs whose
// session cwds all share a /home/<user>/... prefix therefore peg
// opendirectoryd and automountd at hundreds of percent CPU.
//
// Sourcing the prefix set from mount(8) (rather than parsing
// /etc/auto_master directly) captures prefixes pulled in via
// +auto_master directory-service includes, which never appear
// in the local config file.
var autofsPrefixes = detectAutofsPrefixes(context.Background())

// detectAutofsPrefixes returns the autofs-managed path prefixes
// reported by the running mount table. Non-darwin hosts and
// exec failures both return nil.
func detectAutofsPrefixes(ctx context.Context) []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	data, err := autofsMountSource(ctx)
	if err != nil {
		return nil
	}
	prefixes := parseMountOutputForAutofs(data)
	// Share the discovered prefixes with the probe classifier: custom
	// autofs mounts such as /corp/home must classify as automount so
	// symlinked cwds, siblings, and gitfile targets cannot reach Lstat
	// inside them; only this package can discover them.
	export.RegisterAutomountPrefixes(prefixes)
	return prefixes
}

// parseMountOutputForAutofs extracts the mount points of autofs
// filesystems from mount(8) output. Typical macOS lines look
// like:
//
//	map auto_home on /System/Volumes/Data/home (autofs, automounted, nobrowse)
//	server.example:/export on /corp/home (autofs, nobrowse)
//
// macOS presents the Data volume at / via an APFS firmlink, so
// /System/Volumes/Data is stripped to match the path form that
// client code observes.
func parseMountOutputForAutofs(data []byte) []string {
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.Contains(line, "(autofs") {
			continue
		}
		_, after, ok := strings.Cut(line, " on ")
		if !ok {
			continue
		}
		rest := after
		before, _, ok := strings.CutLast(rest, " (")
		if !ok {
			continue
		}
		mount := strings.TrimSpace(before)
		mount = strings.TrimPrefix(mount, "/System/Volumes/Data")
		if mount == "" || mount == "/" {
			continue
		}
		out = append(out, strings.TrimRight(mount, "/")+"/")
	}
	return out
}

// isForeignOSPath reports whether cwd should bypass the local
// git-root walk.
//
//   - Windows-convention paths on POSIX hosts (drive letters, UNC
//     prefixes) cannot exist as real filesystem locations.
//   - Paths under a local autofs prefix whose first component does
//     not resolve: walking them on macOS triggers automountd per
//     ancestor, and auto_home's resolver asks opendirectoryd to
//     enumerate every user record — a hundred-percent-CPU storm
//     under bulk remote sync.
//
// An autofs prefix that does resolve (e.g. an enterprise NFS-backed
// /home) falls through to the walk so repository roots are still
// found.
func isForeignOSPath(cwd, cleaned string, winPath bool) bool {
	if winPath {
		return runtime.GOOS != "windows"
	}
	for _, prefix := range autofsPrefixes {
		if !strings.HasPrefix(cleaned, prefix) {
			continue
		}
		return !autofsFirstLevelResolves(prefix, cleaned)
	}
	return false
}

// autofsProbeTTL bounds how long a probe result (positive or
// negative) is trusted. Long enough that a bulk sync pays for
// one probe per unique prefix user; short enough that a long-
// running server rediscovers a mount that came up after startup.
const autofsProbeTTL = 60 * time.Second

// nowFn is indirected so TTL-expiry tests can advance the clock.
var nowFn = time.Now

type autofsProbeEntry struct {
	resolves bool
	expires  time.Time
}

// autofsProbes memoises whether the first path component under an
// autofs prefix resolves locally. Keyed by the probed path
// (e.g. "/home/wes"), so a bulk sync whose cwds all share a
// single <prefix>/<user> pays one probe rather than one per
// session.
//
// Writes go through autofsProbeSF to collapse concurrent misses
// for the same key into a single OsStat call — critical because
// sync workers probe in parallel.
var (
	autofsProbesMu sync.Mutex
	autofsProbes   = map[string]autofsProbeEntry{}
	autofsProbeSF  singleflight.Group
)

// resetAutofsProbes clears the cache and in-flight probes.
// Intended for tests that need deterministic probe counts.
func resetAutofsProbes() {
	autofsProbesMu.Lock()
	autofsProbes = map[string]autofsProbeEntry{}
	autofsProbesMu.Unlock()
	autofsProbeSF = singleflight.Group{}
}

// autofsFirstLevelResolves probes whether <prefix>/<first-comp>
// exists as a real filesystem entry. Results are cached for
// autofsProbeTTL and concurrent misses share a single probe.
func autofsFirstLevelResolves(prefix, cleaned string) bool {
	rest := cleaned[len(prefix):]
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	key := prefix + rest

	if resolves, ok := lookupAutofsProbe(key); ok {
		return resolves
	}

	v, _, _ := autofsProbeSF.Do(key, func() (any, error) {
		// Re-check inside the singleflight slot: a prior
		// caller for the same key may have just populated
		// the cache while we were waiting for the slot.
		if resolves, ok := lookupAutofsProbe(key); ok {
			return resolves, nil
		}
		_, err := OsStat(key)
		resolves := err == nil
		storeAutofsProbe(key, resolves)
		return resolves, nil
	})
	return v.(bool)
}

func lookupAutofsProbe(key string) (bool, bool) {
	autofsProbesMu.Lock()
	defer autofsProbesMu.Unlock()
	entry, ok := autofsProbes[key]
	if !ok || !nowFn().Before(entry.expires) {
		return false, false
	}
	return entry.resolves, true
}

func storeAutofsProbe(key string, resolves bool) {
	autofsProbesMu.Lock()
	autofsProbes[key] = autofsProbeEntry{
		resolves: resolves,
		expires:  nowFn().Add(autofsProbeTTL),
	}
	autofsProbesMu.Unlock()
}

// LooksLikeWindowsPath returns true when cwd appears to use
// Windows path conventions: a drive letter (e.g. "C:\...") or a
// UNC prefix ("\\server\..."). On POSIX, backslash is a legal
// filename character so we must not blindly rewrite it.
func LooksLikeWindowsPath(cwd string) bool {
	if len(cwd) >= 3 && cwd[1] == ':' && cwd[2] == '\\' {
		c := cwd[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	if strings.HasPrefix(cwd, "\\\\") {
		return true
	}
	return false
}

func isInvalidPathBase(name string) bool {
	if name == "." || name == ".." || name == "/" || name == string(filepath.Separator) {
		return true
	}
	if strings.ContainsAny(name, "/\\") {
		return true
	}
	return false
}

// FindGitRepoRoot returns the repository root that owns cwd and whether Git
// metadata links cwd to it as a worktree. It returns "" when cwd may not be
// probed or has no repository.
func FindGitRepoRoot(ctx context.Context, cwd string) (root string, linked bool) {
	if !ProbeGitRootForCwd(cwd) {
		return "", false
	}
	return findGitRepoRootCtx(ctx, cwd)
}

// findGitRepoRootCtx walks upward from cwd to find the enclosing git
// repository root. Supports both standard repos (.git directory)
// and linked worktrees/submodules (.git file). When cwd no longer
// exists on disk, sibling directories are checked for worktree
// .git files that can reveal the true repo root.
func findGitRepoRootCtx(ctx context.Context, cwd string) (string, bool) {
	if cwd == "" {
		return "", false
	}

	dir := cwd
	cwdMissing := false
	if info, err := OsStat(dir); err == nil {
		if !info.IsDir() {
			dir = filepath.Dir(dir)
		}
	} else {
		// Avoid treating non-path strings as cwd.
		if !strings.ContainsRune(dir, filepath.Separator) {
			return "", false
		}
		cwdMissing = true
		dir = filepath.Dir(dir)
	}

	// When the original path is gone, walk up to the first
	// existing ancestor and check its children for worktree
	// .git files. This handles nested worktrees (e.g.
	// worktrees/project/branch/cmd/server) where the whole
	// subtree may be deleted.
	if cwdMissing {
		sibDir := dir
		for {
			if _, err := OsStat(sibDir); err == nil {
				break
			}
			parent := filepath.Dir(sibDir)
			if parent == sibDir {
				break
			}
			sibDir = parent
		}
		if root := repoRootFromSiblingsCtx(ctx, sibDir, cwd); root != "" {
			return root, deletedChildIsWorktree(sibDir, cwd, root)
		}
	}

	root, _, canonicalLinked := findGitRepoRootLocal(dir)
	return root, canonicalLinked
}

func findGitRepoRootLocal(
	dir string,
) (root string, conservative, canonicalLinked bool) {
	for {
		gitPath := filepath.Join(dir, ".git")
		info, err := statGitEntry(gitPath)
		if errors.Is(err, errRefusedGitEntry) {
			// A .git symlink into a refused location marks a repo
			// boundary we must not look through.
			return dir, false, false
		}
		if err == nil {
			if info.IsDir() {
				return dir, false, false
			}
			if info.Mode().IsRegular() {
				if !gitFileTargetsProbeable(dir, gitPath) {
					// The gitfile targets a directory the protected-path
					// policy refuses. Stop at the worktree itself.
					return dir, false, false
				}
				if root := repoRootFromGitFile(dir, gitPath); root != "" {
					if root == dir {
						return root, true, false
					}
					return root, false, true
				}
				// Keep conservative fallback for gitfile repos
				// when metadata cannot be parsed.
				return dir, true, false
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, false
		}
		dir = parent
	}
}

// repoRootFromSiblingsCtx checks child directories of dir for
// linked-worktree .git files and uses them to discover the
// true repo root. Submodule .git files are skipped, and all
// candidates must agree on the same root to avoid
// misattributing unrelated paths.
func repoRootFromSiblingsCtx(
	ctx context.Context, dir, cwd string,
) string {
	scan := projectRootMemoFrom(ctx).scan(dir, func() siblingScanResult {
		return scanSiblingRepoCandidates(dir)
	})
	if scan.selfIsRepo {
		return ""
	}
	if scan.worktreeCount == 0 {
		if scan.dirCount != 1 ||
			!deletedChildIsWorktree(dir, cwd, scan.singleDirRoot) {
			return ""
		}
		return scan.singleDirRoot
	}
	return scan.agreedRoot
}

func scanSiblingRepoCandidates(dir string) siblingScanResult {
	var result siblingScanResult
	// If dir is itself a repo or worktree, let the normal upward walk
	// handle it. A refused .git symlink counts too: it is a boundary the
	// walk stops at, and typing it must not follow the link.
	if _, err := statGitEntry(filepath.Join(dir, ".git")); err == nil ||
		errors.Is(err, errRefusedGitEntry) {
		result.selfIsRepo = true
		return result
	}
	entries, ok := readSiblingScanEntries(dir)
	if !ok {
		return result
	}
	worktreeMarker := string(filepath.Separator) + ".git" +
		string(filepath.Separator) + "worktrees" +
		string(filepath.Separator)
	// Two-pass scan: first collect linked-worktree roots,
	// then optionally include .git directory siblings only
	// when worktree evidence exists.
	type siblingInfo struct {
		root  string // resolved repo root
		isDir bool   // true = .git directory, false = .git file
	}
	var siblings []siblingInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		gitPath := filepath.Join(dir, entry.Name(), ".git")
		// Vet before typing: when the existing ancestor is the home
		// directory, siblings include Documents and the other guarded
		// folders, and even an Lstat of <sibling>/.git reaches inside
		// them — and a guarded sibling holding a real .git directory
		// would flow into deletedChildIsWorktree's ReadDir. The lexical
		// check answers without touching the filesystem.
		if !ProbeGitfileTarget(gitPath) {
			continue
		}
		info, err := statGitEntry(gitPath)
		if err != nil {
			continue
		}
		if info.IsDir() {
			siblings = append(siblings, siblingInfo{
				root:  filepath.Join(dir, entry.Name()),
				isDir: true,
			})
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		// Sibling gitfiles and their targets get the same vetting as the
		// upward walk: repoRootFromGitFile reads commondir and config from
		// whatever the gitfile names, which the deleted cwd never vetted.
		if !gitFileTargetsProbeable(filepath.Join(dir, entry.Name()), gitPath) {
			continue
		}
		gitDir := pathutil.GitPointerPath(readGitDirFromFile(gitPath), filepath.Dir(gitPath), filepath.Join(dir, entry.Name()))
		if gitDir == "" {
			continue
		}
		if !strings.Contains(gitDir, worktreeMarker) {
			continue
		}
		root := repoRootFromGitFile(
			filepath.Join(dir, entry.Name()), gitPath,
		)
		if root == "" {
			continue
		}
		siblings = append(siblings, siblingInfo{
			root:  root,
			isDir: false,
		})
	}

	// Count worktree and directory siblings.
	for _, s := range siblings {
		if s.isDir {
			result.dirCount++
			result.singleDirRoot = s.root
		} else {
			result.worktreeCount++
		}
	}

	// With linked-worktree siblings, all candidates must
	// agree on the same root. Without worktree siblings,
	// accept a single main checkout only if its
	// .git/worktrees/ exists, proving it has (or had)
	// linked worktrees.
	if result.worktreeCount == 0 {
		return result
	}

	var found string
	for _, s := range siblings {
		if found == "" {
			found = s.root
		} else if found != s.root {
			return result
		}
	}
	result.agreedRoot = found
	return result
}

// maxSiblingScanEntries bounds the directories a deleted cwd's sibling scan
// will read. Worktree containers hold a few hundred checkouts at most. A
// deleted cwd whose nearest existing ancestor is a temp directory with tens of
// thousands of entries would otherwise vet and stat every entry, which took
// seconds on each pass that resolved the stale path. Serial tests lower it.
var maxSiblingScanEntries = 1024

// readSiblingScanEntries lists dir for the sibling scan. It reports false when
// dir cannot be read or holds more than maxSiblingScanEntries entries, which
// rules dir out as a worktree container.
func readSiblingScanEntries(dir string) ([]os.DirEntry, bool) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	entries, err := f.ReadDir(maxSiblingScanEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	return entries, len(entries) <= maxSiblingScanEntries
}

// deletedChildIsWorktree checks whether the first missing
// path component (the deleted child under dir) matches an
// entry in the repo's .git/worktrees/ directory.
func deletedChildIsWorktree(
	dir, cwd, repoRoot string,
) bool {
	rel, err := filepath.Rel(dir, cwd)
	if err != nil || rel == "." {
		return false
	}
	child, _, _ := strings.Cut(
		filepath.ToSlash(rel), "/")
	if child == "" {
		return false
	}
	wtDir := filepath.Join(repoRoot, ".git", "worktrees")
	// The .git entry was vetted by the sibling scan, but worktrees inside
	// a real .git directory can itself be a symlink; vet the exact path
	// (classification follows links) before enumerating through it.
	if !ProbeGitfileTarget(wtDir) {
		return false
	}
	entries, err := os.ReadDir(wtDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == child {
			return true
		}
	}
	return false
}

func repoRootFromGitFile(repoDir, gitFilePath string) string {
	gitDir := pathutil.GitPointerPath(readGitDirFromFile(gitFilePath), filepath.Dir(gitFilePath), repoDir)
	if gitDir == "" {
		return ""
	}
	commonDir := readCommonDir(gitDir, repoDir)
	if commonDir != "" {
		if filepath.Base(commonDir) == ".git" {
			return filepath.Dir(commonDir)
		}
		if gitConfigCoreBare(commonDir) {
			// Bare repositories have no main checkout root. Return a
			// conceptual sibling path so the caller can use its basename
			// as the stable repository name.
			name := strings.TrimSuffix(filepath.Base(commonDir), ".git")
			if !isInvalidPathBase(name) {
				return filepath.Join(filepath.Dir(commonDir), name)
			}
		}
	}

	// Fallback for linked worktrees if commondir is missing.
	marker := string(filepath.Separator) + ".git" +
		string(filepath.Separator) + "worktrees" +
		string(filepath.Separator)
	if root, _, found := strings.Cut(gitDir, marker); found {
		if root != "" {
			return filepath.Clean(root)
		}
	}

	return repoDir
}

// gitFileTargetsProbeable reports whether the gitdir target recorded in a
// linked-worktree .git file, and the common directory that target references,
// may be read under the protected-path policy. Both come from file contents,
// not from the vetted cwd, so a worktree in an unguarded directory can point
// at a main repository inside a protected folder; reading commondir, config,
// or HEAD there would raise the consent prompt the cwd gate prevented. The
// .git entry itself is vetted first: it lives in the already-vetted dir, but
// as a symlink it can lead anywhere, and reading it would follow the link.
func gitFileTargetsProbeable(dir, gitPath string) bool {
	if !ProbeGitfileTarget(gitPath) {
		return false
	}
	gitDir := readGitDirFromFile(gitPath)
	if gitDir == "" {
		// Nothing parseable means no target will be read from here.
		return true
	}
	gitDir = pathutil.GitPointerPath(gitDir, filepath.Dir(gitPath), dir)
	if gitDir == "" {
		return false
	}
	if !ProbeGitfileTarget(gitDir) {
		return false
	}
	// The commondir and config files sit inside vetted directories, but as
	// symlinks they can lead anywhere; vet the exact file paths
	// (classification follows links) before the reads that follow —
	// readCommonDir here, gitConfigCoreBare in repoRootFromGitFile.
	if !ProbeGitfileTarget(filepath.Join(gitDir, "commondir")) {
		return false
	}
	commonDir := readCommonDir(gitDir, dir)
	if commonDir == "" {
		// No commondir means a submodule-style gitdir: the gitdir is the
		// effective common directory holding config and HEAD. Vet them
		// exactly — inside a vetted directory, a file symlink can still
		// lead into a guarded folder.
		return ProbeGitfileTarget(filepath.Join(gitDir, "config")) &&
			ProbeGitfileTarget(filepath.Join(gitDir, "HEAD"))
	}
	return ProbeGitfileTarget(commonDir) &&
		ProbeGitfileTarget(filepath.Join(commonDir, "config"))
}

func readGitDirFromFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		const prefix = "gitdir:"
		if strings.HasPrefix(strings.ToLower(line), prefix) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}

func readCommonDir(gitDir, cwd string) string {
	b, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(b))
	if value == "" {
		return ""
	}
	return pathutil.GitPointerPath(value, gitDir, cwd)
}

func gitConfigCoreBare(gitDir string) bool {
	b, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil {
		return false
	}

	inCore := false
	for raw := range strings.SplitSeq(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" ||
			strings.HasPrefix(line, "#") ||
			strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				inCore = false
				continue
			}
			section := strings.TrimSpace(line[1:end])
			section, _, _ = strings.Cut(section, " ")
			inCore = strings.EqualFold(section, "core")
			continue
		}
		if !inCore {
			continue
		}

		key, value, hasValue := strings.Cut(line, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "bare") {
			continue
		}
		if !hasValue {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "yes", "on", "1":
			return true
		default:
			return false
		}
	}
	return false
}

func trimBranchSuffix(name, gitBranch string) string {
	branch := strings.TrimSpace(gitBranch)
	if name == "" || branch == "" {
		return name
	}
	branch = strings.TrimPrefix(branch, "refs/heads/")
	branchToken := normalizeBranchToken(branch)
	if branchToken == "" {
		return name
	}
	if isDefaultBranchToken(branchToken) {
		return name
	}

	// "." covers worktrunk's default sibling layout, "<repo>.<branch>".
	for _, sep := range []string{"-", "_", "."} {
		suffix := sep + branchToken
		if strings.HasSuffix(
			strings.ToLower(name),
			strings.ToLower(suffix),
		) {
			base := strings.TrimRight(
				name[:len(name)-len(suffix)], "-_.",
			)
			if base != "" {
				return base
			}
		}
	}
	return name
}

func normalizeBranchToken(branch string) string {
	var b strings.Builder
	b.Grow(len(branch))

	lastDash := false
	for _, r := range branch {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
			lastDash = false
		case r == '/', r == '-', r == '_', r == '.', unicode.IsSpace(r):
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}

	out := strings.Trim(b.String(), "-")
	return out
}

func isDefaultBranchToken(branch string) bool {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "main", "master", "trunk", "develop", "dev":
		return true
	default:
		return false
	}
}

// NeedsProjectReparse checks if a stored project name looks like
// an un-decoded encoded path that should be re-extracted.
func NeedsProjectReparse(project string) bool {
	if strings.HasPrefix(project, "roborev_ci_") {
		return true
	}
	bad := []string{
		"_Users", "_home", "_private", "_tmp", "_var",
	}
	for _, prefix := range bad {
		if strings.HasPrefix(project, prefix) {
			return true
		}
	}
	return strings.Contains(project, "_var_folders_") ||
		strings.Contains(project, "_var_tmp_")
}
