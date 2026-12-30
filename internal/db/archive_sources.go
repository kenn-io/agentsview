package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/config"
)

var ErrArchiveSourceConflict = errors.New("archive source identity or target conflicts")

type (
	ArchiveAttachmentKey    struct{ RepositoryID, SnapshotID string }
	ArchiveSourceIdentity   struct{ ArchiveID, DeviceID, RootID, SourceKey string }
	ArchiveSourceProvenance struct {
		Attachment ArchiveAttachmentKey
		Source     ArchiveSourceIdentity
		ManifestID string
	}
)

type ArchiveSessionProvenance struct {
	ArchiveSourceProvenance
	NativeSessionID string
}

func ArchiveReceiverTx(ctx context.Context, tx *sql.Tx) error {
	var archiveOnly bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key='archive_only' AND value='1')`).Scan(&archiveOnly)
	if err != nil {
		return err
	}
	if archiveOnly {
		return ErrArchiveOnly
	}
	return nil
}

// ValidateArchiveDeviceTx runs again inside each content publication, so later
// identity adoption cannot silently turn attached history into local exports.
func ValidateArchiveDeviceTx(ctx context.Context, tx *sql.Tx, device string) error {
	if err := config.ValidateInstallationID(device); err != nil {
		return err
	}
	var local bool
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE related(machine) AS (
		SELECT ? UNION SELECT p.value FROM pg_sync_state p JOIN related r ON p.key=?||r.machine
	) SELECT EXISTS(SELECT 1 FROM related WHERE machine='local' OR machine IN (
		SELECT value FROM pg_sync_state WHERE key IN ('artifact_local_installation_id','artifact_local_machine_name')))`,
		device, MachineAliasKeyPrefix).Scan(&local)
	if err != nil {
		return err
	}
	if local {
		return fmt.Errorf("%w: source belongs to the receiving installation", ErrArchiveSourceConflict)
	}
	return nil
}

func CheckArchiveSourceBindingTx(ctx context.Context, tx *sql.Tx, p ArchiveSourceProvenance) error {
	s := p.Source
	var manifestID string
	if err := tx.QueryRowContext(ctx, `SELECT manifest_id FROM archive_source_bindings
		WHERE archive_id=? AND device_id=? AND root_id=? AND source_key=?`,
		s.ArchiveID, s.DeviceID, s.RootID, s.SourceKey).Scan(&manifestID); err != nil {
		return err
	}
	if manifestID != p.ManifestID {
		return ErrArchiveSourceConflict
	}
	return nil
}

const ArchiveMembershipWhere = `repository_id=? AND snapshot_id=? AND archive_id=? AND device_id=? AND root_id=? AND source_key=?`

func ArchiveMembershipArgs(p ArchiveSourceProvenance) []any {
	s := p.Source
	return []any{p.Attachment.RepositoryID, p.Attachment.SnapshotID, s.ArchiveID, s.DeviceID, s.RootID, s.SourceKey}
}

// Restoring a member requires another parse even if its source finished while
// the member was trashed, or finishes while the restore commits. Several snapshots can share that source. Count only
// newly pending memberships so restoring another member cannot double-count it.
func invalidateRestoredArchiveSourceTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE archive_attachments SET pending_count=pending_count+1
		WHERE (repository_id,snapshot_id) IN (
			SELECT s.repository_id,s.snapshot_id FROM archive_attachment_sources s
			JOIN archive_session_provenance p USING(archive_id,device_id,root_id,source_key)
			WHERE p.session_id=? AND s.completed_target=s.target
		)`, sessionID); err != nil {
		return err
	}
	// A fresh marker also fences completions already in flight.
	_, err := tx.ExecContext(ctx, `UPDATE archive_attachment_sources SET completed_target='restored:'||lower(hex(randomblob(8)))
		WHERE (archive_id,device_id,root_id,source_key) IN (
			SELECT archive_id,device_id,root_id,source_key FROM archive_session_provenance WHERE session_id=?
		)`, sessionID)
	return err
}
