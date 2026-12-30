package db

import (
	"context"
	"database/sql"
)

const ConversationVisibleBackfillPendingKey = "conversation_visible_backfill_pending"

// Upgrade the derived export index from archived dialogue without reparsing
// source files or changing opaque message identities.
func ensureConversationVisibleSchema(ctx context.Context, tx *sql.Tx, digestAdded, deferBackfills, usageOnly bool) error {
	if _, err := tx.ExecContext(ctx, conversationVisibleRevisionSQL); err != nil {
		return err
	}
	if digestAdded {
		active, err := ConversationExportActiveTx(ContextTransaction{Ctx: ctx, Tx: tx})
		if err != nil {
			return err
		}
		if active {
			if deferBackfills {
				_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO archive_metadata(key, value) VALUES (?, '1')`, ConversationVisibleBackfillPendingKey)
				return err
			}
			if err := RefreshConversationMessagesFromArchiveTx(ctx, tx, ConversationArchiveFilter(usageOnly)); err != nil {
				return err
			}
			return ApplyConversationPolicyGapsTx(ctx, tx, "1=1")
		}
	}
	if !deferBackfills {
		return DrainPendingConversationVisibleBackfillTx(ctx, tx, usageOnly)
	}
	return nil
}

func ConversationVisiblePending(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, ConversationVisibleBackfillPendingKey).Scan(&pending)
	return pending, err
}

func DrainPendingConversationVisibleBackfillTx(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	pending, err := ConversationVisiblePending(ctx, tx)
	if err != nil || !pending {
		return err
	}
	if err := RefreshConversationMessagesFromArchiveTx(ctx, tx, ConversationArchiveFilter(usageOnly)); err != nil {
		return err
	}
	if err := ApplyConversationPolicyGapsTx(ctx, tx, "1=1"); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, ConversationVisibleBackfillPendingKey)
	return err
}

// Add a forward trigger for projection-only edits. The existing trigger owns
// changes to stored text, order, identity and deletion; do not publish twice
// when the same write changes both projections.
const conversationVisibleRevisionSQL = `
CREATE TRIGGER IF NOT EXISTS conversation_visible_revise
AFTER UPDATE OF visible_digest,visible_text_bytes,visible_gap ON conversation_messages
WHEN (OLD.visible_digest IS NOT NEW.visible_digest OR OLD.visible_text_bytes IS NOT NEW.visible_text_bytes OR OLD.visible_gap IS NOT NEW.visible_gap)
 AND OLD.ordinal IS NEW.ordinal AND OLD.role IS NEW.role AND OLD.timestamp IS NEW.timestamp
 AND OLD.source_id IS NEW.source_id AND OLD.digest IS NEW.digest AND OLD.text_bytes IS NEW.text_bytes
 AND OLD.gap IS NEW.gap AND OLD.deleted IS NEW.deleted AND OLD.removed IS NEW.removed
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 UPDATE conversation_messages SET revision=(SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision')
 WHERE session_id=NEW.session_id AND message_id=NEW.message_id;
END;
CREATE TRIGGER IF NOT EXISTS conversation_session_classification
AFTER UPDATE OF agent,is_automated,relationship_type ON sessions
WHEN (OLD.agent IS NOT NEW.agent OR OLD.is_automated IS NOT NEW.is_automated OR OLD.relationship_type IS NOT NEW.relationship_type)
 AND (EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.id))
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted)
 SELECT NEW.id,CAST(value AS INTEGER),(NEW.deleted_at IS NOT NULL) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;
CREATE TRIGGER IF NOT EXISTS conversation_session_details
AFTER UPDATE OF machine,display_name,session_name ON sessions
WHEN (OLD.machine IS NOT NEW.machine OR OLD.display_name IS NOT NEW.display_name OR OLD.session_name IS NOT NEW.session_name)
 AND OLD.agent IS NEW.agent AND OLD.is_automated IS NEW.is_automated AND OLD.relationship_type IS NEW.relationship_type
 AND (EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=NEW.id AND removed=0) OR EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=NEW.id))
BEGIN
 INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1;
 INSERT INTO conversation_session_changes(session_id,revision,deleted)
 SELECT NEW.id,CAST(value AS INTEGER),(NEW.deleted_at IS NOT NULL) FROM archive_metadata WHERE key='conversation_publication_revision'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,deleted=excluded.deleted;
END;`
