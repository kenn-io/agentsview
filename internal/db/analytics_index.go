package db

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
)

// ensureAnalyticsIndexLocked keeps model and tool-time lookups off message
// body pages. Call after opening the writer and after a deferred bulk build.
func ensureAnalyticsIndexLocked(ctx context.Context, w *WriteHandle) error {
	if err := buildAnalyticsIndexLocked(ctx, w); err != nil {
		return err
	}
	return optimizeStatisticsLocked(ctx, w)
}

func (db *DB) refreshStatistics(ctx context.Context) error {
	// An interrupted index build would have to start over from scratch.
	if err := db.runDeferredWriterStep(ctx, "analytics_index", func(w *WriteHandle) error {
		return buildAnalyticsIndexLocked(ctx, w)
	}); err != nil {
		return err
	}
	var tables []string
	if err := db.runDeferredWriterTurns(ctx, func(turnCtx context.Context, w *WriteHandle) (err error) {
		tables, err = staleTablesLocked(turnCtx, w)
		return err
	}); err != nil {
		return err
	}
	for _, table := range tables {
		targets, err := RetryAcrossHandoff(ctx, db, func() ([]string, error) {
			release, err := db.AcquireBulkRead(ctx)
			if err != nil {
				return nil, err
			}
			defer release()
			return statisticsTargets(ctx, db.Reader(), table)
		})
		if err != nil {
			return err
		}
		for _, name := range targets {
			if err := db.runDeferredWriterTurns(ctx, func(turnCtx context.Context, w *WriteHandle) error {
				return analyzeLocked(turnCtx, w, name)
			}); err != nil {
				return err
			}
		}
	}
	return db.runDeferredWriterTurns(ctx, finishStatisticsLocked)
}

func buildAnalyticsIndexLocked(ctx context.Context, w *WriteHandle) error {
	w.owner.Mu.setStep("check_idx_messages_analytics_metadata")
	defer w.owner.Mu.setStep("")
	var exists bool
	if err := w.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_index_info('idx_messages_analytics_metadata')
		WHERE name = 'source_subtype'
	)`).Scan(&exists); err != nil {
		return fmt.Errorf("checking analytics metadata index: %w", err)
	}
	if !exists {
		log.Print("building SQLite analytics metadata index; startup waits for the message scan to finish")
		w.owner.Mu.setStep("drop_idx_messages_analytics_metadata")
		if _, err := w.Exec(ctx, `DROP INDEX IF EXISTS idx_messages_analytics_metadata`); err != nil {
			return fmt.Errorf("dropping stale analytics metadata index: %w", err)
		}
		w.owner.Mu.setStep("idx_messages_analytics_metadata")
		if _, err := w.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_analytics_metadata
			ON messages(session_id, id, timestamp, model, ordinal, source_subtype)`); err != nil {
			return fmt.Errorf("creating analytics metadata index: %w", err)
		}
	}
	return nil
}

func optimizeStatisticsLocked(ctx context.Context, w *WriteHandle) error {
	defer w.owner.Mu.setStep("")
	tables, err := staleTablesLocked(ctx, w)
	if err != nil {
		return err
	}
	for _, table := range tables {
		w.owner.Mu.setStep("optimize")
		targets, err := statisticsTargets(ctx, w, table)
		if err != nil {
			return err
		}
		for _, name := range targets {
			if err := analyzeLocked(ctx, w, name); err != nil {
				return err
			}
		}
	}
	return finishStatisticsLocked(ctx, w)
}

func staleTablesLocked(ctx context.Context, w *WriteHandle) ([]string, error) {
	// Discard any statistics loaded before an interrupted transaction rolled back.
	if err := reloadStatisticsLocked(ctx, w); err != nil {
		return nil, err
	}
	w.owner.Mu.setStep("optimize")
	// Ask SQLite which tables it would analyze, including tables this
	// connection hasn't queried. The low bit lists statements without running them.
	rows, err := w.Query(ctx, `PRAGMA main.optimize = 0x10013`)
	if err != nil {
		return nil, err
	}
	statements, err := ScanStrings(rows)
	if err != nil {
		return nil, err
	}
	// SQLite may already use a refreshed index for the table size after
	// a restart. Find the other full indexes still waiting for a recount.
	rows, err = w.Query(ctx, `SELECT s.tbl FROM sqlite_stat1 s
		JOIN pragma_index_list(s.tbl) i ON i.name = s.idx AND NOT i.partial
		GROUP BY s.tbl HAVING max(CAST(s.stat AS INTEGER)) > 10 * min(CAST(s.stat AS INTEGER))`)
	if err != nil {
		return nil, err
	}
	tables, err := ScanStrings(rows)
	if err != nil {
		return nil, err
	}
	for _, statement := range statements {
		name := strings.TrimSuffix(strings.TrimPrefix(statement, `ANALYZE "main"."`), `"`)
		name = strings.ReplaceAll(name, `""`, `"`)
		if !strings.HasSuffix(name, "_fts_data") && !slices.Contains(tables, name) {
			tables = append(tables, name)
		}
	}
	return tables, nil
}

func statisticsName(name string) string {
	return `main."` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func statisticsTargets(ctx context.Context, q MessageRowsQuerier, table string) ([]string, error) {
	// SQLite records WITHOUT ROWID primary keys under the table name.
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema = 'main' AND name = ? AND wr`, table)
	if err != nil {
		return nil, err
	}
	whole, err := ScanStrings(rows)
	if err != nil {
		return nil, err
	}

	// Rewrites can drive rowids far above the row count. Use maintained
	// totals where available, otherwise rule out growth by the rowid span
	// before counting. Separate min and max let SQLite seek both ends.
	from := " FROM " + statisticsName(table)
	actual := "(SELECT count(*)" + from + ")"
	withoutRowID := len(whole) != 0
	switch {
	case table == "messages":
		actual = `(SELECT value FROM stats WHERE key = 'message_count')`
	case table == "sessions":
		actual = `(SELECT value FROM stats WHERE key = 'session_count')`
	case !withoutRowID:
		actual = `CASE WHEN (SELECT max(rowid)` + from + `) - (SELECT min(rowid)` + from + `) + 1 > 10 * smallest THEN ` + actual + ` ELSE 0 END`
	}

	// Refresh partial indexes first so a stale full index still signals
	// growth if we stop before finishing them.
	rows, err = q.QueryContext(ctx, `WITH indexes AS (
		SELECT i.name, i.partial, CAST(s.stat AS INTEGER) AS saved
		FROM pragma_index_list(?1) i LEFT JOIN sqlite_stat1 s
			ON s.tbl = ?1 AND s.idx = CASE WHEN ?2 AND i.origin = 'pk' THEN ?1 ELSE i.name END
	), baseline AS (
		SELECT count(*) FILTER (WHERE NOT partial AND NOT ?2) AS full_indexes,
			coalesce(min(saved) FILTER (WHERE NOT partial),
				(SELECT CAST(stat AS INTEGER) FROM sqlite_stat1 WHERE tbl = ?1 AND idx IS NULL)) AS smallest
		FROM indexes
	), growth AS MATERIALIZED (
		SELECT *, CASE WHEN smallest IS NOT NULL THEN `+actual+` ELSE 0 END AS actual FROM baseline
	)
	SELECT name FROM (
		SELECT name, partial FROM indexes, growth
		WHERE full_indexes > 0 AND (saved IS NULL OR
			(actual > 10 * smallest AND (partial OR actual > 10 * saved)))
		UNION ALL
		SELECT ?1, 0 FROM growth WHERE full_indexes = 0 AND
			(smallest IS NULL OR actual > 10 * smallest OR EXISTS (SELECT 1 FROM indexes WHERE saved IS NULL))
	) ORDER BY partial DESC`, table, withoutRowID)
	if err != nil {
		return nil, fmt.Errorf("selecting statistics for %s: %w", table, err)
	}
	return ScanStrings(rows)
}

func analyzeLocked(ctx context.Context, w *WriteHandle, name string) error {
	w.owner.Mu.setStep("analyze")
	if _, err := w.Exec(ctx, `PRAGMA analysis_limit = 500; ANALYZE `+statisticsName(name)); err != nil {
		return fmt.Errorf("analyzing %s: %w", name, err)
	}
	return nil
}

func finishStatisticsLocked(ctx context.Context, w *WriteHandle) error {
	// FTS5 deletes merged segments by rowid range; small estimates turn that
	// into a full-table scan. Use about SQLite's unanalyzed row estimate so
	// segment deletes stay indexed while an archive grows from empty.
	w.owner.Mu.setStep("update_search_statistics")
	if _, err := w.Exec(ctx, `UPDATE sqlite_stat1 SET stat = '1000000'
		WHERE tbl GLOB '*_fts_data' AND CAST(stat AS INTEGER) < 1000000`); err != nil {
		return fmt.Errorf("updating search statistics: %w", err)
	}
	return reloadStatisticsLocked(ctx, w)
}

func reloadStatisticsLocked(ctx context.Context, w *WriteHandle) error {
	w.owner.Mu.setStep("analyze_sqlite_schema")
	if _, err := w.Exec(ctx, `ANALYZE sqlite_schema`); err != nil {
		return fmt.Errorf("reloading archive query statistics: %w", err)
	}
	return nil
}
