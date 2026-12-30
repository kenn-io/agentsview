package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
)

// ErrSessionExternalParentInvalid identifies invalid external parent input.
var ErrSessionExternalParentInvalid = errors.New("invalid session parent link")

// ExternalRelationshipType is the relationship every launcher link records.
// A worker started by an orchestrator is delegated work, which the session
// tree, sidebar, and usage rollups already model as a subagent. The SQL below
// spells it as a literal.
const ExternalRelationshipType = "subagent"

// SessionExternalParent is a parent link supplied by whatever launched a
// session. It is stored apart from parsed transcript data and applies only
// while the parser found no parent of its own.
type SessionExternalParent struct {
	SessionID        string `json:"session_id"`
	ParentSessionID  string `json:"parent_session_id"`
	RelationshipType string `json:"relationship_type"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	// SessionFound reports whether the session is already archived. A link
	// for a session that has not synced yet applies when it does.
	SessionFound bool `json:"session_found"`
	// Applied reports whether the link is the session's effective parent.
	// It is false while the session is not archived or when a parser-derived
	// parent takes precedence.
	Applied bool `json:"applied"`
	// Changed reports whether a write moved the session's effective parent.
	Changed bool `json:"-"`
}

// GetSessionExternalParent returns the stored external parent link, or
// sql.ErrNoRows when none is recorded.
func (db *DB) GetSessionExternalParent(
	ctx context.Context, sessionID string,
) (SessionExternalParent, error) {
	sessionID = strings.TrimSpace(sessionID)
	return loadSessionExternalParent(ctx, db.Reader(), sessionID)
}

// ScopedSessionExternalParent pairs a session's stored external parent with
// its recorded machine for owner-guarded mirror backfills.
type ScopedSessionExternalParent struct {
	SessionID       string
	ParentSessionID string
	Machine         string
}

// ListScopedSessionExternalParents returns stored external parent links for
// sessions matching the project filter scope.
func (db *DB) ListScopedSessionExternalParents(
	ctx context.Context, projects, excludeProjects []string,
) (map[string]ScopedSessionExternalParent, error) {
	query := `SELECT ep.session_id, ep.parent_session_id, s.machine
		FROM session_external_parents ep
		JOIN sessions s ON s.id = ep.session_id`
	where, args := ProjectScopeWhere("s.project", projects, excludeProjects)
	if where != "" {
		query += " WHERE " + where
	}
	rows, err := db.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing scoped external parents: %w", err)
	}
	defer rows.Close()
	out := make(map[string]ScopedSessionExternalParent)
	for rows.Next() {
		var row ScopedSessionExternalParent
		if err := rows.Scan(&row.SessionID, &row.ParentSessionID, &row.Machine); err != nil {
			return nil, fmt.Errorf("scanning scoped external parent: %w", err)
		}
		out[row.SessionID] = row
	}
	return out, rows.Err()
}

// SessionExternalParentsBySession returns stored parent IDs for the requested sessions.
func (db *DB) SessionExternalParentsBySession(ctx context.Context, sessionIDs []string) (map[string]string, error) {
	out := make(map[string]string)
	err := forEachSessionIDBatch(sessionIDs, func(chunk []string) error {
		ph, args := sessionIDArgs(chunk)
		rows, err := db.Reader().QueryContext(ctx, `SELECT session_id, parent_session_id FROM session_external_parents WHERE session_id IN (`+ph+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent string
			if err := rows.Scan(&id, &parent); err != nil {
				return err
			}
			out[id] = parent
		}
		return rows.Err()
	})
	return out, err
}

// WithSessionParentWriter serializes parent operations with archive writes.
// The callback must use the supplied writer for parent writes.
func (db *DB) WithSessionParentWriter(ctx context.Context, fn func(*SessionParentWriter) error) error {
	if err := db.RequireWritable(); err != nil {
		return err
	}
	if err := db.LockWriterCtx(ctx); err != nil {
		return err
	}
	defer db.Mu.Unlock()
	return fn(&SessionParentWriter{db: db})
}

// SessionParentWriter writes parent links while the archive writer is held.
type SessionParentWriter struct{ db *DB }

// Set records a parent link while the archive writer is held.
func (w *SessionParentWriter) Set(ctx context.Context, sessionID, parentID string) (SessionExternalParent, error) {
	return w.db.setSessionExternalParentLocked(ctx, sessionID, parentID)
}

// Clear removes a parent link while the archive writer is held.
func (w *SessionParentWriter) Clear(ctx context.Context, sessionID string) (SessionExternalParent, error) {
	return w.db.clearSessionExternalParentLocked(ctx, sessionID)
}

// SetSessionExternalParent records a launcher-supplied parent and applies
// it when the session has no transcript parent or spawn edge.
func (db *DB) SetSessionExternalParent(
	ctx context.Context, sessionID, parentID string,
) (SessionExternalParent, error) {
	var link SessionExternalParent
	err := db.WithSessionParentWriter(ctx, func(w *SessionParentWriter) error {
		var err error
		link, err = w.Set(ctx, sessionID, parentID)
		return err
	})
	return link, err
}

func (db *DB) setSessionExternalParentLocked(ctx context.Context, sessionID, parentID string) (SessionExternalParent, error) {
	sessionID = strings.TrimSpace(sessionID)
	parentID = strings.TrimSpace(parentID)
	switch {
	case sessionID == "":
		return SessionExternalParent{}, fmt.Errorf(
			"%w: session_id is required", ErrSessionExternalParentInvalid)
	case parentID == "":
		return SessionExternalParent{}, fmt.Errorf(
			"%w: parent_session_id is required", ErrSessionExternalParentInvalid)
	case parentID == sessionID:
		return SessionExternalParent{}, fmt.Errorf(
			"%w: a session cannot be its own parent", ErrSessionExternalParentInvalid)
	}

	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("beginning session parent write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	link, err := setSessionExternalParentTx(ctx, tx, sessionID, parentID)
	if err != nil {
		return SessionExternalParent{}, err
	}
	if err := tx.Commit(); err != nil {
		return SessionExternalParent{}, fmt.Errorf("committing session parent: %w", err)
	}
	return link, nil
}

func setSessionExternalParentTx(ctx context.Context, tx *sql.Tx, sessionID, parentID string) (SessionExternalParent, error) {
	queryRow := func(ctx context.Context, query string, args ...any) RowScanner {
		return tx.QueryRowContext(ctx, query, args...)
	}
	if _, err := storeExternalParent(ctx, tx.ExecContext, queryRow, sessionID, parentID, true); err != nil {
		return SessionExternalParent{}, err
	}
	moved, err := applyStoredExternalParents(ctx, tx, []string{sessionID})
	if err != nil {
		return SessionExternalParent{}, err
	}
	link, err := loadSessionExternalParent(ctx, tx, sessionID)
	if err != nil {
		return SessionExternalParent{}, err
	}
	link.Changed = moved > 0
	return link, nil
}

// ClearSessionExternalParent removes a launcher-supplied parent. When the
// link was the session's effective parent, the session returns to having
// none. Clearing an absent link succeeds without changing the session.
func (db *DB) ClearSessionExternalParent(
	ctx context.Context, sessionID string,
) (SessionExternalParent, error) {
	var link SessionExternalParent
	err := db.WithSessionParentWriter(ctx, func(w *SessionParentWriter) error {
		var err error
		link, err = w.Clear(ctx, sessionID)
		return err
	})
	return link, err
}

func (db *DB) clearSessionExternalParentLocked(ctx context.Context, sessionID string) (SessionExternalParent, error) {
	sessionID = strings.TrimSpace(sessionID)
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("beginning session parent clear: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	link, err := loadSessionExternalParent(ctx, tx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		link.SessionID = sessionID
		err = tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE id = ?)", sessionID).Scan(&link.SessionFound)
		return link, err
	}
	if err != nil {
		return SessionExternalParent{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM session_external_parents WHERE session_id = ?", sessionID,
	); err != nil {
		return SessionExternalParent{}, fmt.Errorf("deleting session parent: %w", err)
	}
	if err := enqueueArtifactExportTx(tx, sessionID); err != nil {
		return SessionExternalParent{}, err
	}
	// An explicit unlink also drops the spawn record the link left, unless a
	// spawn edge still names the session.
	cleared, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET parent_session_id = NULL,
			relationship_type = `+unlinkedRelationshipSQL("0")+`,
			spawn_linked = 0,
			friction_rules_version = '',
			sync_marker = MAX(COALESCE(sync_marker, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		WHERE id = ? AND parent_session_id = ? AND relationship_type = 'subagent'
		AND COALESCE(parser_parent_session_id, '') = ''
		AND NOT `+spawnEdgeExistsSQL("sessions"), sessionID, link.ParentSessionID)
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("removing session parent: %w", err)
	}
	removed, err := cleared.RowsAffected()
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("counting removed session parent: %w", err)
	}
	// A link that no longer applied, such as one whose parent was deleted,
	// still left a spawn record.
	unrecordedRelationship := `IIF(COALESCE(parent_session_id, '') = '' AND relationship_type = 'subagent',
				` + unlinkedRelationshipSQL("0") + `, relationship_type)`
	forgotten, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET relationship_type = `+unrecordedRelationship+`,
			spawn_linked = 0,
			friction_rules_version = IIF(relationship_type IS `+unrecordedRelationship+`, friction_rules_version, ''),
			sync_marker = MAX(COALESCE(sync_marker, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		WHERE id = ? AND spawn_linked = 1
		AND NOT `+spawnEdgeExistsSQL("sessions"), sessionID)
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("removing session spawn record: %w", err)
	}
	unrecorded, err := forgotten.RowsAffected()
	if err != nil {
		return SessionExternalParent{}, fmt.Errorf("counting removed session spawn record: %w", err)
	}
	removed += unrecorded
	// Dropping the link can release another link whose chain ran through it.
	moved, err := applySessionExternalParentsFor(ctx, tx, []string{sessionID})
	if err != nil {
		return SessionExternalParent{}, err
	}
	if err := tx.Commit(); err != nil {
		return SessionExternalParent{}, fmt.Errorf("committing session parent clear: %w", err)
	}
	link.Changed = removed > 0 || moved > 0
	link.Applied = false
	return link, nil
}

// spawnEdgeExistsSQL reports whether a tool call records the session row
// named by alias as a spawned subagent. Linking derives that session's
// parent from the edge, so a launcher-supplied link never owns it.
func spawnEdgeExistsSQL(alias string) string {
	return SpawnEdgeExistsDialectSQL(alias, SQLiteQueryDialect())
}

// SpawnEdgeExistsDialectSQL is spawnEdgeExistsSQL for any dialect. A pushed
// transcript's tool calls only name other sessions, and a pushed session was
// launched elsewhere, so neither side of an edge may be a pushed session.
// SQLite keeps push receipts; PostgreSQL mirrors them as received_by_push.
func SpawnEdgeExistsDialectSQL(alias string, dialect QueryDialect) string {
	if dialect.Name != "sqlite" {
		return `EXISTS (
			SELECT 1 FROM tool_calls tc
			WHERE tc.subagent_session_id = ` + alias + `.id
			AND NOT ` + openCodeSessionSQL(alias) + `
			AND NOT ` + alias + `.received_by_push
			AND tc.session_id IS DISTINCT FROM tc.subagent_session_id
			AND NOT EXISTS (SELECT 1 FROM sessions spr WHERE spr.id = tc.session_id AND spr.received_by_push)
		)`
	}
	return `EXISTS (
			SELECT 1 FROM tool_calls tc
			WHERE tc.subagent_session_id = ` + alias + `.id
			AND NOT ` + openCodeSessionSQL(alias) + `
			AND NOT EXISTS (SELECT 1 FROM session_push_receipts own WHERE own.session_id = ` + alias + `.id)
			AND tc.session_id IS NOT tc.subagent_session_id
			AND ` + ActiveSubagentSpawnerSQL + `
		)`
}

func loadSessionExternalParent(
	ctx context.Context, q RecallQueryRower, sessionID string,
) (SessionExternalParent, error) {
	var (
		link          SessionExternalParent
		currentParent sql.NullString
		currentType   sql.NullString
		parserParent  sql.NullString
		spawned       bool
		parentFound   bool
	)
	err := q.QueryRowContext(ctx, `
		SELECT ep.session_id, ep.parent_session_id,
			ep.created_at, ep.updated_at,
			s.id IS NOT NULL, s.parent_session_id, s.relationship_type,
			s.parser_parent_session_id,
			s.id IS NOT NULL AND `+spawnEdgeExistsSQL("s")+`,
			EXISTS (SELECT 1 FROM sessions parent WHERE parent.id = ep.parent_session_id)
		FROM session_external_parents ep
		LEFT JOIN sessions s ON s.id = ep.session_id
		WHERE ep.session_id = ?`, sessionID,
	).Scan(
		&link.SessionID, &link.ParentSessionID,
		&link.CreatedAt, &link.UpdatedAt,
		&link.SessionFound, &currentParent, &currentType, &parserParent,
		&spawned, &parentFound,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionExternalParent{}, err
		}
		return SessionExternalParent{}, fmt.Errorf("loading session parent: %w", err)
	}
	link.RelationshipType = ExternalRelationshipType
	link.Applied = link.SessionFound && parentFound &&
		parserParent.String == "" && !spawned &&
		currentParent.String == link.ParentSessionID &&
		currentType.String == link.RelationshipType
	return link, nil
}

// externalParentStepSQL is the parent a chain walk follows from the session
// row p and its launcher link pe: the launcher link when no transcript parent
// or spawn edge outranks it, and the stored parent otherwise, so the answer
// never depends on which link was applied first.
var externalParentStepSQL = `CASE
		WHEN pe.session_id IS NOT NULL
			AND COALESCE(p.parser_parent_session_id, '') = ''
			AND NOT ` + spawnEdgeExistsSQL("p") + `
		THEN pe.parent_session_id
		ELSE NULLIF(p.parent_session_id, '')
	END`

// externalParentChainSQL reports whether the parent chain from the start
// expression reaches the target expression, following externalParentStepSQL.
func externalParentChainSQL(start, target string) string {
	return `EXISTS (
		WITH RECURSIVE chain(id) AS (
			SELECT ` + start + `
			UNION
			SELECT ` + externalParentStepSQL + `
			FROM chain
			LEFT JOIN sessions p ON p.id = chain.id
			LEFT JOIN session_external_parents pe ON pe.session_id = chain.id
			WHERE ` + externalParentStepSQL + ` IS NOT NULL
		)
		SELECT 1 FROM chain WHERE id = ` + target + `
	)`
}

// applySessionExternalParentsSQL recomputes the launcher links that
// linksSQL selects (session_id, parent_session_id) from
// current evidence. A link is the effective parent
// when the parent exists, the session has no transcript parent or spawn edge, and the link's
// chain does not lead back to the session; otherwise a session it once
// applied to returns to no parent with its parser classification.
// Launcher annotations advance mirror selection without changing Recall coverage.
func applySessionExternalParentsSQL(linksSQL string) string {
	// LIMIT -1 keeps the planner from flattening l into the update, which
	// would walk each chain once per reference to blocked, and the unary plus
	// keeps it from indexing l and scanning sessions instead of seeking them.
	return `
	UPDATE sessions
	SET parent_session_id = IIF(l.blocked, NULL, l.parent_session_id),
		relationship_type = IIF(l.blocked, ` + effectiveParentlessRelationshipSQL + `, 'subagent'),
		-- A link that applied once keeps the session a spawned worker after
		-- its parent is deleted.
		spawn_linked = IIF(l.blocked, sessions.spawn_linked, 1),
		-- Friction review reads the hierarchy; a moved session needs a new one.
		friction_rules_version = '',
		sync_marker = MAX(COALESCE(sync_marker, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now'))
	FROM (
		SELECT ep.session_id, ep.parent_session_id,
			` + externalParentChainSQL("ep.parent_session_id", "ep.session_id") + `
			OR NOT EXISTS (SELECT 1 FROM sessions parent WHERE parent.id = ep.parent_session_id) AS blocked
		FROM (` + linksSQL + `) AS ep
		LIMIT -1
	) AS l
	WHERE sessions.id = +l.session_id
	AND COALESCE(sessions.parser_parent_session_id, '') = ''
	AND NOT ` + spawnEdgeExistsSQL("sessions") + `
	AND (
		COALESCE(sessions.parent_session_id, '') <> IIF(l.blocked, '', l.parent_session_id)
		OR sessions.relationship_type <> IIF(l.blocked, ` + effectiveParentlessRelationshipSQL + `, 'subagent')
		OR (NOT l.blocked AND sessions.spawn_linked = 0)
	)`
}

var applyAllSessionExternalParentsSQL = applySessionExternalParentsSQL(
	"SELECT * FROM session_external_parents")

// scopedSessionExternalParentsSQL limits the recompute to links that a write
// of the sessions selected by start can move. A changed session x only alters
// the links whose chain runs through it, which all sit in its subtree
// (walked over stored parents and launcher links alike). Within that subtree
// a link can start closing a loop only if its session is also above x, and
// can stop closing one only if it is not applied now; the rest keep their
// answer, so their chains are never walked.
func scopedSessionExternalParentsSQL(start string) string {
	return applySessionExternalParentsSQL(`
		WITH RECURSIVE
		down(id) AS (
			` + start + `
			UNION
			SELECT c.id FROM down JOIN sessions c ON c.parent_session_id = down.id
			UNION
			SELECT c.session_id FROM down
			JOIN session_external_parents c ON c.parent_session_id = down.id
		),
		up(id) AS (
			` + start + `
			UNION
			SELECT ` + externalParentStepSQL + `
			FROM up
			LEFT JOIN sessions p ON p.id = up.id
			LEFT JOIN session_external_parents pe ON pe.session_id = up.id
			WHERE ` + externalParentStepSQL + ` IS NOT NULL
		)
		SELECT ep.session_id, ep.parent_session_id
		FROM down
		CROSS JOIN session_external_parents ep ON ep.session_id = down.id
		CROSS JOIN sessions cur ON cur.id = ep.session_id
		WHERE ep.session_id IN (SELECT id FROM up)
		OR cur.parent_session_id IS NOT ep.parent_session_id
		OR cur.relationship_type IS NOT 'subagent'
		OR NOT EXISTS (SELECT 1 FROM sessions parent WHERE parent.id = ep.parent_session_id)`)
}

// applyScopedSessionExternalParentsSQL binds the JSON id list twice.
var applyScopedSessionExternalParentsSQL = scopedSessionExternalParentsSQL(
	"SELECT value FROM json_each(?)")

// ApplySessionExternalParents recomputes every launcher link and returns the
// number of sessions whose effective parent changed. Full linking passes use
// it to catch removed spawn edges, which never write the worker's row.
func ApplySessionExternalParents(ctx context.Context, tx *sql.Tx) (int, error) {
	moved, err := execSessionExternalParents(ctx, tx, applyAllSessionExternalParentsSQL)
	return len(moved), err
}

// applySessionExternalParentsFor recomputes the launcher links that a change
// to the given sessions can move, so its cost tracks the batch rather than
// the number of links.
func applySessionExternalParentsFor(
	ctx context.Context,
	tx sessionWriter,
	ids []string,
) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var linked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM session_external_parents)",
	).Scan(&linked); err != nil {
		return 0, fmt.Errorf("checking session parents: %w", err)
	}
	if !linked {
		return 0, nil
	}
	moved, err := moveExternalParents(ctx, tx, ids)
	return len(moved), err
}

// Session triggers queue children whose effective parent moved. A stored
// link also travels with the child when its parent isn't in this archive.
func applyStoredExternalParents(ctx context.Context, tx sessionWriter, saved []string) (int, error) {
	if len(saved) == 0 {
		return 0, nil
	}
	moved, err := moveExternalParents(ctx, tx, saved)
	if err != nil {
		return 0, err
	}
	queued := make(map[string]bool, len(moved))
	for _, id := range moved {
		queued[id] = true
	}
	for _, id := range saved {
		if !queued[id] {
			if _, err := tx.ExecContext(ctx, enqueueArtifactExportSQL, id); err != nil {
				return 0, fmt.Errorf("enqueueing artifact export for %s: %w", id, err)
			}
		}
	}
	return len(moved), nil
}

func moveExternalParents(ctx context.Context, tx sessionWriter, ids []string) ([]string, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encoding session ids: %w", err)
	}
	return execSessionExternalParents(ctx, tx, applyScopedSessionExternalParentsSQL, string(encoded), string(encoded))
}

func execSessionExternalParents(
	ctx context.Context,
	tx sessionWriter,
	query string, args ...any,
) ([]string, error) {
	ids, err := linkSubagentsTx(ctx, tx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("applying session parents: %w", err)
	}
	return ids, nil
}

// storeExternalParent saves a launcher link after rejecting one whose parent
// chain already leads back to the session. Unless replace is set, an existing
// link stays. It reports whether it wrote the link.
// rejectExternalParentCycle refuses a parent that already descends from the
// session.
func rejectExternalParentCycle(
	ctx context.Context, queryRow func(context.Context, string, ...any) RowScanner,
	sessionID, parentID string,
) error {
	var cyclic bool
	if err := queryRow(ctx,
		"SELECT "+externalParentChainSQL("?", "?"), parentID, sessionID,
	).Scan(&cyclic); err != nil {
		return fmt.Errorf("checking session parent ancestry: %w", err)
	}
	if cyclic {
		return fmt.Errorf(
			"%w: %s is already a descendant of %s",
			ErrSessionExternalParentInvalid, parentID, sessionID)
	}
	return nil
}

func storeExternalParent(
	ctx context.Context,
	exec func(context.Context, string, ...any) (sql.Result, error),
	queryRow func(context.Context, string, ...any) RowScanner,
	sessionID, parentID string, replace bool,
) (bool, error) {
	if err := rejectExternalParentCycle(ctx, queryRow, sessionID, parentID); err != nil {
		return false, err
	}
	if _, err := exec(ctx, `
		UPDATE sessions SET parser_relationship_type = CASE
			WHEN COALESCE(parser_parent_session_id, '') = '' AND `+spawnEdgeExistsSQL("sessions")+`
			THEN `+parentlessRelationshipSQL+` ELSE relationship_type END
		WHERE id = ? AND parser_relationship_type IS NULL`, sessionID); err != nil {
		return false, fmt.Errorf("initializing parser relationship: %w", err)
	}
	conflict := "DO NOTHING"
	if replace {
		conflict = `DO UPDATE SET
			parent_session_id = excluded.parent_session_id,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`
	}
	res, err := exec(ctx, `
		INSERT INTO session_external_parents (session_id, parent_session_id)
		VALUES (?, ?) ON CONFLICT(session_id) `+conflict, sessionID, parentID)
	if err != nil {
		return false, fmt.Errorf("saving session parent: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SaveLaunchedRuns links each run the session launched to it, keeping any
// link the run already has, such as one its SessionStart hook recorded.
func SaveLaunchedRuns(
	ctx context.Context,
	tx sessionWriter,
	parentID string, runs []string,
) (int, error) {
	queryRow := func(ctx context.Context, query string, args ...any) RowScanner {
		return tx.QueryRowContext(ctx, query, args...)
	}
	var saved []string
	for _, run := range runs {
		stored, err := storeExternalParent(ctx, tx.ExecContext, queryRow, run, parentID, false)
		if errors.Is(err, ErrSessionExternalParentInvalid) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if stored {
			saved = append(saved, run)
		}
	}
	return applyStoredExternalParents(ctx, tx, saved)
}

// SaveLaunchedRuns links runs to parentID in batches so sync can write between them,
// keeping links the runs already have. skip, called under the writer lock,
// names runs to leave alone. It reports whether any session's parent moved.
func (db *DB) SaveLaunchedRuns(ctx context.Context, parentID string, runs []string, skip func(id string) bool) (bool, error) {
	moved := false
	err := forEachSessionIDBatch(runs, func(batch []string) error {
		return db.WithSessionParentWriter(ctx, func(*SessionParentWriter) error {
			tx, err := db.Writer().BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("beginning launched run links: %w", err)
			}
			defer func() { _ = tx.Rollback() }()
			var keep []string
			for _, run := range batch {
				if skip == nil || !skip(run) {
					keep = append(keep, run)
				}
			}
			changed, err := SaveLaunchedRuns(ctx, tx, parentID, keep)
			if err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			moved = moved || changed > 0
			return nil
		})
	})
	return moved, err
}
