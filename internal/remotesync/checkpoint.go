package remotesync

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"log"
	"path/filepath"
	"time"

	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

const mirrorCheckpointPrefix = "remote_import_progress:"

// Keep one checkpoint per host in the archive that received the writes.
// Only its ID goes in the bounded journal, even for a full import. Neither
// half alone is sufficient to skip a source.
type mirrorCheckpoint struct {
	ID          string
	DatabaseID  string
	DataVersion int
	Sources     syncpkg.RemoteImportProgress
}

func (pending *PreparedDeltaImport) startCheckpoint(
	ctx context.Context, id string, journal MirrorChangeJournal, observed []string, reset bool,
) mirrorCheckpoint {
	databaseID, err := pending.database.GetDatabaseID(ctx)
	if err != nil {
		log.Printf("remote sync: read checkpoint database identity: %v", err)
		return mirrorCheckpoint{}
	}
	checkpoint := mirrorCheckpoint{
		ID: id, DatabaseID: databaseID, DataVersion: db.CurrentDataVersion(),
		Sources: make(syncpkg.RemoteImportProgress),
	}
	if id != "" && !reset {
		raw, err := pending.database.GetSyncState(ctx, mirrorCheckpointPrefix+pending.layout.paths.host)
		var saved mirrorCheckpoint
		if err == nil && raw != "" {
			err = json.Unmarshal([]byte(raw), &saved)
		}
		if err == nil && saved.ID == id && saved.DatabaseID == databaseID &&
			saved.DataVersion == checkpoint.DataVersion && saved.Sources != nil {
			err = pending.invalidateChanges(ctx, saved.Sources, journal, observed)
			if err == nil {
				checkpoint.Sources = saved.Sources
			}
		}
		if err != nil {
			log.Printf("remote sync: replay without checkpoint: %v", err)
		}
	}
	pending.config.RemoteProgress = checkpoint.Sources
	return checkpoint
}

// Use the same attribution as the import. A companion or shared database
// can change a source whose own path and mtime did not change. Full journals
// have no individual entries, so plan just this transfer for invalidation.
func (pending *PreparedDeltaImport) invalidateChanges(
	ctx context.Context, sources syncpkg.RemoteImportProgress, journal MirrorChangeJournal, observed []string,
) error {
	if len(observed) == 0 {
		return nil
	}
	paths := make([]string, 0, len(observed))
	for _, path := range observed {
		physical, err := safeLocalArchivePath(pending.layout.paths.root, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		paths = append(paths, physical)
	}
	if !journal.FullImport {
		changed := make(map[string]struct{}, len(paths))
		for _, path := range paths {
			changed[path] = struct{}{}
		}
		sources.Invalidate(pending.plan.PruneScope(changed))
		return nil
	}
	planner := syncpkg.NewEngine(ctx, pending.database, pending.config)
	defer planner.Close()
	plan, err := planner.PlanChangedPathsContext(ctx, paths)
	if err != nil {
		return err
	}
	sources.Invalidate(syncpkg.ChangedPathPruneScope{Files: plan.Files, FallbackProviders: plan.FallbackProviders})
	return nil
}

// Save after cancellation while still holding the mirror lock. Failure of
// either write leaves the original journal replayable, at worst repeating work.
func (p *PreparedRemote) finishCheckpoint(ctx context.Context) {
	m := p.mirrorImport
	checkpoint := m.checkpoint
	if checkpoint.DatabaseID == "" {
		return
	}
	if checkpoint.ID == "" && (m.outcome == JournalRetired || len(checkpoint.Sources) == 0) {
		return
	}
	ctx, cancel := context.WithTimeout(syncpkg.WithFreshWriteTurn(context.WithoutCancel(ctx)), 3*time.Minute)
	defer cancel()
	key := mirrorCheckpointPrefix + p.sync.Host
	if m.outcome == JournalRetired {
		if err := serialize(ctx, func() error { return p.sync.DB.DeleteSyncState(ctx, key) }); err != nil {
			log.Printf("remote sync: clear checkpoint: %v", err)
		}
		return
	}
	checkpoint.ID = rand.Text()
	data, err := json.Marshal(checkpoint)
	if err == nil {
		err = serialize(ctx, func() error {
			return p.sync.DB.SetSyncStatesForDatabase(ctx, checkpoint.DatabaseID, map[string]string{key: string(data)})
		})
	}
	if err == nil {
		m.journal.ResumeID = checkpoint.ID
		err = p.replaceJournal(m.journalPath, m.journal)
	}
	if err != nil {
		log.Printf("remote sync: save checkpoint: %v", err)
	}
}
