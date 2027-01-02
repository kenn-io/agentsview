package sourcedb

import (
	"context"
	"fmt"
)

// LoadSkippedFiles returns all persisted skip cache entries
// as a map from file_path to file_mtime.
func (store *Source) LoadSkippedFiles(ctx context.Context) (map[string]int64, error) {
	rows, err := store.Reader().Query(ctx,
		"SELECT file_path, file_mtime FROM skipped_files",
	)
	if err != nil {
		return nil, fmt.Errorf(
			"loading skipped files: %w", err,
		)
	}
	defer rows.Close()

	result := make(map[string]int64)
	for rows.Next() {
		var path string
		var mtime int64
		if err := rows.Scan(&path, &mtime); err != nil {
			return nil, fmt.Errorf(
				"scanning skipped file: %w", err,
			)
		}
		result[path] = mtime
	}
	return result, rows.Err()
}

// ReplaceSkippedFiles replaces all skip cache entries in a
// single transaction. This is called after each sync cycle
// to persist the in-memory skip cache.
func (store *Source) ReplaceSkippedFiles(ctx context.Context,
	entries map[string]int64,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		"DELETE FROM skipped_files",
	); err != nil {
		return fmt.Errorf("clearing skipped files: %w", err)
	}

	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO skipped_files"+
			" (file_path, file_mtime) VALUES (?, ?)",
	)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	for path, mtime := range entries {
		if _, err := stmt.ExecContext(ctx, path, mtime); err != nil {
			return fmt.Errorf(
				"inserting skipped file %s: %w",
				path, err,
			)
		}
	}

	return tx.Commit()
}

// DeleteSkippedFile removes a single skip cache entry.
func (store *Source) DeleteSkippedFile(ctx context.Context, path string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	_, err := store.Writer().Exec(ctx,
		"DELETE FROM skipped_files WHERE file_path = ?",
		path,
	)
	return err
}

// DeleteSkippedFileAndPrefix removes one exact cache key and every variant
// beginning with prefix. Sync uses this for hash-qualified source keys so a
// tombstone cannot leave a durable sibling that survives process restart.
func (store *Source) DeleteSkippedFileAndPrefix(ctx context.Context, path, prefix string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	_, err := store.Writer().Exec(ctx,
		`DELETE FROM skipped_files
		 WHERE file_path = ? OR (file_path >= ? AND file_path < ?)`,
		path, prefix, prefix+"\U0010ffff",
	)
	return err
}
