package db

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/parser"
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
DROP TRIGGER IF EXISTS conversation_project_update;
CREATE TRIGGER IF NOT EXISTS conversation_project_update AFTER UPDATE ON session_project_identity_snapshots
WHEN (OLD.project IS NOT NEW.project OR OLD.machine IS NOT NEW.machine OR OLD.root_path IS NOT NEW.root_path
 OR OLD.git_remote IS NOT NEW.git_remote OR OLD.git_remote_name IS NOT NEW.git_remote_name
 OR OLD.repository_path IS NOT NEW.repository_path OR OLD.worktree_name IS NOT NEW.worktree_name
 OR OLD.worktree_root_path IS NOT NEW.worktree_root_path OR OLD.worktree_relationship IS NOT NEW.worktree_relationship
 OR OLD.checkout_state IS NOT NEW.checkout_state OR OLD.git_branch IS NOT NEW.git_branch
 OR OLD.remote_resolution IS NOT NEW.remote_resolution OR OLD.path_exact IS NOT NEW.path_exact) AND (EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.session_id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.session_id))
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

func EnsureConversationSchemaLocked(ctx context.Context, w *WriteHandle) error {
	return ensureConversationSchemaOptionsLocked(ctx, w, false, false)
}

func ensureConversationSchemaOptionsLocked(ctx context.Context, w *WriteHandle, deferBackfills, usageOnly bool) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, conversationSchemaSQL); err != nil {
		return fmt.Errorf("creating conversation export state: %w", err)
	}
	columns := make(migrationColumns)
	queryRow := func(query string, args ...any) RowScanner { return tx.QueryRowContext(ctx, query, args...) }
	exec := func(query string, args ...any) (sql.Result, error) { return tx.ExecContext(ctx, query, args...) }
	added, err := columns.applyColumnMigrations([]schemaColumnMigration{
		{"conversation_messages", "visible_digest", "ALTER TABLE conversation_messages ADD COLUMN visible_digest TEXT NOT NULL DEFAULT ''"},
		{"conversation_messages", "visible_text_bytes", "ALTER TABLE conversation_messages ADD COLUMN visible_text_bytes INTEGER NOT NULL DEFAULT 0"},
		{"conversation_messages", "visible_gap", "ALTER TABLE conversation_messages ADD COLUMN visible_gap TEXT NOT NULL DEFAULT 'visible_text_unavailable'"},
	}, queryRow, exec, nil)
	if err != nil {
		return err
	}
	if err := ensureConversationVisibleSchema(ctx, tx, added["conversation_messages.visible_digest"], deferBackfills, usageOnly); err != nil {
		return err
	}
	added, err = columns.applyColumnMigrations([]schemaColumnMigration{
		{"conversation_messages", "usage_key", "ALTER TABLE conversation_messages ADD COLUMN usage_key TEXT"},
		{"conversation_messages", "usage_revision", "ALTER TABLE conversation_messages ADD COLUMN usage_revision INTEGER NOT NULL DEFAULT 0"},
	}, queryRow, exec, nil)
	if err != nil {
		return err
	}
	if err := ensureConversationUsageSchema(ctx, tx, added["conversation_messages.usage_key"], deferBackfills); err != nil {
		return err
	}
	if err := ensureConversationToolSchema(ctx, tx, deferBackfills); err != nil {
		return err
	}
	if !deferBackfills {
		if err := repairWithdrawnConversationRowsTx(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func runDeferredConversationBackfillsLocked(ctx context.Context, w *WriteHandle, usageOnly bool) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := DrainPendingConversationVisibleBackfillTx(ctx, tx, usageOnly); err != nil {
		return err
	}
	if err := drainPendingConversationUsageKeyBackfillTx(ctx, tx); err != nil {
		return err
	}
	if err := backfillUsageSessionChangesTx(ctx, tx); err != nil {
		return err
	}
	if err := repairWithdrawnConversationRowsTx(ctx, tx); err != nil {
		return err
	}
	active, err := ConversationExportActiveTx(ContextTransaction{Ctx: ctx, Tx: tx})
	if err != nil {
		return err
	}
	if active {
		if err := JournalConversationToolSessionsTx(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const ConversationExportInitializedKey = "conversation_export_initialized"

// ConversationExportActiveTx reports whether the archive maintains its message
// projection. A cold archive skips that work until its first export.
func ConversationExportActiveTx(tx transactionQueries) (bool, error) {
	var active bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, ConversationExportInitializedKey).Scan(&active)
	return active, err
}

func ConversationArchiveFilter(usageOnly bool) string {
	if usageOnly {
		return `NOT (role='user' AND content='' AND COALESCE(model,'')='' AND (source_type='usage_reply_boundary' OR (source_uuid='' AND COALESCE(timestamp,'')='')))`
	}
	return "1=1"
}

// A session written under usage policy keeps its gap until a full rewrite,
// even when the projection is rebuilt from text that is present again.
func ApplyConversationPolicyGapsTx(ctx context.Context, tx *sql.Tx, where string) error {
	_, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET body=NULL,digest='',text_bytes=0,gap='archive_content_excluded',visible_digest='',visible_text_bytes=0,visible_gap='archive_content_excluded'
	 WHERE removed=0 AND session_id IN (SELECT session_id FROM conversation_session_changes WHERE gap='archive_content_excluded') AND `+where)
	return err
}

const RefreshConversationMessagesSQL = `SELECT m.session_id,m.ordinal,m.role,m.content,` + SQLiteDialogueExprM + `,COALESCE(m.timestamp,''),m.source_uuid,
	 COALESCE(c.message_id,lower(hex(randomblob(16)))),COALESCE(c.gap,''),COUNT(*) OVER (PARTITION BY m.session_id,m.source_uuid)
	 FROM (SELECT * FROM messages WHERE role IN ('user','assistant') AND is_system=0 AND source_subtype!='tool_result' AND %s) m
	 LEFT JOIN conversation_messages c ON c.session_id=m.session_id AND c.ordinal=m.ordinal AND c.removed=0
	 ORDER BY m.session_id,m.ordinal`

// Initialize exports or refresh copied rows after archive policy has changed
// their stored content. These are the same archived messages, so keep their IDs.
func RefreshConversationMessagesFromArchiveTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(RefreshConversationMessagesSQL, where), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	queries := ContextTransaction{Ctx: ctx, Tx: tx}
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
		if msg.SessionID != session || len(pending) == ConversationRowsPerStmt {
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

// withdrawConversationRowsTx turns the live export rows of rewound messages
// into tombstones. A refresh reads only messages that are still part of the
// conversation, so it leaves these rows as they are.
func withdrawConversationRowsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET deleted=1,removed=1,body=NULL
	 WHERE removed=0 AND EXISTS(SELECT 1 FROM messages m WHERE m.session_id=conversation_messages.session_id
	 AND m.ordinal=conversation_messages.ordinal AND m.source_subtype='`+parser.SourceSubtypeWithdrawn+`') AND `+where, args...); err != nil {
		return fmt.Errorf("withdrawing rewound messages from the conversation export: %w", err)
	}
	return nil
}

const conversationWithdrawnRepairedKey = "conversation_withdrawn_repaired"

// repairWithdrawnConversationRowsTx runs once per archive that has an export
// index. Before rewinds reached the export, a rewind in these two agents left
// its messages live. An empty index stays unmarked, because a rebuild fills it
// with rows from an archive that may not be repaired yet.
func repairWithdrawnConversationRowsTx(ctx context.Context, tx *sql.Tx) error {
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO archive_metadata(key,value)
	 SELECT ?,'1' WHERE EXISTS(SELECT 1 FROM conversation_messages)`, conversationWithdrawnRepairedKey)
	if err != nil {
		return err
	}
	if added, err := result.RowsAffected(); err != nil || added == 0 {
		return err
	}
	return withdrawConversationRowsTx(ctx, tx, `session_id IN (SELECT id FROM sessions WHERE agent IN (?,?))`,
		string(parser.AgentGemini), string(parser.AgentQwen))
}
