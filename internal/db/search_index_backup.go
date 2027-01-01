package db

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// searchIndexes returns the FTS5 indexes that AgentsView rebuilds from the rows
// they index. An index with its own copy of the text, in a _content table, is
// not one of them.
func searchIndexes(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return queryStrings(ctx, tx, `SELECT name FROM sqlite_master AS fts
		WHERE type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE%USING fts5(%'
		AND NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = fts.name || '_content')
		ORDER BY name`)
}

// SearchIndexTables returns the tables in which SQLite stores the search indexes.
func SearchIndexTables(ctx context.Context, tx *sql.Tx) ([]string, error) {
	indexes, err := searchIndexes(ctx, tx)
	if err != nil {
		return nil, err
	}
	var tables []string
	for _, index := range indexes {
		stored, err := queryStrings(ctx, tx, `SELECT name FROM sqlite_master WHERE type = 'table'
			AND name IN (?1 || '_data', ?1 || '_idx', ?1 || '_docsize', ?1 || '_config')`, index)
		if err != nil {
			return nil, err
		}
		tables = append(tables, stored...)
	}
	return tables, nil
}

// CopyWithoutSearchIndexes writes the archive behind conn to a new file without
// its search indexes, which may be unreadable. AgentsView builds them again when
// it opens the copy. It changes the schema of the source, so the source must be
// disposable. conn must use one connection.
func CopyWithoutSearchIndexes(ctx context.Context, conn *sql.DB, target string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := forgetSearchIndexesTx(ctx, tx); err != nil {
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
func forgetSearchIndexesTx(ctx context.Context, tx *sql.Tx) error {
	indexes, err := searchIndexes(ctx, tx)
	if err != nil || len(indexes) == 0 {
		return err
	}
	stored, err := SearchIndexTables(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA writable_schema = ON"); err != nil {
		return err
	}
	for _, table := range slices.Concat(indexes, stored) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_master WHERE tbl_name = ?", table); err != nil {
			return err
		}
	}
	// The triggers that fill an index sit on the table that it indexes.
	usesIndex := regexp.MustCompile(`\b(` + strings.Join(indexes, "|") + `)\b`)
	rows, err := tx.QueryContext(ctx, "SELECT name, sql FROM sqlite_master WHERE type = 'trigger'")
	if err != nil {
		return err
	}
	defer rows.Close()
	var triggers []string
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return err
		}
		if usesIndex.MatchString(definition) {
			triggers = append(triggers, name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range triggers {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_master WHERE type = 'trigger' AND name = ?", name); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM stats WHERE key IN (?, ?, ?, ?, ?)", CjkFTSFingerprintStatsKey,
		SearchCorpusVersionStatsKey, ToolSubstringStateKey, SessionNameIndexStateKey, substringBuildCursorKey)
	return err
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
