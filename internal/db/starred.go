package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// StarSession marks a session as starred. Uses INSERT...SELECT
// with an EXISTS check so the operation is atomic and avoids FK
// errors if the session is concurrently deleted.  Returns false
// if the session does not exist (idempotent for already-starred).
func (db *DB) StarSession(ctx context.Context, sessionID string) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	res, err := w.Exec(ctx, `
		INSERT OR IGNORE INTO starred_sessions (session_id)
		SELECT ? WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ?)`,
		sessionID, sessionID)
	if err != nil {
		return false, fmt.Errorf("starring session %s: %w", sessionID, err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return true, nil // newly starred
	}
	// Zero rows: either already starred or session doesn't exist.
	var exists int
	err = w.QueryRow(ctx,
		"SELECT 1 FROM sessions WHERE id = ?", sessionID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // session doesn't exist
	}
	if err != nil {
		return false, fmt.Errorf("checking session %s: %w", sessionID, err)
	}
	return true, nil // already starred
}

// UnstarSession removes a session's star.
func (db *DB) UnstarSession(ctx context.Context, sessionID string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx,
		"DELETE FROM starred_sessions WHERE session_id = ?",
		sessionID,
	)
	if err != nil {
		return fmt.Errorf("unstarring session %s: %w", sessionID, err)
	}
	return nil
}

// ListStarredSessionIDs omits sessions in Trash without removing their stars.
func (db *DB) ListStarredSessionIDs(
	ctx context.Context,
) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx,
		// EXISTS keeps the few stars driving the lookup. Without row statistics,
		// SQLite can plan a join as a scan of every session.
		`SELECT ss.session_id FROM starred_sessions ss
		 WHERE EXISTS (
			SELECT 1 FROM sessions s
			WHERE s.id = ss.session_id AND s.deleted_at IS NULL
		 )
		 ORDER BY ss.created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("listing starred sessions: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning starred session: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListStarredSessionIDsForScope returns starred session IDs restricted to
// the given project scope (see BuildSessionFilterSQL's project/exclude
// semantics), sorted for deterministic output. Cost is bounded by the
// number of starred rows (one join lookup each), not archive size: callers
// needing a scope-filtered curation fingerprint should use this instead of
// filtering ListStarredSessionIDs's unscoped result against a
// separately-loaded session list.
func (db *DB) ListStarredSessionIDsForScope(
	ctx context.Context, projects, excludeProjects []string,
) ([]string, error) {
	stars, err := db.StarTimesForScope(ctx, projects, excludeProjects)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(stars)), nil
}

// StarTimesForScope maps session IDs to the creation time of each current star.
func (db *DB) StarTimesForScope(
	ctx context.Context, projects, excludeProjects []string,
) (map[string]string, error) {
	where, args := curationScopeWhere("s", projects, excludeProjects)
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT ss.session_id, ss.created_at FROM starred_sessions ss
		 JOIN sessions s ON s.id = ss.session_id`+where,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing scoped starred sessions: %w", err)
	}
	defer rows.Close()

	stars := make(map[string]string)
	for rows.Next() {
		var id, created string
		if err := rows.Scan(&id, &created); err != nil {
			return nil, fmt.Errorf("scanning scoped starred session: %w", err)
		}
		stars[id] = created
	}
	return stars, rows.Err()
}

// curationScopeWhere builds a " WHERE ..." clause (with a leading space, ""
// when unfiltered) restricting alias.project to projects/excludeProjects.
// Shared by ListStarredSessionIDsForScope and ListPinnedSessionIDsForScope,
// which both join a curation table to sessions under the same alias
// convention to compute a project-scoped curation fingerprint.
func curationScopeWhere(alias string, projects, excludeProjects []string) (string, []any) {
	clause, args := projectScopeSQL(alias+".project", projects, excludeProjects)
	if clause == "" {
		return "", nil
	}
	return " WHERE " + clause, args
}

// projectScopeSQL matches exact stored project names, as in replica push.
func projectScopeSQL(column string, projects, excludeProjects []string) (string, []any) {
	var args []any
	var where []string
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		for i, p := range projects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, column+" IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(excludeProjects) > 0 {
		placeholders := make([]string, len(excludeProjects))
		for i, p := range excludeProjects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, column+" NOT IN ("+strings.Join(placeholders, ", ")+")")
	}
	return strings.Join(where, " AND "), args
}

// BulkStarSessions stars multiple sessions in a single transaction.
// Used for migrating localStorage stars to the database.
func (db *DB) BulkStarSessions(ctx context.Context, sessionIDs []string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	if len(sessionIDs) == 0 {
		return nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Use INSERT ... SELECT ... WHERE EXISTS so that stale IDs
	// (sessions pruned or deleted from disk) are silently skipped
	// instead of causing a foreign key violation that aborts the
	// entire migration transaction.
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO starred_sessions (session_id)
		SELECT ? WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ?)`)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for _, id := range sessionIDs {
		if _, err := stmt.ExecContext(ctx, id, id); err != nil {
			return fmt.Errorf("starring session %s: %w", id, err)
		}
	}

	return tx.Commit()
}
