package sync

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// ReconcileCommitTrailers discovers editor commits independently of source writes.
func (e *Engine) ReconcileCommitTrailers(ctx context.Context) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if e.reconcileCommitTrailersLocked(ctx) > 0 {
		e.emit("sessions")
	}
}

func (e *Engine) reconcileCommitTrailersLocked(ctx context.Context) int {
	return e.reconcileCommitTrailersWithBudget(ctx, 60*time.Second)
}

// A nonpositive budget permits one repository attempt before yielding.
func (e *Engine) reconcileCommitTrailersWithBudget(ctx context.Context, budget time.Duration) (stored int) {
	if e.noTrailerScan || e.files.Ephemeral || e.writer.ForceParse || e.writer.DB.ArchiveContent().UsageOnly() {
		return
	}
	repositories, err := e.writer.DB.TrailerRepositories(ctx)
	if err != nil {
		log.Printf("trailer repositories: %v", err)
		return
	}
	type trailerRepoTarget struct {
		rootPath string
		origin   string
	}
	paths := map[string]trailerRepoTarget{}
	refreshedIdentity := map[string]bool{}
	for _, r := range repositories {
		if !e.writer.CwdFilter.Allows(r.Cwd) {
			continue
		}
		surviving := e.survivingTrailerCwd(r.Machine, r.Cwd)
		cacheKey := r.Machine + "\x00" + surviving
		var identity sessionwrite.ProjectIdentityCacheEntry
		if !refreshedIdentity[cacheKey] {
			refreshedIdentity[cacheKey] = true
			identity = e.writer.RefreshProjectIdentity(r.Machine, surviving)
		} else {
			identity = e.writer.CachedProjectIdentity(r.Machine, surviving)
		}
		if identity.GitDir == "" {
			continue
		}
		key := identity.RepositoryPath
		if key == "" {
			key = identity.RootPath
		}
		origin, _ := export.NormalizeGitRemote(identity.GitRemote)
		paths[key] = trailerRepoTarget{rootPath: identity.RootPath, origin: origin}
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	start := time.Now()
	if e.trailerScanAttempts == nil {
		e.trailerScanAttempts = make(map[string]time.Time)
	}
	order := slices.Sorted(maps.Keys(paths))
	slices.SortStableFunc(order, func(a, b string) int {
		return e.trailerScanAttempts[a].Compare(e.trailerScanAttempts[b])
	})
	for _, repo := range order {
		if ctx.Err() != nil {
			return
		}
		// Failed scans also yield their place to repositories still waiting.
		e.trailerScanAttempts[repo] = time.Now()
		target := paths[repo]
		n, err := e.reconcileRepositoryTrailers(ctx, repo, target.rootPath, target.origin)
		if err != nil {
			log.Printf("commit trailers in %s: %v", repo, err)
		}
		stored += n
		if time.Since(start) >= budget {
			return
		}
	}
	return stored
}

// survivingTrailerCwd returns the nearest existing ancestor of a session cwd.
// Archived sessions can name temporary subdirectories that were removed, and
// the checkout that contained them still holds the session's commits.
func (e *Engine) survivingTrailerCwd(machine, cwd string) string {
	if !sessionwrite.SafeLocalAbsolutePath(cwd) {
		return cwd
	}
	for dir := filepath.Clean(cwd); e.writer.MayDiscoverLocalProject(machine, dir); {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return cwd
}

func (e *Engine) reconcileRepositoryTrailers(ctx context.Context, repo, path, origin string) (int, error) {
	gitDir, commonDir, _ := sessionwrite.GitDirectoryContext(path, e.writer.MayProbeLocalPath)
	if !e.writer.MayProbeLocalPath(filepath.Join(gitDir, "HEAD")) ||
		!e.writer.MayProbeLocalPath(filepath.Join(gitDir, "commondir")) ||
		!e.writer.MayProbeLocalPath(filepath.Join(commonDir, "config")) {
		return 0, nil
	}
	// A checkout whose worktree record was pruned still has a .git file
	// naming the removed directory. Git cannot open it, and a failed scan
	// every pass would only repeat the same error.
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	commits, err := gitlog.ScanCommitTrailers(ctx, path)
	if err != nil {
		return 0, err
	}
	if !e.writer.CwdFilter.Empty() {
		for i := range commits {
			allowed := commits[i].Sessions[:0]
			for _, value := range commits[i].Sessions {
				agent, id, ok := strings.Cut(value, ":")
				def, known := parser.AgentByPrefix(strings.TrimPrefix(agent+":", "claude:"))
				if !ok || !known {
					continue
				}
				session, err := e.writer.DB.GetSessionFull(ctx, def.IDPrefix+id)
				if err != nil {
					return 0, err
				}
				if session != nil && e.writer.CwdFilter.Allows(session.Cwd) {
					allowed = append(allowed, value)
				}
			}
			commits[i].Sessions = allowed
		}
	}
	return e.writer.DB.StoreTrailerCommitLinks(ctx, repo, origin, commits)
}
