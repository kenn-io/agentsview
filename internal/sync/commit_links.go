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

func (e *Engine) resolveTranscriptCommitLinksForSessions(ctx context.Context, sessionIDs []string) int {
	if e.ephemeral || e.forceParse || e.db.ArchiveContent() != config.ArchiveContentFull || len(sessionIDs) == 0 {
		return 0
	}
	stored, _ := e.resolveTranscriptCommitLinks(ctx, sessionIDs)
	return stored
}

func (e *Engine) resolveAllTranscriptCommitLinksLocked(ctx context.Context) int {
	if e.ephemeral || e.forceParse || e.db.ArchiveContent() != config.ArchiveContentFull {
		return 0
	}
	stored, _ := e.resolveTranscriptCommitLinks(ctx, nil)
	return stored
}

func (e *Engine) resolvePendingTranscriptCommitLinksLocked(ctx context.Context) int {
	if e.ephemeral || e.forceParse || e.db.ArchiveContent() != config.ArchiveContentFull {
		return 0
	}
	pending, err := e.db.CommitLinksResolvePending(ctx)
	if err != nil || !pending {
		return 0
	}
	stored, complete := e.resolveTranscriptCommitLinks(ctx, nil)
	if complete && ctx.Err() == nil {
		if err := e.db.ClearCommitLinksResolvePending(ctx); err != nil {
			log.Printf("clear commit link resolve pending: %v", err)
		}
	}
	return stored
}

func (e *Engine) resolveTranscriptCommitLinks(ctx context.Context, sessionIDs []string) (int, bool) {
	candidates, err := e.db.TranscriptCommitLinkCandidates(ctx, sessionIDs)
	if err != nil {
		log.Printf("transcript commit link candidates: %v", err)
		return 0, false
	}
	if len(candidates) == 0 {
		return 0, true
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

	complete := true
	for _, repoRoot := range slices.Sorted(maps.Keys(byRepo)) {
		if resolveCtx.Err() != nil {
			complete = false
			break
		}
		batch := byRepo[repoRoot]
		if batch == nil {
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
			complete = false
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

	if len(toStore) == 0 {
		return 0, complete
	}
	stored, err := e.db.StoreResolvedCommitLinks(ctx, toStore)
	if err != nil {
		log.Printf("store resolved commit links: %v", err)
		return 0, false
	}
	return stored, complete
}
