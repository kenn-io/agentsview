package sessionwrite

import (
	"context"
	"os"
	"runtime"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// ResolveDirectoryIdentities looks up the Git repository of each directory on
// this machine, the way a local sync attributes a session recorded there. The
// result is keyed by the requested directory and omits directories that do not
// exist or have no repository.
func ResolveDirectoryIdentities(
	ctx context.Context, dirs []string, scanProtectedPaths bool,
) (map[string]db.RemoteOriginSessionIdentity, error) {
	if scanProtectedPaths {
		parser.SetAllowProtectedPathProbes(true)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // turns off the protected-path check, as in the sync engine
	}
	w := &Writer{ScanProtectedPaths: scanProtectedPaths, HomeDir: home, Goos: runtime.GOOS}
	identities := make(map[string]db.RemoteOriginSessionIdentity, len(dirs))
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if identity, ok := w.directoryIdentity(ctx, dir); ok {
			identities[dir] = identity
		}
	}
	return identities, nil
}

func (w *Writer) directoryIdentity(
	ctx context.Context, dir string,
) (db.RemoteOriginSessionIdentity, bool) {
	if !w.MayDiscoverLocalProject("", dir) {
		return db.RemoteOriginSessionIdentity{}, false
	}
	obs, ok := w.projectIdentityObservation(db.Session{Project: "unnamed", Machine: "local", Cwd: dir})
	// The relationship stays unknown for a missing directory, one outside any
	// repository, and a checkout whose Git metadata may not be read.
	if !ok || obs.WorktreeRelationship != export.WorktreeMain && obs.WorktreeRelationship != export.WorktreeLinked {
		return db.RemoteOriginSessionIdentity{}, false
	}
	// The branch checked out now says nothing about the branch of a session.
	return db.RemoteOriginSessionIdentity{
		Project:              parser.ExtractProjectFromCwdWithBranchContext(ctx, dir, ""),
		RootPath:             obs.RootPath,
		GitRemote:            export.SanitizeGitRemoteForStorage(obs.GitRemote),
		GitRemoteName:        obs.GitRemoteName,
		RepositoryPath:       obs.RepositoryPath,
		WorktreeName:         obs.WorktreeName,
		WorktreeRootPath:     obs.WorktreeRootPath,
		WorktreeRelationship: obs.WorktreeRelationship,
		RemoteResolution:     obs.RemoteResolution,
		RemoteCandidateCount: obs.RemoteCandidateCount,
	}, true
}
