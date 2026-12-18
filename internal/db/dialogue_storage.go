package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
)

// StoredDialogue returns the dialogue_text value every backend writes for a
// message. A dialogue projection that repeats content on a message without
// thinking text is stored as NULL, and isContent reports that case. Search
// reads COALESCE(dialogue_text, content), so the NULL finds the same text
// without a second copy. A message with thinking text keeps its copy: search
// treats a NULL dialogue beside thinking text as a legacy row whose content
// still contains the thinking.
//
// SQLite and PostgreSQL record isContent in messages.dialogue_is_content,
// and the hosted raw archive also records it in raw_message_dialogue.is_content.
// Their readers use the marker to distinguish known copies from unclassified rows.
func StoredDialogue(content, thinking string, dialogue *string) (stored *string, isContent bool) {
	if dialogue != nil && thinking == "" && *dialogue == content {
		return nil, true
	}
	return dialogue, false
}

// restoreDialogue rebuilds a projection that SQLite stored as NULL because it
// repeated Content.
func restoreDialogue(m *Message, isContent bool) {
	if isContent {
		m.DialogueText = new(m.Content)
	}
}

// SQL that reads the full dialogue projection of a SQLite messages row, for
// readers that build messages or digests in SQL. Search reads
// COALESCE(dialogue_text, content), which needs no flag.
const (
	sqliteDialogueExprM    = `CASE WHEN m.dialogue_is_content THEN m.content ELSE m.dialogue_text END`
	sqliteDialogueExprBare = `CASE WHEN dialogue_is_content THEN content ELSE dialogue_text END`
)

const (
	dialogueDedupeCursorKey = "dialogue_dedupe_cursor"
	dialogueDedupeBatchSize = 5000
)

// addDialogueIsContent adds messages.dialogue_is_content and either moves
// existing duplicate dialogue synchronously or queues batched background
// deduplication when deferRewrite is true on a populated archive.
//
// The rewrite leaves COALESCE(dialogue_text, content) unchanged on every row,
// so the full-text indexes need no work. messages_au and the writer's CJK temp
// trigger compare dialogue_text itself and would delete and reinsert each
// row's identical index entry, so they are dropped for the UPDATE and
// restored.
func addDialogueIsContent(ctx context.Context, w *writerHandle, progress OpenProgressFunc, deferRewrite bool) error {
	var present bool
	if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages')
		WHERE name = 'dialogue_is_content')`).Scan(&present); err != nil {
		return fmt.Errorf("probing messages.dialogue_is_content: %w", err)
	}
	if present {
		if !deferRewrite {
			for {
				done, err := dedupeDialogueBatchLocked(ctx, w)
				if err != nil {
					return err
				}
				if done {
					return nil
				}
			}
		}
		return nil
	}
	populated, err := tableHasRowsLocked(ctx, w, "messages")
	if err != nil {
		return fmt.Errorf("checking messages for dialogue storage migration: %w", err)
	}
	if deferRewrite && populated {
		tx, err := w.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("starting deferred dialogue storage migration: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "ALTER TABLE messages ADD COLUMN dialogue_is_content INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("adding messages.dialogue_is_content: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stats(key, value) VALUES (?, 0)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, dialogueDedupeCursorKey); err != nil {
			return fmt.Errorf("queueing dialogue deduplication: %w", err)
		}
		return tx.Commit()
	}
	progress.report("Removing duplicate dialogue text")
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting dialogue storage migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var updateTrigger string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT sql FROM sqlite_master
		WHERE type = 'trigger' AND name = 'messages_au'), '')`).Scan(&updateTrigger); err != nil {
		return fmt.Errorf("probing message update FTS trigger: %w", err)
	}
	var cjkUpdateTrigger string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT sql FROM sqlite_temp_master
		WHERE type = 'trigger' AND name = 'messages_cjk_au'), '')`).Scan(&cjkUpdateTrigger); err != nil {
		return fmt.Errorf("probing CJK update FTS trigger: %w", err)
	}
	for _, statement := range []string{
		"ALTER TABLE messages ADD COLUMN dialogue_is_content INTEGER NOT NULL DEFAULT 0",
		"DROP TRIGGER IF EXISTS messages_au",
		"DROP TRIGGER IF EXISTS temp.messages_cjk_au",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrating dialogue storage: %w", err)
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE messages SET dialogue_text = NULL, dialogue_is_content = 1
		WHERE dialogue_text = content AND thinking_text = ''`)
	if err != nil {
		return fmt.Errorf("deduplicating dialogue text: %w", err)
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("counting deduplicated dialogue: %w", err)
	}
	if updateTrigger != "" {
		if _, err := tx.ExecContext(ctx, updateTrigger); err != nil {
			return fmt.Errorf("restoring message update FTS trigger: %w", err)
		}
	}
	if cjkUpdateTrigger != "" {
		if _, err := tx.ExecContext(ctx, strings.Replace(cjkUpdateTrigger, "CREATE TRIGGER", "CREATE TEMP TRIGGER", 1)); err != nil {
			return fmt.Errorf("restoring CJK update FTS trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing dialogue storage migration: %w", err)
	}
	log.Printf("migration: added column messages.dialogue_is_content; dropped %d duplicate dialogue copies", moved)
	return nil
}

// dedupeDialogueBatchLocked deduplicates one bounded rowid batch of duplicate
// dialogue copies when dialogue_dedupe_cursor is pending in stats.
func dedupeDialogueBatchLocked(ctx context.Context, w *writerHandle) (bool, error) {
	var cursor int64
	err := w.QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, dialogueDedupeCursorKey).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading dialogue deduplication cursor: %w", err)
	}
	var maxID int64
	var count int
	if err := w.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0), COUNT(*) FROM (
		SELECT id FROM messages WHERE id > ? ORDER BY id LIMIT ?
	)`, cursor, dialogueDedupeBatchSize).Scan(&maxID, &count); err != nil {
		return false, fmt.Errorf("scanning dialogue deduplication batch: %w", err)
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("starting dialogue deduplication batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if count == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, dialogueDedupeCursorKey); err != nil {
			return false, fmt.Errorf("clearing dialogue deduplication cursor: %w", err)
		}
		return true, tx.Commit()
	}
	var updateTrigger string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT sql FROM sqlite_master
		WHERE type = 'trigger' AND name = 'messages_au'), '')`).Scan(&updateTrigger); err != nil {
		return false, fmt.Errorf("probing message update FTS trigger: %w", err)
	}
	var cjkUpdateTrigger string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT sql FROM sqlite_temp_master
		WHERE type = 'trigger' AND name = 'messages_cjk_au'), '')`).Scan(&cjkUpdateTrigger); err != nil {
		return false, fmt.Errorf("probing CJK update FTS trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS messages_au"); err != nil {
		return false, fmt.Errorf("dropping message update FTS trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS temp.messages_cjk_au"); err != nil {
		return false, fmt.Errorf("dropping CJK update FTS trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET dialogue_text = NULL, dialogue_is_content = 1
		WHERE id > ? AND id <= ? AND dialogue_text = content AND thinking_text = ''`, cursor, maxID); err != nil {
		return false, fmt.Errorf("deduplicating dialogue text batch: %w", err)
	}
	if updateTrigger != "" {
		if _, err := tx.ExecContext(ctx, updateTrigger); err != nil {
			return false, fmt.Errorf("restoring message update FTS trigger: %w", err)
		}
	}
	if cjkUpdateTrigger != "" {
		if _, err := tx.ExecContext(ctx, strings.Replace(cjkUpdateTrigger, "CREATE TRIGGER", "CREATE TEMP TRIGGER", 1)); err != nil {
			return false, fmt.Errorf("restoring CJK update FTS trigger: %w", err)
		}
	}
	done := count < dialogueDedupeBatchSize
	if done {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, dialogueDedupeCursorKey); err != nil {
			return false, fmt.Errorf("clearing dialogue deduplication cursor: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE stats SET value = ? WHERE key = ?`, maxID, dialogueDedupeCursorKey); err != nil {
			return false, fmt.Errorf("advancing dialogue deduplication cursor: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing dialogue deduplication batch: %w", err)
	}
	return done, nil
}
