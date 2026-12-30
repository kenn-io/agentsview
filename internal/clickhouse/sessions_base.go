package clickhouse

import (
	"context"
	"database/sql"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/readbase"
)

type sessionsSQL struct{ *Store }

func (s sessionsSQL) StarredSessionIDsSQL() (string, []any) {
	return (readbase.SessionQueries{}).StarredSessionIDsSQL()
}

func (s sessionsSQL) PinnedMessagesSQL(sessionID, project string) (string, []any) {
	return (readbase.SessionQueries{}).PinnedMessagesSQL(sessionID, project)
}

func (s sessionsSQL) TrashedSessionsSQL(columns string) string {
	return (readbase.SessionQueries{}).TrashedSessionsSQL(columns)
}

func (s sessionsSQL) ChildSessionsSQL(columns, parentID string) (string, []any) {
	// Two-stage lookup: collect candidate IDs without FINAL so the
	// parent_session_id bloom_filter skips non-matching granules (under
	// final=1, ClickHouse widens matching granules across overlapping parts).
	// The outer query then reads only those IDs by primary key with FINAL
	// and re-checks parent_session_id and deleted_at against the latest row.
	return "SELECT " + columns + ` FROM sessions
		WHERE id IN (
			SELECT id FROM sessions
			WHERE parent_session_id = ?
			SETTINGS final = 0
		)
		  AND parent_session_id = ?
		  AND deleted_at IS NULL
		ORDER BY COALESCE(started_at, created_at) ASC, id ASC`, []any{parentID, parentID}
}

func (s sessionsSQL) SessionTreeMarkerSQL(id string) (string, []any) {
	return "SELECT id, " + s.SessionVersionColumns() + ` FROM sessions
		WHERE (id = ? OR id IN (
			SELECT id FROM sessions
			WHERE parent_session_id = ?
			SETTINGS final = 0
		))
		  AND (id = ? OR (parent_session_id = ? AND deleted_at IS NULL))`, []any{id, id, id, id}
}

func (s sessionsSQL) AllMessagesSQL() string {
	return (readbase.SessionQueries{}).AllMessagesSQL()
}

func (s sessionsSQL) SessionVersionColumns() string {
	return (readbase.SessionQueries{}).SessionVersionColumns()
}

func (s sessionsSQL) SidebarSQL(f db.SessionFilter, dialect db.QueryDialect) (string, []any) {
	return (readbase.SessionQueries{}).SidebarSQL(f, dialect)
}

func (s *Store) sessions() readbase.Sessions {
	return readbase.NewSessions(sessionsSQL{Store: s})
}

func (s *Store) ListStarredSessionIDs(ctx context.Context) ([]string, error) {
	return s.sessions().ListStarredSessionIDs(ctx)
}

func (s *Store) ListPinnedMessages(
	ctx context.Context, sessionID string, project string,
) ([]db.PinnedMessage, error) {
	return s.sessions().ListPinnedMessages(ctx, sessionID, project)
}

func (s sessionsSQL) GetMachineMetadataSQL(prefix string) (string, []any) {
	return `
		SELECT key, value FROM sync_metadata
		WHERE startsWith(key, ?)`, []any{prefix}
}

func (s sessionsSQL) ListSecretFindingsSQL(f annotationdb.SecretFindingFilter) (string, []any) {
	return readbase.SecretFindingsSQL(f, "toDate(COALESCE(s.started_at, s.created_at))", "toDate(?)", "sf.finding_index")
}

func (s *Store) ListSecretFindings(
	ctx context.Context, f annotationdb.SecretFindingFilter,
) (annotationdb.SecretFindingPage, error) {
	return s.sessions().ListSecretFindings(ctx, f)
}

func (s *Store) GetMachineLabels(ctx context.Context) (map[string]string, error) {
	return s.sessions().GetMachineLabels(ctx)
}

func (s *Store) GetMachineAliases(ctx context.Context) (map[string]string, error) {
	return s.sessions().GetMachineAliases(ctx)
}

func (s *Store) SecretFindingSource(
	ctx context.Context, f db.SecretFinding,
) (string, bool, error) {
	return s.sessions().SecretFindingSource(ctx, f)
}

func (s *Store) GetMessages(ctx context.Context, sessionID string, from, limit int, asc bool) ([]db.Message, error) {
	return s.sessions().GetMessages(ctx, sessionID, from, limit, asc)
}

func (s *Store) GetMessagesWindow(ctx context.Context, sessionID string, w db.MessageWindow) ([]db.Message, error) {
	return s.sessions().GetMessagesWindow(ctx, sessionID, w)
}

func (s *Store) GetAllMessages(ctx context.Context, sessionID string) ([]db.Message, error) {
	return s.sessions().GetAllMessages(ctx, sessionID)
}

func (s sessionsSQL) ToolCallsSQL(ordinals int) string {
	filter := readbase.OrdinalFilterSQL("message_ordinal", ordinals)
	return `
		SELECT message_ordinal, call_index, tool_name, category,
			tool_use_id, input_json, skill_name, result_content_length,
			result_content, subagent_session_id, file_path, observed_outcome, observed_repeat, sequence_ending
		FROM tool_calls
		WHERE session_id = ?` + filter + `
		ORDER BY message_ordinal, call_index`
}

func (s sessionsSQL) ToolResultEventsSQL(ordinals int) string {
	filter := readbase.OrdinalFilterSQL("tool_call_message_ordinal", ordinals)
	return `
		SELECT tool_call_message_ordinal, call_index,
			tool_use_id, agent_id, subagent_session_id, source, status,
			content, content_length, timestamp, event_index
		FROM tool_result_events
		WHERE session_id = ?` + filter + `
		ORDER BY tool_call_message_ordinal, call_index, event_index`
}

func (s *Store) GetSessionActivity(ctx context.Context, sessionID string) (*analyticsdb.SessionActivityResponse, error) {
	return s.sessions().GetSessionActivity(ctx, sessionID)
}

func (s *Store) GetSessionTiming(ctx context.Context, sessionID string) (*db.SessionTiming, error) {
	return s.sessions().GetSessionTiming(ctx, sessionID)
}

func (s sessionsSQL) TurnRows(ctx context.Context, session *db.Session) ([]db.TurnRow, error) {
	return s.queryTurnRows(ctx, session)
}

func (s sessionsSQL) CallRows(ctx context.Context, id string) ([]db.CallRow, error) {
	return s.queryCallRows(ctx, id)
}

func (s *Store) ListSessions(ctx context.Context, f db.SessionFilter) (listingdb.SessionPage, error) {
	return s.sessions().ListSessions(ctx, f)
}

func (s sessionsSQL) Dialect() db.QueryDialect { return db.ClickHouseQueryDialect() }

func (s sessionsSQL) SessionColumns(source bool) string {
	if source {
		return sessionCols + ", file_path, file_size, local_modified_at"
	}
	return sessionCols
}

func (s sessionsSQL) ScanSessions(rows *sql.Rows, source, activity bool) ([]db.Session, error) {
	return listingdb.ScanSessionRows(rows, source, activity, scanSessionWithSource)
}

func (s *Store) GetSidebarSessionIndex(ctx context.Context, f db.SessionFilter) (listingdb.SidebarSessionIndex, error) {
	return s.sessions().GetSidebarSessionIndex(ctx, f)
}

func (s *Store) GetSession(ctx context.Context, id string) (*db.Session, error) {
	return s.sessions().GetSession(ctx, id)
}

func (s sessionsSQL) SessionSQL(full bool) string {
	if full {
		return "SELECT " + sessionFullCols + " FROM sessions PREWHERE id = ?"
	}
	return "SELECT " + sessionCols + " FROM sessions PREWHERE id = ? WHERE deleted_at IS NULL"
}

func (s *Store) GetSessionFull(ctx context.Context, id string) (*db.Session, error) {
	return s.sessions().GetSessionFull(ctx, id)
}

func (s sessionsSQL) ScanSession(row readbase.Row, full bool) (db.Session, error) {
	if full {
		return scanSessionProjection(row, true, false)
	}
	return scanSession(row)
}

func (s *Store) ListTrashedSessions(ctx context.Context) ([]db.Session, error) {
	return s.sessions().ListTrashedSessions(ctx)
}

func (s *Store) GetChildSessions(ctx context.Context, parentID string) ([]db.Session, error) {
	return s.sessions().GetChildSessions(ctx, parentID)
}

func (s *Store) GetSessionVersion(ctx context.Context, id string) (int, int64, bool) {
	return s.sessions().GetSessionVersion(ctx, id)
}

// Session and transcript reads run on the pages pool; see pageMaxOpenConns.
func (s sessionsSQL) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.pageQueryContext(ctx, query, args...)
}

func (s sessionsSQL) QueryRowContext(ctx context.Context, query string, args ...any) readbase.Row {
	return s.pageQueryRowContext(ctx, query, args...)
}

func (s sessionsSQL) FormatTime(value any) string { return formatDBTime(value) }

func (s sessionsSQL) ParseTime(value string) (time.Time, bool) { return parseTimestamp(value) }

func (s sessionsSQL) ReadError(operation readbase.ReadOperation, err error) error {
	return operation.Wrap(s.MemoryBackendName(), err)
}

func (s sessionsSQL) MessageWindowSQL(sessionID string, w db.MessageWindow) (string, []any, bool) {
	if w.Around == nil && w.ObservedRevision == nil {
		return readbase.MessageWindowSQL(readbase.MessageColumns, "''", embeddableMessagePredicate, nil, sessionID, w)
	}
	return readbase.MessageWindowSQL(readbase.MessageColumns, revisionCol, embeddableMessagePredicate, []any{sessionID}, sessionID, w)
}

func (s sessionsSQL) ScanMessages(rows db.MessageRows) ([]db.Message, error) {
	return scanMessages(rows)
}

func (s *Store) GetMatchingMachineIDs(ctx context.Context, candidates []string) ([]string, error) {
	return s.sessions().GetMatchingMachineIDs(ctx, candidates)
}

func (s *Store) GetSessionTreeMarker(ctx context.Context, id string) (db.SessionTreeSnapshot, error) {
	return s.sessions().GetSessionTreeMarker(ctx, id)
}
