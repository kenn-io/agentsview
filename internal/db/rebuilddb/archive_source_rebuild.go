package rebuilddb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// CopyAttachedArchiveStateFrom supplies identity and completion state before
// replacement sessions are parsed and reserves ownership until rows are restored.
func (store *Rebuild) CopyAttachedArchiveStateFrom(ctx context.Context, source string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old_db", source); err != nil {
		return err
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db") }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := copyAttachedArchiveStateTx(ctx, tx); err != nil {
		return err
	}
	owners := make(map[string]db.ArchiveSessionProvenance)
	if db.OldDBHasTable(ctx, tx, "archive_session_provenance") {
		rows, err := tx.QueryContext(ctx, `SELECT session_id,archive_id,device_id,root_id,source_key,manifest_id,native_session_id FROM old_db.archive_session_provenance`)
		if err != nil {
			return fmt.Errorf("reading attached archive ownership: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var owner db.ArchiveSessionProvenance
			source := &owner.Source
			if err := rows.Scan(&id, &source.ArchiveID, &source.DeviceID, &source.RootID, &source.SourceKey, &owner.ManifestID, &owner.NativeSessionID); err != nil {
				return fmt.Errorf("reading attached archive owner: %w", err)
			}
			owners[id] = owner
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	store.ArchiveRebuildProvenance.Store(&owners)
	return nil
}

func copyAttachedArchiveStateTx(ctx context.Context, tx *sql.Tx) error {
	// This existing pre-parse ownership barrier also reserves immutable pushes.
	if err := db.CopySessionPushReceiptsTx(ctx, tx); err != nil {
		return err
	}
	for _, item := range []struct{ table, columns string }{
		{"archive_attachments", "repository_id,snapshot_id,archive_id,target,pending_count"},
		{"archive_source_bindings", "archive_id,device_id,root_id,source_key,manifest_id"},
		{"archive_attachment_sources", "repository_id,snapshot_id,archive_id,device_id,root_id,source_key,target,completed_target,last_error"},
	} {
		if !db.OldDBHasTable(ctx, tx, item.table) {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO main."+item.table+" ("+item.columns+") SELECT "+item.columns+" FROM old_db."+item.table); err != nil {
			return fmt.Errorf("copying attached archive state: %w", err)
		}
	}
	if db.OldDBHasTable(ctx, tx, "pg_sync_state") {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.pg_sync_state(key,value) SELECT key,value FROM old_db.pg_sync_state
   WHERE key IN ('artifact_local_installation_id','artifact_local_machine_name') OR key LIKE 'machine\_alias:%' ESCAPE '\' OR key LIKE 'machine\_origin:%' ESCAPE '\' OR key LIKE 'machine\_label:%' ESCAPE '\'`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE archive_attachments SET pending_count=(SELECT count(*) FROM archive_attachment_sources s
  WHERE s.repository_id=archive_attachments.repository_id AND s.snapshot_id=archive_attachments.snapshot_id AND s.completed_target!=s.target)`)
	return err
}

func (store *Rebuild) AttachedArchiveIDPrefixes(ctx context.Context) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT device_id FROM archive_source_bindings GROUP BY device_id ORDER BY device_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prefixes []string
	for rows.Next() {
		var device string
		if err := rows.Scan(&device); err != nil {
			return nil, err
		}
		prefixes = append(prefixes, device+"~")
	}
	return prefixes, rows.Err()
}
