package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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
func (db *DB) AssignSessionProject(
	ctx context.Context,
	sessionID string,
	project string,
) (SessionProjectAssignment, error) {
	if err := db.requireWritable(); err != nil {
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

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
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
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, sessionID, []string{previousProject, project},
		); err != nil {
			return SessionProjectAssignment{}, err
		}
	}

	if err := moveSubagentTreeTx(ctx, tx, sessionID, project); err != nil {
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
func (db *DB) ClearSessionProjectAssignment(
	ctx context.Context,
	sessionID string,
) (ClearedSessionProjectAssignment, error) {
	if err := db.requireWritable(); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ClearedSessionProjectAssignment{}, fmt.Errorf("%w: session_id is required", ErrSessionProjectAssignmentInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"beginning session project assignment clear: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	var machine, assignedProject, originalProject string
	if err := tx.QueryRowContext(ctx, `
		SELECT s.machine, s.project, spa.original_project
		FROM sessions s
		JOIN session_project_assignments spa ON spa.session_id = s.id
		WHERE s.id = ? AND s.deleted_at IS NULL`, sessionID,
	).Scan(&machine, &assignedProject, &originalProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM session_project_assignments WHERE session_id = ?`, sessionID,
	); err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"deleting session project assignment: %w", err,
		)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET project = ?,
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, originalProject, sessionID,
	); err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"restoring automatic session project: %w", err,
		)
	}

	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"loading active worktree mappings: %w", err,
		)
	}
	evaluation, err := evaluateWorktreeMappingsTx(
		ctx, tx, machine, mappings, nil, sessionID,
	)
	if err != nil {
		return ClearedSessionProjectAssignment{}, fmt.Errorf(
			"evaluating cleared session project assignment: %w", err,
		)
	}
	effectiveProject := originalProject
	if len(evaluation.updates) > 0 {
		update := evaluation.updates[0]
		if _, err := updateSessionProjectTx(ctx, tx, update, true); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		effectiveProject = update.nextProject
	}
	if err := db.applyRecordedRepositoryProjectTx(ctx, tx, sessionID); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	// A separately moved subagent rejoins its parent at the parent's
	// current project, even if the parent moved again in the meantime.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions AS child SET project = parent.project
		FROM sessions AS parent
		WHERE child.id = ? AND child.relationship_type = 'subagent'
		  AND child.parent_session_id = parent.id AND child.project != parent.project`, sessionID); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT project FROM sessions WHERE id = ?`, sessionID).Scan(&effectiveProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if err := moveSubagentTreeTx(ctx, tx, sessionID, effectiveProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if assignedProject != effectiveProject {
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, sessionID, []string{assignedProject, effectiveProject},
		); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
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

// Stop at the nearest explicit assignment. UNION bounds malformed cycles.
const inheritedSessionProjectSQL = `
	WITH RECURSIVE lineage(id) AS (
		SELECT ?
		UNION
		SELECT s.parent_session_id FROM sessions s JOIN lineage ON s.id = lineage.id
		WHERE s.relationship_type = 'subagent' AND s.parent_session_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id)
	)
	SELECT a.project FROM lineage JOIN session_project_assignments a ON a.session_id = lineage.id`

func moveSubagentTreeTx(ctx context.Context, tx *sql.Tx, id, project string) error {
	tree := filteredSubagentTree("id = ?1", `AND NOT EXISTS (
		SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id
	)`)
	rows, err := tx.QueryContext(ctx, `
		SELECT id, machine, cwd, project FROM sessions
		WHERE project != ?2 AND deleted_at IS NULL AND `+tree, id, project)
	if err != nil {
		return fmt.Errorf("listing subagents for project move: %w", err)
	}
	defer rows.Close()
	var updates []worktreeMappingSessionUpdate
	for rows.Next() {
		u := worktreeMappingSessionUpdate{nextProject: project}
		if err := rows.Scan(&u.id, &u.machine, &u.cwd, &u.currentProject); err != nil {
			return err
		}
		updates = append(updates, u)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := updateSessionProjectTx(ctx, tx, u, true); err != nil {
			return err
		}
		if err := reconcileSessionProjectIdentityAggregatesTx(ctx, tx, u.id, []string{u.currentProject, project}); err != nil {
			return err
		}
	}
	return nil
}
