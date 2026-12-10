package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/worktree"
)

type projectIdentityCacheEntry struct {
	rootPath         string
	repositoryPath   string
	gitDir           string
	gitRemoteName    string
	gitRemote        string
	remoteResolution export.ProjectResolution
	remoteCandidates int
	worktreeName     string
	worktreeRootPath string
	worktreeKind     export.WorktreeRelationship
	mappingVersion   uint64
	discoveredAt     time.Time
	expiresAt        time.Time
}

type projectIdentityWrittenEntry struct {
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

func (e *Engine) projectIdentityObservation(
	s db.Session,
) (export.ProjectIdentityObservation, bool) {
	project := strings.TrimSpace(s.Project)
	machine := strings.TrimSpace(s.Machine)
	rootPath := strings.TrimSpace(s.Cwd)
	if project == "" || machine == "" {
		return export.ProjectIdentityObservation{}, false
	}

	cached := e.cachedProjectIdentity(machine, rootPath)
	observedAt := cached.discoveredAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	obs := export.ProjectIdentityObservation{
		SessionID:             s.ID,
		Project:               project,
		Machine:               machine,
		RootPath:              cached.rootPath,
		ObservedAt:            observedAt,
		RecoveredFromNeighbor: cached.gitDir == "" && cached.repositoryPath != "",
	}
	obs.GitRemoteName = cached.gitRemoteName
	obs.GitRemote = cached.gitRemote
	obs.RemoteResolution = cached.remoteResolution
	obs.RemoteCandidateCount = cached.remoteCandidates
	obs.WorktreeName = cached.worktreeName
	obs.WorktreeRootPath = cached.worktreeRootPath
	obs.RepositoryPath = cached.repositoryPath
	obs.WorktreeRelationship = cached.worktreeKind
	obs.GitBranch = strings.TrimSpace(s.GitBranch)
	if obs.GitBranch != "" {
		obs.CheckoutState = export.CheckoutBranch
	} else {
		obs.CheckoutState, obs.GitBranch = readGitCheckout(
			cached.gitDir, e.mayProbeLocalPath,
		)
	}
	return obs, true
}

func (e *Engine) projectIdentityObservationForWrite(
	pw pendingWrite,
	s db.Session,
) (export.ProjectIdentityObservation, bool) {
	if pw.sourceIdentityUnverified {
		return export.ProjectIdentityObservation{}, false
	}
	if obs, ok := e.originProjectIdentityObservation(s, pw.sess.GitRemote); ok {
		return obs, true
	}
	obs, ok := e.projectIdentityObservation(s)
	if !ok {
		return obs, false
	}
	// The source records the repository at session time. A checkout may
	// since have disappeared or changed remotes, so prefer that evidence.
	obs = export.WithRecordedGitRemote(obs, pw.sess.GitRemote)
	e.invalidateWrittenIdentityForCheckout(obs)
	return obs, true
}

func (e *Engine) invalidateWrittenIdentityForCheckout(obs export.ProjectIdentityObservation) {
	if obs.SessionID == "" && obs.RootPath == "" && obs.RepositoryPath == "" {
		return
	}
	e.projectIdentityMu.Lock()
	defer e.projectIdentityMu.Unlock()
	if obs.SessionID != "" {
		delete(e.projectIdentityWritten, obs.SessionID)
	}
	e.recordCheckoutRemoteLocked("", obs)
}

// recordCheckoutRemoteLocked tracks the last observed remote per checkout and
// invalidates conflicting cache entries only when a checkout's remote changes,
// keeping unchanged observations O(1) while handling post-batch transitions.
func (e *Engine) recordCheckoutRemoteLocked(skipSessionKey string, obs export.ProjectIdentityObservation) {
	if obs.SourceRecorded || (obs.RootPath == "" && obs.RepositoryPath == "") {
		return
	}
	if e.projectIdentityCheckoutRemote == nil {
		e.projectIdentityCheckoutRemote = make(map[string]string)
	}
	changed := false
	for _, p := range []string{obs.RootPath, obs.RepositoryPath} {
		if p == "" {
			continue
		}
		k := obs.Machine + "\x00" + p
		if prev, ok := e.projectIdentityCheckoutRemote[k]; ok && prev != obs.GitRemote {
			changed = true
		}
		e.projectIdentityCheckoutRemote[k] = obs.GitRemote
	}
	if !changed {
		return
	}
	sameCheckout := func(root, repo string) bool {
		return (obs.RootPath != "" && root == obs.RootPath) ||
			(obs.RepositoryPath != "" && repo == obs.RepositoryPath)
	}
	for key, entry := range e.projectIdentityWritten {
		if key == skipSessionKey || entry.machine != obs.Machine || entry.gitRemote == obs.GitRemote {
			continue
		}
		if sameCheckout(entry.rootPath, entry.repositoryPath) {
			delete(e.projectIdentityWritten, key)
		}
	}
	prefix := obs.Machine + "\x00"
	for key, entry := range e.projectIdentityCache {
		if !strings.HasPrefix(key, prefix) || entry.gitRemote == obs.GitRemote {
			continue
		}
		if sameCheckout(entry.rootPath, entry.repositoryPath) {
			delete(e.projectIdentityCache, key)
		}
	}
}

// mayDiscoverLocalProject reports whether path may be probed on the local
// filesystem. Only sessions recorded on this machine qualify: another
// machine's cwd (e.g. /home/... from a synced Linux host) is meaningless
// here, and on macOS merely stat'ing such paths wakes the /home automounter —
// with tens of thousands of remote sessions and a one-minute cache TTL that
// becomes a sustained automountd/opendirectoryd CPU storm.
// mayProbeLocalPath also guards export.NormalizeRootPath, which resolves
// symlinks and would reach into a protected location on its own.
func (e *Engine) mayDiscoverLocalProject(machine, path string) bool {
	return !e.disableProjectDiscovery && e.idPrefix == "" && e.pathRewriter == nil &&
		e.isLocalMachineAttribution(machine) && e.mayProbeLocalPath(path)
}

// clearResyncDiscoveryCaches forces a rebuild to observe current checkout identity.
func (e *Engine) clearResyncDiscoveryCaches() {
	e.clearVerifiedSources()
	e.projectIdentityMu.Lock()
	clear(e.projectIdentityCache)
	clear(e.projectIdentityWritten)
	e.projectIdentityMu.Unlock()
}

func (e *Engine) refreshProjectIdentity(machine, rootPath string) projectIdentityCacheEntry {
	e.projectIdentityMu.Lock()
	delete(e.projectIdentityCache, machine+"\x00"+rootPath)
	e.projectIdentityMu.Unlock()
	return e.cachedProjectIdentity(machine, rootPath)
}

func (e *Engine) cachedProjectIdentity(machine, rootPath string) projectIdentityCacheEntry {
	var mappingVer uint64
	if e.db != nil {
		mappingVer = e.db.WorktreeMappingVersion()
	}
	e.projectIdentityMu.Lock()
	defer e.projectIdentityMu.Unlock()
	if e.projectIdentityCache == nil {
		e.projectIdentityCache = make(map[string]projectIdentityCacheEntry)
	}
	cacheKey := machine + "\x00" + rootPath
	now := time.Now()
	if cached, ok := e.projectIdentityCache[cacheKey]; ok &&
		cached.mappingVersion == mappingVer &&
		now.Before(cached.expiresAt) {
		return cached
	}
	identity := projectIdentityCacheEntry{rootPath: rootPath, mappingVersion: mappingVer}
	if e.mayDiscoverLocalProject(machine, rootPath) {
		if normalized, ok, err := export.NormalizeRootPath(rootPath); err == nil && ok {
			identity.rootPath = normalized
		}
		var customBoundary func(string) string
		if e.db != nil {
			customBoundary = func(cleaned string) string {
				return e.db.ActiveWorktreeMappingBoundary(context.Background(), machine, cleaned)
			}
		}
		if discovered := discoverLocalGitIdentityWithBoundary(
			rootPath, e.mayProbeLocalPath, customBoundary,
		); discovered.rootPath != "" {
			identity.rootPath = discovered.rootPath
			identity.repositoryPath = discovered.repositoryPath
			identity.gitDir = discovered.gitDir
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
				// Only verified live Git checkouts record gitRemoteName; deleted
				// worktrees recovered from a parent repo or sibling leave it empty
				// so recovery fills unknown rows without acting as a live rename.
				if discovered.gitDir != "" {
					identity.gitRemoteName = selection.Name
				}
				identity.gitRemote = selection.Raw
			}
		}
	}
	if identity.worktreeRootPath == "" {
		identity.worktreeName = filepath.Base(identity.rootPath)
		identity.worktreeRootPath = identity.rootPath
		identity.worktreeKind = export.WorktreeUnknown
	}
	identity.discoveredAt = now.UTC()
	identity.expiresAt = now.Add(projectIdentityCacheTTL)
	e.projectIdentityCache[cacheKey] = identity
	return identity
}

func (e *Engine) writeProjectIdentityObservation(
	ctx context.Context, s db.Session,
) error {
	return e.writeProjectIdentityObservationWithSnapshotProject(
		ctx, s, s.Project, "",
	)
}

// writeProjectIdentityObservationWithSnapshotProject prefers recordedRemote,
// the session's source-recorded repository URL, over checkout discovery.
func (e *Engine) writeProjectIdentityObservationWithSnapshotProject(
	ctx context.Context,
	s db.Session,
	snapshotProject string,
	recordedRemote string,
) error {
	obs, ok := e.projectIdentityObservation(s)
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
	e.projectIdentityMu.Lock()
	if e.projectIdentityWritten == nil {
		e.projectIdentityWritten = make(map[string]projectIdentityWrittenEntry)
	}
	prev, hadPrev := e.projectIdentityWritten[sessionKey]
	if hadPrev && prev.fingerprint == fingerprint && !obs.ObservedAt.After(prev.observedAt) {
		e.projectIdentityMu.Unlock()
		return nil
	}
	e.projectIdentityMu.Unlock()

	applied, err := e.db.UpsertProjectIdentityObservationWithSnapshotProjectApplied(
		ctx, obs, snapshotProject,
	)
	if err != nil {
		return err
	}
	if !applied {
		return nil
	}

	e.projectIdentityMu.Lock()
	e.projectIdentityWritten[sessionKey] = projectIdentityWrittenEntry{
		fingerprint:    fingerprint,
		machine:        obs.Machine,
		rootPath:       obs.RootPath,
		repositoryPath: obs.RepositoryPath,
		gitRemote:      obs.GitRemote,
		observedAt:     obs.ObservedAt,
	}
	e.recordCheckoutRemoteLocked(sessionKey, obs)
	e.projectIdentityMu.Unlock()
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
		strconv.FormatBool(obs.RecoveredFromNeighbor),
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
	return discoverLocalGitIdentityWithBoundary(cwd, mayProbe, nil)
}

func discoverLocalGitIdentityWithBoundary(
	cwd string, mayProbe func(string) bool, customBoundary func(string) string,
) localGitIdentity {
	if !safeLocalAbsolutePath(cwd) {
		return localGitIdentity{}
	}
	cleaned := filepath.Clean(cwd)
	// Skip macOS automounter namespaces: probing them wakes
	// automountd/opendirectoryd for paths that virtually never exist
	// locally (see export.IsAutomountNamespacePath).
	if export.IsAutomountNamespacePath(runtime.GOOS, cleaned) || !mayProbe(cleaned) {
		return localGitIdentity{}
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return localGitIdentity{}
		}
		if _, lstatErr := os.Lstat(cleaned); lstatErr == nil {
			// cleaned exists as a dangling symlink; never climb past it into an
			// unrelated enclosing repository or assume a neighbor worktree.
			return localGitIdentity{}
		}
		if bound := selectWorktreeDiscoveryBoundary(cleaned, customBoundary, worktree.MatchKnownLayout(cleaned)); bound.path != "" {
			surviving, fullResolved, dangling := survivingAncestorWithinBoundary(cleaned, bound.path, mayProbe)
			if dangling {
				return localGitIdentity{}
			}
			if surviving != "" {
				if fullResolved != "" && fullResolved != cleaned {
					if targetBound := selectWorktreeDiscoveryBoundary(fullResolved, customBoundary, worktree.MatchKnownLayout(fullResolved)); targetBound.path != "" && !worktree.PathWithinRoot(surviving, targetBound.path) {
						return discoverDeletedWorktreeGitIdentity(targetBound.match, mayProbe)
					}
				}
				// A surviving ancestor inside bound.path means the checkout root
				// itself still exists on disk; apply live tool/mapping boundaries
				// so missing files beneath an existing generic hosting path still
				// resolve to their enclosing repository.
				liveBound := selectWorktreeDiscoveryBoundary(cleaned, customBoundary, worktree.MatchToolLayout(cleaned)).path
				return discoverGitIdentityWithinBoundary(surviving, liveBound, customBoundary, mayProbe)
			}
			return discoverDeletedWorktreeGitIdentity(bound.match, mayProbe)
		}
		surviving, fullResolved, ok := resolveMissingPathPrefix(cleaned, mayProbe)
		if !ok {
			return localGitIdentity{}
		}
		if fullResolved != "" && fullResolved != cleaned {
			if bound := selectWorktreeDiscoveryBoundary(fullResolved, customBoundary, worktree.MatchKnownLayout(fullResolved)); bound.path != "" {
				if worktree.PathWithinRoot(surviving, bound.path) {
					liveBound := selectWorktreeDiscoveryBoundary(fullResolved, customBoundary, worktree.MatchToolLayout(fullResolved)).path
					return discoverGitIdentityWithinBoundary(surviving, liveBound, customBoundary, mayProbe)
				}
				return discoverDeletedWorktreeGitIdentity(bound.match, mayProbe)
			}
		}
		return discoverGitIdentityWithinBoundary(surviving, "", customBoundary, mayProbe)
	}
	bound := selectWorktreeDiscoveryBoundary(cleaned, customBoundary, worktree.MatchToolLayout(cleaned))
	return discoverGitIdentityWithinBoundary(resolved, bound.path, customBoundary, mayProbe)
}

type worktreeDiscoveryBoundary struct {
	path  string
	match worktree.PathLayoutMatch
}

func selectWorktreeDiscoveryBoundary(
	cleaned string,
	customBoundary func(string) string,
	match worktree.PathLayoutMatch,
) worktreeDiscoveryBoundary {
	known := match.NativeRoot()
	var custom string
	if customBoundary != nil {
		custom = customBoundary(cleaned)
	}
	if custom != "" && (known == "" || (custom != known && worktree.PathWithinRoot(custom, known))) {
		return worktreeDiscoveryBoundary{path: custom}
	}
	if known == "" {
		return worktreeDiscoveryBoundary{}
	}
	return worktreeDiscoveryBoundary{path: known, match: match}
}

func resolveBoundaryPath(boundary string, mayProbe func(string) bool) string {
	if boundary == "" {
		return ""
	}
	resolved := filepath.Clean(boundary)
	if mayProbe(resolved) {
		if evalBound, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = evalBound
		}
	}
	return resolved
}

func discoverGitIdentityWithinBoundary(
	resolved, boundary string, customBoundary func(string) string, mayProbe func(string) bool,
) localGitIdentity {
	resolvedBound := resolveBoundaryPath(boundary, mayProbe)
	targetBound := resolveBoundaryPath(
		selectWorktreeDiscoveryBoundary(resolved, customBoundary, worktree.MatchToolLayout(resolved)).path,
		mayProbe,
	)
	switch {
	case resolvedBound == "", !worktree.PathWithinRoot(resolved, resolvedBound):
		// Either the recorded path had no boundary (for example a symlink
		// alias into a non-Git worktree) or resolved escaped the recorded
		// boundary; apply any tool or mapping boundary governing resolved.
		resolvedBound = targetBound
	case targetBound != "" && worktree.PathWithinRoot(targetBound, resolvedBound):
		resolvedBound = targetBound
	}
	return discoverGitIdentityFromRoot(
		findLocalGitRoot(resolved, resolvedBound, mayProbe),
		mayProbe,
	)
}

func discoverGitIdentityFromRoot(
	root string, mayProbe func(string) bool,
) localGitIdentity {
	if root == "" {
		return localGitIdentity{}
	}
	gitDir, commonDir, relationship := gitDirectoryContext(root, mayProbe)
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

func survivingAncestorWithinBoundary(
	cleaned, boundary string, mayProbe func(string) bool,
) (surviving, fullResolved string, dangling bool) {
	cur := filepath.Dir(cleaned)
	missingParts := []string{filepath.Base(cleaned)}
	for worktree.PathWithinRoot(cur, boundary) {
		if mayProbe(cur) {
			if _, err := os.Lstat(cur); err == nil {
				resolved, evalErr := filepath.EvalSymlinks(cur)
				if evalErr != nil {
					return "", "", true
				}
				full := resolved
				for _, missingPart := range slices.Backward(missingParts) {
					full = filepath.Join(full, missingPart)
				}
				return resolved, full, false
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		missingParts = append(missingParts, filepath.Base(cur))
		cur = parent
	}
	return "", "", false
}

// resolveMissingPathPrefix walks upward from a missing path to the nearest
// existing entry, preserving the missing relative suffix. If an entry exists
// only as a dangling symlink (Lstat succeeds while EvalSymlinks fails), it
// stops and returns ok=false so discovery never climbs past a broken symlink
// into an unrelated enclosing repository.
func resolveMissingPathPrefix(
	cleaned string, mayProbe func(string) bool,
) (surviving, fullResolved string, ok bool) {
	cur := filepath.Dir(cleaned)
	missingParts := []string{filepath.Base(cleaned)}
	for cur != "" && cur != "." {
		if export.IsAutomountNamespacePath(runtime.GOOS, cur) || !mayProbe(cur) {
			return "", "", false
		}
		if _, err := os.Lstat(cur); err == nil {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return "", "", false
			}
			full := resolved
			for _, missingPart := range slices.Backward(missingParts) {
				full = filepath.Join(full, missingPart)
			}
			return resolved, full, true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		missingParts = append(missingParts, filepath.Base(cur))
		cur = parent
	}
	return "", "", false
}

const maxDeletedWorktreeSiblingScan = 1024

// discoverDeletedWorktreeGitIdentity recovers repository identity when a
// short-lived linked worktree was deleted before sync inspected it, using
// either the surviving parent repository (for nested worktree layouts) or
// surviving sibling linked worktrees under a single-repo worktree container.
func discoverDeletedWorktreeGitIdentity(
	match worktree.PathLayoutMatch, mayProbe func(string) bool,
) localGitIdentity {
	switch match.Kind {
	case worktree.PathLayoutNested:
		repoRoot := match.NativeRepoRoot()
		if !mayProbe(repoRoot) {
			return localGitIdentity{}
		}
		resolvedRepo, err := filepath.EvalSymlinks(repoRoot)
		if err != nil || findLocalGitRoot(resolvedRepo, "", mayProbe) != resolvedRepo {
			return localGitIdentity{}
		}
		_, commonDir, _ := gitDirectoryContext(resolvedRepo, mayProbe)
		if commonDir == "" {
			return localGitIdentity{}
		}
		configPath := filepath.Join(commonDir, "config")
		if !mayProbe(configPath) {
			return localGitIdentity{}
		}
		worktreeRoot := filepath.Join(resolvedRepo, filepath.FromSlash(match.MarkerDir), match.Leaf)
		return localGitIdentity{
			rootPath:       worktreeRoot,
			repositoryPath: repositoryPathForGitContext(resolvedRepo, commonDir, mayProbe),
			worktreeKind:   export.WorktreeLinked,
			remotes:        readGitRemotes(configPath),
		}
	case worktree.PathLayoutContainer:
		containerDir := match.NativeContainerDir()
		if !mayProbe(containerDir) {
			return localGitIdentity{}
		}
		resolvedContainer, err := filepath.EvalSymlinks(containerDir)
		if err != nil || gitEntryMarksRoot(filepath.Join(resolvedContainer, ".git"), mayProbe) {
			return localGitIdentity{}
		}
		entries, err := os.ReadDir(resolvedContainer)
		if err != nil || len(entries) == 0 || len(entries) > maxDeletedWorktreeSiblingScan {
			return localGitIdentity{}
		}
		var agreedCommonDir string
		linkedCount := 0
		for _, entry := range entries {
			if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			childPath := filepath.Join(resolvedContainer, entry.Name())
			if !mayProbe(childPath) {
				continue
			}
			if entry.Type()&os.ModeSymlink != 0 {
				resolvedChild, evalErr := filepath.EvalSymlinks(childPath)
				if evalErr != nil || !mayProbe(resolvedChild) {
					continue
				}
				info, statErr := os.Stat(resolvedChild)
				if statErr != nil || !info.IsDir() {
					continue
				}
				childPath = resolvedChild
			}
			if !gitEntryMarksRoot(filepath.Join(childPath, ".git"), mayProbe) {
				continue
			}
			_, commonDir, rel := gitDirectoryContext(childPath, mayProbe)
			if commonDir == "" {
				return localGitIdentity{}
			}
			if mayProbe(commonDir) {
				if evalCommon, evalErr := filepath.EvalSymlinks(commonDir); evalErr == nil {
					commonDir = evalCommon
				}
			}
			if agreedCommonDir == "" {
				agreedCommonDir = commonDir
			} else if agreedCommonDir != commonDir {
				return localGitIdentity{}
			}
			if rel == export.WorktreeLinked {
				linkedCount++
			}
		}
		if linkedCount == 0 || agreedCommonDir == "" {
			return localGitIdentity{}
		}
		configPath := filepath.Join(agreedCommonDir, "config")
		if !mayProbe(configPath) {
			return localGitIdentity{}
		}
		worktreeRoot := filepath.Join(resolvedContainer, match.Leaf)
		return localGitIdentity{
			rootPath:       worktreeRoot,
			repositoryPath: repositoryPathForGitContext(worktreeRoot, agreedCommonDir, mayProbe),
			worktreeKind:   export.WorktreeLinked,
			remotes:        readGitRemotes(configPath),
		}
	default:
		return localGitIdentity{}
	}
}

func safeLocalAbsolutePath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || strings.Contains(p, "://") {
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

func findLocalGitRoot(start, boundary string, mayProbe func(string) bool) string {
	dir := filepath.Clean(start)
	bound := ""
	if boundary != "" {
		bound = filepath.Clean(boundary)
	}
	for {
		if bound != "" && !worktree.PathWithinRoot(dir, bound) {
			return ""
		}
		if gitEntryMarksRoot(filepath.Join(dir, ".git"), mayProbe) {
			return dir
		}
		if bound != "" && dir == bound {
			return ""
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
// through, and gitDirectoryContext refuses the reads under it.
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

func gitDirectoryContext(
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
	data, err := os.ReadFile(headPath)
	if err != nil {
		return export.CheckoutUnknown, ""
	}
	head := strings.TrimSpace(string(data))
	const branchPrefix = "ref: refs/heads/"
	if after, ok := strings.CutPrefix(head, branchPrefix); ok {
		branch := strings.TrimSpace(after)
		if branch != "" {
			return export.CheckoutBranch, branch
		}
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
