package sync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
	r := &directoryResolver{
		Engine: &Engine{
			scanProtectedPaths: scanProtectedPaths,
			homeDir:            userHomeDirOrEmpty(),
			goos:               runtime.GOOS,
		},
		deletedWorktrees: make(map[string][]string),
	}
	identities := make(map[string]db.RemoteOriginSessionIdentity, len(dirs))
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if identity, ok := r.directoryIdentity(ctx, dir); ok {
			identities[dir] = identity
		}
	}
	return identities, nil
}

// directoryResolver uses an engine's local Git discovery without an archive.
type directoryResolver struct {
	*Engine
	deletedWorktrees map[string][]string // by repository path
}

func (r *directoryResolver) directoryIdentity(
	ctx context.Context, dir string,
) (db.RemoteOriginSessionIdentity, bool) {
	if !r.mayDiscoverLocalProject("", dir) {
		return db.RemoteOriginSessionIdentity{}, false
	}
	named := dir
	obs, ok := r.verifiedCheckout(dir)
	if !ok {
		obs, named, ok = r.missingDirectoryCheckout(ctx, filepath.Clean(dir))
	}
	if !ok {
		return db.RemoteOriginSessionIdentity{}, false
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, named, "")
	if project == "" {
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
func (r *directoryResolver) verifiedCheckout(dir string) (export.ProjectIdentityObservation, bool) {
	obs, ok := r.projectIdentityObservation(db.Session{Project: "checkout", Machine: "local", Cwd: dir})
	return obs, ok && (obs.WorktreeRelationship == export.WorktreeMain ||
		obs.WorktreeRelationship == export.WorktreeLinked)
}

// missingDirectoryCheckout resolves a deleted directory: a folder removed from
// a surviving checkout, or a deleted worktree that its repository still lists.
// Surviving neighbors alone do not show which repository a folder belonged to.
// It also returns an existing folder of that repository, which names the
// project; the neighbors of the deleted one can belong to another repository.
func (r *directoryResolver) missingDirectoryCheckout(
	ctx context.Context, dir string,
) (obs export.ProjectIdentityObservation, named string, ok bool) {
	parent := dir
	for {
		if _, err := os.Stat(parent); err == nil {
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return obs, "", false
		}
		parent = next
	}
	if parent == dir {
		return obs, "", false
	}
	type checkout struct {
		obs   export.ProjectIdentityObservation
		named string
		ok    bool
	}
	surviving, neighbor := checkout{named: parent}, checkout{}
	surviving.obs, surviving.ok = r.verifiedCheckout(parent)
	// Without siblings to scan, the root found for dir is just its parent's.
	around, _ := parser.FindGitRepoRoot(ctx, parent)
	if root, _ := parser.FindGitRepoRoot(ctx, dir); root != "" && root != around {
		neighbor.named = root
		neighbor.obs, neighbor.ok = r.verifiedCheckout(root)
	}
	// A worktree folder can sit inside its own repository, so a listed
	// worktree comes before the checkout around it.
	for _, repository := range []checkout{surviving, neighbor} {
		if !repository.ok {
			continue
		}
		worktree := r.deletedWorktreeHolding(repository.obs.RepositoryPath, dir)
		if worktree == "" {
			continue
		}
		// The repository's own checkout says nothing about the lost one.
		obs = repository.obs
		obs.RootPath, obs.WorktreeRootPath = worktree, worktree
		obs.WorktreeName = filepath.Base(worktree)
		obs.WorktreeRelationship = export.WorktreeLinked
		obs.CheckoutState, obs.GitBranch = export.CheckoutUnknown, ""
		return obs, repository.named, true
	}
	// A home directory kept in Git surrounds every project below it, and
	// worktrees of another repository beside dir contradict the checkout
	// around them. Neither shows where the deleted folder belonged.
	if !surviving.ok || r.isHomeDir(surviving.obs.RootPath) ||
		neighbor.ok && neighbor.obs.RepositoryPath != surviving.obs.RepositoryPath {
		return obs, "", false
	}
	return surviving.obs, surviving.named, true
}

func (r *directoryResolver) isHomeDir(path string) bool {
	return r.homeDir != "" && path == resolveExistingPathPrefix(r.homeDir)
}

// deletedWorktreeHolding returns the deleted worktree of repository that held
// dir, by the checkout paths Git records for its linked worktrees.
func (r *directoryResolver) deletedWorktreeHolding(repository, dir string) string {
	worktrees, ok := r.deletedWorktrees[repository]
	if !ok {
		worktrees = r.listDeletedWorktrees(repository)
		r.deletedWorktrees[repository] = worktrees
	}
	dir = resolveExistingPathPrefix(dir)
	holding := ""
	for _, worktree := range worktrees {
		if len(worktree) > len(holding) && lexicalPathContains(worktree, dir) {
			holding = worktree
		}
	}
	return holding
}

func (r *directoryResolver) listDeletedWorktrees(repository string) []string {
	commonDir := filepath.Join(repository, ".git")
	if !r.mayProbeLocalPath(commonDir) {
		return nil
	}
	if _, err := os.Stat(commonDir); err != nil {
		commonDir = repository // a bare repository is its own Git directory
	}
	entriesDir := filepath.Join(commonDir, "worktrees")
	if !r.mayProbeLocalPath(entriesDir) {
		return nil
	}
	entries, err := os.ReadDir(entriesDir)
	if err != nil {
		return nil
	}
	var worktrees []string
	for _, entry := range entries {
		entryDir := filepath.Join(entriesDir, entry.Name())
		pointer := filepath.Join(entryDir, "gitdir")
		if !r.mayProbeLocalPath(pointer) {
			continue
		}
		data, err := os.ReadFile(pointer)
		if err != nil {
			continue
		}
		gitFile := strings.TrimSpace(string(data))
		if !filepath.IsAbs(gitFile) {
			gitFile = filepath.Join(entryDir, gitFile)
		}
		worktree := filepath.Dir(gitFile)
		if !r.mayProbeLocalPath(worktree) {
			continue
		}
		if _, err := os.Stat(worktree); err == nil {
			continue
		}
		worktrees = append(worktrees, resolveExistingPathPrefix(worktree))
	}
	return worktrees
}
