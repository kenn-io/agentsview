package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
)

// substringWalkFirstBatch is how many messages the sessions of a substring
// walk's first batch hold, including whole sessions. Each later batch holds
// twice as many, so a search whose matches sit in recent sessions reads little,
// and one that must read every session runs only a few more statements than a
// single scan.
var substringWalkFirstBatch = 2048

// walkContentSessions calls visit with batches of the sessions in f's
// lexical scope, newest first in substringOrder, until visit reports that it
// has every row it needs. Each batch is a "session_id IN (...)" condition and
// its argument, in the form sessionScopeSubquery returns, and its message
// count for budgeting (at least one per session).
//
// substringOrder sorts by session recency, then session ID, then position in
// the session, so the rows of one session are contiguous and every row of an
// earlier batch sorts before every row of a later one. Reading the batches in
// order therefore yields the rows in the same order as one statement over the
// whole scope. Substring search checks candidate text in each batch and
// fetches full bodies only for page rows. Stopping when a batch fills the page
// avoids checking older sessions.
func walkContentSessions(
	sessions []contentSession,
	visit func(scope string, args []any) (bool, error),
) error {
	budget := substringWalkFirstBatch
	for len(sessions) > 0 {
		var ids []string
		held := 0
		for len(sessions) > 0 && (len(ids) == 0 || held < budget) {
			ids = append(ids, sessions[0].id)
			held += max(sessions[0].messages, 1)
			sessions = sessions[1:]
		}
		scope, args, err := contentSessionScope(ids)
		if err != nil {
			return err
		}
		done, err := visit(scope, args)
		if err != nil || done {
			return err
		}
		budget *= 2
	}
	return nil
}

func contentSessionScope(ids []string) (string, []any, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return "", nil, err
	}
	return "session_id IN (SELECT value FROM json_each(?))", []any{string(list)}, nil
}

// contentSession is a session a substring walk reads and the number of
// messages it holds.
type contentSession struct {
	id       string
	messages int
}

// listContentSessions lists the sessions in f's lexical scope in the order
// walkContentSessions reads them.
func listContentSessions(
	ctx context.Context, q messageRowsQuerier, f ContentSearchFilter,
) ([]contentSession, error) {
	where, args := contentScopeWhere(f)
	return listScopeSessions(ctx, q, where, args, f.SessionID)
}

// listScopeSessions lists the sessions matching where, newest first, then by
// ID.
func listScopeSessions(
	ctx context.Context, q messageRowsQuerier, where string, args []any, sessionID string,
) ([]contentSession, error) {
	query, err := scopeSessionsSQL(ctx, q, where, sessionID)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing search sessions: %w", err)
	}
	defer rows.Close()
	var sessions []contentSession
	for rows.Next() {
		var s contentSession
		if err := rows.Scan(&s.id, &s.messages); err != nil {
			return nil, fmt.Errorf("scanning search session: %w", err)
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing search sessions: %w", err)
	}
	return sessions, nil
}

// scopeSessionsSQL returns listScopeSessions' query. Unless one session is
// named, it reads the wide idx_sessions_search_recency, which holds every
// column the scope reads, so listing never touches session rows or sorts.
// Before deferred maintenance widens that index, it returns the plain query,
// which gives the same order: julianday of an empty string and of NULL are
// both NULL.
func scopeSessionsSQL(ctx context.Context, q messageRowsQuerier, where, sessionID string) (string, error) {
	if sessionID == "" {
		wide, err := indexHasColumns(ctx, q, "idx_sessions_search_recency", searchRecencyIndexColumns)
		if err != nil {
			return "", err
		}
		if wide {
			return `SELECT id, message_count FROM sessions INDEXED BY idx_sessions_search_recency
				WHERE ` + where + `
				ORDER BY julianday(COALESCE(ended_at, started_at)) DESC, id ASC`, nil
		}
	}
	return `SELECT id, message_count FROM sessions WHERE ` + where + `
		ORDER BY julianday(COALESCE(ended_at, started_at, '')) DESC, id ASC`, nil
}
