package sync

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// Check every unreserved member before staging freshness or session writes.
func (e *Engine) validateSourceSessionOwnership(ctx context.Context, res sourcefile.Result) (map[string]bool, error) {
	ids := make([]string, 0, len(res.Results)+len(res.ExcludedSessionIDs)+len(res.EmptyPlaceholderSessionIDs)+1)
	for _, result := range res.Results {
		ids = append(ids, sessionwrite.ApplyIDPrefixToID(e.writer.IDPrefix, result.Session.ID))
	}
	ids = append(ids, e.writer.ApplyIDPrefixToSessionIDs(res.ExcludedSessionIDs)...)
	ids = append(ids, e.writer.ApplyIDPrefixToSessionIDs(res.EmptyPlaceholderSessionIDs)...)
	if res.Incremental != nil {
		ids = append(ids, sessionwrite.ApplyIDPrefixToID(e.writer.IDPrefix, res.Incremental.SessionID))
	}
	reserved, err := e.writer.DB.SessionPushReservations(ctx, ids)
	if err != nil {
		return nil, err
	}
	baseline := e.writer.HistoryDB()
	for _, result := range res.Results {
		if reserved[sessionwrite.ApplyIDPrefixToID(e.writer.IDPrefix, result.Session.ID)] {
			continue
		}
		session, err := ingest.ConvertSessionContext(ctx, result.Session, nil)
		if err != nil {
			return nil, err
		}
		if err := e.writer.ApplyRemoteRewritesContext(ctx, &session, nil); err != nil {
			return nil, err
		}
		provenance, err := e.writer.SessionArchiveProvenance(&session, result.Session.ID)
		if err != nil {
			return nil, err
		}
		if baseline != e.writer.DB && provenance != nil {
			if err := baseline.CheckExistingArchiveProvenance(ctx, session.ID, *provenance); err != nil {
				return nil, err
			}
		}
		if err := e.writer.DB.CheckArchiveSessionProvenance(ctx, session, provenance); err != nil {
			return nil, err
		}
	}
	if !e.files.SourceAllowsParserExclusions(res) {
		return reserved, nil
	}
	var excluded []string
	for _, id := range e.writer.ApplyIDPrefixToSessionIDs(res.ExcludedSessionIDs) {
		if id == "" || reserved[id] {
			continue
		}
		if err := e.writer.DB.CheckArchiveSessionProvenance(ctx, db.Session{ID: id}, nil); err != nil {
			return nil, err
		}
		excluded = append(excluded, id)
	}
	if len(excluded) > 0 && e.parserExclusionPolicy != nil {
		if err := e.parserExclusionPolicy(ctx, excluded); err != nil {
			return nil, err
		}
	}
	return reserved, nil
}

// SyncAttachedSource checks completion and prepares one source under the sync
// lock, so a concurrent rebuild cannot make the selected pending work stale.
func (e *Engine) SyncAttachedSource(ctx context.Context, source db.ArchiveSourceProvenance, target string,
	prepare func() (EngineConfig, string, func() error, error), progress ProgressFunc,
) (stats SyncStats, retErr error) {
	retErr = e.RunExclusive(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.writer.ArchiveStore == nil {
			pending, err := e.writer.DB.ArchiveSourcePending(ctx, source, target)
			if err != nil || !pending {
				return err
			}
		}
		// Restores take no sync lock; fence completion against one that lands
		// after this parse has skipped the trashed member.
		observed, err := e.writer.DB.ArchiveSourceCompletion(ctx, source)
		if err != nil {
			return err
		}
		cfg, path, cleanup, err := prepare()
		if err != nil {
			return err
		}
		if cfg.ArchiveWriteProvenance == nil || cleanup == nil {
			return errors.New("archive source ownership and cleanup are required")
		}
		// Only scoped bulk writes publish ownership with content.
		if !cfg.DiscardPendingWritesOnCancel {
			return errors.New("archive source writes require scoped bulk publication")
		}
		baseline := e.writer.HistoryDB()
		active, err := baseline.ArchiveSourceSessionIDs(ctx, source.Source)
		if err != nil {
			return err
		}
		seen := make(map[string]bool)
		policy := cfg.ArchiveSessionPolicy
		cfg.ArchiveSessionPolicy = func(ctx context.Context, session *db.Session, native string) (bool, error) {
			seen[session.ID] = true
			if policy != nil {
				keep, err := policy(ctx, session, native)
				if err != nil || !keep {
					return keep, err
				}
			}
			return true, nil
		}
		cfg.ParserExclusionPolicy = func(ctx context.Context, ids []string) error {
			for _, id := range ids {
				existing, err := baseline.GetSessionFull(ctx, id)
				if err != nil {
					return err
				}
				if existing != nil {
					return errors.New("archive parser exclusion conflicts with an existing session")
				}
			}
			return nil
		}
		child := NewEngine(ctx, e.writer.DB, cfg)
		defer child.Close()
		child.writer.ArchiveStore, child.writer.ArchiveRebuildIndex = e.writer.ArchiveStore, e.writer.ArchiveRebuildIndex
		child.files.DeferredSourceCwd, child.deferredNativeTitles = e.files.DeferredSourceCwd, e.deferredNativeTitles
		if progress != nil {
			progress(Progress{Phase: PhaseSyncing, Detail: "Reading archived session"})
		}
		parseErr := child.ReparsePathsContext(ctx, []string{path})
		stats = child.LastSyncStats()
		stats.nonContainerDiscovered = stats.filesDiscovered
		if parseErr != nil {
			return parseErr
		}
		if stats.TotalSessions == 0 || !stats.ProcessingComplete() {
			return errors.New("archive source parse incomplete")
		}
		for _, id := range active {
			if !seen[id] {
				return fmt.Errorf("archive parser did not retain active session %s", id)
			}
		}
		if err := cleanup(); err != nil {
			return err
		}
		return e.writer.DB.CompleteArchiveSourceFrom(ctx, source, target, observed)
	})
	if stats.ChangedArchive() {
		e.emit("sessions")
	}
	return stats, retErr
}
