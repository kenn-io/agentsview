package rebuilddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

type ArchiveSourceTarget struct {
	Provenance   db.ArchiveSourceProvenance
	Target       string
	LastError    string
	MachineLabel string
}
type ArchiveAttachmentStatus struct {
	ArchiveID string
	Target    string
	Pending   int64
}

func (store *Rebuild) RegisterArchiveAttachment(ctx context.Context, key db.ArchiveAttachmentKey, archiveID string) error {
	if err := db.RawArchiveFields(key.RepositoryID, key.SnapshotID, archiveID); err != nil {
		return err
	}
	return store.Update(ctx, func(tx *sql.Tx) error {
		if err := db.ArchiveReceiverTx(ctx, tx); err != nil {
			return err
		}
		var replaced bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_attachments WHERE snapshot_id=? AND repository_id!=?)`, key.SnapshotID, key.RepositoryID).Scan(&replaced); err != nil {
			return err
		}
		if replaced {
			return fmt.Errorf("%w: snapshot repository identity changed", db.ErrArchiveSourceConflict)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO archive_attachments(repository_id,snapshot_id,archive_id)
			VALUES(?,?,?) ON CONFLICT DO NOTHING`, key.RepositoryID, key.SnapshotID, archiveID)
		if err != nil {
			return err
		}
		var saved string
		if err := tx.QueryRowContext(ctx, `SELECT archive_id FROM archive_attachments WHERE repository_id=? AND snapshot_id=?`,
			key.RepositoryID, key.SnapshotID).Scan(&saved); err != nil {
			return err
		}
		if saved != archiveID {
			return db.ErrArchiveSourceConflict
		}
		return nil
	})
}

// SetArchiveAttachmentTargets registers the complete selected source set and
// updates completion requirements after a parser or content-policy change.
func (store *Rebuild) SetArchiveAttachmentTargets(ctx context.Context, key db.ArchiveAttachmentKey, target string, sources []ArchiveSourceTarget) error {
	if err := db.RawArchiveFields(key.RepositoryID, key.SnapshotID, target); err != nil {
		return err
	}
	return store.Update(ctx, func(tx *sql.Tx) error {
		if err := db.ArchiveReceiverTx(ctx, tx); err != nil {
			return err
		}
		var archiveID string
		if err := tx.QueryRowContext(ctx, `SELECT archive_id FROM archive_attachments WHERE repository_id=? AND snapshot_id=?`,
			key.RepositoryID, key.SnapshotID).Scan(&archiveID); err != nil {
			return err
		}
		seen := make(map[db.ArchiveSourceIdentity]bool, len(sources))
		for _, source := range sources {
			p := source.Provenance
			if p.Attachment != key || p.Source.ArchiveID != archiveID || seen[p.Source] {
				return db.ErrArchiveSourceConflict
			}
			seen[p.Source] = true
			if err := setArchiveSourceTargetTx(ctx, tx, source); err != nil {
				return err
			}
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM archive_attachment_sources WHERE repository_id=? AND snapshot_id=?`,
			key.RepositoryID, key.SnapshotID).Scan(&count); err != nil {
			return err
		}
		if count != len(sources) {
			return fmt.Errorf("%w: registered source set differs", db.ErrArchiveSourceConflict)
		}
		_, err := tx.ExecContext(ctx, `UPDATE archive_attachments SET target=?,pending_count=(
			SELECT count(*) FROM archive_attachment_sources WHERE repository_id=? AND snapshot_id=? AND completed_target!=target)
			WHERE repository_id=? AND snapshot_id=?`, target, key.RepositoryID, key.SnapshotID, key.RepositoryID, key.SnapshotID)
		return err
	})
}

func setArchiveSourceTargetTx(ctx context.Context, tx *sql.Tx, source ArchiveSourceTarget) error {
	p, s := source.Provenance, source.Provenance.Source
	if err := db.RawArchiveFields(s.ArchiveID, s.DeviceID, s.RootID, s.SourceKey, p.ManifestID, source.Target); err != nil {
		return err
	}
	if err := db.ValidateArchiveDeviceTx(ctx, tx, s.DeviceID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO archive_source_bindings(archive_id,device_id,root_id,source_key,manifest_id)
		VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, s.ArchiveID, s.DeviceID, s.RootID, s.SourceKey, p.ManifestID)
	if err != nil {
		return err
	}
	if err := db.CheckArchiveSourceBindingTx(ctx, tx, p); err != nil {
		return err
	}
	if source.MachineLabel != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pg_sync_state(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, db.MachineLabelKeyPrefix+s.DeviceID, source.MachineLabel); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_attachment_sources(repository_id,snapshot_id,archive_id,device_id,root_id,source_key,target)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(repository_id,snapshot_id,archive_id,device_id,root_id,source_key)
		DO UPDATE SET target=excluded.target`, p.Attachment.RepositoryID, p.Attachment.SnapshotID,
		s.ArchiveID, s.DeviceID, s.RootID, s.SourceKey, source.Target)
	return err
}

func (store *Rebuild) ArchiveAttachmentStatus(ctx context.Context, key db.ArchiveAttachmentKey) (ArchiveAttachmentStatus, error) {
	var result ArchiveAttachmentStatus
	err := store.Reader().QueryRowContext(ctx, `SELECT archive_id,target,pending_count FROM archive_attachments
		WHERE repository_id=? AND snapshot_id=?`, key.RepositoryID, key.SnapshotID).
		Scan(&result.ArchiveID, &result.Target, &result.Pending)
	return result, err
}

func (store *Rebuild) PendingArchiveSources(ctx context.Context, key db.ArchiveAttachmentKey, after db.ArchiveSourceIdentity, limit int) ([]ArchiveSourceTarget, error) {
	if limit <= 0 || limit > 10000 {
		return nil, errors.New("invalid pending archive source page size")
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT s.archive_id,s.device_id,s.root_id,s.source_key,b.manifest_id,s.target,s.last_error
		FROM archive_attachment_sources s JOIN archive_source_bindings b USING(archive_id,device_id,root_id,source_key)
		WHERE s.repository_id=? AND s.snapshot_id=? AND s.completed_target!=s.target AND (s.root_id,s.source_key)>(?,?) ORDER BY s.root_id,s.source_key LIMIT ?`,
		key.RepositoryID, key.SnapshotID, after.RootID, after.SourceKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ArchiveSourceTarget
	for rows.Next() {
		item := ArchiveSourceTarget{Provenance: db.ArchiveSourceProvenance{Attachment: key}}
		s := &item.Provenance.Source
		if err := rows.Scan(&s.ArchiveID, &s.DeviceID, &s.RootID, &s.SourceKey, &item.Provenance.ManifestID, &item.Target, &item.LastError); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// ArchiveSourcePending checks the target again after acquiring the sync lock.
// A rebuild can finish a source after the drainer selected its pending page.
func (store *Rebuild) ArchiveSourcePending(ctx context.Context, p db.ArchiveSourceProvenance, target string) (bool, error) {
	var wanted, completed string
	err := store.Reader().QueryRowContext(ctx, `SELECT target,completed_target FROM archive_attachment_sources WHERE `+db.ArchiveMembershipWhere,
		db.ArchiveMembershipArgs(p)...).Scan(&wanted, &completed)
	if err != nil {
		return false, err
	}
	if target == "" || wanted != target {
		return false, db.ErrArchiveSourceConflict
	}
	return completed != target, nil
}

func (store *Rebuild) CompleteArchiveSource(ctx context.Context, p db.ArchiveSourceProvenance, target string) error {
	return store.completeArchiveSource(ctx, p, target, nil)
}

// ArchiveSourceCompletion reads the completion marker before a source is
// parsed. Restoring a member replaces the marker during that parse.
func (store *Rebuild) ArchiveSourceCompletion(ctx context.Context, p db.ArchiveSourceProvenance) (string, error) {
	var completed string
	err := store.Reader().QueryRowContext(ctx, `SELECT completed_target FROM archive_attachment_sources WHERE `+db.ArchiveMembershipWhere,
		db.ArchiveMembershipArgs(p)...).Scan(&completed)
	return completed, err
}

// CompleteArchiveSourceFrom completes a source only if its marker still equals
// observed. A member restored during the parse keeps the source pending, so
// the next drain applies the upgrade the trashed member skipped.
func (store *Rebuild) CompleteArchiveSourceFrom(ctx context.Context, p db.ArchiveSourceProvenance, target, observed string) error {
	return store.completeArchiveSource(ctx, p, target, &observed)
}

func (store *Rebuild) completeArchiveSource(ctx context.Context, p db.ArchiveSourceProvenance, target string, observed *string) error {
	return store.Update(ctx, func(tx *sql.Tx) error {
		if err := db.CheckArchiveSourceBindingTx(ctx, tx, p); err != nil {
			return err
		}
		var wanted, completed string
		if err := tx.QueryRowContext(ctx, `SELECT target,completed_target FROM archive_attachment_sources WHERE `+db.ArchiveMembershipWhere,
			db.ArchiveMembershipArgs(p)...).Scan(&wanted, &completed); err != nil {
			return err
		}
		if target == "" || target != wanted {
			return db.ErrArchiveSourceConflict
		}
		if completed == target || (observed != nil && completed != *observed) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE archive_attachment_sources SET completed_target=target,last_error=''
			WHERE `+db.ArchiveMembershipWhere, db.ArchiveMembershipArgs(p)...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE archive_attachments SET pending_count=pending_count-1
			WHERE repository_id=? AND snapshot_id=?`, p.Attachment.RepositoryID, p.Attachment.SnapshotID)
		return err
	})
}

func (store *Rebuild) RecordArchiveSourceError(ctx context.Context, p db.ArchiveSourceProvenance, message string) error {
	if strings.TrimSpace(message) == "" || len(message) > 64<<10 {
		return errors.New("invalid archive source error")
	}
	return store.Update(ctx, func(tx *sql.Tx) error {
		if err := db.CheckArchiveSourceBindingTx(ctx, tx, p); err != nil {
			return err
		}
		args := append([]any{message}, db.ArchiveMembershipArgs(p)...)
		result, err := tx.ExecContext(ctx, `UPDATE archive_attachment_sources SET last_error=? WHERE `+db.ArchiveMembershipWhere, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return sql.ErrNoRows
		}
		return err
	})
}

// ArchiveSessionOwners returns the attached snapshot memberships for one
// session. No memberships means the session was not imported from an
// attachment.
func (store *Rebuild) ArchiveSessionOwners(ctx context.Context, sessionID string) ([]db.ArchiveSessionProvenance, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT p.archive_id,p.device_id,p.root_id,p.source_key,p.manifest_id,p.native_session_id,
		a.repository_id,a.snapshot_id FROM archive_session_provenance p
		LEFT JOIN archive_attachment_sources a ON a.archive_id=p.archive_id AND a.device_id=p.device_id AND a.root_id=p.root_id AND a.source_key=p.source_key
		WHERE p.session_id=? ORDER BY a.repository_id,a.snapshot_id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owners []db.ArchiveSessionProvenance
	for rows.Next() {
		var p db.ArchiveSessionProvenance
		var repository, snapshot sql.NullString
		s := &p.Source
		if err := rows.Scan(&s.ArchiveID, &s.DeviceID, &s.RootID, &s.SourceKey, &p.ManifestID, &p.NativeSessionID, &repository, &snapshot); err != nil {
			return nil, err
		}
		if !repository.Valid || !snapshot.Valid {
			return nil, fmt.Errorf("%w: missing snapshot ownership", db.ErrArchiveSourceConflict)
		}
		p.Attachment = db.ArchiveAttachmentKey{RepositoryID: repository.String, SnapshotID: snapshot.String}
		owners = append(owners, p)
	}
	return owners, rows.Err()
}
