package db

import (
	"context"
	"database/sql"
	"fmt"
)

// A separate move starts a new tree. Include trashed sessions so restoring
// them preserves the same project as their siblings.
var AssignmentTree = filteredSubagentTree("id = ?1", `AND NOT EXISTS (
	SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id AND a.inherited = 0
)`)

const ProjectSnapshotKeys = `
	SELECT DISTINCT snap.machine, snap.root_path, snap.git_remote, s.project
	FROM sessions s JOIN session_project_identity_snapshots snap ON snap.session_id = s.id`

var ChangedProjects = ` WHERE s.project != ?2 AND s.` + AssignmentTree

// A new session's snapshot can still hold the insert trigger's provisional folder.
var observedProjectKeys = ProjectSnapshotKeys + `
	JOIN project_identity_observations o ON o.project = s.project AND o.machine = snap.machine
		AND o.root_path = snap.root_path AND o.git_remote = snap.git_remote` + ChangedProjects

func SweepSessionProjectTx(ctx context.Context, tx sessionWriter, id string) error {
	// Every follower has a row, so a newly linked session only needs to
	// consult its immediate parent. A direct move always takes precedence.
	var assigned sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN own.inherited = 0 THEN own.project ELSE COALESCE(parent.project, own.project) END
		FROM sessions s
		LEFT JOIN session_project_assignments own ON own.session_id = s.id
		LEFT JOIN session_project_assignments parent ON parent.session_id = s.parent_session_id AND s.relationship_type = 'subagent'
		WHERE s.id = ?`, id).Scan(&assigned); err != nil {
		return err
	}
	if !assigned.Valid {
		return nil
	}
	project := assigned.String
	// Mirrors store whether a session is assigned, so push new followers even
	// when their project stays the same.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE project = ?2 AND NOT EXISTS (
			SELECT 1 FROM session_project_assignments a WHERE a.session_id = sessions.id
		) AND `+AssignmentTree, id, project); err != nil {
		return fmt.Errorf("marking inherited projects for mirrors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_project_assignments (session_id, project, original_project, inherited)
			SELECT id, ?2, project, 1 FROM sessions WHERE `+AssignmentTree+`
			ON CONFLICT(session_id) DO UPDATE SET project = excluded.project,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE inherited = 1 AND project != excluded.project`, id, project); err != nil {
		return fmt.Errorf("saving inherited projects: %w", err)
	}
	rows, err := tx.QueryContext(ctx, observedProjectKeys, id, project)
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
		WHERE project != ?2 AND `+AssignmentTree, id, project); err != nil {
		return err
	}
	for _, change := range changes {
		if err := ReconcileProjectIdentityAggregateKeyExec(ctx, tx, change.machine, change.root, change.remote, []string{change.previous, project}); err != nil {
			return err
		}
	}
	return nil
}
