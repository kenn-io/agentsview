package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrReplaceUnchanged reports a replacement whose messages already match the stored transcript.
var ErrReplaceUnchanged = errors.New("replacement matches the stored transcript")

// ReplaceSessionKeepingTrashedCopy replaces messages and keeps the previous row, messages, tools, name, and pins in Trash atomically; with KeepTrashedCopyOnlyOnPinLoss, it returns an empty ID when all pins survive.
func (db *DB) ReplaceSessionKeepingTrashedCopy(
	ctx context.Context, write SessionBatchWrite,
) (string, error) {
	if err := db.requireWritable(); err != nil {
		return "", err
	}
	write.ReplaceMessages = true
	write.RejectMessageCountDecrease = false
	sanitized, err := sanitizeSessionBatchWriteContext(ctx, write)
	if err != nil {
		return "", err
	}
	write = db.storageSessionBatchWrite(sanitized)
	id := write.Session.ID

	// Writers hold db.mu, so the row read here matches the messages the transaction reads.
	db.mu.Lock()
	defer db.mu.Unlock()
	src, err := db.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("session %s not found", id)
	}
	if src.DeletedAt != nil {
		return "", ErrSessionTrashed
	}
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("beginning session replace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ctxTx := contextTransaction{ctx: ctx, tx: tx}
	var pending recallEvidenceRevocationEvents

	var active int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, id,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSessionTrashed
	}
	if err != nil {
		return "", fmt.Errorf("checking session %s: %w", id, err)
	}

	stored, err := sessionMessagesTx(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if transcriptMessagesEqual(stored, write.Messages) && (!db.usageOnlyStorage() || write.Session.MessageCount >= src.MessageCount) {
		return "", ErrReplaceUnchanged
	}

	events, err := usageEventsWithQuerier(ctx, tx, id, 0)
	if err != nil {
		return "", err
	}
	planUsage, err := sessionPlanUsageWithQuerier(ctx, tx, id)
	if err != nil {
		return "", err
	}

	// The batch writer replaces a session's usage events and plan usage, so keep the stored ones unless the import supplies its own.
	if len(write.UsageEvents) == 0 {
		write.UsageEvents = events
	}
	if write.PlanUsage == nil {
		write.PlanUsage = planUsage
	}
	externalParent, err := loadSessionExternalParent(ctx, tx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var snapshot replacementSnapshot
	if _, err := db.writeOneSessionBatchTx(
		ctx, tx, ctxTx, write, &pending, db.usageOnlyStorage(), &snapshot,
	); err != nil {
		return "", err
	}
	pins := slices.DeleteFunc(snapshot.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	keepCopy := !write.KeepTrashedCopyOnlyOnPinLoss
	if !keepCopy {
		var restored int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`, id).Scan(&restored); err != nil {
			return "", fmt.Errorf("counting restored pins: %w", err)
		}
		keepCopy = restored < len(pins)
	}
	copyID := ""
	if keepCopy {
		copyID, err = db.writeTrashedSessionCopyTx(ctx, tx, ctxTx, *src, stored, events, planUsage, pins, externalParent, &pending)
		if err != nil {
			return "", err
		}
	}

	if _, err := linkSubagentSessionsForSessionsTx(ctx, tx, []string{id, copyID}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("committing session replace: %w", err)
	}
	changed := []string{id}
	if copyID != "" {
		changed = append(changed, copyID)
	}
	db.notifyUsageSessions(changed)
	pending.flush()
	return copyID, nil
}

func (db *DB) writeTrashedSessionCopyTx(ctx context.Context, tx *sql.Tx, queries contextTransaction, src Session, stored []Message, events []UsageEvent, planUsage *SessionPlanUsage, pins []savedPin, externalParent SessionExternalParent, pending *recallEvidenceRevocationEvents) (string, error) {
	copyID := replacedSessionCopyID(src.ID, time.Now())
	copyWrite := db.storageSessionBatchWrite(sessionCopyWrite(src, copyID, stored))
	copyWrite.UsageEvents = make([]UsageEvent, len(events))
	for i, ev := range events {
		ev.ID, ev.SessionID = 0, copyID
		copyWrite.UsageEvents[i] = ev
	}
	copyWrite.PlanUsage = planUsage
	if _, err := db.writeOneSessionBatchTx(ctx, tx, queries, copyWrite, pending, db.usageOnlyStorage(), nil); err != nil {
		return "", fmt.Errorf("writing replaced session copy: %w", err)
	}
	if externalParent.SessionID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_external_parents (session_id, parent_session_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, copyID, externalParent.ParentSessionID, externalParent.CreatedAt, externalParent.UpdatedAt); err != nil {
			return "", fmt.Errorf("copying replaced session parent: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET display_name = ?, deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`, src.DisplayName, copyID); err != nil {
		return "", fmt.Errorf("trashing replaced session copy: %w", err)
	}
	if err := copySessionPinsTx(ctx, tx, pins, copyID); err != nil {
		return "", err
	}
	return copyID, nil
}

// trashLostPinsOnResyncTx keeps the original session in Trash when a rewind or parser upgrade drops a pinned message.
func (db *DB) trashLostPinsOnResyncTx(ctx context.Context, tx *sql.Tx, sourcePath string) error {
	// A copy absent from old_db was already made while reparsing into this database.
	rows, err := tx.QueryContext(ctx, `
		SELECT n.id FROM main.sessions n
		JOIN old_db.sessions o ON o.id = n.id
		WHERE ((n.agent = 'aider' AND o.data_version < 246)
			OR n.agent IN ('vscode-copilot', 'positron'))
		AND (SELECT COUNT(*) FROM old_db.pinned_messages p JOIN old_db.messages m ON m.id = p.message_id WHERE p.session_id = n.id)
			> (SELECT COUNT(*) FROM main.pinned_messages p WHERE p.session_id = n.id)
		AND NOT EXISTS (SELECT 1 FROM main.sessions c
			WHERE c.id > n.id || ':replaced:' AND c.id < n.id || ':replaced;'
			AND c.id NOT IN (SELECT id FROM old_db.sessions))`)
	if err != nil {
		return fmt.Errorf("finding lost pins: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scanning lost pins: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return err
	}
	old, err := OpenReadOnly(ctx, sourcePath)
	if err != nil {
		return err
	}
	defer old.Close()
	for _, id := range ids {
		if err := db.copyStoredSessionToTrashTx(ctx, tx, old, id); err != nil {
			return fmt.Errorf("keeping pinned session %s: %w", id, err)
		}
	}
	return nil
}

// copyStoredSessionToTrashTx writes the session as stored in old to Trash in tx.
func (db *DB) copyStoredSessionToTrashTx(ctx context.Context, tx *sql.Tx, old *DB, id string) error {
	src, err := old.GetArtifactExportSession(ctx, id)
	if err != nil {
		return err
	}
	if src == nil {
		return fmt.Errorf("session %s not found", id)
	}
	oldTx, err := old.reader.Load().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = oldTx.Rollback() }()
	stored, err := sessionMessagesTx(ctx, oldTx, id)
	if err != nil {
		return err
	}
	events, err := usageEventsWithQuerier(ctx, oldTx, id, 0)
	if err != nil {
		return err
	}
	planUsage, err := sessionPlanUsageWithQuerier(ctx, oldTx, id)
	if err != nil {
		return err
	}
	externalParent, err := loadSessionExternalParent(ctx, oldTx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pins, err := savePinsFromTx(contextTransaction{ctx: ctx, tx: oldTx}, id, 0)
	if err != nil {
		return err
	}
	_, err = db.writeTrashedSessionCopyTx(ctx, tx, contextTransaction{ctx: ctx, tx: tx}, *src, stored, events, planUsage, pins, externalParent, &recallEvidenceRevocationEvents{})
	return err
}

// replacedSessionCopyID names the trashed copy after its source and the replacement time.
func replacedSessionCopyID(id string, now time.Time) string {
	return id + ":replaced:" + now.UTC().Format("20060102T150405.000000000Z")
}

// sessionCopyWrite rekeys a stored session and its messages under copyID without the source file's identity.
func sessionCopyWrite(src Session, copyID string, msgs []Message) SessionBatchWrite {
	sess := src
	sess.ID = copyID
	sess.FilePath, sess.FileSize, sess.FileMtime = nil, nil, nil
	sess.FileInode, sess.FileDevice, sess.FileHash = nil, nil, nil
	rows := make([]Message, len(msgs))
	for i, m := range msgs {
		m.ID, m.SessionID = 0, copyID
		m.ToolCalls = slices.Clone(m.ToolCalls)
		for j := range m.ToolCalls {
			m.ToolCalls[j].SessionID, m.ToolCalls[j].MessageID = copyID, 0
		}
		rows[i] = m
	}
	return SessionBatchWrite{
		Session:           sess,
		Messages:          rows,
		SkipSignalUpdates: true,
		ResultsFiltered:   true,
	}
}

// copySessionPinsTx copies pins to the message at the same ordinal in another session.
func copySessionPinsTx(ctx context.Context, tx *sql.Tx, pins []savedPin, toID string) error {
	for _, pin := range pins {
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO pinned_messages (session_id, message_id, ordinal, note, created_at)
		SELECT ?, cm.id, cm.ordinal, ?, ? FROM messages cm
		WHERE cm.session_id = ? AND cm.ordinal = ?`, toID, pin.note, pin.createdAt, toID, pin.ordinal,
		); err != nil {
			return fmt.Errorf("copying pins to %s: %w", toID, err)
		}
	}
	return nil
}

type replacementSnapshot struct {
	stored []Message
	pins   []savedPin
}

// Read the last committed version while the writer holds the replacement
// transaction. Read the original archive during a rebuild.
func (db *DB) copyPriorSessionTx(ctx context.Context, tx *sql.Tx, queries contextTransaction, source *DB, id string, stored []Message, pins []savedPin, pending *recallEvidenceRevocationEvents) (string, error) {
	src, err := source.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("missing pinned session %s", id)
	}
	old, err := source.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = old.Rollback() }()
	if stored == nil {
		stored, err = sessionMessagesTx(ctx, old, id)
		if err != nil {
			return "", err
		}
	}
	if pins == nil {
		pins, err = savePinsTx(old, id, nil)
		if err != nil {
			return "", err
		}
		pins = slices.DeleteFunc(pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	}
	events, err := usageEventsWithQuerier(ctx, old, id, 0)
	if err != nil {
		return "", err
	}
	plan, err := sessionPlanUsageWithQuerier(ctx, old, id)
	if err != nil {
		return "", err
	}
	parent, err := loadSessionExternalParent(ctx, old, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return db.writeTrashedSessionCopyTx(ctx, tx, queries, *src, stored, events, plan, pins, parent, pending)
}
