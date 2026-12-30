package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
)

const ImageTextBackfillKey = "image_text_occurrences_backfill_v2"

// BackfillImageTextOccurrences releases the writer between sessions so sync
// can record new images while the scan runs.
func (db *DB) BackfillImageTextOccurrences(ctx context.Context) error {
	for {
		done, err := RetryAcrossHandoff(ctx, db, func() (bool, error) {
			var finished bool
			err := db.Update(ctx, func(tx *sql.Tx) error {
				var err error
				finished, err = backfillImageTextSession(ctx, tx)
				return err
			})
			return finished, err
		})
		if err != nil || done {
			return err
		}
	}
}

func backfillImageTextSession(ctx context.Context, tx *sql.Tx) (bool, error) {
	q := ContextTransaction{Ctx: ctx, Tx: tx}
	// Lock before reading progress, including when the first scan starts.
	if _, err := q.Exec(`UPDATE stats SET value=value WHERE key=?`, ImageTextBackfillKey); err != nil {
		return false, err
	}
	var state int64
	if err := q.QueryRow(`SELECT COALESCE((SELECT value FROM stats WHERE key=?),0)`, ImageTextBackfillKey).Scan(&state); err != nil {
		return false, err
	}
	if state < 2 {
		// Older releases wrote 1 after indexing tool results but not prompts.
		// Negative values record the last session and enable indexing during sync.
		// PendingImageText uses insertion order to break ties in session time.
		after := max(-state, 0)
		var rowID int64
		var id string
		err := q.QueryRow(`SELECT rowid,id FROM sessions WHERE rowid > ? ORDER BY rowid LIMIT 1`, after).Scan(&rowID, &id)
		if err == nil {
			if _, err := q.Exec(`INSERT OR REPLACE INTO stats(key,value) VALUES (?,?)`, ImageTextBackfillKey, -rowID); err != nil {
				return false, err
			}
			if err := RefreshImageTextOccurrencesTx(q, id); err != nil {
				return false, fmt.Errorf("backfilling image text occurrences: %w", err)
			}
			return false, nil
		}
		if err != sql.ErrNoRows {
			return false, err
		}
		if err := markImageTextSessionsModifiedTx(ctx, tx); err != nil {
			return false, err
		}
	}
	// Copied text can look unused until its session has been scanned.
	if _, err := q.Exec(`DELETE FROM image_text_cache WHERE NOT EXISTS (SELECT 1 FROM image_text_occurrences o WHERE o.image_hash=image_text_cache.image_hash)`); err != nil {
		return false, err
	}
	if state < 2 {
		_, err := q.Exec(`INSERT OR REPLACE INTO stats(key,value) VALUES (?,2)`, ImageTextBackfillKey)
		return true, err
	}
	return true, nil
}

// RefreshImageTextOccurrencesTx records image locations after the final tool-result projection.
func RefreshImageTextOccurrencesTx(tx transactionQueries, sessionID string) error {
	if err := refreshImageTextOccurrencesWhereTx(tx, sessionID, "", ""); err != nil {
		return err
	}
	return refreshPromptImageOccurrencesTx(tx, sessionID, nil, true)
}

func refreshMessageDiffImageTextTx(tx transactionQueries, sessionID string, plan messageDiffPlan, useDiff bool) error {
	if !useDiff {
		return RefreshImageTextOccurrencesTx(tx, sessionID)
	}
	msgs := append([]Message(nil), plan.inserts...)
	for _, update := range plan.Updates {
		msgs = append(msgs, update.msg)
	}
	return refreshIncrementalImageTextOccurrencesTx(tx, sessionID, msgs, nil)
}

// refreshIncrementalImageTextOccurrencesTx refreshes only changed tool results.
func refreshIncrementalImageTextOccurrencesTx(tx transactionQueries, sessionID string, msgs []Message, updated []string) error {
	if err := refreshPromptImageOccurrencesTx(tx, sessionID, msgs, false); err != nil {
		return err
	}
	// No matching rows: remove occurrences whose source row disappeared.
	if err := refreshImageTextOccurrencesWhereTx(tx, sessionID, " AND 0", " AND 0"); err != nil {
		return err
	}
	ids := make(map[string]bool)
	ordinals := make(map[int]bool)
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			if call.ToolUseID != "" {
				ids[call.ToolUseID] = true
			} else {
				ordinals[msg.Ordinal] = true
			}
			for _, event := range call.ResultEvents {
				ids[event.ToolUseID] = true
			}
		}
	}
	for _, id := range updated {
		ids[id] = true
	}
	delete(ids, "")
	for id := range ids {
		if err := refreshImageTextOccurrencesWhereTx(tx, sessionID, ` AND tc.tool_use_id=?`, ` AND e.tool_use_id=?`, id); err != nil {
			return err
		}
	}
	for ordinal := range ordinals {
		if err := refreshImageTextOccurrencesWhereTx(tx, sessionID, ` AND tc.message_id IN (SELECT id FROM messages WHERE session_id=tc.session_id AND ordinal=?)`, ` AND e.tool_call_message_ordinal=?`, ordinal); err != nil {
			return err
		}
	}
	return nil
}

// refreshImageTextOccurrencesWhereTx replaces the matching tool results' occurrences and drops those of removed results.
func refreshImageTextOccurrencesWhereTx(tx transactionQueries, sessionID, callFilter, eventFilter string, args ...any) error {
	var enabled int
	if err := tx.QueryRow(`SELECT count(*) FROM stats WHERE key=? AND value!=0`, ImageTextBackfillKey).Scan(&enabled); err != nil {
		return err
	}
	if enabled == 0 {
		return nil
	}
	occurrences, err := imageTextOccurrencesQuery(tx, sessionID, callFilter, eventFilter, args)
	if err != nil {
		return err
	}
	deleteArgs := append(append([]any{sessionID, sessionID}, args...), sessionID)
	if _, err := tx.Exec(`DELETE FROM image_text_occurrences WHERE session_id=? AND ((call_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM tool_calls WHERE id=call_id)) OR (event_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM tool_result_events WHERE id=event_id))
		OR call_id IN (SELECT tc.id FROM tool_calls tc WHERE tc.session_id=? `+callFilter+`) OR event_id IN (SELECT e.id FROM tool_result_events e WHERE e.session_id=? `+eventFilter+`))`, append(deleteArgs, args...)...); err != nil {
		return err
	}
	for _, o := range occurrences {
		var call, event any
		if o.CallID != 0 {
			call = o.CallID
		}
		if o.EventID != 0 {
			event = o.EventID
		}
		if _, err := tx.Exec(`INSERT INTO image_text_occurrences(session_id,call_id,event_id,image_index,image_hash) VALUES(?,?,?,?,?)`, sessionID, call, event, o.Index, o.Hash); err != nil {
			return err
		}
	}
	return nil
}

func imageTextOccurrencesQuery(tx transactionQueries, sessionID, callFilter, eventFilter string, args []any) ([]ImageTextOccurrence, error) {
	queryArgs := append([]any{sessionID}, args...)
	queryArgs = append(queryArgs, sessionID)
	queryArgs = append(queryArgs, args...)
	rows, err := tx.Query(`SELECT tc.id, 0, COALESCE(tc.result_content, '') FROM tool_calls tc
		JOIN messages mm ON mm.id=tc.message_id
		WHERE tc.session_id=? AND (tc.result_content LIKE '%image%' OR tc.result_content LIKE '%data:%') AND `+NoToolResultEventsSQL+` `+callFilter+`
		UNION ALL SELECT 0, e.id, e.content FROM tool_result_events e WHERE e.session_id=? AND (e.content LIKE '%image%' OR e.content LIKE '%data:%') `+eventFilter, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var occurrences []ImageTextOccurrence
	for rows.Next() {
		var callID, eventID int64
		var content string
		if err := rows.Scan(&callID, &eventID, &content); err != nil {
			return nil, err
		}
		for _, image := range RetainedToolResultImages(content) {
			if image.SHA256 != "" {
				occurrences = append(occurrences, ImageTextOccurrence{CallID: callID, EventID: eventID, Index: image.Index, Hash: image.SHA256})
			}
		}
	}
	return occurrences, rows.Err()
}

// CopyImageTextWithOccurrencesFrom carries the old image cache across a resync and rebuilds occurrences for completed scans or cached text.
func (db *DB) CopyImageTextWithOccurrencesFrom(ctx context.Context, sourcePath string) error {
	enabled, err := db.CopyImageTextFrom(ctx, sourcePath)
	if err != nil || !enabled {
		return err
	}
	// Sync never writes to the replacement archive, and a failed rebuild
	// discards it, so the scan needs only one commit.
	return db.Update(ctx, func(tx *sql.Tx) error {
		for {
			done, err := backfillImageTextSession(ctx, tx)
			if err != nil || done {
				return err
			}
		}
	})
}

// refreshPromptImageOccurrencesTx replaces prompt image locations after message writes.
func refreshPromptImageOccurrencesTx(tx transactionQueries, sessionID string, msgs []Message, full bool) error {
	var enabled int
	if err := tx.QueryRow(`SELECT count(*) FROM stats WHERE key=? AND value!=0`, ImageTextBackfillKey).Scan(&enabled); err != nil || enabled == 0 {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM image_text_occurrences WHERE session_id=? AND message_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM messages WHERE id=message_id)`, sessionID); err != nil {
		return err
	}
	filter := ""
	args := []any{sessionID}
	if !full {
		if len(msgs) == 0 {
			return nil
		}
		ordinals := make([]int, 0, len(msgs))
		for _, m := range msgs {
			ordinals = append(ordinals, m.Ordinal)
		}
		encoded, err := json.Marshal(ordinals)
		if err != nil {
			return err
		}
		filter = " AND ordinal IN (SELECT value FROM json_each(?))"
		args = append(args, string(encoded))
	}
	if _, err := tx.Exec(`DELETE FROM image_text_occurrences WHERE session_id=? AND message_id IN (SELECT id FROM messages WHERE session_id=?`+filter+`)`, append([]any{sessionID}, args...)...); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, content FROM messages WHERE session_id=? AND role='user' AND content LIKE '%![image](%'`+filter, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type occurrence struct {
		id    int64
		image RetainedImage
	}
	var found []occurrence
	for rows.Next() {
		var id int64
		var content string
		if err = rows.Scan(&id, &content); err != nil {
			break
		}
		for _, image := range MarkdownAssetImages(content) {
			found = append(found, occurrence{id, image})
		}
	}
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		return err
	}
	for _, o := range found {
		if _, err = tx.Exec(`INSERT INTO image_text_occurrences(session_id,message_id,image_index,image_hash) VALUES(?,?,?,?)`, sessionID, o.id, o.image.Index, o.image.SHA256); err != nil {
			return err
		}
	}
	return nil
}
