package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/searchtext"
)

// The same corpus version invalidates ordinary FTS and the CJK fingerprint.
const (
	// Version 3 introduced folded text. Version 4 omits inline images from
	// the dialogue column while keeping rendered transcript search intact.
	SearchCorpusVersion         = "4"
	SearchCorpusVersionStatsKey = "message_search_corpus_version"
)

// refreshDialogueFTS upgrades the derived index once, preserving every message.
func refreshDialogueFTS(ctx context.Context, w *WriteHandle) (bool, error) {
	var version string
	err := w.QueryRowContext(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key = ?", SearchCorpusVersionStatsKey).Scan(&version)
	if err == nil {
		stored, parseErr := strconv.Atoi(version)
		current, _ := strconv.Atoi(SearchCorpusVersion)
		if parseErr == nil && stored >= current {
			query := discardMessageBuild
			if stored == current {
				query += "DROP TRIGGER IF EXISTS messages_au; DROP VIEW IF EXISTS message_search_content;" + schemaFTS
			}
			tx, err := w.BeginTx(ctx, nil)
			if err != nil {
				return false, err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return false, fmt.Errorf("refreshing message FTS: %w", err)
			}
			return false, tx.Commit()
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("reading search corpus version: %w", err)
	}
	return true, nil
}

func rebuildMessageFTS(ctx context.Context, w *WriteHandle, progress OpenProgressFunc) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	progress.report("Updating full-text search")
	for _, query := range slices.Concat(messageFTSDrops, []string{"DROP VIEW IF EXISTS message_search_content", schemaFTS, searchtext.RebuildMessageFTSSQL("messages_fts")}) {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("refreshing dialogue FTS: %w", err)
		}
	}
	return commitMessageFTS(ctx, tx)
}

func commitMessageFTS(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats(key, value) VALUES(?, ?)
  ON CONFLICT(key) DO UPDATE SET value = excluded.value`, SearchCorpusVersionStatsKey, SearchCorpusVersion); err != nil {
		return fmt.Errorf("storing search corpus version: %w", err)
	}
	return tx.Commit()
}

var messageFTSTriggerDrops = []string{
	"DROP TRIGGER IF EXISTS messages_ai", "DROP TRIGGER IF EXISTS messages_ad", "DROP TRIGGER IF EXISTS messages_au",
	"DROP TRIGGER IF EXISTS image_text_ai", "DROP TRIGGER IF EXISTS image_text_ad", "DROP TRIGGER IF EXISTS image_text_au",
}

const messageFTSBuildKey = "message_fts_build_" + SearchCorpusVersion

var messageBuildNames = strings.NewReplacer("messages_fts", "messages_fts_build", "messages_a", "messages_build_a", "image_text_a", "image_text_build_a")

// Only mirror writes behind the cursor. FTS5 cannot delete an unindexed row.
var messageFTSBuildSchema = func() string {
	const cursor = "(SELECT value FROM stats WHERE key='" + messageFTSBuildKey + "')"
	return strings.NewReplacer(
		"AFTER DELETE ON messages BEGIN", "AFTER DELETE ON messages WHEN old.id <= "+cursor+" BEGIN",
		"AFTER DELETE ON image_text_cache BEGIN", "AFTER DELETE ON image_text_cache WHEN old.id <= "+cursor+" BEGIN",
		"ON messages BEGIN", "ON messages WHEN new.id <= "+cursor+" BEGIN",
		"ON image_text_cache BEGIN", "ON image_text_cache WHEN new.id <= "+cursor+" BEGIN",
		"WHEN (old.role", "WHEN new.id <= "+cursor+" AND (old.role",
	).Replace(messageBuildNames.Replace(schemaFTS))
}()

var dropMessageBuild = messageBuildNames.Replace(strings.Join(messageFTSTriggerDrops, ";")) + "; DELETE FROM stats WHERE key GLOB 'message_fts_build_*';"

// Another release may have finished the index beside an interrupted build.
var discardMessageBuild = dropMessageBuild + "DROP TABLE IF EXISTS messages_fts_build; DROP TABLE IF EXISTS messages_fts_retired_data;"

var messageFTSDrops = slices.Concat(messageFTSTriggerDrops, []string{"DROP TABLE IF EXISTS messages_fts", discardMessageBuild})

func PrepareMessageFTSRepair(ctx context.Context, w *WriteHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, query := range slices.Concat(messageFTSTriggerDrops, []string{"DROP VIEW IF EXISTS message_search_content", schemaMessageSearchView}) {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("preparing message FTS repair: %w", err)
		}
	}
	return retireMessageFTS(ctx, tx, "messages_fts")
}

// Other views may reference columns that startup hasn't added yet.
func alterMessageFTS(ctx context.Context, tx *sql.Tx, query string) error {
	if _, err := tx.ExecContext(ctx, "PRAGMA legacy_alter_table=ON"); err != nil {
		return err
	}
	_, renameErr := tx.ExecContext(ctx, query)
	_, resetErr := tx.ExecContext(context.WithoutCancel(ctx), "PRAGMA legacy_alter_table=OFF")
	return errors.Join(renameErr, resetErr)
}

// Detach the large data table before dropping the index so quick_check
// never sees a partially deleted FTS index. Names come from the schema.
func detachFTSData(ctx context.Context, tx *sql.Tx, table, retired string) error {
	if exists, err := TxHasTable(ctx, tx, table); err != nil || !exists {
		return err
	}
	data := retired + "_retired_data"
	return alterMessageFTS(ctx, tx, "DROP TABLE IF EXISTS "+data+"; ALTER TABLE "+table+"_data RENAME TO "+data)
}

func retireMessageFTS(ctx context.Context, tx *sql.Tx, table string) error {
	if err := detachFTSData(ctx, tx, table, "messages_fts"); err != nil {
		return fmt.Errorf("retiring message FTS: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
		return err
	}
	return tx.Commit()
}

// Merge two rowid scans. Ordering the view instead sorts all remaining rows per batch.
const messageFTSBatchSQL = `SELECT id, COALESCE(octet_length(dialogue_text), octet_length(content)) +
 CASE WHEN role = 'user' THEN COALESCE(octet_length(dialogue_text), octet_length(content)) ELSE octet_length(content) END
 FROM messages WHERE id > ?1
 UNION ALL SELECT id, octet_length(text) FROM image_text_cache WHERE id > ?1
 ORDER BY id LIMIT ?2`

func buildMessageFTSBatch(ctx context.Context, w *WriteHandle) (bool, error) {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if cleaned, err := deleteRetiredFTSBatchTx(ctx, tx, "messages_fts"); err != nil {
		return false, err
	} else if cleaned {
		return false, tx.Commit()
	}
	var after int64
	err = tx.QueryRowContext(ctx, "SELECT value FROM stats WHERE key=?", messageFTSBuildKey).Scan(&after)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, dropMessageBuild); err != nil {
			return false, err
		}
		if stale, err := TxHasTable(ctx, tx, "messages_fts_build"); err != nil {
			return false, err
		} else if stale {
			return false, retireMessageFTS(ctx, tx, "messages_fts_build")
		}
		if _, err := tx.ExecContext(ctx, messageFTSBuildSchema); err != nil {
			return false, err
		}
		after = math.MinInt64 // Screenshot text has negative IDs.
	} else if err != nil {
		return false, err
	}
	last, err := substringBatchEndTx(ctx, tx, after, messageFTSBatchSQL)
	if err != nil {
		return false, err
	}
	if last == after {
		if err := alterMessageFTS(ctx, tx, dropMessageBuild+"ALTER TABLE messages_fts_build RENAME TO messages_fts"); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, schemaFTS+searchTokenSQL); err != nil {
			return false, err
		}
		return true, commitMessageFTS(ctx, tx)
	}
	if _, err := tx.ExecContext(ctx, searchtext.RebuildMessageFTSSQL("messages_fts_build")+" WHERE id > ? AND id <= ?", after, last); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO stats(key,value) VALUES(?,?)", messageFTSBuildKey, last); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

var retiredFTSBatchRows = 2000

// SetRetiredFTSBatchRowsForTest shrinks cleanup batches for serial tests.
func SetRetiredFTSBatchRowsForTest(rows int) func() {
	previous := retiredFTSBatchRows
	retiredFTSBatchRows = rows
	return func() { retiredFTSBatchRows = previous }
}

// Delete one batch from the first retired index left, yielding the writer
// before the next batch or the final drop.
func deleteRetiredFTSBatchTx(ctx context.Context, tx *sql.Tx, indexes ...string) (bool, error) {
	for _, index := range indexes {
		data := index + "_retired_data"
		if exists, err := TxHasTable(ctx, tx, data); err != nil {
			return false, err
		} else if !exists {
			continue
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM "+data+" WHERE id IN (SELECT id FROM "+data+" ORDER BY id LIMIT ?)", retiredFTSBatchRows)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 0 {
			return true, err
		}
		_, err = tx.ExecContext(ctx, "DROP TABLE "+data)
		return true, err
	}
	return false, nil
}

// BlockingSearchRepairPending reports whether message search indexes still need repair.
func (db *DB) BlockingSearchRepairPending() bool {
	return db.MessageFTSRepairPending.Load() || db.SearchIndexRepairPending.Load()
}

// SearchRepairPending reports whether deferred search index repair is owed.
func (db *DB) SearchRepairPending() bool {
	return db.BlockingSearchRepairPending() || db.toolSubstringRepairPending.Load() || db.recallFTSRepairPending.Load()
}

// SetRepairBatchHookForTest observes RepairMessageFTS after each committed
// batch, outside the writer lock. Call before starting RepairMessageFTS.
func (db *DB) SetRepairBatchHookForTest(afterBatch func()) {
	db.repairBatchHook = afterBatch
}

// RepairMessageFTS rebuilds deferred search indexes. Writers wait while it holds db.Mu.
func (db *DB) RepairMessageFTS(ctx context.Context) error {
	pending, err := usageCounterFillPending(db.Reader().QueryRowContext(ctx, usageCounterFillPendingSQL))
	if err != nil {
		return err
	}
	if !db.SearchRepairPending() && !pending {
		return nil
	}
	var toolBuilder *toolSubstringBuilder
	for {
		// Wait only once so a stream of saves still lets one batch through.
		if idle := db.searchRepair.idle(); idle != nil {
			select {
			case <-idle:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		searchPending := db.SearchRepairPending()
		if !searchPending {
			if err := db.waitForUsageRollups(ctx); err != nil {
				return err
			}
		}
		done, err := RetryAcrossHandoff(ctx, db, func() (bool, error) {
			if err := db.LockWriterCtx(ctx); err != nil {
				return false, err
			}
			defer db.Mu.Unlock()
			if db.SearchRepairPending() {
				db.searchRepairWriting.Store(true)
				defer db.searchRepairWriting.Store(false)
			}
			if db.WriterClosed() {
				return false, ErrWriterClosed
			}
			w := db.Writer()
			if db.MessageFTSRepairPending.Load() {
				db.Mu.nameHold("message_fts")
				var exists bool
				if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='messages_fts')`).Scan(&exists); err != nil {
					return false, err
				}
				if !exists {
					if done, err := buildMessageFTSBatch(ctx, w); err != nil || !done {
						return false, err
					}
				} else if _, err := w.ExecContext(ctx, searchTokenSQL); err != nil {
					return false, err
				}
				db.MessageFTSRepairPending.Store(false)
			}
			if db.SearchIndexRepairPending.Load() {
				db.Mu.setStep("buildSubstringIndexBatch")
				if done, err := buildSubstringIndexBatch(ctx, w); err != nil || !done {
					return false, err
				}
				db.Mu.setStep("ensureCJKFTS")
				if _, err := ensureCJKFTS(ctx, w, false, false); err != nil {
					return false, err
				}
				db.SearchIndexRepairPending.Store(false)
			}
			if db.recallFTSRepairPending.Load() {
				db.Mu.setStep("EnsureRecallFTSLocked")
				if _, err := EnsureRecallFTSLocked(ctx, w, false); err != nil {
					return false, err
				}
				db.recallFTSRepairPending.Store(false)
			}
			if db.toolSubstringRepairPending.Load() {
				db.Mu.setStep("repairToolSubstringBatch")
				done, err := repairToolSubstringBatch(ctx, w, &toolBuilder)
				if err != nil {
					return false, err
				}
				if !done {
					return false, nil
				}
				toolBuilder = nil
				db.toolSubstringRepairPending.Store(false)
			}
			if searchPending {
				return false, nil
			}
			db.Mu.setStep("fillMessageUsageCounterBatch")
			done, err := fillMessageUsageCounterBatch(ctx, w)
			if err != nil {
				return false, fmt.Errorf("filling message usage counters: %w", err)
			}
			return done, nil
		})
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if db.repairBatchHook != nil {
			db.repairBatchHook()
		}
	}
}
