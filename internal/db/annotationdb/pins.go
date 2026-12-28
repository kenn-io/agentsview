package annotationdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// PinMessage creates a pin for a message. If the message is
// already pinned, the note is updated. The message must belong to
// the specified session (enforced via INSERT ... SELECT).
func (store *Annotation) PinMessage(ctx context.Context,
	sessionID string, messageID int64, note *string,
) (int64, error) {
	if store.UsageOnlyStorage() {
		// A usage archive stores no free text, and a note is free text.
		note = nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()

	// Use INSERT ... SELECT to enforce session-message ownership
	// and read ordinal from the messages table (not the client).
	// RowsAffected is not checked because SQLite may report 0 on
	// an idempotent upsert (same note value). Instead we rely on
	// the subsequent SELECT to detect a missing pin.
	if _, err := store.Writer().Exec(ctx,
		`INSERT INTO pinned_messages (session_id, message_id, ordinal, note)
		 SELECT ?, m.id, m.ordinal, ?
		 FROM messages m
		 WHERE m.id = ? AND m.session_id = ?
		 ON CONFLICT(session_id, message_id) DO UPDATE SET note = excluded.note`,
		sessionID, note, messageID, sessionID,
	); err != nil {
		return 0, fmt.Errorf("pinning message: %w", err)
	}

	// Retrieve the actual row ID (LastInsertId is unreliable on
	// upsert in SQLite). If no row exists the message did not
	// belong to the session (the INSERT ... SELECT matched nothing).
	var id int64
	err := store.Writer().QueryRow(ctx,
		"SELECT id FROM pinned_messages WHERE session_id = ? AND message_id = ?",
		sessionID, messageID,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("retrieving pin id: %w", err)
	}
	return id, nil
}

// UnpinMessage removes a pin.
func (store *Annotation) UnpinMessage(ctx context.Context, sessionID string, messageID int64) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	_, err := store.Writer().Exec(ctx,
		"DELETE FROM pinned_messages WHERE session_id = ? AND message_id = ?",
		sessionID, messageID,
	)
	return err
}

// ListPinnedMessages returns all pins, optionally filtered by session or project.
// Pass empty sessionID for all pins across all sessions.
// When listing all pins, message content and role are included.
// project is only applied when sessionID is empty.
func (store *Annotation) ListPinnedMessages(
	ctx context.Context, sessionID string, project string,
) ([]db.PinnedMessage, error) {
	return db.PinnedMessagesWithQuerier(ctx, store.Reader(), sessionID, project)
}

// PinCurationEntry is one pinned message's full curation-relevant identity:
// the state a curation fingerprint needs to detect not just a note-only
// edit (PinMessage on an already-pinned message updates the note in place,
// leaving the pinned message id set unchanged) but also an unpin-then-repin
// of the same message (which gets a new pin row ID and CreatedAt even
// though MessageID is unchanged) and a NULL-vs-empty-string note change
// (an explicit empty note is a different state than never having pinned a
// note at all). HasNote distinguishes those last two cases instead of
// collapsing both to an empty string the way a COALESCE-over-note read
// would.
type PinCurationEntry struct {
	ID        int64
	MessageID int64
	CreatedAt string
	Note      string
	HasNote   bool
}

// ListPinnedSessionIDsForScope returns the distinct session IDs that have
// at least one pinned message, restricted to the given project scope and
// sorted for deterministic output. Like ListStarredSessionIDsForScope,
// cost is bounded by the number of pinned rows, not archive size; mirror
// pushes use it to load the pin side of the curation set without listing
// every mirror session.
func (store *Annotation) ListPinnedSessionIDsForScope(
	ctx context.Context, projects, excludeProjects []string,
) ([]string, error) {
	where, args := curationScopeWhere("s", projects, excludeProjects)
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT DISTINCT pm.session_id FROM pinned_messages pm
		 JOIN sessions s ON s.id = pm.session_id`+where+
			` ORDER BY pm.session_id`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing scoped pinned session ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning scoped pinned session id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetPinnedMessageIDs returns message IDs that are pinned for a session.
func (store *Annotation) GetPinnedMessageIDs(
	ctx context.Context, sessionID string,
) (map[int64]bool, error) {
	rows, err := store.Reader().QueryContext(ctx,
		"SELECT message_id FROM pinned_messages WHERE session_id = ?",
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// PinReferenceStore removes a retained normalized anchor after its message disappears.
type PinReferenceStore interface {
	RemovePinReference(ctx context.Context, sessionID, messageKey string) error
}
