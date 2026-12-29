package sessionwrite

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

type ProjectIdentityCacheEntry struct {
	RootPath         string
	RepositoryPath   string
	GitDir           string
	gitRemoteName    string
	GitRemote        string
	remoteResolution export.ProjectResolution
	remoteCandidates int
	worktreeName     string
	worktreeRootPath string
	worktreeKind     export.WorktreeRelationship
	DiscoveredAt     time.Time
	ExpiresAt        time.Time
}

type ProjectIdentityWrittenEntry struct {
	fingerprint    string
	machine        string
	rootPath       string
	repositoryPath string
	gitRemote      string
	observedAt     time.Time
}

type localGitIdentity struct {
	rootPath       string
	repositoryPath string
	gitDir         string
	remotes        map[string]string
	worktreeKind   export.WorktreeRelationship
}

func identityObservationOrZero(
	obs export.ProjectIdentityObservation,
	ok bool,
) export.ProjectIdentityObservation {
	if !ok {
		return export.ProjectIdentityObservation{}
	}
	return obs
}

func (w *Writer) projectIdentityObservation(
	s db.Session,
) (export.ProjectIdentityObservation, bool) {
	project := strings.TrimSpace(s.Project)
	machine := strings.TrimSpace(s.Machine)
	rootPath := s.Cwd
	if strings.TrimSpace(rootPath) == "" {
		rootPath = ""
	}
	if project == "" || machine == "" {
		return export.ProjectIdentityObservation{}, false
	}

	cached := w.CachedProjectIdentity(machine, rootPath)
	observedAt := cached.DiscoveredAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	obs := export.ProjectIdentityObservation{
		SessionID:  s.ID,
		Project:    project,
		Machine:    machine,
		RootPath:   cached.RootPath,
		ObservedAt: observedAt,
	}
	obs.GitRemoteName = cached.gitRemoteName
	obs.GitRemote = cached.GitRemote
	obs.RemoteResolution = cached.remoteResolution
	obs.RemoteCandidateCount = cached.remoteCandidates
	obs.WorktreeName = cached.worktreeName
	obs.WorktreeRootPath = cached.worktreeRootPath
	obs.RepositoryPath = cached.RepositoryPath
	obs.WorktreeRelationship = cached.worktreeKind
	obs.GitBranch = strings.TrimSpace(s.GitBranch)
	if obs.GitBranch != "" {
		obs.CheckoutState = export.CheckoutBranch
	} else {
		obs.CheckoutState, obs.GitBranch = readGitCheckout(
			cached.GitDir, w.MayProbeLocalPath,
		)
	}
	return obs, true
}

func (w *Writer) projectIdentityObservationForWrite(
	ctx context.Context,
	pw PendingWrite,
	s db.Session,
) (export.ProjectIdentityObservation, bool) {
	if pw.sourceIdentityUnverified {
		return export.ProjectIdentityObservation{}, false
	}
	if obs, ok := w.originProjectIdentityObservation(s, pw.Sess.GitRemote); ok {
		return obs, true
	}
	if obs, ok := w.storedOriginCheckout(ctx, pw, s); ok {
		return obs, true
	}
	obs, ok := w.projectIdentityObservation(s)
	if !ok {
		return obs, false
	}
	// The source records the repository at session time. A checkout may
	// since have disappeared or changed remotes, so prefer that evidence.
	obs = export.WithRecordedGitRemote(obs, pw.Sess.GitRemote)
	w.invalidateWrittenIdentityForCheckout(obs)
	return obs, true
}

// Worktree associations are verified when the session file is parsed; when the checkout can't be verified then, the relationship stays unknown until the file changes or a full resync.
func (w *Writer) projectIdentityObservationForFullParse(ctx context.Context, pw PendingWrite, s db.Session) (export.ProjectIdentityObservation, bool) {
	obs, ok := w.projectIdentityObservationForWrite(ctx, pw, s)
	if ok && !obs.OriginImported {
		obs = w.withSourceRecordedRoot(obs, pw, s)
		if strings.TrimSpace(s.GitBranch) == "" && s.ID != "" {
			if reader, ok := w.ArchiveStore.(interface {
				ListSessionProjectIdentitySnapshotsByID(context.Context, []string) (map[string]export.ProjectIdentityObservation, error)
			}); ok {
				if snaps, err := reader.ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID}); err == nil {
					if oldSnap, ok := snaps[s.ID]; ok && oldSnap.CheckoutState != "" && oldSnap.CheckoutState != export.CheckoutUnknown {
						obs.CheckoutState = oldSnap.CheckoutState
						obs.GitBranch = oldSnap.GitBranch
					}
				}
			}
		}
	}
	return obs, ok
}

// withSourceRecordedRoot marks the observation's root verified when the
// source recorded that same folder, or for Claude, Codex, and Antigravity CLI
// a folder inside it. With no checkout on disk, the root the
// source recorded stands in for the repository. A Grok linked worktree keeps
// its link only when its recorded root and checkout are the ones on disk.
func (w *Writer) withSourceRecordedRoot(obs export.ProjectIdentityObservation, pw PendingWrite, s db.Session) export.ProjectIdentityObservation {
	root, repo, exact := sourceRecordedRoot(pw, s)
	if parser.AgentType(s.Agent) == parser.AgentGrok && obs.WorktreeRelationship == export.WorktreeLinked {
		if exact && pw.Sess.SourceRepositoryPath != "" && w.MayDiscoverLocalProject(s.Machine, root) && w.MayDiscoverLocalProject(s.Machine, pw.Sess.SourceRepositoryPath) {
			source, sourceErr := evalSymlinks(pw.Sess.SourceRepositoryPath)
			worktree, rootErr := evalSymlinks(root)
			if sourceErr == nil && rootErr == nil && obs.WorktreeRootPath == worktree && obs.RepositoryPath == source {
				obs.PathExact = true
				return obs
			}
		}
		obs.RepositoryPath, obs.WorktreeRelationship = "", export.WorktreeUnknown
	}
	if obs.RepositoryPath == "" {
		obs.RootPath, obs.RepositoryPath, obs.WorktreeRootPath = root, repo, repo
		obs.WorktreeName = filepath.Base(root)
	}
	obs.PathExact = exact && filepath.Clean(obs.RootPath) == filepath.Clean(root)
	if exact && !obs.PathExact && w.MayDiscoverLocalProject(s.Machine, root) && w.MayDiscoverLocalProject(s.Machine, obs.RootPath) {
		recorded, recordedErr := evalSymlinks(root)
		discovered, discoveredErr := evalSymlinks(obs.RootPath)
		obs.PathExact = recordedErr == nil && discoveredErr == nil &&
			(recorded == discovered || parser.AgentType(s.Agent) != parser.AgentGrok && lexicalPathContains(discovered, recorded))
	}
	return obs
}

// sourceRecordedRoot returns the root the source recorded for the stored cwd,
// the repository it names, and whether the source proves that root. Grok
// records the git root holding the cwd. Claude, Codex, and Antigravity CLI
// record only the cwd, which can sit inside a checkout, so it stands as the
// root. Antigravity CLI's cwd is recorded only when its source resolved it; a
// folder guessed from history is not.
func sourceRecordedRoot(pw PendingWrite, s db.Session) (root, repo string, exact bool) {
	agent := parser.AgentType(s.Agent)
	recorded := pw.SourceCwdResolution.State == parser.SourceCwdUnspecified
	if agent == parser.AgentAntigravityCLI {
		recorded = pw.SourceCwdResolution.State == parser.SourceCwdResolved && pw.SourceCwdResolution.Path == s.Cwd
	}
	if !recorded || pw.Sess.Cwd != s.Cwd {
		return s.Cwd, "", false
	}
	switch agent {
	case parser.AgentGrok:
		root = pw.Sess.SourceRootPath
		rel, err := filepath.Rel(root, s.Cwd)
		if root != "" && err == nil && filepath.IsAbs(s.Cwd) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return root, root, true
		}
	case parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI:
		_, exact = export.NormalizeStoredRootPath(s.Cwd)
	default:
	}
	return s.Cwd, "", exact
}

func (w *Writer) invalidateWrittenIdentityForCheckout(obs export.ProjectIdentityObservation) {
	if obs.SessionID == "" && obs.RootPath == "" && obs.RepositoryPath == "" {
		return
	}
	w.ProjectIdentityMu.Lock()
	defer w.ProjectIdentityMu.Unlock()
	if obs.SessionID != "" {
		delete(w.ProjectIdentityWritten, obs.SessionID)
	}
	w.recordCheckoutRemoteLocked("", obs)
}

// recordCheckoutRemoteLocked tracks the last observed remote per checkout and
// invalidates conflicting cache entries only when a checkout's remote changes,
// keeping unchanged observations O(1) while handling post-batch transitions.
func (w *Writer) recordCheckoutRemoteLocked(skipSessionKey string, obs export.ProjectIdentityObservation) {
	if obs.SourceRecorded || (obs.RootPath == "" && obs.RepositoryPath == "") {
		return
	}
	if w.ProjectIdentityCheckoutRemote == nil {
		w.ProjectIdentityCheckoutRemote = make(map[string]string)
	}
	changed := false
	for _, p := range []string{obs.RootPath, obs.RepositoryPath} {
		if p == "" {
			continue
		}
		k := obs.Machine + "\x00" + p
		if prev, ok := w.ProjectIdentityCheckoutRemote[k]; ok && prev != obs.GitRemote {
			changed = true
		}
		w.ProjectIdentityCheckoutRemote[k] = obs.GitRemote
	}
	if !changed {
		return
	}
	sameCheckout := func(root, repo string) bool {
		return (obs.RootPath != "" && root == obs.RootPath) ||
			(obs.RepositoryPath != "" && repo == obs.RepositoryPath)
	}
	for key, entry := range w.ProjectIdentityWritten {
		if key == skipSessionKey || entry.machine != obs.Machine || entry.gitRemote == obs.GitRemote {
			continue
		}
		if sameCheckout(entry.rootPath, entry.repositoryPath) {
			delete(w.ProjectIdentityWritten, key)
		}
	}
	prefix := obs.Machine + "\x00"
	for key, entry := range w.ProjectIdentityCache {
		if !strings.HasPrefix(key, prefix) || entry.GitRemote == obs.GitRemote {
			continue
		}
		if sameCheckout(entry.RootPath, entry.RepositoryPath) {
			delete(w.ProjectIdentityCache, key)
		}
	}
}

// MayDiscoverLocalProject reports whether path may be probed on the local
// filesystem. Only sessions recorded on this machine qualify: another
// machine's cwd (e.g. /home/... from a synced Linux host) is meaningless
// here, and on macOS merely stat'ing such paths wakes the /home automounter —
// with tens of thousands of remote sessions and a one-minute cache TTL that
// becomes a sustained automountd/opendirectoryd CPU storm.
// MayProbeLocalPath also guards export.NormalizeRootPath, which resolves
// symlinks and would reach into a protected location on its own.
func (w *Writer) MayDiscoverLocalProject(machine, path string) bool {
	return !w.DisableProjectDiscovery && w.IDPrefix == "" && w.PathRewriter == nil &&
		w.isLocalMachineAttribution(machine) && w.MayProbeLocalPath(path)
}

func (w *Writer) RefreshProjectIdentity(machine, rootPath string) ProjectIdentityCacheEntry {
	w.ProjectIdentityMu.Lock()
	delete(w.ProjectIdentityCache, machine+"\x00"+rootPath)
	w.ProjectIdentityMu.Unlock()
	return w.CachedProjectIdentity(machine, rootPath)
}

// CachedProjectIdentity returns the repository of a local folder and looks it up
// at most once per cache period.
func (w *Writer) CachedProjectIdentity(machine, rootPath string) ProjectIdentityCacheEntry {
	w.ProjectIdentityMu.Lock()
	defer w.ProjectIdentityMu.Unlock()
	if w.ProjectIdentityCache == nil {
		w.ProjectIdentityCache = make(map[string]ProjectIdentityCacheEntry)
	}
	cacheKey := machine + "\x00" + rootPath
	now := time.Now()
	if cached, ok := w.ProjectIdentityCache[cacheKey]; ok &&
		now.Before(cached.ExpiresAt) {
		return cached
	}
	identity := ProjectIdentityCacheEntry{RootPath: rootPath}
	if w.MayDiscoverLocalProject(machine, rootPath) {
		if normalized, ok, err := export.NormalizeRootPath(rootPath); err == nil && ok {
			identity.RootPath = normalized
		}
		if discovered := discoverLocalGitIdentity(
			rootPath, w.MayProbeLocalPath,
		); discovered.rootPath != "" {
			identity.RootPath = discovered.rootPath
			identity.RepositoryPath = discovered.repositoryPath
			identity.GitDir = discovered.gitDir
			identity.worktreeRootPath = discovered.rootPath
			identity.worktreeName = filepath.Base(discovered.rootPath)
			identity.worktreeKind = discovered.worktreeKind
			selection := export.ResolveRemoteSelection(discovered.remotes)
			identity.remoteResolution = selection.Resolution
			if selection.Resolution == export.ProjectResolutionUnknown {
				identity.remoteResolution = export.ProjectResolutionResolved
			}
			identity.remoteCandidates = countNormalizedRemoteCandidates(discovered.remotes)
			if selection.Resolution == export.ProjectResolutionResolved {
				identity.gitRemoteName = selection.Name
				identity.GitRemote = selection.Raw
			}
		}
	}
	if identity.worktreeRootPath == "" {
		identity.worktreeName = filepath.Base(identity.RootPath)
		identity.worktreeRootPath = identity.RootPath
		identity.worktreeKind = export.WorktreeUnknown
	}
	identity.DiscoveredAt = now.UTC()
	identity.ExpiresAt = now.Add(projectIdentityCacheTTL)
	w.ProjectIdentityCache[cacheKey] = identity
	return identity
}

func (w *Writer) WriteProjectIdentityObservation(
	ctx context.Context, s db.Session,
) error {
	return w.writeProjectIdentityObservationWithSnapshotProject(
		ctx, s, s.Project, "",
	)
}

// writeProjectIdentityObservationWithSnapshotProject prefers recordedRemote,
// the session's source-recorded repository URL, over checkout discovery.
func (w *Writer) writeProjectIdentityObservationWithSnapshotProject(
	ctx context.Context,
	s db.Session,
	snapshotProject string,
	recordedRemote string,
) error {
	obs, ok := w.projectIdentityObservation(s)
	if !ok {
		return nil
	}
	obs = export.WithRecordedGitRemote(obs, recordedRemote)
	snapshot := obs
	snapshot.Project = snapshotProject
	sessionKey := obs.SessionID
	if sessionKey == "" {
		sessionKey = obs.Project + "\x00" + obs.Machine + "\x00" + obs.RootPath
	}
	fingerprint := projectIdentityObservationFingerprint(obs) + "\x00" +
		projectIdentityObservationFingerprint(snapshot)
	w.ProjectIdentityMu.Lock()
	if w.ProjectIdentityWritten == nil {
		w.ProjectIdentityWritten = make(map[string]ProjectIdentityWrittenEntry)
	}
	prev, hadPrev := w.ProjectIdentityWritten[sessionKey]
	if hadPrev && prev.fingerprint == fingerprint && !obs.ObservedAt.After(prev.observedAt) {
		w.ProjectIdentityMu.Unlock()
		return nil
	}
	w.ProjectIdentityMu.Unlock()

	applied, err := w.DB.UpsertProjectIdentityObservationWithSnapshotProjectApplied(
		ctx, obs, snapshotProject,
	)
	if err != nil {
		return err
	}
	if !applied {
		return nil
	}

	w.ProjectIdentityMu.Lock()
	w.ProjectIdentityWritten[sessionKey] = ProjectIdentityWrittenEntry{
		fingerprint:    fingerprint,
		machine:        obs.Machine,
		rootPath:       obs.RootPath,
		repositoryPath: obs.RepositoryPath,
		gitRemote:      obs.GitRemote,
		observedAt:     obs.ObservedAt,
	}
	w.recordCheckoutRemoteLocked(sessionKey, obs)
	w.ProjectIdentityMu.Unlock()
	return nil
}

func projectIdentityObservationFingerprint(
	obs export.ProjectIdentityObservation,
) string {
	return strings.Join([]string{
		obs.Project,
		obs.SessionID,
		obs.Machine,
		obs.RootPath,
		obs.GitRemote,
		obs.GitRemoteName,
		obs.WorktreeName,
		obs.WorktreeRootPath,
		obs.RepositoryPath,
		string(obs.WorktreeRelationship),
		string(obs.CheckoutState),
		obs.GitBranch,
		string(obs.RemoteResolution),
		strconv.Itoa(obs.RemoteCandidateCount),
	}, "\x00")
}

func countNormalizedRemoteCandidates(remotes map[string]string) int {
	unique := make(map[string]struct{}, len(remotes))
	for _, raw := range remotes {
		if normalized, ok := export.NormalizeGitRemote(raw); ok {
			unique[normalized] = struct{}{}
		}
	}
	return len(unique)
}

func discoverLocalGitIdentity(
	cwd string, mayProbe func(string) bool,
) localGitIdentity {
	if !SafeLocalAbsolutePath(cwd) {
		return localGitIdentity{}
	}
	// Skip macOS automounter namespaces: probing them wakes
	// automountd/opendirectoryd for paths that virtually never exist
	// locally (see export.IsAutomountNamespacePath).
	if export.IsAutomountNamespacePath(runtime.GOOS, filepath.Clean(cwd)) {
		return localGitIdentity{}
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(cwd))
	if err != nil {
		return localGitIdentity{}
	}
	root := findLocalGitRoot(resolved, mayProbe)
	if root == "" {
		return localGitIdentity{}
	}
	gitDir, commonDir, relationship := GitDirectoryContext(root, mayProbe)
	result := localGitIdentity{
		rootPath:       root,
		repositoryPath: repositoryPathForGitContext(root, commonDir, mayProbe),
		gitDir:         gitDir,
		worktreeKind:   relationship,
	}
	// The common directory comes from gitfile contents and can point
	// anywhere, including a protected location the vetted cwd never named,
	// and the config file inside a vetted one can itself be a symlink out;
	// vetting the exact file path covers both.
	if commonDir != "" {
		configPath := filepath.Join(commonDir, "config")
		if mayProbe(configPath) {
			result.remotes = readGitRemotes(configPath)
		}
	}
	return result
}

func SafeLocalAbsolutePath(p string) bool {
	if strings.TrimSpace(p) == "" || strings.Contains(p, "://") {
		return false
	}
	if looksWindowsDrivePath(p) {
		return runtime.GOOS == "windows" && filepath.IsAbs(p)
	}
	if looksRemotePrefixedPath(p) {
		return false
	}
	return filepath.IsAbs(p)
}

func looksRemotePrefixedPath(p string) bool {
	colon := strings.Index(p, ":")
	if colon <= 0 {
		return false
	}
	prefix := p[:colon]
	return !strings.ContainsAny(prefix, `/\`)
}

func looksWindowsDrivePath(p string) bool {
	if len(p) < 3 || p[1] != ':' {
		return false
	}
	drive := p[0]
	if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
		return false
	}
	return p[2] == '\\' || p[2] == '/'
}

func findLocalGitRoot(start string, mayProbe func(string) bool) string {
	dir := filepath.Clean(start)
	for {
		if gitEntryMarksRoot(filepath.Join(dir, ".git"), mayProbe) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// gitEntryMarksRoot reports whether gitPath denotes a git directory or
// gitfile, following a symlink only when its target passes mayProbe. A
// refused link still marks a root: it is a repo boundary we must not look
// through, and GitDirectoryContext refuses the reads under it.
func gitEntryMarksRoot(gitPath string, mayProbe func(string) bool) bool {
	info, err := os.Lstat(gitPath)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if !mayProbe(gitPath) {
			return true
		}
		followed, err := os.Stat(gitPath)
		if err != nil {
			return false
		}
		return followed.IsDir() || followed.Mode().IsRegular()
	}
	return info.IsDir() || info.Mode().IsRegular()
}

func GitDirectoryContext(
	root string, mayProbe func(string) bool,
) (gitDir, commonDir string, relationship export.WorktreeRelationship) {
	gitPath := filepath.Join(root, ".git")
	// root is vetted, but the .git entry itself can be a symlink into a
	// guarded location; classification follows links, so vetting the exact
	// path keeps both the type probe and the gitfile read (and every later
	// HEAD, config, and commondir read under the returned directories)
	// from traversing into it.
	if !mayProbe(gitPath) {
		return "", "", export.WorktreeUnknown
	}
	if info, err := os.Stat(gitPath); err == nil && info.IsDir() {
		return gitPath, gitPath, export.WorktreeMain
	}
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return "", "", export.WorktreeUnknown
	}
	line := strings.TrimSpace(string(data))
	line = strings.TrimPrefix(line, "gitdir:")
	line = strings.TrimSpace(line)
	if line == "" {
		return "", "", export.WorktreeUnknown
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(root, line)
	}
	// The gitfile target comes from file contents, not from the vetted
	// cwd: a linked worktree in an unguarded directory can point at a
	// main repository inside a protected folder, and reading commondir or
	// HEAD there would raise the consent prompt the cwd gate prevented.
	if !mayProbe(line) {
		return "", "", export.WorktreeUnknown
	}
	commonDir = line
	relationship = export.WorktreeMain
	// The commondir file sits inside the vetted gitdir, but as a symlink
	// it can lead anywhere; vet the exact path (classification follows
	// links) before reading through it.
	commondirPath := filepath.Join(line, "commondir")
	if !mayProbe(commondirPath) {
		return filepath.Clean(line), filepath.Clean(commonDir), relationship
	}
	if data, err := os.ReadFile(commondirPath); err == nil {
		common := strings.TrimSpace(string(data))
		if filepath.IsAbs(common) {
			commonDir = common
		} else {
			commonDir = filepath.Clean(filepath.Join(line, common))
		}
		relationship = export.WorktreeLinked
	}
	return filepath.Clean(line), filepath.Clean(commonDir), relationship
}

func repositoryPathForGitContext(
	root, commonDir string, mayProbe func(string) bool,
) string {
	repositoryPath := commonDir
	if commonDir == "" {
		repositoryPath = root
	} else if filepath.Base(commonDir) == ".git" {
		repositoryPath = filepath.Dir(commonDir)
	}
	// Storing the path string is harmless; resolving its symlinks is a
	// filesystem walk that must respect the protected-path policy.
	if !mayProbe(repositoryPath) {
		return filepath.Clean(repositoryPath)
	}
	if resolved, err := filepath.EvalSymlinks(repositoryPath); err == nil {
		return resolved
	}
	return filepath.Clean(repositoryPath)
}

const maxGitHEADBytes = 4 << 10

func hasASCIIControlByte(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func readGitCheckout(
	gitDir string, mayProbe func(string) bool,
) (export.CheckoutState, string) {
	if gitDir == "" {
		return export.CheckoutUnknown, ""
	}
	// HEAD sits inside the vetted git directory, but as a symlink it can
	// lead anywhere; vet the exact path before reading through it.
	headPath := filepath.Join(gitDir, "HEAD")
	if !mayProbe(headPath) {
		return export.CheckoutUnknown, ""
	}
	f, err := os.Open(headPath)
	if err != nil {
		return export.CheckoutUnknown, ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGitHEADBytes+1))
	if err != nil || len(data) > maxGitHEADBytes {
		return export.CheckoutUnknown, ""
	}
	head := strings.TrimSpace(string(data))
	const branchPrefix = "ref: refs/heads/"
	if after, ok := strings.CutPrefix(head, branchPrefix); ok {
		if hasASCIIControlByte(after) {
			return export.CheckoutUnknown, ""
		}
		branch := strings.TrimSpace(after)
		if branch != "" {
			return export.CheckoutBranch, branch
		}
		return export.CheckoutUnknown, ""
	}
	if head != "" {
		return export.CheckoutDetached, ""
	}
	return export.CheckoutUnknown, ""
}

func readGitRemotes(configPath string) map[string]string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}
	remotes := map[string]string{}
	var current string
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			current = remoteNameFromGitConfigSection(trimmed)
			continue
		}
		if current == "" {
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "url") {
			continue
		}
		if parsed, ok := parseGitConfigValue(value); ok {
			remotes[current] = parsed
		}
	}
	return remotes
}

// parseGitConfigValue decodes a single-line git-config(1) value, handling
// double quotes, standard escape sequences, and unquoted inline comments while
// trimming only unquoted leading and trailing whitespace.
func parseGitConfigValue(raw string) (string, bool) {
	raw = strings.TrimRight(raw, "\r")
	raw = strings.TrimLeft(raw, " \t")
	var out strings.Builder
	var pendingSpace strings.Builder
	inQuotes := false
	escaped := false
	for i := range len(raw) {
		c := raw[i]
		if escaped {
			escaped = false
			switch c {
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			case '"', '\\':
				out.WriteByte(c)
			default:
				return "", false
			}
			continue
		}
		if c == '\\' {
			if pendingSpace.Len() > 0 {
				out.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			escaped = true
			continue
		}
		if c == '"' {
			if !inQuotes && pendingSpace.Len() > 0 {
				out.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes {
			if c == '#' || c == ';' {
				break
			}
			if c == ' ' || c == '\t' {
				pendingSpace.WriteByte(c)
				continue
			}
		}
		if pendingSpace.Len() > 0 {
			out.WriteString(pendingSpace.String())
			pendingSpace.Reset()
		}
		out.WriteByte(c)
	}
	if inQuotes || escaped {
		return "", false
	}
	return out.String(), true
}

func remoteNameFromGitConfigSection(section string) string {
	section = strings.Trim(section, "[]")
	if !strings.HasPrefix(section, `remote `) {
		return ""
	}
	name := strings.TrimSpace(strings.TrimPrefix(section, `remote `))
	return strings.Trim(name, `"`)
}

const projectIdentityCacheTTL = time.Minute

func (w *Writer) ProjectIdentityObservationForBackfill(
	session db.Session,
) export.ProjectIdentityObservation {
	obs, ok := w.projectIdentityObservation(session)
	if !ok {
		obs = export.ProjectIdentityObservation{
			SessionID:  session.ID,
			Project:    strings.TrimSpace(session.Project),
			Machine:    strings.TrimSpace(session.Machine),
			RootPath:   session.Cwd,
			GitBranch:  strings.TrimSpace(session.GitBranch),
			ObservedAt: time.Now().UTC(),
		}
		if obs.GitBranch != "" {
			obs.CheckoutState = export.CheckoutBranch
		}
	}
	return obs
}
