package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// The collector may already have flushed a fork before another worker notices
// a new parent page. Revoke freshness before the pass reports completion.
func (e *Engine) finishCodexParentInventoryBatch(ctx context.Context, stats *SyncStats) error {
	sources, err := codex.ValidateCodexParentInventoryBatch(ctx)
	// Like collector flushes, demotion must finish even when parsing was canceled.
	completionCtx := context.WithoutCancel(ctx)
	for _, source := range sources {
		stats.recordDeferred(source.Path)
		stats.recordRetryCause(sourcefile.RetryCause{Path: source.Path, Reason: "Codex parent inventory changed"})
		e.files.InvalidateVerifiedSource(source.Agent, source.Path)
		e.writer.UnresolvedCodexForks.Invalidate(sessionwrite.VerifiedSourceKey{Agent: source.Agent, Path: source.Path})
		target := e.writer.EffectiveSourcePath(source.Path)
		ids, readErr := e.writer.DB.ListSessionIDsByFilePath(completionCtx, target, string(source.Agent))
		err = errors.Join(err, readErr)
		if readErr == nil {
			if e.writer.ArchiveStore != nil {
				var preserve []string
				for _, id := range ids {
					stored, lookupErr := sourcefile.SavedHistory(completionCtx, e.writer.ArchiveStore, id)
					err = errors.Join(err, lookupErr)
					if lookupErr == nil && stored != nil {
						preserve = append(preserve, id)
					}
				}
				if len(preserve) > 0 {
					_, deleteErr := e.writer.DB.DeleteParserExcludedSessions(completionCtx, preserve)
					err = errors.Join(err, deleteErr)
					if deleteErr == nil {
						stats.deferredPreservedIDs = append(stats.deferredPreservedIDs, preserve...)
						ids = slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(preserve, id) })
					}
				}
			}
			err = errors.Join(err, e.writer.DB.SetSessionDataVersionsContext(completionCtx, ids, max(db.CurrentDataVersion()-1, 0)))
		}
		_, clearErr := e.files.ClearSkipPersistent(completionCtx, sessionwrite.ProviderAgentSkipCacheKey(source.Path, source.Agent))
		err = errors.Join(err, clearErr, e.writer.DB.DeleteProviderStatHash(completionCtx, source.Agent, target))
	}
	if err != nil {
		err = fmt.Errorf("validate Codex parent inventory: %w", err)
		stats.RecordFailed()
		if e.writer.ArchiveStore != nil {
			stats.abort(err.Error())
		}
		return err
	}
	return nil
}
