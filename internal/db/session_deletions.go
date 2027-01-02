package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const ArchiveMetadataSessionDeletionRevisionKey = "session_deletion_publication_revision"

// Install after column migrations so older archives gain the referenced columns first.
const sessionDeletionJournalTriggerSQL = `
DROP TRIGGER IF EXISTS trg_sessions_deletion_journal_delete;
CREATE TRIGGER trg_sessions_deletion_journal_delete
AFTER DELETE ON sessions
BEGIN
 INSERT INTO archive_metadata (key, value)
  VALUES ('session_deletion_publication_revision', '1')
 ON CONFLICT(key) DO UPDATE SET
  value = CAST(value AS INTEGER) + 1,
  updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
 INSERT INTO session_deletion_changes (session_id, project, machine, revision, deleted)
  SELECT OLD.id, OLD.project, COALESCE(OLD.machine, ''), CAST(value AS INTEGER), 1
  FROM archive_metadata WHERE key = 'session_deletion_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET
  project = excluded.project, machine = excluded.machine, revision = excluded.revision, deleted = 1;
END;

DROP TRIGGER IF EXISTS trg_sessions_deletion_journal_insert;
CREATE TRIGGER trg_sessions_deletion_journal_insert
AFTER INSERT ON sessions
WHEN EXISTS (SELECT 1 FROM session_deletion_changes WHERE session_id = NEW.id)
BEGIN
 INSERT INTO archive_metadata (key, value)
  VALUES ('session_deletion_publication_revision', '1')
 ON CONFLICT(key) DO UPDATE SET
  value = CAST(value AS INTEGER) + 1,
  updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
 INSERT INTO session_deletion_changes (session_id, project, machine, revision, deleted)
  SELECT NEW.id, NEW.project, COALESCE(NEW.machine, ''), CAST(value AS INTEGER), 0
  FROM archive_metadata WHERE key = 'session_deletion_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET
  project = excluded.project, machine = excluded.machine, revision = excluded.revision, deleted = 0;
END;`

// Install after column migrations so older archives gain the referenced columns first.
const sessionClassificationJournalTriggerSQL = `
DROP TRIGGER IF EXISTS trg_sessions_classification_journal_update;
CREATE TRIGGER trg_sessions_classification_journal_update
AFTER UPDATE OF relationship_type, is_automated ON sessions
WHEN OLD.relationship_type IS NOT NEW.relationship_type OR OLD.is_automated IS NOT NEW.is_automated
BEGIN
 INSERT INTO archive_metadata (key, value)
  VALUES ('session_deletion_publication_revision', '1')
 ON CONFLICT(key) DO UPDATE SET
  value = CAST(value AS INTEGER) + 1,
  updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
 INSERT INTO session_deletion_changes (session_id, project, machine, revision, deleted)
  SELECT NEW.id, NEW.project, COALESCE(NEW.machine, ''), CAST(value AS INTEGER), 0
  FROM archive_metadata WHERE key = 'session_deletion_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET
  project = excluded.project, machine = excluded.machine, revision = excluded.revision, deleted = 0;
END;`

// SessionDeletionPublicationRevision is an O(1) change token for hard
// session deletions and repairs, advanced by triggers.
func (db *DB) SessionDeletionPublicationRevision(ctx context.Context) (int64, error) {
	return db.ArchiveJournalRevision(ctx, ArchiveMetadataSessionDeletionRevisionKey, "session deletion publication")
}

func (db *DB) ArchiveJournalRevision(ctx context.Context, key, description string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return ArchiveJournalRevision(ctx, db.Reader(), key, description)
}

func ArchiveJournalRevision(ctx context.Context, q SessionExportQuerier, key, description string) (int64, error) {
	var raw string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading %s revision: %w", description, err)
	}
	revision, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || revision < 0 {
		return 0, fmt.Errorf("invalid %s revision %q", description, raw)
	}
	return revision, nil
}

// SessionDeletionTombstone identifies one hard-deleted session a mirror
// must remove. Project is retained so filtered mirrors can skip
// out-of-scope tombstones; Machine records the deleted session's source
// machine so legacy mirror rows lacking a source_archive_id can still be
// matched and cleaned up after deletion.
type SessionDeletionTombstone struct {
	SessionID string
	Project   string
	Machine   string
}

// DeletedSessionMachinesByIDs returns the recorded source machine for any of
// ids that has a hard-deletion tombstone with a non-empty machine in
// session_deletion_changes.
func (db *DB) DeletedSessionMachinesByIDs(
	ctx context.Context, ids []string,
) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	err := QueryChunked(ids, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := db.Reader().QueryContext(ctx,
			"SELECT session_id, machine FROM session_deletion_changes "+
				"WHERE deleted = 1 AND machine != '' AND session_id IN "+placeholders,
			args...)
		if err != nil {
			return fmt.Errorf("reading deleted session machines: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, machine string
			if err := rows.Scan(&id, &machine); err != nil {
				return fmt.Errorf("scanning deleted session machine: %w", err)
			}
			out[id] = machine
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListDeletedSessionMachines returns every hard-deleted session ID in
// session_deletion_changes that recorded a non-empty source machine.
func (db *DB) ListDeletedSessionMachines(ctx context.Context) (map[string]string, error) {
	rows, err := db.Reader().QueryContext(ctx,
		"SELECT session_id, machine FROM session_deletion_changes WHERE deleted = 1 AND machine != ''")
	if err != nil {
		return nil, fmt.Errorf("listing deleted session machines: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, machine string
		if err := rows.Scan(&id, &machine); err != nil {
			return nil, fmt.Errorf("scanning deleted session machine: %w", err)
		}
		out[id] = machine
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadSessionDeletionDelta returns tombstones journaled in
// (afterRevision, throughRevision], filtered to the given project scope.
func (db *DB) LoadSessionDeletionDelta(
	ctx context.Context, afterRevision, throughRevision int64,
	projects, excludeProjects []string,
) ([]SessionDeletionTombstone, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if afterRevision < 0 || throughRevision < afterRevision {
		return nil, fmt.Errorf(
			"invalid session deletion publication window (%d, %d]",
			afterRevision, throughRevision,
		)
	}
	if afterRevision == throughRevision {
		return nil, nil
	}

	where, args := sessionDeletionPublicationChangeWhere(
		"c", afterRevision, throughRevision, projects, excludeProjects,
	)
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT c.session_id, c.project, c.machine
		FROM session_deletion_changes c
		`+where+` AND c.deleted = 1
		ORDER BY c.revision`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing session deletion tombstones: %w", err)
	}
	defer rows.Close()

	var tombstones []SessionDeletionTombstone
	for rows.Next() {
		var t SessionDeletionTombstone
		if err := rows.Scan(&t.SessionID, &t.Project, &t.Machine); err != nil {
			return nil, fmt.Errorf("scanning session deletion tombstone: %w", err)
		}
		tombstones = append(tombstones, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session deletion tombstones: %w", err)
	}
	return tombstones, nil
}

// LoadSessionDeletionChanges returns the IDs of every session journaled in
// (afterRevision, throughRevision], whether it was deleted, reinserted, or repaired.
func (db *DB) LoadSessionDeletionChanges(
	ctx context.Context, afterRevision, throughRevision int64,
) ([]string, error) {
	return db.LoadSessionJournalChanges(ctx, "session_deletion_changes", "session deletion", afterRevision, throughRevision)
}

// table is an internal schema name, never caller-supplied input.
func (db *DB) LoadSessionJournalChanges(
	ctx context.Context, table, description string, afterRevision, throughRevision int64,
) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if afterRevision < 0 || throughRevision < afterRevision {
		return nil, fmt.Errorf(
			"invalid %s publication window (%d, %d]",
			description, afterRevision, throughRevision,
		)
	}
	return LoadSessionJournalChanges(ctx, db.Reader(), table, description, afterRevision, throughRevision)
}

func LoadSessionJournalChanges(ctx context.Context, q SessionExportQuerier, table, description string, afterRevision, throughRevision int64) ([]string, error) {
	if afterRevision == throughRevision {
		return nil, nil
	}
	where, args := sessionDeletionPublicationChangeWhere("c", afterRevision, throughRevision, nil, nil)
	rows, err := q.QueryContext(ctx, `
		SELECT c.session_id
		FROM `+table+` c
		`+where+`
		ORDER BY c.revision`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing %s changes: %w", description, err)
	}
	defer rows.Close()

	var sessionIDs []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, fmt.Errorf("scanning %s change: %w", description, err)
		}
		sessionIDs = append(sessionIDs, sessionID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating %s changes: %w", description, err)
	}
	return sessionIDs, nil
}

func sessionDeletionPublicationChangeWhere(
	alias string,
	afterRevision, throughRevision int64,
	projects, excludeProjects []string,
) (string, []any) {
	where := "WHERE " + alias + ".revision > ? AND " + alias + ".revision <= ?"
	args := []any{afterRevision, throughRevision}
	appendProjects := func(values []string, negate bool) {
		if len(values) == 0 {
			return
		}
		placeholders := make([]string, len(values))
		for i, value := range values {
			placeholders[i] = "?"
			args = append(args, value)
		}
		op := " IN "
		if negate {
			op = " NOT IN "
		}
		where += " AND " + alias + ".project" + op +
			"(" + strings.Join(placeholders, ",") + ")"
	}
	appendProjects(projects, false)
	appendProjects(excludeProjects, true)
	return where, args
}
