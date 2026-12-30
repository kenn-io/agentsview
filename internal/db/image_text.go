package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"math"
	"time"

	"go.kenn.io/docbank/document/ocr"
)

// ImageTextDataVersion is the first version that maintains image text.
const ImageTextDataVersion = 173

// MirrorDataVersion marks mirror rows carrying image text for older binaries.
func MirrorDataVersion(version int, hasImageText bool) int {
	// Version 207 changes archive exports only; mirror sessions retain version 206.
	if version == 207 {
		version = 206
	}
	if hasImageText {
		return max(version, ImageTextDataVersion)
	}
	return version
}

// CurrentMirrorDataVersion is the version mirror sessions written now carry.
func CurrentMirrorDataVersion() int { return MirrorDataVersion(DataVersion, false) }

type ImageTextOccurrence struct {
	CallID, EventID int64
	Index           int
	Hash            string
}
type PendingImageText struct {
	Content   string
	MessageID int64
	Index     int
}

// ImageTextRow is one successful extraction at a portable source location.
// SourceKind is "message" for a prompt, "tool_call" for a call result, and
// "event" for a tool result event. CallIndex and EventIndex are zero for prompts.
type ImageTextRow struct {
	SessionID      string `json:"session_id"`
	SourceKind     string `json:"source_kind"`
	MessageOrdinal int    `json:"message_ordinal"`
	CallIndex      int    `json:"call_index"`
	EventIndex     int    `json:"event_index"`
	ImageIndex     int    `json:"image_index"`
	ImageHash      string `json:"image_hash"`
	Processor      string `json:"processor"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	Revision       string `json:"revision"`
	Text           string `json:"text"`
}

const pendingImageTextFilter = ` WHERE (c.image_hash IS NULL OR (c.succeeded=0 AND c.retry_at<=?))
 AND NOT (? AND EXISTS (SELECT 1 FROM image_text_cache r WHERE r.image_hash=o.image_hash AND r.succeeded=1 AND r.text<>''))
`

// CountPendingImageText includes failed reads even while their retry is delayed.
func (db *DB) CountPendingImageText(ctx context.Context, processor string, skipWithText bool) (left int, scanning bool, err error) {
	err = db.Reader().QueryRowContext(ctx, `SELECT COUNT(DISTINCT o.image_hash),
 NOT EXISTS(SELECT 1 FROM stats WHERE key=? AND value=2)
 FROM image_text_occurrences o
 LEFT JOIN image_text_cache c ON c.image_hash=o.image_hash AND c.processor=?`+pendingImageTextFilter,
		ImageTextBackfillKey, processor, "9999-12-31T23:59:59Z", skipWithText).Scan(&left, &scanning)
	return
}

// PendingImageText returns hashes and their newest occurrence times, with
// images from the last 24 hours first. Within each group, untried images
// precede due retries, oldest retry first, with the most recent session breaking ties.
func (db *DB) PendingImageText(ctx context.Context, processor string, cutoff time.Time, limit int, skipWithText bool) (hashes []string, newest []time.Time, err error) {
	// Read timestamp from idx_messages_velocity. It follows content in the
	// message row, so reading it by message ID would load every inline image.
	// Date result events by the calling message for the same reason: the
	// event timestamp follows its inline image and has no covering index.
	rows, err := db.Reader().QueryContext(ctx, `SELECT o.image_hash,
 COALESCE(MAX(unixepoch(COALESCE(NULLIF(m.timestamp,''),NULLIF(s.ended_at,''),s.started_at),'subsec')),0) AS newest
 FROM image_text_occurrences o
 LEFT JOIN image_text_cache c ON c.image_hash=o.image_hash AND c.processor=?
 JOIN sessions s ON s.id=o.session_id
 LEFT JOIN tool_result_events e ON e.id=o.event_id
 LEFT JOIN tool_calls tc ON tc.id=o.call_id
 LEFT JOIN messages src ON src.id=COALESCE(o.message_id,tc.message_id)
 LEFT JOIN messages m INDEXED BY idx_messages_velocity ON m.session_id=o.session_id AND m.ordinal=COALESCE(e.tool_call_message_ordinal,src.ordinal)
 `+pendingImageTextFilter+`
 GROUP BY o.image_hash ORDER BY (newest >= unixepoch(?,'-1 day','subsec')) DESC, MAX(c.image_hash IS NOT NULL), MAX(c.retry_at), MAX(julianday(COALESCE(NULLIF(s.ended_at,''), NULLIF(s.started_at,''), s.created_at))) DESC, MAX(o.rowid) DESC, o.image_hash LIMIT ?`, processor, cutoff.UTC().Format(time.RFC3339), skipWithText, cutoff.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		var seconds float64
		if err := rows.Scan(&hash, &seconds); err != nil {
			return nil, nil, err
		}
		hashes = append(hashes, hash)
		newest = append(newest, time.UnixMilli(int64(math.Round(seconds*1000))).UTC())
	}
	return hashes, newest, rows.Err()
}

// ImageTextSources lists the row of every retained copy of an image in the order to try them.
// It leaves out content so a widely shared image stays bounded; ImageTextSource loads one copy.
func (db *DB) ImageTextSources(ctx context.Context, hash string) ([]int64, error) {
	rows, err := db.Reader().QueryContext(ctx, `SELECT rowid FROM image_text_occurrences
 WHERE image_hash=? ORDER BY session_id,call_id,event_id,message_id,image_index`, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ImageTextSource loads one listed copy. It returns sql.ErrNoRows when a sync
// has replaced the image there, so its content never belongs to another image.
func (db *DB) ImageTextSource(ctx context.Context, hash string, id int64) (PendingImageText, error) {
	var p PendingImageText
	err := db.Reader().QueryRowContext(ctx, `SELECT COALESCE(e.content,tc.result_content,m.content,''),o.image_index,COALESCE(o.message_id,0)
 FROM image_text_occurrences o LEFT JOIN tool_calls tc ON tc.id=o.call_id LEFT JOIN tool_result_events e ON e.id=o.event_id LEFT JOIN messages m ON m.id=o.message_id
 WHERE o.rowid=? AND o.image_hash=?`, id, hash).Scan(&p.Content, &p.Index, &p.MessageID)
	return p, err
}

func (db *DB) requireImageTextStorage() error {
	if db.ArchiveContent().UsageOnly() {
		return fmt.Errorf("%w: image text requires transcript content", ErrArchiveContentExcluded)
	}
	return nil
}

// ImageTextFailure returns the last reader error for the archive, including local
// setup failures that don't count as attempts against a particular image.
func (db *DB) ImageTextFailure(ctx context.Context) (string, error) {
	return SessionExportMetadataValue(ctx, db.Reader(), "image_text_failure", nil, "image text failure")
}

func (db *DB) SaveImageTextFailure(ctx context.Context, value string) error {
	if err := db.requireImageTextStorage(); err != nil {
		return err
	}
	return db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO archive_metadata(key,value) VALUES ('image_text_failure',?)`, value)
		return err
	})
}

// An empty previous value clears unconditionally on pause. A status read
// must not clear a newer failure that arrived while it counted screenshots.
func (db *DB) ClearImageTextFailure(ctx context.Context, previous string) error {
	return db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='image_text_failure' AND (?='' OR value=?)`, previous, previous)
		return err
	})
}

// SkipImageText records a terminal input without treating it as a successful read.
func (db *DB) SkipImageText(ctx context.Context, hash string, identity ocr.Identity) error {
	return db.saveImageText(ctx, hash, identity, "", false, true)
}

func (db *DB) SaveImageText(ctx context.Context, hash string, identity ocr.Identity, text string, failure bool) error {
	return db.saveImageText(ctx, hash, identity, text, failure, false)
}

func (db *DB) saveImageText(ctx context.Context, hash string, identity ocr.Identity, text string, failure, skipped bool) error {
	if err := db.requireImageTextStorage(); err != nil {
		return err
	}
	db.Mu.Lock()
	defer db.Mu.Unlock()
	if failure {
		_, err := db.Writer().ExecContext(ctx, `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,failures,retry_at) SELECT (SELECT COALESCE(MIN(id),0)-1 FROM image_text_cache),?,?,?,?,?,1,? WHERE EXISTS (SELECT 1 FROM image_text_occurrences WHERE image_hash=?)
			ON CONFLICT(image_hash,processor) DO UPDATE SET failures=failures+1, retry_at=strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+' || min(3600, 60 * (1 << min(failures, 6))) || ' seconds')`, hash, identity.Fingerprint, identity.Provider, identity.Model, identity.Revision, time.Now().UTC().Add(time.Minute).Format(time.RFC3339), hash)
		return err
	}
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text,succeeded,updated_at) SELECT (SELECT COALESCE(MIN(id),0)-1 FROM image_text_cache),?,?,?,?,?,?,1,strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE EXISTS (SELECT 1 FROM image_text_occurrences WHERE image_hash=?)
		ON CONFLICT(image_hash,processor) DO UPDATE SET text=excluded.text,succeeded=1,failures=0,retry_at='',updated_at=excluded.updated_at`, hash, identity.Fingerprint, identity.Provider, identity.Model, identity.Revision, text, hash)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM image_text_cache WHERE image_hash=? AND processor<>? AND EXISTS (SELECT 1 FROM image_text_cache WHERE image_hash=? AND processor=? AND succeeded=1 AND text<>'')`, hash, identity.Fingerprint, hash, identity.Fingerprint); err != nil {
		return err
	}
	if !skipped {
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='image_text_failure'`); err != nil {
			return err
		}
	}
	// Advance the mirror cursor without invalidating Recall's content stamp.
	if _, err = tx.ExecContext(ctx, `UPDATE sessions
		SET sync_marker = MAX(COALESCE(sync_marker, ''), strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		WHERE id IN (SELECT session_id FROM image_text_occurrences WHERE image_hash=?)`, hash); err != nil {
		return fmt.Errorf("marking image text sessions modified: %w", err)
	}
	return tx.Commit()
}

func markImageTextSessionsModifiedTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET sync_marker=MAX(COALESCE(sync_marker,''),strftime('%Y-%m-%dT%H:%M:%fZ','now')) WHERE id IN (SELECT DISTINCT o.session_id FROM image_text_occurrences o JOIN image_text_cache c ON c.image_hash=o.image_hash WHERE c.succeeded=1 AND c.text<>'')`)
	return err
}

// HasImageTextData reports whether any image-text cache, occurrence, or
// backfill marker rows are stored. Uses a read connection so disabled-feature
// startup checks stay lock-free.
func (db *DB) HasImageTextData(ctx context.Context) (bool, error) {
	var has bool
	err := db.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_text_cache)
		OR EXISTS(SELECT 1 FROM image_text_occurrences)
		OR EXISTS(SELECT 1 FROM archive_metadata WHERE key='image_text_failure')
		OR EXISTS(SELECT 1 FROM stats WHERE key=?)`, ImageTextBackfillKey).Scan(&has)
	return has, err
}

// ClearImageText removes the active index and published matches. Cached text
// is removed when image text is disabled. Retries across a writer handoff so
// deferred post-listen cleanup runs immediately once a startup rebuild reopens
// the writer instead of waiting on task backoff.
func (db *DB) ClearImageText(ctx context.Context) error {
	has, err := db.HasImageTextData(ctx)
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	_, err = RetryAcrossHandoff(ctx, db, func() (struct{}, error) {
		return struct{}{}, db.Update(ctx, func(tx *sql.Tx) error {
			if err := markImageTextSessionsModifiedTx(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM image_text_occurrences`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key=?`, ImageTextBackfillKey); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='image_text_failure'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM image_text_cache`)
			return err
		})
	})
	return err
}

func (db *DB) CopyImageTextFrom(ctx context.Context, sourcePath string) (bool, error) {
	if err := db.requireImageTextStorage(); err != nil {
		return false, err
	}
	db.Mu.Lock()
	defer db.Mu.Unlock()
	conn, err := db.Writer().Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, `ATTACH DATABASE ? AS old_db`, sourcePath); err != nil {
		return false, err
	}
	defer func() { _, _ = ExecWithoutCancel(ctx, conn, `DETACH DATABASE old_db`) }()
	var enabled bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM old_db.stats WHERE key=? AND (value>0 OR EXISTS (SELECT 1 FROM old_db.image_text_cache)))`, ImageTextBackfillKey).Scan(&enabled); err != nil {
		return false, err
	}
	if _, err = conn.ExecContext(ctx, `INSERT OR IGNORE INTO image_text_cache(id,image_hash,processor,provider,model,revision,text,succeeded,failures,retry_at,updated_at) SELECT (SELECT COALESCE(MIN(id),0) FROM main.image_text_cache)-ROW_NUMBER() OVER (),image_hash,processor,provider,model,revision,text,succeeded,failures,retry_at,updated_at FROM old_db.image_text_cache c`); err != nil {
		return false, fmt.Errorf("copy image text: %w", err)
	}
	return enabled, nil
}

func (db *DB) SessionImageTextRows(ctx context.Context, id string) ([]ImageTextRow, error) {
	rows, err := db.SessionImageTextRowsBySession(ctx, []string{id})
	return rows[id], err
}

// SessionImageTextRowsBySession reads mirror image text in one archive snapshot.
func (db *DB) SessionImageTextRowsBySession(ctx context.Context, ids []string) (map[string][]ImageTextRow, error) {
	tx, err := db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := sessionImageTextRows(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]ImageTextRow)
	for _, row := range rows {
		out[row.SessionID] = append(out[row.SessionID], row)
	}
	return out, tx.Commit()
}

func sessionImageTextRows(ctx context.Context, q MessageRowsQuerier, ids []string) ([]ImageTextRow, error) {
	selected, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT o.session_id,
		CASE WHEN o.message_id IS NOT NULL THEN 'message' WHEN o.event_id IS NULL THEN 'tool_call' ELSE 'event' END,
		COALESCE(e.tool_call_message_ordinal,m.ordinal),COALESCE(e.call_index,tc.call_index,0),COALESCE(e.event_index,0),
		o.image_index,o.image_hash,c.processor,c.provider,c.model,c.revision,c.text
		FROM image_text_occurrences o
		JOIN image_text_cache c ON c.image_hash=o.image_hash AND c.succeeded=1 AND c.text<>''
		LEFT JOIN tool_result_events e ON e.id=o.event_id
		LEFT JOIN tool_calls tc ON tc.id=o.call_id
		LEFT JOIN messages m ON m.id=COALESCE(o.message_id,tc.message_id)
		WHERE o.session_id IN (SELECT value FROM json_each(?))
		  AND (e.id IS NOT NULL OR m.id IS NOT NULL)
		ORDER BY 1,2,3,4,5,6,8`, string(selected))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImageTextRow
	for rows.Next() {
		var r ImageTextRow
		if err := rows.Scan(&r.SessionID, &r.SourceKind, &r.MessageOrdinal, &r.CallIndex, &r.EventIndex,
			&r.ImageIndex, &r.ImageHash, &r.Processor, &r.Provider, &r.Model, &r.Revision, &r.Text); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
