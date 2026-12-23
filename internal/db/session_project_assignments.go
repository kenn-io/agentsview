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
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, sessionID, []string{previousProject, project},
		); err != nil {
			return SessionProjectAssignment{}, err
		}
	}

	if err := sweepSessionProjectTx(ctx, tx, sessionID); err != nil {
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

	var assignedProject string
	if err := tx.QueryRowContext(ctx, `
		SELECT s.project FROM sessions s JOIN session_project_assignments a ON a.session_id = s.id
		WHERE s.id = ? AND a.inherited = 0 AND s.deleted_at IS NULL`, sessionID).Scan(&assignedProject); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	// Remove the overrides first: the sessions trigger reapplies any active assignment.
	rows, err := tx.QueryContext(ctx, `
		DELETE FROM session_project_assignments WHERE session_id IN (SELECT id FROM sessions WHERE `+assignmentTree+`)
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
		mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
		if err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		evaluation, err := evaluateWorktreeMappingsTx(ctx, tx, machine, mappings, nil, id)
		if err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
		for _, update := range evaluation.updates {
			if _, err := updateSessionProjectTx(ctx, tx, update, true); err != nil {
				return ClearedSessionProjectAssignment{}, err
			}
		}
		if err := db.applyRecordedRepositoryProjectTx(ctx, tx, id); err != nil {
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
		if err := reconcileProjectIdentityAggregateKeyExec(ctx, tx, machine, root, remote, []string{assignedProject, project}); err != nil {
			return ClearedSessionProjectAssignment{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return ClearedSessionProjectAssignment{}, err
	}
	if err := sweepSessionProjectTx(ctx, tx, sessionID); err != nil {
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

// A separate move starts a new tree. Include trashed sessions so restoring
// them preserves the same project as their siblings.
var assignmentTree = filteredSubagentTree("id = ?1", `AND NOT EXISTS (
	SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id AND a.inherited = 0
)`)

var changedProjectKeys = `
	SELECT DISTINCT snap.machine, snap.root_path, snap.git_remote, s.project
	FROM sessions s JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
	WHERE s.project != ?2 AND s.` + assignmentTree

func sweepSessionProjectTx(ctx context.Context, tx sessionWriter, id string) error {
	// Every follower has a row, so a newly linked session only needs to
	// consult its immediate parent. A direct move always takes precedence.
	var assigned sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN own.inherited = 0 OR s.relationship_type != 'subagent' OR COALESCE(s.parent_session_id, '') = '' THEN own.project ELSE parent.project END
		FROM sessions s
		LEFT JOIN session_project_assignments own ON own.session_id = s.id
		LEFT JOIN session_project_assignments parent ON parent.session_id = s.parent_session_id AND s.relationship_type = 'subagent'
		WHERE s.id = ?`, id).Scan(&assigned); err != nil {
		return err
	}
	if !assigned.Valid {
		return expireFollowedProjectsTx(ctx, tx, id)
	}
	project := assigned.String
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_project_assignments (session_id, project, original_project, inherited)
			SELECT id, ?2, project, 1 FROM sessions WHERE `+assignmentTree+`
			ON CONFLICT(session_id) DO UPDATE SET project = excluded.project,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE inherited = 1 AND project != excluded.project`, id, project); err != nil {
		return fmt.Errorf("saving inherited projects: %w", err)
	}
	rows, err := tx.QueryContext(ctx, changedProjectKeys, id, project)
	if err != nil {
		return err
	}
	defer rows.Close()
	type change struct{ machine, root, remote, previous string }
	var changes []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.machine, &c.root, &c.remote, &c.previous); err != nil {
			return err
		}
		changes = append(changes, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET project = ?2, local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE project != ?2 AND `+assignmentTree, id, project); err != nil {
		return err
	}
	for _, change := range changes {
		if err := reconcileProjectIdentityAggregateKeyExec(ctx, tx, change.machine, change.root, change.remote, []string{change.previous, project}); err != nil {
			return err
		}
	}
	return nil
}

// expireFollowedProjectsTx ends a followed move after the session gets a parent
// with no assignment: it and its followers return to their automatic projects.
func expireFollowedProjectsTx(ctx context.Context, tx sessionWriter, id string) error {
	rows, err := tx.QueryContext(ctx, `
		DELETE FROM session_project_assignments
		WHERE EXISTS (SELECT 1 FROM session_project_assignments WHERE session_id = ?1 AND inherited = 1)
			AND session_id IN (SELECT id FROM sessions WHERE `+assignmentTree+`)
		RETURNING session_id, project, original_project`, id)
	if err != nil {
		return fmt.Errorf("expiring inherited projects: %w", err)
	}
	defer rows.Close()
	type expired struct{ id, assigned, original string }
	var followers []expired
	for rows.Next() {
		var f expired
		if err := rows.Scan(&f.id, &f.assigned, &f.original); err != nil {
			return err
		}
		followers = append(followers, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range followers {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET project = ?, local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ?`, f.original, f.id); err != nil {
			return err
		}
		if err := reconcileSessionProjectIdentityAggregatesTx(ctx, tx, f.id, []string{f.assigned, f.original}); err != nil {
			return err
		}
	}
	return nil
}

// RestoreSubagentProjects includes subagents first discovered during a rebuild.
func (db *DB) RestoreSubagentProjects(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT session_id FROM session_project_assignments JOIN sessions ON sessions.id = session_id WHERE inherited = 0")
	if err != nil {
		return err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := sweepSessionProjectTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
