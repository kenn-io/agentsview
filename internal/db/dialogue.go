package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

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
		if parseErr == nil && stored > current {
			return false, nil
		}
		if parseErr == nil && stored == current {
			// Upgrade trigger behavior without rebuilding an already-current index.
			tx, err := w.BeginTx(ctx, nil)
			if err != nil {
				return false, err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS messages_au; DROP VIEW IF EXISTS message_search_content;"+schemaFTS); err != nil {
				return false, fmt.Errorf("refreshing message update FTS trigger: %w", err)
			}
			return false, tx.Commit()
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("reading search corpus version: %w", err)
	}
	return true, nil
}

func rebuildMessageFTS(ctx context.Context, w *WriteHandle, progress OpenProgressFunc, rotateToken bool) error {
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
	if rotateToken {
		if _, err := tx.ExecContext(ctx, searchTokenSQL); err != nil {
			return err
		}
	}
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

const dropRetiredMessageFTS = "DROP TABLE IF EXISTS messages_fts_retired_data"

var messageFTSDrops = slices.Concat(messageFTSTriggerDrops, []string{"DROP TABLE IF EXISTS messages_fts", dropRetiredMessageFTS})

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
	exists, err := TxHasTable(ctx, tx, "messages_fts")
	if err != nil {
		return err
	}
	if exists {
		// Other views may reference columns that startup hasn't added yet.
		if _, err := tx.ExecContext(ctx, dropRetiredMessageFTS+"; PRAGMA legacy_alter_table=ON"); err != nil {
			return err
		}
		// Detach the large data table so quick_check never sees a partially deleted FTS index.
		_, renameErr := tx.ExecContext(ctx, "ALTER TABLE messages_fts_data RENAME TO messages_fts_retired_data; DROP TABLE messages_fts")
		_, resetErr := tx.ExecContext(context.WithoutCancel(ctx), "PRAGMA legacy_alter_table=OFF")
		if err := errors.Join(renameErr, resetErr); err != nil {
			return fmt.Errorf("retiring message FTS: %w", err)
		}
	}
	return tx.Commit()
}

func deleteRetiredMessageFTSBatch(ctx context.Context, w *WriteHandle) error {
	result, err := w.ExecContext(ctx, `DELETE FROM messages_fts_retired_data WHERE id IN (
 SELECT id FROM messages_fts_retired_data ORDER BY id LIMIT 2000)`)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 0 {
		return err
	}
	_, err = w.ExecContext(ctx, dropRetiredMessageFTS)
	return err
}

// BlockingSearchRepairPending reports whether search repair holds the writer
// for a full index rebuild.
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
			if db.WriterClosed() {
				return false, ErrWriterClosed
			}
			w := db.Writer()
			if db.MessageFTSRepairPending.Load() {
				var exists, retired bool
				if err := w.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='messages_fts'),
 EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='messages_fts_retired_data')`).Scan(&exists, &retired); err != nil {
					return false, err
				}
				if retired {
					return false, deleteRetiredMessageFTSBatch(ctx, w)
				}
				if !exists {
					if err := rebuildMessageFTS(ctx, w, nil, true); err != nil {
						return false, err
					}
				} else if _, err := w.ExecContext(ctx, searchTokenSQL); err != nil {
					return false, err
				}
				db.MessageFTSRepairPending.Store(false)
			}
			if db.SearchIndexRepairPending.Load() {
				if done, err := buildSubstringIndexBatch(ctx, w); err != nil || !done {
					return false, err
				}
				if _, err := ensureCJKFTS(ctx, w, false, false); err != nil {
					return false, err
				}
				db.SearchIndexRepairPending.Store(false)
			}
			if db.recallFTSRepairPending.Load() {
				if _, err := EnsureRecallFTSLocked(ctx, w, false); err != nil {
					return false, err
				}
				db.recallFTSRepairPending.Store(false)
			}
			if db.toolSubstringRepairPending.Load() {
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
