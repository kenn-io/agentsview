package sync

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/export"
)

const (
	defaultCommitLinkResolveBudget = 60 * time.Second
	minCommitLinkRepoBudget        = 2 * time.Second
)

type commitPrefixResolver func(
	context.Context,
	string,
	[]gitlog.CommitPrefixCandidate,
) (map[gitlog.CommitPrefixCandidate]string, error)

func (e *Engine) resolvePendingCommitLinks(ctx context.Context) int {
	e.syncMu.Lock()
	resolved := e.resolvePendingCommitLinksLocked(ctx)
	e.syncMu.Unlock()
	if resolved > 0 {
		e.mu.Lock()
		e.lastSync = time.Now()
		e.lastSyncStats = SyncStats{LinksUpdated: resolved}
		e.mu.Unlock()
		e.emit("sessions")
	}
	return resolved
}

func (e *Engine) expandCommitLocalPath(machine, raw string) string {
	if raw != "~" && !strings.HasPrefix(raw, "~/") && !strings.HasPrefix(raw, `~\`) {
		return raw
	}
	if !e.isLocalMachineAttribution(machine) {
		return raw
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return raw
	}
	if raw == "~" {
		return home
	}
	return filepath.Join(home, filepath.FromSlash(raw[2:]))
}

func (e *Engine) discoverExplicitGitDir(machine, rawGitDir string) (gitDir, commonDir, origin string) {
	if !safeLocalAbsolutePath(rawGitDir) ||
		export.IsAutomountNamespacePath(runtime.GOOS, filepath.Clean(rawGitDir)) ||
		!e.mayDiscoverLocalProject(machine, rawGitDir) {
		return "", "", ""
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(rawGitDir))
	if err != nil || !e.mayDiscoverLocalProject(machine, resolved) {
		return "", "", ""
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", "", ""
	}
	if !info.IsDir() {
		data, err := os.ReadFile(resolved)
		if err != nil {
			return "", "", ""
		}
		line := strings.TrimSpace(string(data))
		line, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return "", "", ""
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return "", "", ""
		}
		if !filepath.IsAbs(line) {
			line = filepath.Join(filepath.Dir(resolved), line)
		}
		if !e.mayDiscoverLocalProject(machine, line) {
			return "", "", ""
		}
		resolved, err = filepath.EvalSymlinks(filepath.Clean(line))
		if err != nil || !e.mayDiscoverLocalProject(machine, resolved) {
			return "", "", ""
		}
	}
	headPath := filepath.Join(resolved, "HEAD")
	if !e.mayProbeLocalPath(headPath) {
		return "", "", ""
	}
	if headInfo, err := os.Stat(headPath); err != nil || headInfo.IsDir() {
		return "", "", ""
	}
	commonDir = resolved
	commondirPath := filepath.Join(resolved, "commondir")
	if !e.mayProbeLocalPath(commondirPath) {
		return "", "", ""
	}
	if data, err := os.ReadFile(commondirPath); err == nil {
		common := strings.TrimSpace(string(data))
		if common != "" {
			if !filepath.IsAbs(common) {
				common = filepath.Join(resolved, common)
			}
			common = filepath.Clean(common)
			if !e.mayProbeLocalPath(common) {
				return "", "", ""
			}
			commonDir = common
		}
	}
	configPath := filepath.Join(commonDir, "config")
	if !e.mayProbeLocalPath(configPath) {
		return "", "", ""
	}
	if selection := export.ResolveRemoteSelection(readGitRemotes(configPath)); selection.Resolution == export.ProjectResolutionResolved {
		origin, _ = export.NormalizeGitRemote(selection.Raw)
	}
	return resolved, commonDir, origin
}

// resolvePendingCommitLinksLocked drains commit_link_resolve_queue in bounded
// work proportional to queued sessions. Each repository gets a fair slice of
// the pass budget and repository order rotates across passes so one slow
// repository cannot starve healthy repositories. Sessions whose repository
// resolution fails, times out, or is canceled remain queued for the next pass.
func (e *Engine) resolvePendingCommitLinksLocked(ctx context.Context) int {
	if e.ephemeral || e.forceParse || e.db.ArchiveContent() != config.ArchiveContentFull || ctx.Err() != nil {
		return 0
	}
	queuedIDs, err := e.db.PendingCommitLinkSessions(ctx)
	if err != nil {
		log.Printf("pending commit link sessions: %v", err)
		return 0
	}
	if len(queuedIDs) == 0 {
		return 0
	}
	candidates, err := e.db.TranscriptCommitLinkCandidates(ctx, queuedIDs)
	if err != nil {
		log.Printf("transcript commit link candidates: %v", err)
		return 0
	}

	type repoBatch struct {
		gitDir     string
		commonDir  string
		origin     string
		candidates []db.CommitLinkCandidate
	}
	byRepo := make(map[string]*repoBatch)
	refreshedIdentity := make(map[string]bool)
	var toStore []db.CommitLink

	for _, c := range candidates {
		var repoRoot, gitDir, commonDir, origin string
		if c.GitDir != "" {
			expandedGitDir := e.expandCommitLocalPath(c.Machine, c.GitDir)
			if !e.cwdFilter.allows(expandedGitDir) {
				continue
			}
			gitDir, commonDir, origin = e.discoverExplicitGitDir(c.Machine, expandedGitDir)
			if gitDir == "" {
				continue
			}
			repoRoot = gitDir
		} else {
			if c.Repository == "" {
				continue
			}
			expandedRepo := e.expandCommitLocalPath(c.Machine, c.Repository)
			if !e.cwdFilter.allows(expandedRepo) {
				continue
			}
			surviving := e.survivingTrailerCwd(c.Machine, expandedRepo)
			cacheKey := c.Machine + "\x00" + surviving
			var identity projectIdentityCacheEntry
			if !refreshedIdentity[cacheKey] {
				refreshedIdentity[cacheKey] = true
				identity = e.refreshProjectIdentity(c.Machine, surviving)
			} else {
				identity = e.cachedProjectIdentity(c.Machine, surviving)
			}
			if identity.gitDir == "" {
				continue
			}
			repoRoot = identity.rootPath
			gitDir, commonDir, _ = gitDirectoryContext(repoRoot, e.mayProbeLocalPath)
			if gitDir == "" {
				continue
			}
			origin, _ = export.NormalizeGitRemote(identity.gitRemote)
		}
		if c.Verified && origin == "" {
			continue
		}
		batch := byRepo[repoRoot]
		if batch == nil {
			batch = &repoBatch{gitDir: gitDir, commonDir: commonDir, origin: origin}
			byRepo[repoRoot] = batch
		}
		batch.candidates = append(batch.candidates, c)
	}

	repoRoots := slices.Sorted(maps.Keys(byRepo))
	if e.commitLinkRepoCursor != "" && len(repoRoots) > 1 {
		idx, found := slices.BinarySearch(repoRoots, e.commitLinkRepoCursor)
		if found {
			idx = (idx + 1) % len(repoRoots)
		}
		if idx > 0 && idx < len(repoRoots) {
			repoRoots = slices.Concat(repoRoots[idx:], repoRoots[:idx])
		}
	}

	deadline := time.Now().Add(defaultCommitLinkResolveBudget)
	resolvePrefixes := e.resolveCommitPrefixesHook
	if resolvePrefixes == nil {
		resolvePrefixes = gitlog.ResolveCommitPrefixes
	}

	failedSessions := make(map[string]struct{})
	markBatchFailed := func(batch *repoBatch) {
		for _, c := range batch.candidates {
			failedSessions[c.SessionID] = struct{}{}
		}
	}

	for i, repoRoot := range repoRoots {
		batch := byRepo[repoRoot]
		if batch == nil {
			continue
		}
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			markBatchFailed(batch)
			continue
		}
		e.commitLinkRepoCursor = repoRoot
		if !e.mayProbeLocalPath(filepath.Join(batch.gitDir, "HEAD")) ||
			!e.mayProbeLocalPath(filepath.Join(batch.gitDir, "commondir")) ||
			!e.mayProbeLocalPath(filepath.Join(batch.commonDir, "config")) {
			continue
		}
		if _, err := os.Stat(filepath.Join(batch.gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
			continue
		}

		remainingRepos := len(repoRoots) - i
		repoBudget := remaining / time.Duration(remainingRepos)
		if repoBudget < minCommitLinkRepoBudget {
			repoBudget = min(minCommitLinkRepoBudget, remaining)
		}
		func() {
			repoCtx, repoCancel := context.WithTimeout(ctx, repoBudget)
			defer repoCancel()

			needsObjFmt := false
			for _, c := range batch.candidates {
				if !c.Verified && len(c.SHA) == 40 {
					needsObjFmt = true
					break
				}
			}
			isSHA256 := false
			if needsObjFmt {
				objFmt, err := gitlog.ObjectFormat(repoCtx, repoRoot)
				if err != nil {
					log.Printf("detect commit object format in %s: %v", repoRoot, err)
					markBatchFailed(batch)
					return
				}
				isSHA256 = objFmt == "sha256"
			}

			var toResolve []db.CommitLinkCandidate
			var queries []gitlog.CommitPrefixCandidate
			for _, c := range batch.candidates {
				if c.Verified {
					if batch.origin == "" {
						continue
					}
					toResolve = append(toResolve, c)
					queries = append(queries, gitlog.CommitPrefixCandidate{ShortSHA: c.SHA, Subject: c.Subject})
					continue
				}
				if len(c.SHA) == 40 && !isSHA256 && batch.origin == "" {
					toStore = append(toStore, db.CommitLink{
						SessionID:      c.SessionID,
						SHA:            c.SHA,
						Branch:         c.Branch,
						Subject:        c.Subject,
						Repository:     c.Repository,
						MessageOrdinal: c.MessageOrdinal,
						CallIndex:      c.CallIndex,
						ToolUseID:      c.ToolUseID,
						CommittedAt:    c.CommittedAt,
					})
					continue
				}
				toResolve = append(toResolve, c)
				queries = append(queries, gitlog.CommitPrefixCandidate{ShortSHA: c.SHA, Subject: c.Subject})
			}
			if len(queries) == 0 {
				return
			}
			resolved, err := resolvePrefixes(repoCtx, repoRoot, queries)
			if err != nil {
				log.Printf("resolve commit links in %s: %v", repoRoot, err)
				markBatchFailed(batch)
				return
			}
			for _, c := range toResolve {
				fullSHA, ok := resolved[gitlog.CommitPrefixCandidate{ShortSHA: c.SHA, Subject: c.Subject}]
				if c.Verified {
					if !ok || fullSHA != c.SHA {
						continue
					}
					toStore = append(toStore, db.CommitLink{
						SessionID:      c.SessionID,
						SHA:            c.SHA,
						Branch:         c.Branch,
						Subject:        c.Subject,
						Repository:     c.Repository,
						Origin:         batch.origin,
						MessageOrdinal: c.MessageOrdinal,
						CallIndex:      c.CallIndex,
						ToolUseID:      c.ToolUseID,
						CommittedAt:    c.CommittedAt,
					})
					continue
				}
				if len(c.SHA) == 40 && !isSHA256 {
					origin := ""
					if ok && fullSHA == c.SHA {
						origin = batch.origin
					}
					toStore = append(toStore, db.CommitLink{
						SessionID:      c.SessionID,
						SHA:            c.SHA,
						Branch:         c.Branch,
						Subject:        c.Subject,
						Repository:     c.Repository,
						Origin:         origin,
						MessageOrdinal: c.MessageOrdinal,
						CallIndex:      c.CallIndex,
						ToolUseID:      c.ToolUseID,
						CommittedAt:    c.CommittedAt,
					})
					continue
				}
				if !ok || !db.IsFullCommitSHA(fullSHA) || (isSHA256 && len(fullSHA) != 64) {
					continue
				}
				toStore = append(toStore, db.CommitLink{
					SessionID:      c.SessionID,
					SHA:            fullSHA,
					Branch:         c.Branch,
					Subject:        c.Subject,
					Repository:     c.Repository,
					Origin:         batch.origin,
					MessageOrdinal: c.MessageOrdinal,
					CallIndex:      c.CallIndex,
					ToolUseID:      c.ToolUseID,
					CommittedAt:    c.CommittedAt,
				})
			}
		}()
	}

	var stored int
	if len(toStore) > 0 {
		stored, err = e.db.StoreResolvedCommitLinks(ctx, toStore)
		if err != nil {
			log.Printf("store resolved commit links: %v", err)
			return 0
		}
	}

	doneIDs := make([]string, 0, len(queuedIDs))
	for _, id := range queuedIDs {
		if _, failed := failedSessions[id]; !failed {
			doneIDs = append(doneIDs, id)
		}
	}
	if len(doneIDs) > 0 && ctx.Err() == nil {
		if err := e.db.ClearPendingCommitLinkSessions(ctx, doneIDs); err != nil {
			log.Printf("clear pending commit link sessions: %v", err)
		}
	}
	return stored
}
