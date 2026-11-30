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
		origin     string
		candidates []db.CommitLinkCandidate
	}
	byRepo := make(map[string]*repoBatch)
	var toStore []db.CommitLink
	var toRemove []db.CommitLinkRef

	for _, c := range candidates {
		if c.Repository == "" || !e.cwdFilter.allows(c.Repository) {
			continue
		}
		identity := e.cachedProjectIdentity(c.Machine, e.survivingTrailerCwd(c.Machine, c.Repository))
		if identity.gitDir == "" {
			continue
		}
		origin, _ := export.NormalizeGitRemote(identity.gitRemote)
		if len(c.SHA) == 64 && db.IsFullCommitSHA(c.SHA) {
			if origin != "" {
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
			}
			continue
		}
		batch := byRepo[identity.rootPath]
		if batch == nil {
			batch = &repoBatch{origin: origin}
			byRepo[identity.rootPath] = batch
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
		gitDir, commonDir, _ := gitDirectoryContext(repoRoot, e.mayProbeLocalPath)
		if !e.mayProbeLocalPath(filepath.Join(gitDir, "HEAD")) ||
			!e.mayProbeLocalPath(filepath.Join(gitDir, "commondir")) ||
			!e.mayProbeLocalPath(filepath.Join(commonDir, "config")) {
			continue
		}
		if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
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

			has40 := false
			for _, c := range batch.candidates {
				if len(c.SHA) == 40 {
					has40 = true
					break
				}
			}
			isSHA256 := false
			if has40 {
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
				if len(c.SHA) == 40 && !isSHA256 {
					if batch.origin != "" {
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
					}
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
				if isSHA256 && len(c.SHA) == 40 {
					toRemove = append(toRemove, db.CommitLinkRef{SessionID: c.SessionID, SHA: c.SHA})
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
	if len(toStore) > 0 || len(toRemove) > 0 {
		stored, err = e.db.ApplyResolvedCommitLinks(ctx, toStore, toRemove)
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
