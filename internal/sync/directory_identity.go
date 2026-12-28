package sync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// ResolveDirectoryIdentities looks up the Git repository of each directory on
// this machine, the way a local sync attributes a session recorded there. The
// result is keyed by the requested directory and omits directories without a
// repository.
func ResolveDirectoryIdentities(
	ctx context.Context, dirs []string, scanProtectedPaths bool,
) (map[string]db.RemoteOriginSessionIdentity, error) {
	if scanProtectedPaths {
		parser.SetAllowProtectedPathProbes(true)
	}
	// Deleted directories under one parent share its sibling scan.
	ctx = parser.WithProjectRootMemo(ctx)
	e := &Engine{
		scanProtectedPaths: scanProtectedPaths,
		homeDir:            userHomeDirOrEmpty(),
		goos:               runtime.GOOS,
	}
	identities := make(map[string]db.RemoteOriginSessionIdentity, len(dirs))
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if identity, ok := e.directoryIdentity(ctx, dir); ok {
			identities[dir] = identity
		}
	}
	return identities, nil
}

func (e *Engine) directoryIdentity(
	ctx context.Context, dir string,
) (db.RemoteOriginSessionIdentity, bool) {
	if !e.mayDiscoverLocalProject("", dir) {
		return db.RemoteOriginSessionIdentity{}, false
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, dir, "")
	if project == "" {
		return db.RemoteOriginSessionIdentity{}, false
	}
	obs, ok := e.verifiedCheckout(dir)
	if !ok {
		obs, ok = e.missingDirectoryCheckout(ctx, filepath.Clean(dir))
	}
	if !ok {
		return db.RemoteOriginSessionIdentity{}, false
	}
	return db.RemoteOriginSessionIdentity{
		Project:              project,
		RootPath:             obs.RootPath,
		GitRemote:            export.SanitizeGitRemoteForStorage(obs.GitRemote),
		GitRemoteName:        obs.GitRemoteName,
		RepositoryPath:       obs.RepositoryPath,
		WorktreeName:         obs.WorktreeName,
		WorktreeRootPath:     obs.WorktreeRootPath,
		WorktreeRelationship: obs.WorktreeRelationship,
		CheckoutState:        obs.CheckoutState,
		GitBranch:            obs.GitBranch,
		RemoteResolution:     obs.RemoteResolution,
		RemoteCandidateCount: obs.RemoteCandidateCount,
	}, true
}

// verifiedCheckout returns the checkout holding dir. A checkout whose Git
// metadata may not be read is not verified.
func (e *Engine) verifiedCheckout(dir string) (export.ProjectIdentityObservation, bool) {
	obs, ok := e.projectIdentityObservation(db.Session{Project: "checkout", Machine: "local", Cwd: dir})
	return obs, ok && (obs.WorktreeRelationship == export.WorktreeMain ||
		obs.WorktreeRelationship == export.WorktreeLinked)
}

// missingDirectoryCheckout resolves a deleted directory: a folder removed from
// a surviving checkout, or a deleted worktree that its repository still lists.
// Surviving neighbors alone do not show which repository a folder belonged to.
func (e *Engine) missingDirectoryCheckout(
	ctx context.Context, dir string,
) (export.ProjectIdentityObservation, bool) {
	missing, parent := "", dir
	for {
		if _, err := os.Stat(parent); err == nil {
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return export.ProjectIdentityObservation{}, false
		}
		missing, parent = parent, next
	}
	if missing == "" {
		return export.ProjectIdentityObservation{}, false
	}
	root, linked := parser.FindGitRepoRoot(ctx, dir)
	if root == "" {
		return export.ProjectIdentityObservation{}, false
	}
	repository, ok := e.verifiedCheckout(root)
	if !ok {
		return export.ProjectIdentityObservation{}, false
	}
	// A parent in the main checkout is no proof against a worktree folder kept
	// inside the repository, so a listed worktree takes precedence there.
	if surviving, ok := e.verifiedCheckout(parent); ok &&
		surviving.RepositoryPath == repository.RepositoryPath &&
		(!linked || surviving.WorktreeRelationship == export.WorktreeLinked) {
		return surviving, true
	}
	if !linked {
		return export.ProjectIdentityObservation{}, false
	}
	// The repository's own checkout says nothing about the lost one.
	repository.RootPath, repository.WorktreeRootPath = missing, missing
	repository.WorktreeName = filepath.Base(missing)
	repository.WorktreeRelationship = export.WorktreeLinked
	repository.CheckoutState, repository.GitBranch = export.CheckoutUnknown, ""
	return repository, true
}
