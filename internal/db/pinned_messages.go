package db

import (
	"context"
	"fmt"
)

// PinnedMessage represents a row in the pinned_messages table.
type PinnedMessage struct {
	MessageKey string  `json:"message_key,omitempty"`
	Unresolved bool    `json:"unresolved,omitempty"`
	ID         int64   `json:"id"`
	SessionID  string  `json:"session_id"`
	MessageID  int64   `json:"message_id"`
	Ordinal    int     `json:"ordinal"`
	Note       *string `json:"note,omitempty"`
	Content    *string `json:"content,omitempty"`
	Role       *string `json:"role,omitempty"`
	CreatedAt  string  `json:"created_at"`

	// Session metadata — populated only for the "all pins" query.
	SessionProject      *string `json:"session_project,omitempty"`
	SessionAgent        *string `json:"session_agent,omitempty"`
	SessionDisplayName  *string `json:"session_display_name,omitempty"`
	SessionFirstMessage *string `json:"session_first_message,omitempty"`
}

const pinnedBaseCols = `id, session_id, message_id, ordinal, note, created_at`

func scanPinnedRow(rs RowScanner) (PinnedMessage, error) {
	var p PinnedMessage
	err := rs.Scan(
		&p.ID, &p.SessionID, &p.MessageID,
		&p.Ordinal, &p.Note, &p.CreatedAt,
	)
	return p, err
}

func scanPinnedRowWithContent(rs RowScanner) (PinnedMessage, error) {
	var p PinnedMessage
	err := rs.Scan(
		&p.ID, &p.SessionID, &p.MessageID,
		&p.Ordinal, &p.Note, &p.CreatedAt,
		&p.Content, &p.Role,
		&p.SessionProject, &p.SessionAgent, &p.SessionDisplayName,
		&p.SessionFirstMessage,
	)
	return p, err
}

func PinnedMessagesWithQuerier(ctx context.Context, q MessageRowsQuerier, sessionID, project string) ([]PinnedMessage, error) {
	var query string
	var args []any
	if sessionID != "" {
		query = "SELECT " + pinnedBaseCols +
			" FROM pinned_messages WHERE session_id = ?" +
			" ORDER BY created_at DESC"
		args = []any{sessionID}
	} else {
		// Join sessions to exclude trashed sessions and include
		// session metadata (project, agent, display_name) so the
		// frontend doesn't need a separate lookup.
		query = `SELECT p.id, p.session_id, p.message_id, p.ordinal,
				p.note, p.created_at, m.content, m.role,
				s.project, s.agent, COALESCE(s.display_name, s.session_name), s.first_message
			FROM pinned_messages p
			JOIN sessions s ON p.session_id = s.id AND s.deleted_at IS NULL
			LEFT JOIN messages m ON p.message_id = m.id`
		b := NewQueryBuilder(SQLiteQueryDialect(), 0)
		if pred := b.ProjectPredicate("s.project", project, true); pred != "" {
			query, args = query+" WHERE "+pred, b.Args()
		}
		query += " ORDER BY p.created_at DESC LIMIT 500"
	}

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing pinned messages: %w", err)
	}
	defer rows.Close()

	var pins []PinnedMessage
	withContent := sessionID == ""
	for rows.Next() {
		var p PinnedMessage
		var scanErr error
		if withContent {
			p, scanErr = scanPinnedRowWithContent(rows)
		} else {
			p, scanErr = scanPinnedRow(rows)
		}
		if scanErr != nil {
			return nil, fmt.Errorf("scanning pinned message: %w", scanErr)
		}
		pins = append(pins, p)
	}
	return pins, rows.Err()
}
