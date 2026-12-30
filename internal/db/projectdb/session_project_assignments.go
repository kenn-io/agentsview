package projectdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ErrSessionProjectAssignmentInvalid identifies invalid assignment input.
var ErrSessionProjectAssignmentInvalid = errors.New("invalid session project assignment")

// SessionProjectAssignment is a user-selected project override for one
// session. It takes precedence over parser discovery and folder mapping rules.
type SessionProjectAssignment struct {
	SessionID       string `json:"session_id"`
	Project         string `json:"project"`
	OriginalProject string `json:"original_project"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// ClearedSessionProjectAssignment describes the automatic project selected
// after removing a one-session override.
type ClearedSessionProjectAssignment struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
}

// AssignSessionProject moves a session and its subagents without creating folder
// mapping evidence.
func (store *Project) AssignSessionProject(
	ctx context.Context,
	sessionID string,
	project string,
) (SessionProjectAssignment, error) {
	if err := store.RequireWritable(); err != nil {
		return SessionProjectAssignment{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	project = parser.NormalizeName(strings.TrimSpace(project))
	if sessionID == "" {
		return SessionProjectAssignment{}, fmt.Errorf("%w: session_id is required", ErrSessionProjectAssignmentInvalid)
	}
	if project == "" {
		return SessionProjectAssignment{}, fmt.Errorf("%w: project is required", ErrSessionProjectAssignmentInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return SessionProjectAssignment{}, fmt.Errorf(
			"beginning session project assignment: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	var previousProject string
	if err := tx.QueryRowContext(ctx,
		`SELECT project FROM sessions WHERE id = ? AND deleted_at IS NULL`,
		sessionID,
	).Scan(&previousProject); err != nil {
		if err == sql.ErrNoRows {
			return SessionProjectAssignment{}, err
		}
		return SessionProjectAssignment{}, fmt.Errorf(
			"loading session for project assignment: %w", err,
		)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_project_assignments (
			session_id, project, original_project
		)
		VALUES (?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			project = excluded.project,
			inherited = 0,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		sessionID, project, previousProject,
	); err != nil {
		return SessionProjectAssignment{}, fmt.Errorf(
			"saving session project assignment: %w", err,
		)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET project = ?,
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, project, sessionID,
	); err != nil {
		return SessionProjectAssignment{}, fmt.Errorf(
			"applying session project assignment: %w", err,
		)
	}
	if previousProject != project {
		if err := db.ReconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, sessionID, []string{previousProject, project},
		); err != nil {
			return SessionProjectAssignment{}, err
		}
	}

	if err := db.SweepSessionProjectTx(ctx, tx, sessionID); err != nil {
		return SessionProjectAssignment{}, err
	}

	var assignment SessionProjectAssignment
	if err := tx.QueryRowContext(ctx, `
		SELECT session_id, project, original_project, created_at, updated_at
		FROM session_project_assignments
		WHERE session_id = ?`, sessionID,
	).Scan(
		&assignment.SessionID, &assignment.Project,
		&assignment.OriginalProject,
		&assignment.CreatedAt, &assignment.UpdatedAt,
	); err != nil {
		return SessionProjectAssignment{}, fmt.Errorf(
			"loading saved session project assignment: %w", err,
		)
	}
	if err := tx.Commit(); err != nil {
		return SessionProjectAssignment{}, fmt.Errorf(
			"committing session project assignment: %w", err,
		)
	}
	return assignment, nil
}

// ClearSessionProjectAssignment removes a one-session override, restores the
// project that was automatic when the override was first created, and applies
// the current folder mapping to that session in the same transaction.
func (store *Project) ClearSessionProjectAssignment(
	ctx context.Context,
	sessionID string,
) (ClearedSessionProjectAssignment, error) {
	if err := store.RequireWritable(); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ClearedSessionProjectAssignment{}, fmt.Errorf("%w: session_id is required", ErrSessionProjectAssignmentInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"beginning session project assignment clear: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	var assignedProject string
	if err := tx.QueryRowContext(ctx, `
		SELECT s.project FROM sessions s JOIN session_project_assignments a ON a.session_id = s.id
		WHERE s.id = ? AND a.inherited = 0 AND s.deleted_at IS NULL`, sessionID).Scan(&assignedProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	// Remove the overrides first: the sessions trigger reapplies any active assignment.
	rows, err := tx.QueryContext(ctx, `
		DELETE FROM session_project_assignments WHERE session_id IN (SELECT id FROM sessions WHERE `+db.AssignmentTree+`)
		RETURNING session_id, original_project`, sessionID)
	if err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, original, machine string
		if err := rows.Scan(&id, &original); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		if err := tx.QueryRowContext(ctx, `
			UPDATE sessions SET project = ?, local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ? RETURNING machine`, original, id).Scan(&machine); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		mappings, err := store.LoadActiveWorktreeMappings(ctx, tx, machine)
		if err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		evaluation, err := evaluateWorktreeMappingsTx(ctx, tx, machine, mappings, nil, id)
		if err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		for _, update := range evaluation.updates {
			if _, err := db.UpdateSessionProjectTx(ctx, tx, update, true); err != nil {
				return ClearedSessionProjectAssignment{}, err
			}
		}
		if err := store.applyRecordedRepositoryProjectTx(ctx, tx, id); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	rows, err = tx.QueryContext(ctx, changedProjectKeys, sessionID, assignedProject)
	if err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var machine, root, remote, project string
		if err := rows.Scan(&machine, &root, &remote, &project); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		if err := db.ReconcileProjectIdentityAggregateKeyExec(ctx, tx, machine, root, remote, []string{assignedProject, project}); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if err := db.SweepSessionProjectTx(ctx, tx, sessionID); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	var effectiveProject string
	if err := tx.QueryRowContext(ctx, "SELECT project FROM sessions WHERE id = ?", sessionID).Scan(&effectiveProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if err := tx.Commit(); err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"committing session project assignment clear: %w", err,
		)
	}
	return ClearedSessionProjectAssignment{
		SessionID: sessionID,
		Project:   effectiveProject,
	}, nil
}

var changedProjectKeys = db.ProjectSnapshotKeys + db.ChangedProjects

// RestoreSubagentProjects includes subagents first discovered during a rebuild.
func (store *Project) RestoreSubagentProjects(ctx context.Context) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT session_id FROM session_project_assignments JOIN sessions ON sessions.id = session_id")
	if err != nil {
		return err
	}
	ids, err := db.ScanStrings(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := db.SweepSessionProjectTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
