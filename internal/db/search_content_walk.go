package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
)

// substringWalkFirstBatch is how many messages the sessions of a substring
// walk's first batch hold, including whole sessions. Each later batch holds
// twice as many, so a search whose matches sit in recent sessions reads little,
// and one that must read every session runs only a few more statements than a
// single scan.
var substringWalkFirstBatch = 2048

// Resolving 10,000 candidates costs about five batches (63,488 messages).
// Narrowing after three slowed project searches and page three in measurements.
var substringWalkNarrowBatches = 5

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
// avoids checking older sessions. When candidate sets are bounded, the walk
// narrows the remaining sessions once after five batches.
func walkContentSessions(
	ctx context.Context, tx *sql.Tx, candidates substringCandidateFilters,
	visit func(scope string, args []any) (bool, error),
) error {
	sessions := candidates.sessions
	budget, pos, batches := substringWalkFirstBatch, 0, 0
	var visited []string
	for {
		var ids []string
		held := 0
		for len(ids) == 0 || held < budget {
			session, ok, err := sessions.at(ctx, pos)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			ids = append(ids, session.id)
			held += max(session.messages, 1)
			pos++
		}
		if len(ids) == 0 {
			break
		}
		if batches < substringWalkNarrowBatches && candidates.narrow != nil {
			visited = append(visited, ids...)
		}
		scope, args, err := contentSessionScope(ids)
		if err != nil {
			return err
		}
		done, err := visit(scope, args)
		if err != nil || done {
			return err
		}
		batches++
		if batches == substringWalkNarrowBatches && candidates.narrow != nil && (!sessions.done || pos < len(sessions.items)) {
			remaining, narrowed, err := candidates.narrow(ctx, tx, visited)
			if err != nil {
				return err
			}
			if narrowed {
				sessions = &contentSessions{items: remaining, done: true}
				pos = 0
			}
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

var contentSessionPage = 256

const (
	contentSessionJulianDay    = "julianday(COALESCE(ended_at, started_at))"
	contentSessionRecencyOrder = contentSessionJulianDay + " DESC, id ASC"
)

// contentSessions incrementally lists a scope within the caller's snapshot.
type contentSessions struct {
	q                    sessionExportQuerier
	where                string
	args                 []any
	items                []contentSession
	page                 int
	undated, done, first bool
	lastID               string
	lastJD               float64
}

func newContentSessions(ctx context.Context, q sessionExportQuerier, f ContentSearchFilter) (*contentSessions, error) {
	where, args := contentScopeWhere(f)
	s := &contentSessions{q: q, where: where, args: args, page: contentSessionPage, first: true}
	wide := false
	var err error
	if f.SessionID == "" {
		wide, err = indexHasColumns(ctx, q, "idx_sessions_search_recency", searchRecencyIndexColumns)
		if err != nil {
			return nil, err
		}
	}
	if !wide {
		s.items, _, err = listScopeSessions(ctx, q, where, args, f.SessionID, 0)
		s.done = true
	}
	return s, err
}

func (s *contentSessions) pageSQL() (string, []any) {
	jd := contentSessionJulianDay
	query := "SELECT id, message_count"
	if !s.undated {
		query += ", " + jd
	}
	query += " FROM sessions INDEXED BY idx_sessions_search_recency WHERE " + s.where
	args := append([]any(nil), s.args...)
	if !s.undated {
		query += " AND " + jd + " IS NOT NULL"
		if !s.first {
			query += " AND " + jd + " <= ? AND (" + jd + " < ? OR id > ?)"
			args = append(args, s.lastJD, s.lastJD, s.lastID)
		}
		query += " ORDER BY " + contentSessionRecencyOrder + " LIMIT ?"
	} else {
		query += " AND " + jd + " IS NULL"
		if !s.first {
			query += " AND id > ?"
			args = append(args, s.lastID)
		}
		query += " ORDER BY id ASC LIMIT ?"
	}
	return query, append(args, s.page)
}

func (s *contentSessions) at(ctx context.Context, i int) (contentSession, bool, error) {
	for i >= len(s.items) && !s.done {
		query, args := s.pageSQL()
		n := 0
		err := func() error {
			rows, err := s.q.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item contentSession
				if s.undated {
					err = rows.Scan(&item.id, &item.messages)
				} else {
					err = rows.Scan(&item.id, &item.messages, &s.lastJD)
				}
				if err != nil {
					return err
				}
				s.items = append(s.items, item)
				s.lastID = item.id
				n++
			}
			return rows.Err()
		}()
		if err != nil {
			return contentSession{}, false, fmt.Errorf("listing search sessions: %w", err)
		}
		if n < s.page {
			if s.undated {
				s.done = true
			} else {
				s.undated = true
				s.first = true
				s.lastID = ""
			}
		} else {
			s.first = false
			s.page *= 2
		}
	}
	if i >= len(s.items) {
		return contentSession{}, false, nil
	}
	return s.items[i], true, nil
}

func (s *contentSessions) messagesAtLeast(ctx context.Context, required int64) (int64, bool, error) {
	var total int64
	for i := 0; ; i++ {
		item, ok, err := s.at(ctx, i)
		if err != nil || !ok {
			return total, err == nil, err
		}
		total += int64(item.messages)
		if total >= required {
			return total, false, nil
		}
	}
}

func (s *contentSessions) rowsAtLeast(ctx context.Context, table string, required int64) (int64, bool, error) {
	var total int64
	for pos := 0; ; {
		_, ok, err := s.at(ctx, pos)
		if err != nil || !ok {
			return total, err == nil, err
		}
		ids := make([]string, 0, len(s.items)-pos)
		for ; pos < len(s.items); pos++ {
			ids = append(ids, s.items[pos].id)
		}
		scope, args, err := contentSessionScope(ids)
		if err != nil {
			return 0, false, err
		}
		var count int64
		err = s.q.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM "+table+" WHERE "+scope+" LIMIT ?)", append(args, required-total)...).Scan(&count)
		if err != nil {
			return 0, false, fmt.Errorf("sizing tool substring scope: %w", err)
		}
		total += count
		if total >= required {
			return total, false, nil
		}
	}
}

// listScopeSessions lists the sessions matching where, newest first, then by
// ID.
func listScopeSessions(
	ctx context.Context, q messageRowsQuerier, where string, args []any, sessionID string, capMessages int64,
) ([]contentSession, bool, error) {
	query, err := scopeSessionsSQL(ctx, q, where, sessionID)
	if err != nil {
		return nil, false, err
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("listing search sessions: %w", err)
	}
	defer rows.Close()
	var sessions []contentSession
	var total int64
	for rows.Next() {
		var s contentSession
		if err := rows.Scan(&s.id, &s.messages); err != nil {
			return nil, false, fmt.Errorf("scanning search session: %w", err)
		}
		sessions = append(sessions, s)
		total += int64(max(s.messages, 0))
		if capMessages > 0 && total > capMessages {
			return sessions, false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("listing search sessions: %w", err)
	}
	return sessions, true, nil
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
				ORDER BY ` + contentSessionRecencyOrder, nil
		}
	}
	return `SELECT id, message_count FROM sessions WHERE ` + where + `
		ORDER BY julianday(COALESCE(ended_at, started_at, '')) DESC, id ASC`, nil
}
