package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// OriginMetadataProvider supplies originating-machine project identity,
// worktree attribution, and tool-call repository touch evidence captured on a
// remote source host so remote imports preserve them without touching the
// collector's local filesystem.
type OriginMetadataProvider interface {
	SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool)
	SessionIdentityByFilePath(remoteFilePath string) (db.RemoteOriginSessionIdentity, bool)
	PathIdentity(remotePath string) (db.RemoteOriginPathIdentity, bool)
	ToolCallTouches(rawSessionID string, ordinal, callIndex int, toolUseID string) ([]export.ProjectReference, bool)
}

func normalizeOriginPath(raw string) string {
	if normalized, ok, err := export.NormalizeRootPath(raw); err == nil && ok {
		return normalized
	}
	return filepath.Clean(raw)
}

// ResolveLocalPathIdentity resolves Git repository, remote, worktree, and
// worktree-mapped project identity for path on the current machine, respecting
// protected-path and automount rules. Non-Git existing directories return
// IsGitRepo=false with their lexical project label.
func ResolveLocalPathIdentity(
	path string,
	scanProtectedPaths bool,
	worktreeMappings []db.WorktreeProjectMapping,
) (db.RemoteOriginPathIdentity, bool) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || !safeLocalAbsolutePath(trimmed) {
		return db.RemoteOriginPathIdentity{}, false
	}
	homeDir := userHomeDirOrEmpty()
	mayProbe := func(p string) bool {
		switch export.ClassifyLocalPathProbe(runtime.GOOS, homeDir, p, scanProtectedPaths) {
		case export.LocalPathProbeAutomountNamespace:
			return false
		case export.LocalPathProbeProtectedUserData:
			return scanProtectedPaths
		case export.LocalPathProbeSafe:
			return true
		}
		return true
	}

	probe := filepath.Clean(trimmed)
	exactExists := false
	for step := 0; ; step++ {
		if !mayProbe(probe) {
			return db.RemoteOriginPathIdentity{}, false
		}
		info, err := os.Stat(probe)
		if err == nil {
			if step == 0 {
				exactExists = true
			}
			if !info.IsDir() {
				probe = filepath.Dir(probe)
			}
			break
		}
		parent := filepath.Dir(probe)
		if !errors.Is(err, os.ErrNotExist) || parent == probe {
			return db.RemoteOriginPathIdentity{}, false
		}
		probe = parent
	}

	result := db.RemoteOriginPathIdentity{
		Path:     trimmed,
		RootPath: normalizeOriginPath(probe),
	}
	discovered := discoverLocalGitIdentity(probe, mayProbe)
	noFS := parser.WithoutFilesystemProjectDiscovery(context.Background())
	var project string
	if discovered.rootPath != "" {
		result.IsGitRepo = true
		result.RootPath = normalizeOriginPath(discovered.rootPath)
		if discovered.repositoryPath != "" {
			result.RepositoryPath = normalizeOriginPath(discovered.repositoryPath)
		}
		result.WorktreeRootPath = result.RootPath
		result.WorktreeName = filepath.Base(discovered.rootPath)
		result.WorktreeRelationship = discovered.worktreeKind
		selection := export.ResolveRemoteSelection(discovered.remotes)
		result.RemoteResolution = selection.Resolution
		if selection.Resolution == export.ProjectResolutionUnknown {
			result.RemoteResolution = export.ProjectResolutionResolved
		}
		result.RemoteCandidateCount = countNormalizedRemoteCandidates(discovered.remotes)
		if selection.Resolution == export.ProjectResolutionResolved {
			result.GitRemoteName = selection.Name
			result.GitRemote = export.SanitizeGitRemoteForStorage(selection.Raw)
		}
		result.CheckoutState, result.GitBranch = readGitCheckout(discovered.gitDir, mayProbe)

		projectPath := discovered.repositoryPath
		if projectPath == "" {
			projectPath = discovered.rootPath
		}
		if strings.HasSuffix(projectPath, ".git") && len(projectPath) > len(".git") {
			projectPath = strings.TrimSuffix(projectPath, ".git")
		}
		project = parser.ExtractProjectFromCwdWithBranchContext(noFS, projectPath, result.GitBranch)
	} else {
		if !exactExists {
			return db.RemoteOriginPathIdentity{}, false
		}
		result.WorktreeName = filepath.Base(probe)
		result.WorktreeRootPath = result.RootPath
		result.WorktreeRelationship = export.WorktreeUnknown
		result.RemoteResolution = export.ProjectResolutionUnknown
		project = parser.ExtractProjectFromCwdWithBranchContext(noFS, result.RootPath, "")
	}

	if len(worktreeMappings) > 0 {
		if mapped, ok := db.ResolveWorktreeProjectFromSortedMappings(worktreeMappings, result.RootPath, project); ok {
			project = mapped
		}
	}
	result.Project = project
	return result, true
}

func (e *Engine) rawSessionID(storedID string) string {
	if e.idPrefix == "" {
		return storedID
	}
	return strings.TrimPrefix(storedID, e.idPrefix)
}

func (e *Engine) remoteFilePath(filePath *string) string {
	if filePath == nil {
		return ""
	}
	raw := strings.TrimSpace(*filePath)
	if raw == "" {
		return ""
	}
	if e.machine != "" && strings.HasPrefix(raw, e.machine+":") {
		return strings.TrimPrefix(raw, e.machine+":")
	}
	return raw
}

func (e *Engine) lookupOriginSession(rawSessionID string, filePath *string) (db.RemoteOriginSessionIdentity, bool) {
	if e.originMetadata == nil {
		return db.RemoteOriginSessionIdentity{}, false
	}
	if orig, ok := e.originMetadata.SessionIdentity(rawSessionID); ok {
		return orig, true
	}
	if fp := e.remoteFilePath(filePath); fp != "" {
		if orig, ok := e.originMetadata.SessionIdentityByFilePath(fp); ok {
			return orig, true
		}
	}
	return db.RemoteOriginSessionIdentity{}, false
}

func (e *Engine) originProjectAndCwd(
	rawSessionID string,
	filePath *string,
	cwd string,
) (project string, originCwd string) {
	if e.originMetadata == nil {
		return "", ""
	}
	if orig, ok := e.lookupOriginSession(rawSessionID, filePath); ok {
		project = strings.TrimSpace(orig.Project)
		originCwd = strings.TrimSpace(orig.Cwd)
		if project != "" || originCwd != "" {
			return project, originCwd
		}
	}
	lookupCwd := strings.TrimSpace(cwd)
	if lookupCwd == "" {
		lookupCwd = originCwd
	}
	if lookupCwd != "" {
		if pathID, ok := e.originMetadata.PathIdentity(lookupCwd); ok {
			return strings.TrimSpace(pathID.Project), originCwd
		}
	}
	return "", originCwd
}

func (e *Engine) snapshotProjectForWrite(pw pendingWrite, s db.Session) string {
	if e.originMetadata != nil && !pw.sourceIdentityUnverified {
		if proj, _ := e.originProjectAndCwd(pw.sess.ID, s.FilePath, s.Cwd); proj != "" {
			return proj
		}
	}
	return pw.sess.Project
}

func (e *Engine) originProjectIdentityObservation(
	s db.Session,
	project string,
	machine string,
	rootPath string,
) (export.ProjectIdentityObservation, bool) {
	if e.originMetadata == nil {
		return export.ProjectIdentityObservation{}, false
	}
	rawID := e.rawSessionID(s.ID)
	if orig, ok := e.lookupOriginSession(rawID, s.FilePath); ok {
		return observationFromOriginSession(s, project, machine, rootPath, orig), true
	}
	if rootPath != "" {
		if pathID, ok := e.originMetadata.PathIdentity(rootPath); ok {
			return observationFromOriginPath(s, project, machine, rootPath, pathID), true
		}
	}
	return export.ProjectIdentityObservation{}, false
}

func observationFromOriginSession(
	s db.Session,
	project string,
	machine string,
	fallbackRoot string,
	orig db.RemoteOriginSessionIdentity,
) export.ProjectIdentityObservation {
	root := strings.TrimSpace(orig.RootPath)
	if root == "" {
		root = strings.TrimSpace(orig.Cwd)
	}
	if root == "" {
		root = fallbackRoot
	}
	observedAt := time.Now().UTC()
	if orig.ObservedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, orig.ObservedAt); err == nil {
			observedAt = parsed.UTC()
		}
	}
	obs := export.ProjectIdentityObservation{
		SessionID:            s.ID,
		Project:              project,
		Machine:              machine,
		RootPath:             root,
		GitRemote:            export.SanitizeGitRemoteForStorage(orig.GitRemote),
		GitRemoteName:        strings.TrimSpace(orig.GitRemoteName),
		RepositoryPath:       strings.TrimSpace(orig.RepositoryPath),
		WorktreeName:         strings.TrimSpace(orig.WorktreeName),
		WorktreeRootPath:     strings.TrimSpace(orig.WorktreeRootPath),
		WorktreeRelationship: orig.WorktreeRelationship,
		CheckoutState:        orig.CheckoutState,
		GitBranch:            strings.TrimSpace(orig.GitBranch),
		RemoteResolution:     orig.RemoteResolution,
		RemoteCandidateCount: orig.RemoteCandidateCount,
		ObservedAt:           observedAt,
	}
	if branch := strings.TrimSpace(s.GitBranch); branch != "" && obs.GitBranch == "" {
		obs.GitBranch = branch
		obs.CheckoutState = export.CheckoutBranch
	}
	return obs
}

func observationFromOriginPath(
	s db.Session,
	project string,
	machine string,
	fallbackRoot string,
	pathID db.RemoteOriginPathIdentity,
) export.ProjectIdentityObservation {
	root := strings.TrimSpace(pathID.RootPath)
	if root == "" {
		root = fallbackRoot
	}
	obs := export.ProjectIdentityObservation{
		SessionID:            s.ID,
		Project:              project,
		Machine:              machine,
		RootPath:             root,
		GitRemote:            export.SanitizeGitRemoteForStorage(pathID.GitRemote),
		GitRemoteName:        strings.TrimSpace(pathID.GitRemoteName),
		RepositoryPath:       strings.TrimSpace(pathID.RepositoryPath),
		WorktreeName:         strings.TrimSpace(pathID.WorktreeName),
		WorktreeRootPath:     strings.TrimSpace(pathID.WorktreeRootPath),
		WorktreeRelationship: pathID.WorktreeRelationship,
		CheckoutState:        pathID.CheckoutState,
		GitBranch:            strings.TrimSpace(pathID.GitBranch),
		RemoteResolution:     pathID.RemoteResolution,
		RemoteCandidateCount: pathID.RemoteCandidateCount,
		ObservedAt:           time.Now().UTC(),
	}
	if branch := strings.TrimSpace(s.GitBranch); branch != "" {
		obs.GitBranch = branch
		obs.CheckoutState = export.CheckoutBranch
	}
	return obs
}
