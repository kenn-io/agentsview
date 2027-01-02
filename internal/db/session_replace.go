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
	if err := db.RequireWritable(); err != nil {
		return "", err
	}
	write.ReplaceMessages = true
	write.RejectMessageCountDecrease = false
	sanitized, err := SanitizeSessionBatchWriteContext(ctx, write)
	if err != nil {
		return "", err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	// Writers hold db.Mu, so the row read here matches the messages the transaction reads.
	db.Mu.Lock()
	defer db.Mu.Unlock()
	write = db.storageSessionBatchWrite(sanitized, db.ToolPayloadWriteCutoff(ctx))
	id := write.Session.ID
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
	images, err := db.ExpiredToolImageFiles(ctx, db.ToolPayloadWriteCutoff(ctx), id)
	if err != nil {
		return "", err
	}
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("beginning session replace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ctxTx := ContextTransaction{Ctx: ctx, Tx: tx}
	var pending RecallEvidenceRevocationEvents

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

	var prior sessionCopyData
	stored, err := prior.read(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if transcriptMessagesEqual(stored, write.Messages) && (!db.UsageOnlyStorage() || write.Session.MessageCount >= src.MessageCount) {
		return "", ErrReplaceUnchanged
	}

	// The batch writer replaces a session's usage events and plan usage, so keep the stored ones unless the import supplies its own.
	if len(write.UsageEvents) == 0 {
		write.UsageEvents = prior.events
	}
	if write.PlanUsage == nil {
		write.PlanUsage = prior.plan
	}
	if _, err := db.writeOneSessionBatchTx(
		ctx, tx, ctxTx, write, &pending, db.UsageOnlyStorage(), &prior,
	); err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	keepCopy := !write.KeepTrashedCopyOnlyOnPinLoss
	if !keepCopy {
		var restored int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`, id).Scan(&restored); err != nil {
			return "", fmt.Errorf("counting restored pins: %w", err)
		}
		keepCopy = restored < len(prior.pins)
	}
	copyID := ""
	if keepCopy {
		copyID, err = db.writeTrashedSessionCopyTx(ctx, tx, ctxTx, *src, prior, &pending)
		if err != nil {
			return "", err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = ?`, id); err != nil {
		return "", fmt.Errorf("clearing replaced session friction findings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET friction_count = 0, friction_hash = '', friction_rules_version = '' WHERE id = ?`, id); err != nil {
		return "", fmt.Errorf("clearing replaced session friction metadata: %w", err)
	}
	if err := reconcileReplacedFrictionForSessionsTx(ctx, tx, []string{id}); err != nil {
		return "", err
	}

	if _, err := LinkSubagentSessionsForSessionsTx(ctx, tx, []string{id, copyID}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("committing session replace: %w", err)
	}
	db.RemoveExpiredToolImagesAfterCommit(ctx, images)
	changed := []string{id}
	if copyID != "" {
		changed = append(changed, copyID)
	}
	db.NotifyUsageSessions(changed)
	pending.Flush()
	return copyID, nil
}

type sessionCopyData struct {
	loaded   bool
	messages []Message
	events   []UsageEvent
	plan     *SessionPlanUsage
	parent   SessionExternalParent
	pins     []savedPin
}

// read loads copy metadata only for replacements that may need a Trash copy.
func (prior *sessionCopyData) read(ctx context.Context, tx *sql.Tx, id string) ([]Message, error) {
	if prior == nil {
		return sessionMessagesTx(ctx, tx, id)
	}
	if prior.loaded {
		return prior.messages, nil
	}
	var err error
	if prior.messages, err = sessionMessagesTx(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.events, err = UsageEventsWithQuerier(ctx, tx, id, 0); err != nil {
		return nil, err
	}
	if prior.plan, err = SessionPlanUsageWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.parent, err = loadSessionExternalParent(ctx, tx, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	prior.loaded = true
	return prior.messages, nil
}

func (db *DB) writeTrashedSessionCopyTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, src Session, prior sessionCopyData, pending *RecallEvidenceRevocationEvents) (string, error) {
	copyID := replacedSessionCopyID(src.ID, time.Now())
	copyWrite := db.storageSessionBatchWrite(sessionCopyWrite(src, copyID, prior.messages), db.ToolPayloadWriteCutoff(ctx))
	copyWrite.UsageEvents = make([]UsageEvent, len(prior.events))
	for i, ev := range prior.events {
		ev.ID, ev.SessionID = 0, copyID
		copyWrite.UsageEvents[i] = ev
	}
	copyWrite.PlanUsage = prior.plan
	if _, err := db.writeOneSessionBatchTx(ctx, tx, queries, copyWrite, pending, db.UsageOnlyStorage(), nil); err != nil {
		return "", fmt.Errorf("writing replaced session copy: %w", err)
	}
	if externalParent := prior.parent; externalParent.SessionID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_external_parents (session_id, parent_session_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, copyID, externalParent.ParentSessionID, externalParent.CreatedAt, externalParent.UpdatedAt); err != nil {
			return "", fmt.Errorf("copying replaced session parent: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET display_name = ?, deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`, src.DisplayName, copyID); err != nil {
		return "", fmt.Errorf("trashing replaced session copy: %w", err)
	}
	if err := copySessionPinsTx(ctx, tx, prior.pins, copyID); err != nil {
		return "", err
	}
	return copyID, nil
}

// TrashLostPinsOnResyncTx keeps the original session in Trash when a rewind or parser upgrade drops a pinned message.
func (db *DB) TrashLostPinsOnResyncTx(ctx context.Context, tx *sql.Tx, sourcePath string) error {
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
	_, err := db.CopyPriorSessionTx(ctx, tx, old, id, &RecallEvidenceRevocationEvents{})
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
	sess.FrictionCount, sess.FrictionHash, sess.FrictionRulesVersion = 0, "", ""
	rows := make([]Message, len(msgs))
	for i, m := range msgs {
		m.ID, m.SessionID = 0, copyID
		m.ToolCalls = copiedToolCalls(m.ToolCalls, copyID)
		rows[i] = m
	}
	return SessionBatchWrite{
		Session:           sess,
		Messages:          rows,
		DataVersion:       src.DataVersion,
		SkipSignalUpdates: true,
		ResultsFiltered:   true,
	}
}

func copiedToolCalls(calls []ToolCall, copyID string) []ToolCall {
	copies := slices.Clone(calls)
	for i := range copies {
		call := &copies[i]
		call.SessionID, call.MessageID = copyID, 0
		// A historical call must not claim the live child on link repair.
		call.SubagentSessionID = ""
		call.ResultEvents = slices.Clone(call.ResultEvents)
		for j := range call.ResultEvents {
			call.ResultEvents[j].SubagentSessionID = ""
		}
	}
	return copies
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

func (db *DB) CopyPriorSessionTx(ctx context.Context, tx *sql.Tx, source *DB, id string, pending *RecallEvidenceRevocationEvents) (string, error) {
	src, err := source.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("missing pinned session %s", id)
	}
	old, err := source.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = old.Rollback() }()
	var prior sessionCopyData
	if _, err := prior.read(ctx, old, id); err != nil {
		return "", err
	}
	prior.pins, err = savePinsTx(old, id, nil)
	if err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	return db.writeTrashedSessionCopyTx(ctx, tx, ContextTransaction{Ctx: ctx, Tx: tx}, *src, prior, pending)
}
