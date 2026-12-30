package conversationdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ConversationExportActive reports whether the archive maintains its
// conversation index, without taking the writer.
func (store *Conversation) ConversationExportActive(ctx context.Context) (bool, error) {
	var active bool
	err := store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, db.ConversationExportInitializedKey).Scan(&active)
	return active, err
}

// SetConversationBuildStartedForTest observes a cold build inside its transaction.
// Call before starting builds.
func (store *Conversation) SetConversationBuildStartedForTest(started func()) {
	store.ConversationTestHook = started
}

// EnsureConversationExportInitialized builds the message projection from the
// stored archive the first time an export needs it, and reports whether this
// call did so. Later writes maintain the projection in their own transactions.
func (store *Conversation) EnsureConversationExportInitialized(ctx context.Context) (bool, error) {
	// ready reports a built index with no visible backfill pending.
	ready := func() (bool, error) {
		active, err := store.ConversationExportActive(ctx)
		if err != nil || !active {
			return false, err
		}
		pending, err := db.ConversationVisiblePending(ctx, store.Reader())
		return !pending, err
	}
	if ok, err := ready(); err != nil || ok {
		return false, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	if store.WriterClosed() {
		if ok, err := ready(); err != nil || ok {
			return false, err
		}
		return false, db.ErrWriterClosed
	}
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if active, err := db.ConversationExportActiveTx(db.ContextTransaction{Ctx: ctx, Tx: tx}); err != nil {
		return false, err
	} else if active {
		if err := db.DrainPendingConversationVisibleBackfillTx(ctx, tx, store.UsageOnlyStorage()); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if store.ConversationTestHook != nil {
		store.ConversationTestHook()
	}
	if err := initializeConversationExportTx(ctx, tx, store.UsageOnlyStorage()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// initializeConversationExportTx projects every stored message once and marks
// the archive active, so later writes maintain the projection themselves.
func initializeConversationExportTx(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	if err := db.RefreshConversationMessagesFromArchiveTx(ctx, tx, db.ConversationArchiveFilter(usageOnly)); err != nil {
		return err
	}
	if err := db.ApplyConversationPolicyGapsTx(ctx, tx, "1=1"); err != nil {
		return err
	}
	if usageOnly {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if err := db.ClearUsageOnlyConversationTx(db.ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	if err := db.JournalConversationToolSessionsTx(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,'1')`, db.ConversationExportInitializedKey)
	return err
}

const conversationCopyColumns = `session_id,message_id,ordinal,role,timestamp,source_id,digest,text_bytes,gap,deleted,removed`

// CopyConversationRowsTx copies conversation state between archives in the
// same cold or active state. A rebuild takes its source's state from
// CopyArchiveIdentityFrom before any copy, so a mismatch is a caller bug.
func CopyConversationRowsTx(ctx context.Context, tx *sql.Tx, where, sessionID string) error {
	var initialized bool
	if db.OldDBHasTable(ctx, tx, "conversation_messages") {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM old_db.archive_metadata WHERE key=?)`, db.ConversationExportInitializedKey).Scan(&initialized); err != nil {
			return err
		}
	}
	active, err := db.ConversationExportActiveTx(db.ContextTransaction{Ctx: ctx, Tx: tx})
	if err != nil {
		return err
	}
	if active != initialized {
		return fmt.Errorf("conversation export state differs (source active=%t, destination active=%t); copy the archive identity first", initialized, active)
	}
	if !active {
		// Session evidence outlives the messages a later scan rebuilds from.
		if db.OldDBHasTable(ctx, tx, "conversation_session_changes") {
			return copyConversationSessionStatesTx(ctx, tx, where, sessionID)
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.conversation_messages (`+conversationCopyColumns+conversationVisibleCopyColumns+`) SELECT `+sessionID+strings.TrimPrefix(conversationCopySelect(ctx, tx), "session_id")+` FROM old_db.conversation_messages WHERE `+where)
	if err != nil {
		return err
	}
	return copyConversationSessionStatesTx(ctx, tx, where, sessionID)
}

func RetainConversationTombstonesTx(ctx context.Context, tx *sql.Tx) error {
	if !db.OldDBHasTable(ctx, tx, "conversation_messages") {
		return nil
	}
	if err := CopyConversationRowsTx(ctx, tx, "session_id NOT IN (SELECT id FROM main.sessions) AND session_id NOT IN (SELECT source_id FROM _codex_page_metadata)", "session_id"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE main.conversation_messages SET deleted=1,removed=1,body=NULL
	 WHERE session_id NOT IN (SELECT id FROM main.sessions) AND removed=0`)
	return err
}

func copyConversationSessionStatesTx(ctx context.Context, tx *sql.Tx, where, sessionID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT `+sessionID+`,gap,
	 COALESCE((SELECT deleted_at IS NOT NULL FROM main.sessions WHERE id=`+sessionID+`),1)
	 FROM old_db.conversation_session_changes s WHERE `+where)
	if err != nil {
		return err
	}
	defer rows.Close()
	type state struct {
		id, gap string
		deleted bool
	}
	var states []state
	for rows.Next() {
		var s state
		if err := rows.Scan(&s.id, &s.gap, &s.deleted); err != nil {
			return err
		}
		states = append(states, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, s := range states {
		if err := db.PutConversationSessionChangeTx(db.ContextTransaction{Ctx: ctx, Tx: tx}, s.id, s.gap, s.deleted); err != nil {
			return err
		}
	}
	return nil
}

// conversationMessagesTx rebuilds the parsed messages behind a session's live
// projection rows, reading text from the archived message at the same ordinal.
func conversationMessagesTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]db.Message, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.ordinal,c.role,c.timestamp,c.source_id,
	 CASE WHEN c.digest='' THEN '' ELSE COALESCE(m.content,'') END,`+db.SQLiteDialogueExprM+`
	 FROM main.conversation_messages c LEFT JOIN main.messages m ON m.session_id=c.session_id AND m.ordinal=c.ordinal
	 WHERE c.session_id=? AND c.removed=0 ORDER BY c.ordinal`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []db.Message
	for rows.Next() {
		msg := db.Message{SessionID: sessionID}
		if err := rows.Scan(&msg.Ordinal, &msg.Role, &msg.Timestamp, &msg.SourceUUID, &msg.Content, &msg.DialogueText); err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
	}
	return msgs, rows.Err()
}

// Rebuilt archives preserve opaque IDs from the old projection before matching
// freshly parsed messages. The new database keeps its own publication counter.
func ReconcileConversationResyncTx(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	if db.OldDBHasTable(ctx, tx, "conversation_session_changes") {
		if err := copyConversationSessionStatesTx(ctx, tx,
			"session_id IN (SELECT source_id FROM _codex_page_metadata)",
			"(SELECT target_id FROM _codex_page_metadata WHERE source_id=s.session_id)"); err != nil {
			return err
		}
	}

	if active, err := db.ConversationExportActiveTx(db.ContextTransaction{Ctx: ctx, Tx: tx}); err != nil || !active {
		return err
	}
	if !db.OldDBHasTable(ctx, tx, "conversation_messages") {
		return nil
	}
	// Trash was copied without reparsing, so keep its original projection and gaps.
	rows, err := tx.QueryContext(ctx, `SELECT s.id, COALESCE(mapped.source_id, s.id) FROM main.sessions s
	 LEFT JOIN _codex_page_metadata mapped ON mapped.target_id = s.id
	 WHERE deleted_at IS NULL
	 AND EXISTS (SELECT 1 FROM old_db.conversation_messages c WHERE c.session_id=COALESCE(mapped.source_id, s.id))
	 AND NOT EXISTS (SELECT 1 FROM _codex_session_ids old WHERE old.source_id=s.id AND old.is_page=1)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type mappedSession struct{ id, sourceID string }
	var ids []mappedSession
	for rows.Next() {
		var id mappedSession
		if err := rows.Scan(&id.id, &id.sourceID); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, mapped := range ids {
		id := mapped.id
		if err := ctx.Err(); err != nil {
			return err
		}
		msgs, err := conversationMessagesTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM main.conversation_messages WHERE session_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO main.conversation_messages (`+conversationCopyColumns+conversationVisibleCopyColumns+`) SELECT ?`+strings.TrimPrefix(conversationCopySelect(ctx, tx), "session_id")+` FROM old_db.conversation_messages WHERE session_id=?`, id, mapped.sourceID); err != nil {
			return err
		}
		if err := db.ReconcileConversationMessagesTx(tx, id, msgs, true, usageOnly); err != nil {
			return err
		}
	}
	return nil
}
