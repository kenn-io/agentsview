package postgres

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
)

// Remember offers on the destination session so dashboard removals survive
// full pushes, but deleting and republishing the session resets its offers.
func (s *Sync) pushCuration(ctx context.Context, marker string, legacy []string) error {
	stars, err := s.local.ListStarredSessionIDsForScope(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	pinned, err := s.local.ListPinnedSessionIDsForScope(ctx, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	if len(stars)+len(pinned) == 0 {
		return nil
	}
	pins, err := s.local.PinnedMessagesBySession(ctx, pinned)
	if err != nil {
		return err
	}
	starred := make(map[string]bool, len(stars))
	for _, id := range stars {
		starred[id] = true
	}

	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		SELECT id, owner_marker, machine, array_to_json(offered_curation)
		FROM sessions WHERE id = ANY($1::text[]) ORDER BY id FOR UPDATE`, slices.Concat(stars, pinned))
	if err != nil {
		return err
	}
	defer rows.Close()
	type destination struct {
		id      string
		offered []string
	}
	var owned []destination
	for rows.Next() {
		var d destination
		var owner, machine sql.NullString
		var raw []byte
		if err := rows.Scan(&d.id, &owner, &machine, &raw); err != nil {
			return err
		}
		pushedMachine := s.machine
		if owner.String == "" {
			session, err := s.local.GetSession(ctx, d.id)
			if err != nil {
				return err
			}
			if session == nil {
				continue
			}
			pushedMachine = db.MirroredSessionMachine(*session, s.machine)
		}
		if !sameSessionOwner(owner.String, machine.String, marker, pushedMachine, legacy) {
			continue
		}
		if err := json.Unmarshal(raw, &d.offered); err != nil {
			return err
		}
		owned = append(owned, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, d := range owned {
		if starred[d.id] && !slices.Contains(d.offered, "star") {
			_, err := tx.ExecContext(ctx, `
		WITH offered AS (
		UPDATE sessions SET offered_curation = array_append(offered_curation, 'star')
		WHERE id = $1 RETURNING id
		)
		INSERT INTO starred_sessions(session_id) SELECT id FROM offered ON CONFLICT DO NOTHING`, d.id)
			if err != nil {
				return err
			}
		}
		for _, pin := range pins[d.id] {
			if pin.Unresolved || slices.Contains(d.offered, pin.CreatedAt) {
				continue
			}
			if err := s.offerPin(ctx, tx, d.id, pin); err != nil {
				return fmt.Errorf("pushing pin for %s: %w", d.id, err)
			}
		}
	}
	return tx.Commit()
}

func (s *Sync) offerPin(ctx context.Context, tx *sql.Tx, id string, pin db.PinnedMessage) error {
	msg, err := s.local.GetMessageByOrdinal(ctx, id, pin.Ordinal)
	if err != nil {
		return err
	}
	if msg == nil || msg.ID != pin.MessageID {
		return nil
	}
	created, ok := ParseSQLiteTimestamp(pin.CreatedAt)
	if !ok {
		return fmt.Errorf("invalid pin timestamp %q", pin.CreatedAt)
	}
	if pin.Note != nil {
		pin.Note = new(sanitizePG(*pin.Note))
	}
	_, err = tx.ExecContext(ctx, `
		WITH offered AS (
		UPDATE sessions SET offered_curation = array_append(offered_curation, $2::text)
		WHERE id = $1 AND EXISTS (
		SELECT 1 FROM messages WHERE session_id = $1 AND ordinal = $3
		AND source_uuid = $4 AND role = $5 AND content = $6
		) RETURNING id
		)
		INSERT INTO pinned_messages(session_id, message_id, ordinal, source_uuid, note, created_at)
		SELECT id, $3, $3, $4, $7, $8 FROM offered ON CONFLICT DO NOTHING`,
		id, pin.CreatedAt, pin.Ordinal, sanitizePG(msg.SourceUUID), sanitizePG(msg.Role), sanitizePG(msg.Content), pin.Note, created)
	return err
}
