package db

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// searchIndexTriggers names the FTS5 indexes that AgentsView rebuilds from the
// rows they index, with the triggers that fill them. Another index in the
// archive, such as one that a user added, is data that AgentsView cannot restore.
var searchIndexTriggers = func() map[string][]string {
	triggers := func(prefixes ...string) (names []string) {
		for _, prefix := range prefixes {
			names = append(names, prefix+"_ai", prefix+"_ad", prefix+"_au")
		}
		return names
	}
	indexes := map[string][]string{
		"messages_fts":             triggers("messages", "image_text"),
		"messages_cjk_fts":         triggers("messages_cjk", "image_text_cjk", "sessions_cjk_pending"),
		"message_trigram_fts":      triggers("messages_trigram"),
		"thinking_trigram_fts":     triggers("messages_trigram"),
		"message_trigram_build":    triggers("messages_trigram_build"),
		"thinking_trigram_build":   triggers("messages_trigram_build"),
		"session_name_trigram_fts": triggers("session_name_trigram_fts"),
		"recall_entries_fts":       triggers("recall_entries"),
		"recall_evidence_fts":      triggers("recall_evidence"),
	}
	for _, field := range ToolSubstringFields {
		indexes[field.Index] = triggers(field.Index)
	}
	return indexes
}()

// SearchIndexTables returns the tables in which SQLite stores the search indexes
// that AgentsView can rebuild.
func SearchIndexTables(ctx context.Context, tx *sql.Tx) ([]string, error) {
	var tables []string
	for _, index := range slices.Sorted(maps.Keys(searchIndexTriggers)) {
		// SQLite keeps no sizes for columnsize=0, so a _docsize table beside such
		// an index is not part of it. An index with a _content table has the only
		// copy of its text.
		stored, err := queryStrings(ctx, tx, `SELECT name FROM sqlite_master AS stored WHERE type = 'table'
			AND name IN (?1 || '_data', ?1 || '_idx', ?1 || '_docsize', ?1 || '_config')
			AND EXISTS (SELECT 1 FROM sqlite_master WHERE name = ?1 AND type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE%USING fts5(%'
				AND (stored.name <> ?1 || '_docsize' OR sql NOT LIKE '%columnsize=0%'))
			AND NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?1 || '_content')
			ORDER BY name`, index)
		if err != nil {
			return nil, err
		}
		tables = append(tables, stored...)
	}
	return tables, nil
}

// CopyWithoutSearchIndexes writes the archive behind conn to a new file without
// the search indexes that the omitted tables store, which are unreadable.
// AgentsView builds them again when it opens the copy. It changes the schema of
// the source, so the source must be disposable. conn must use one connection.
func CopyWithoutSearchIndexes(ctx context.Context, conn *sql.DB, omitted []string, target string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := forgetSearchIndexesTx(ctx, tx, omitted); err != nil {
		return fmt.Errorf("removing search indexes: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("removing search indexes: %w", err)
	}
	// RESET makes SQLite read the changed schema.
	if _, err := conn.ExecContext(ctx, "PRAGMA writable_schema = RESET"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", target); err != nil {
		return fmt.Errorf("copying the archive without search indexes: %w", err)
	}
	return nil
}

// forgetSearchIndexesTx edits the schema directly. DROP TABLE would read the
// indexes, and it needs the tokenizer of the CJK index, which can be missing.
func forgetSearchIndexesTx(ctx context.Context, tx *sql.Tx, omitted []string) error {
	if len(omitted) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA writable_schema = ON"); err != nil {
		return err
	}
	tables, triggers := slices.Clone(omitted), []string(nil)
	for _, table := range omitted {
		if index, ok := strings.CutSuffix(table, "_data"); ok {
			tables = append(tables, index)
			triggers = append(triggers, searchIndexTriggers[index]...)
		}
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_master WHERE tbl_name = ?", table); err != nil {
			return err
		}
	}
	for _, name := range triggers {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_master WHERE type = 'trigger' AND name = ?", name); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key IN (?, ?, ?, ?, ?)", CjkFTSFingerprintStatsKey,
		SearchCorpusVersionStatsKey, ToolSubstringStateKey, SessionNameIndexStateKey, substringBuildCursorKey)
	return err
}

// CheckRowCounts compares each table with its indexes. Rows that damage hid from
// a table are still in the indexes.
func CheckRowCounts(ctx context.Context, conn *sql.DB) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT t.name, min(i.name) FROM pragma_table_list AS t, pragma_index_list(t.name) AS i
		WHERE t.schema = 'main' AND t.type = 'table' AND NOT t.wr AND NOT i.partial GROUP BY t.name ORDER BY t.name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var checks [][2]string
	for rows.Next() {
		var table, index string
		if err := rows.Scan(&table, &index); err != nil {
			return err
		}
		checks = append(checks, [2]string{table, index})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	for _, check := range checks {
		table, index := quote(check[0]), quote(check[1])
		var inTable, inIndex int64
		// For count(*), SQLite ignores INDEXED BY and may read the table itself.
		err := tx.QueryRowContext(ctx, "SELECT (SELECT count(1) FROM "+table+" NOT INDEXED), (SELECT count(1) FROM "+table+" INDEXED BY "+index+")").Scan(&inTable, &inIndex)
		if err != nil {
			return fmt.Errorf("counting the rows of %s: %w", check[0], err)
		}
		if inTable != inIndex {
			return fmt.Errorf("table %s holds %d rows, but its index %s lists %d", check[0], inTable, check[1], inIndex)
		}
	}
	return nil
}

func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}
