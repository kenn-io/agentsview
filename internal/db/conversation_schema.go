package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// This additive migration owns only local conversation export state. Historical
// rows become explicit prose gaps only when writable reparsing cannot supply
// evidence. A pending rebuild must not publish temporary message identities.
const conversationSchemaSQL = `
DROP TRIGGER IF EXISTS conversation_messages_insert;
CREATE TRIGGER IF NOT EXISTS conversation_messages_revision AFTER INSERT ON conversation_messages
WHEN NEW.revision = 0
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 UPDATE conversation_messages SET revision=(SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision')
 WHERE session_id=NEW.session_id AND message_id=NEW.message_id;
END;
DROP TRIGGER IF EXISTS conversation_messages_update;
CREATE TRIGGER IF NOT EXISTS conversation_messages_revise
AFTER UPDATE OF ordinal,role,timestamp,source_id,digest,text_bytes,gap,deleted,removed ON conversation_messages
WHEN OLD.ordinal IS NOT NEW.ordinal OR OLD.role IS NOT NEW.role OR OLD.timestamp IS NOT NEW.timestamp
 OR OLD.source_id IS NOT NEW.source_id OR OLD.digest IS NOT NEW.digest
 OR OLD.text_bytes IS NOT NEW.text_bytes OR OLD.gap IS NOT NEW.gap OR OLD.deleted IS NOT NEW.deleted
 OR OLD.removed IS NOT NEW.removed
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 UPDATE conversation_messages SET revision=(SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision')
 WHERE session_id=NEW.session_id AND message_id=NEW.message_id;
END;
CREATE TRIGGER IF NOT EXISTS conversation_session_delete AFTER DELETE ON sessions
BEGIN
 UPDATE conversation_messages SET deleted=1,removed=1,body=NULL WHERE session_id=OLD.id AND removed=0;
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT OLD.id,CAST(value AS INTEGER),1 FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=1;
END;
CREATE TRIGGER IF NOT EXISTS conversation_session_trash AFTER UPDATE OF deleted_at ON sessions
WHEN OLD.deleted_at IS NOT NEW.deleted_at
BEGIN
 UPDATE conversation_messages SET deleted=(NEW.deleted_at IS NOT NULL) WHERE session_id=NEW.id AND removed=0;
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT NEW.id,CAST(value AS INTEGER),(NEW.deleted_at IS NOT NULL) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;
CREATE TRIGGER IF NOT EXISTS conversation_session_project AFTER UPDATE OF project,machine ON sessions
WHEN (OLD.project IS NOT NEW.project OR OLD.machine IS NOT NEW.machine) AND (EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.id))
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT NEW.id,CAST(value AS INTEGER),(NEW.deleted_at IS NOT NULL) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;
CREATE TRIGGER IF NOT EXISTS conversation_project_insert AFTER INSERT ON session_project_identity_snapshots
WHEN EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.session_id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.session_id)
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT NEW.session_id,CAST(value AS INTEGER),COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id=NEW.session_id),1) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;
CREATE TRIGGER IF NOT EXISTS conversation_project_update AFTER UPDATE ON session_project_identity_snapshots
WHEN (OLD.project IS NOT NEW.project OR OLD.machine IS NOT NEW.machine OR OLD.root_path IS NOT NEW.root_path
 OR OLD.git_remote IS NOT NEW.git_remote OR OLD.git_remote_name IS NOT NEW.git_remote_name
 OR OLD.repository_path IS NOT NEW.repository_path OR OLD.worktree_name IS NOT NEW.worktree_name
 OR OLD.worktree_root_path IS NOT NEW.worktree_root_path OR OLD.worktree_relationship IS NOT NEW.worktree_relationship
 OR OLD.checkout_state IS NOT NEW.checkout_state OR OLD.git_branch IS NOT NEW.git_branch
 OR OLD.remote_resolution IS NOT NEW.remote_resolution) AND (EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.session_id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.session_id))
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT NEW.session_id,CAST(value AS INTEGER),COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id=NEW.session_id),1) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;
CREATE TRIGGER IF NOT EXISTS conversation_project_delete AFTER DELETE ON session_project_identity_snapshots
WHEN EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=OLD.session_id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=OLD.session_id)
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted) SELECT OLD.session_id,CAST(value AS INTEGER),COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id=OLD.session_id),1) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;`

func ensureConversationSchemaLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, conversationSchemaSQL); err != nil {
		return fmt.Errorf("creating conversation export state: %w", err)
	}
	if err := ensureConversationVisibleSchema(ctx, tx); err != nil {
		return err
	}
	if err := ensureConversationUsageSchema(ctx, tx); err != nil {
		return err
	}
	if err := ensureConversationToolSchema(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

const (
	conversationExportInitializedKey = "conversation_export_initialized"
	conversationExportCursorKey      = "conversation_export_cursor"
	conversationExportBatchSize      = 256
)

type conversationExportCursor struct {
	ID   string   `json:"id"`
	Seed []string `json:"seed"`
}

// conversationExportActiveTx reports whether the archive maintains its message
// projection. A cold archive skips that work until its first export.
func conversationExportActiveTx(tx transactionQueries) (bool, error) {
	var active bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, conversationExportInitializedKey).Scan(&active)
	return active, err
}

// ConversationExportActive reports whether the archive maintains its
// conversation index, without taking the writer.
func (db *DB) ConversationExportActive(ctx context.Context) (bool, error) {
	var active bool
	err := db.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, conversationExportInitializedKey).Scan(&active)
	return active, err
}

// ConversationExportPending reports an interrupted initial projection.
func (db *DB) ConversationExportPending(ctx context.Context) (bool, error) {
	var pending bool
	err := db.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, conversationExportCursorKey).Scan(&pending)
	return pending, err
}

// EnsureConversationExportInitialized builds the message projection from the
// stored archive the first time an export needs it, and reports whether this
// call did so. Later writes maintain the projection in their own transactions.
func (db *DB) EnsureConversationExportInitialized(ctx context.Context) (bool, error) {
	db.conversationInitMu.Lock()
	defer db.conversationInitMu.Unlock()
	initialized := false
	for {
		done, changed, err := db.initializeConversationExportBatch(ctx)
		if err != nil {
			return initialized, err
		}
		initialized = initialized || changed
		if done {
			return initialized, nil
		}
	}
}

// ContinueConversationExportInitialization advances one batch when the writer
// is idle. A running initializer already makes progress without this request.
func (db *DB) ContinueConversationExportInitialization(ctx context.Context) (bool, error) {
	if !db.conversationInitMu.TryLock() {
		return false, nil
	}
	defer db.conversationInitMu.Unlock()
	_, changed, err := db.initializeConversationExportBatch(ctx)
	if errors.Is(err, ErrWriterClosed) {
		return false, nil
	}
	return changed, err
}

func (db *DB) initializeConversationExportBatch(ctx context.Context) (bool, bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.writerClosed.Load() {
		return false, false, ErrWriterClosed
	}
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()
	done, changed, err := initializeConversationExportBatchTx(ctx, tx, db.usageOnlyStorage())
	if err != nil {
		return false, false, err
	}
	return done, changed, tx.Commit()
}

// Each committed batch is visible to readers and leaves a cursor for retry.
func initializeConversationExportBatchTx(ctx context.Context, tx *sql.Tx, usageOnly bool) (bool, bool, error) {
	var active bool
	var cursorText sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?), (SELECT value FROM archive_metadata WHERE key=?)`, conversationExportInitializedKey, conversationExportCursorKey).Scan(&active, &cursorText); err != nil {
		return false, false, err
	}
	if active && !cursorText.Valid {
		return true, false, nil
	}
	var cursor conversationExportCursor
	if cursorText.Valid {
		if err := json.Unmarshal([]byte(cursorText.String), &cursor); err != nil {
			return false, false, err
		}
	}
	var rows *sql.Rows
	var err error
	if !cursorText.Valid {
		rows, err = tx.QueryContext(ctx, `SELECT id FROM sessions s ORDER BY `+sidebarActivityExprSQLiteS+` DESC,id DESC LIMIT ?`, conversationExportBatchSize)
	} else {
		seed, marshalErr := json.Marshal(cursor.Seed)
		if marshalErr != nil {
			return false, false, marshalErr
		}
		rows, err = tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id>? AND id NOT IN (SELECT value FROM json_each(?)) ORDER BY id LIMIT ?`, cursor.ID, string(seed), conversationExportBatchSize)
	}
	if err != nil {
		return false, false, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return false, false, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, false, err
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return false, false, err
	}
	filter := `session_id IN (SELECT value FROM json_each(?))`
	if err := refreshConversationMessagesFromArchiveTx(ctx, tx, conversationArchiveFilter(usageOnly)+` AND `+filter, string(encoded)); err != nil {
		return false, false, err
	}
	if err := applyConversationPolicyGapsTx(ctx, tx, filter, string(encoded)); err != nil {
		return false, false, err
	}
	if usageOnly {
		for _, id := range ids {
			if err := clearUsageOnlyConversationTx(contextTransaction{ctx: ctx, tx: tx}, id); err != nil {
				return false, false, err
			}
		}
	}
	if !active {
		if err := journalConversationToolSessionsTx(ctx, tx); err != nil {
			return false, false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,'1')`, conversationExportInitializedKey); err != nil {
			return false, false, err
		}
	}
	if len(ids) < conversationExportBatchSize {
		_, err = tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, conversationExportCursorKey)
		return true, true, err
	}
	if !cursorText.Valid {
		cursor.Seed = ids
	} else {
		cursor.ID = ids[len(ids)-1]
	}
	encoded, err = json.Marshal(cursor)
	if err != nil {
		return false, false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationExportCursorKey, string(encoded))
	return false, true, err
}

func conversationArchiveFilter(usageOnly bool) string {
	if usageOnly {
		return `NOT (role='user' AND content='' AND source_uuid='' AND COALESCE(model,'')='' AND (source_type='usage_reply_boundary' OR COALESCE(timestamp,'')=''))`
	}
	return "1=1"
}

// A session written under usage policy keeps its gap until a full rewrite,
// even when the projection is rebuilt from text that is present again.
func applyConversationPolicyGapsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET body=NULL,digest='',text_bytes=0,gap='archive_content_excluded',visible_digest='',visible_text_bytes=0,visible_gap='archive_content_excluded'
	 WHERE removed=0 AND session_id IN (SELECT session_id FROM conversation_session_changes WHERE gap='archive_content_excluded') AND `+where, args...)
	return err
}

const conversationCopyColumns = `session_id,message_id,ordinal,role,timestamp,source_id,digest,text_bytes,gap,deleted,removed`

const refreshConversationMessagesSQL = `SELECT m.session_id,m.ordinal,m.role,m.content,` + sqliteDialogueExprM + `,COALESCE(m.timestamp,''),m.source_uuid,
	 COALESCE(c.message_id,lower(hex(randomblob(16)))),COALESCE(c.gap,''),COUNT(*) OVER (PARTITION BY m.session_id,m.source_uuid)
	 FROM (SELECT * FROM messages WHERE role IN ('user','assistant') AND is_system=0 AND source_subtype!='tool_result' AND %s) m
	 LEFT JOIN conversation_messages c ON c.session_id=m.session_id AND c.ordinal=m.ordinal AND c.removed=0
	 ORDER BY m.session_id,m.ordinal`

// Initialize exports or refresh copied rows after archive policy has changed
// their stored content. These are the same archived messages, so keep their IDs.
func refreshConversationMessagesFromArchiveTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(refreshConversationMessagesSQL, where), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	queries := contextTransaction{ctx: ctx, tx: tx}
	var pending []conversationRow
	var session string
	var fresh bool
	flush := func() error {
		err := putConversationRowsTx(queries, pending, fresh)
		pending = pending[:0]
		return err
	}
	for rows.Next() {
		var msg Message
		var id, gap string
		var sourceCount int
		if err := rows.Scan(&msg.SessionID, &msg.Ordinal, &msg.Role, &msg.Content, &msg.DialogueText, &msg.Timestamp, &msg.SourceUUID, &id, &gap, &sourceCount); err != nil {
			return err
		}
		if msg.SessionID != session || len(pending) == conversationRowsPerStmt {
			if err := flush(); err != nil {
				return err
			}
		}
		if msg.SessionID != session {
			session = msg.SessionID
			if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=?)`, session).Scan(&fresh); err != nil {
				return err
			}
		}
		row, _ := conversationRowFromMessage(msg)
		row.MessageID = id
		if gap == "identity_ambiguous" || msg.SourceUUID != "" && sourceCount > 1 {
			row.Gap = "identity_ambiguous"
		}
		if gap == "archive_content_excluded" && row.body == nil {
			row.Gap = gap
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

// copyConversationRowsTx copies conversation state between archives in the
// same cold or active state. A rebuild takes its source's state from
// CopyArchiveIdentityFrom before any copy, so a mismatch is a caller bug.
func copyConversationRowsTx(ctx context.Context, tx *sql.Tx, where, sessionID string) error {
	var initialized bool
	if oldDBHasTable(ctx, tx, "conversation_messages") {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM old_db.archive_metadata WHERE key=?)`, conversationExportInitializedKey).Scan(&initialized); err != nil {
			return err
		}
	}
	active, err := conversationExportActiveTx(contextTransaction{ctx: ctx, tx: tx})
	if err != nil {
		return err
	}
	if active != initialized {
		return fmt.Errorf("conversation export state differs (source active=%t, destination active=%t); copy the archive identity first", initialized, active)
	}
	if !active {
		// Session evidence outlives the messages a later scan rebuilds from.
		if oldDBHasTable(ctx, tx, "conversation_session_changes") {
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

func retainConversationTombstonesTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasTable(ctx, tx, "conversation_messages") {
		return nil
	}
	if err := copyConversationRowsTx(ctx, tx, "session_id NOT IN (SELECT id FROM main.sessions) AND session_id NOT IN (SELECT source_id FROM _codex_page_metadata)", "session_id"); err != nil {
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
		if err := putConversationSessionChangeTx(contextTransaction{ctx: ctx, tx: tx}, s.id, s.gap, s.deleted); err != nil {
			return err
		}
	}
	return nil
}

// conversationMessagesTx rebuilds the parsed messages behind a session's live
// projection rows, reading text from the archived message at the same ordinal.
func conversationMessagesTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]Message, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.ordinal,c.role,c.timestamp,c.source_id,
	 CASE WHEN c.digest='' THEN '' ELSE COALESCE(m.content,'') END,`+sqliteDialogueExprM+`
	 FROM main.conversation_messages c LEFT JOIN main.messages m ON m.session_id=c.session_id AND m.ordinal=c.ordinal
	 WHERE c.session_id=? AND c.removed=0 ORDER BY c.ordinal`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []Message
	for rows.Next() {
		msg := Message{SessionID: sessionID}
		if err := rows.Scan(&msg.Ordinal, &msg.Role, &msg.Timestamp, &msg.SourceUUID, &msg.Content, &msg.DialogueText); err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
	}
	return msgs, rows.Err()
}

// Rebuilt archives preserve opaque IDs from the old projection before matching
// freshly parsed messages. The new database keeps its own publication counter.
func reconcileConversationResyncTx(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	if oldDBHasTable(ctx, tx, "conversation_session_changes") {
		if err := copyConversationSessionStatesTx(ctx, tx,
			"session_id IN (SELECT source_id FROM _codex_page_metadata)",
			"(SELECT target_id FROM _codex_page_metadata WHERE source_id=s.session_id)"); err != nil {
			return err
		}
	}

	if active, err := conversationExportActiveTx(contextTransaction{ctx: ctx, tx: tx}); err != nil || !active {
		return err
	}
	if !oldDBHasTable(ctx, tx, "conversation_messages") {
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
		if err := reconcileConversationMessagesTx(tx, id, msgs, true, usageOnly); err != nil {
			return err
		}
	}
	return nil
}
