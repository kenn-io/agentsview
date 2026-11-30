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

// resolvePendingCommitLinksLocked drains commit_link_resolve_queue in bounded
// work proportional to queued sessions. Sessions whose repository resolution
// fails, times out, or is canceled remain queued for the next pass.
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

	for _, c := range candidates {
		if c.Repository == "" || !e.cwdFilter.allows(c.Repository) {
			continue
		}
		identity := e.cachedProjectIdentity(c.Machine, e.survivingTrailerCwd(c.Machine, c.Repository))
		if identity.gitDir == "" {
			continue
		}
		origin, _ := export.NormalizeGitRemote(identity.gitRemote)
		if db.IsFullCommitSHA(c.SHA) {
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

	resolveCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	failedSessions := make(map[string]struct{})
	markBatchFailed := func(batch *repoBatch) {
		for _, c := range batch.candidates {
			failedSessions[c.SessionID] = struct{}{}
		}
	}

	for _, repoRoot := range slices.Sorted(maps.Keys(byRepo)) {
		batch := byRepo[repoRoot]
		if batch == nil {
			continue
		}
		if resolveCtx.Err() != nil {
			markBatchFailed(batch)
			continue
		}
		gitDir, commonDir, _ := gitDirectoryContext(repoRoot, e.mayProbeLocalPath)
		if !e.mayProbeLocalPath(filepath.Join(gitDir, "HEAD")) ||
			!e.mayProbeLocalPath(filepath.Join(gitDir, "commondir")) ||
			!e.mayProbeLocalPath(filepath.Join(commonDir, "config")) {
			continue
		}
		if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		queries := make([]gitlog.CommitPrefixCandidate, 0, len(batch.candidates))
		for _, c := range batch.candidates {
			queries = append(queries, gitlog.CommitPrefixCandidate{ShortSHA: c.SHA, Subject: c.Subject})
		}
		resolved, err := gitlog.ResolveCommitPrefixes(resolveCtx, repoRoot, queries)
		if err != nil {
			log.Printf("resolve commit links in %s: %v", repoRoot, err)
			markBatchFailed(batch)
			continue
		}
		for _, c := range batch.candidates {
			fullSHA, ok := resolved[gitlog.CommitPrefixCandidate{ShortSHA: c.SHA, Subject: c.Subject}]
			if !ok || !db.IsFullCommitSHA(fullSHA) {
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
