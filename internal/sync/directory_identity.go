package sync

import (
	"context"
	"path/filepath"
	"runtime"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// ResolveDirectoryIdentities looks up the Git repository of each directory on
// this machine, the way a local sync attributes a session recorded there. The
// result is keyed by the requested directory and omits directories without a
// repository. A deleted worktree resolves while a sibling worktree still names
// its repository.
func ResolveDirectoryIdentities(
	ctx context.Context, dirs []string, scanProtectedPaths bool,
) (map[string]db.RemoteOriginSessionIdentity, error) {
	if scanProtectedPaths {
		parser.SetAllowProtectedPathProbes(true)
	}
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
	if !safeLocalAbsolutePath(dir) || !e.mayDiscoverLocalProject("", dir) {
		return db.RemoteOriginSessionIdentity{}, false
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, dir, "")
	if project == "" {
		return db.RemoteOriginSessionIdentity{}, false
	}
	session := db.Session{Project: project, Machine: "local", Cwd: dir}
	obs, ok := e.projectIdentityObservation(session)
	if ok && obs.RepositoryPath == "" {
		// The directory is gone. Its repository still holds the remote, but
		// the repository's own checkout says nothing about the lost one.
		root, linked := parser.FindGitRepoRoot(ctx, filepath.Clean(dir))
		if root == "" {
			return db.RemoteOriginSessionIdentity{}, false
		}
		session.Cwd = root
		obs, ok = e.projectIdentityObservation(session)
		obs.RootPath, obs.WorktreeRootPath = dir, dir
		obs.WorktreeName = filepath.Base(dir)
		obs.WorktreeRelationship = export.WorktreeUnknown
		if linked {
			obs.WorktreeRelationship = export.WorktreeLinked
		}
		obs.CheckoutState, obs.GitBranch = export.CheckoutUnknown, ""
	}
	if !ok || obs.RepositoryPath == "" {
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
