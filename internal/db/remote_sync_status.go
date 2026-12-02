package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const remoteSyncOKPrefix = "remote_sync_ok:"
const remoteSyncErrorPrefix = "remote_sync_error:"

// RemoteSyncStatus records the last successful pass and the latest failure.
type RemoteSyncStatus struct {
	LastSync  string `json:"last_sync"`
	LastError string `json:"last_error"`
}

// RecordRemoteSyncOutcome retains the last success when a pass fails.
func (db *DB) RecordRemoteSyncOutcome(ctx context.Context, host string, at time.Time, summary string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("remote sync host is empty")
	}
	okKey := remoteSyncOKPrefix + host
	errorKey := remoteSyncErrorPrefix + host
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key, value := errorKey, summary
	if summary == "" {
		key, value = okKey, at.UTC().Format(time.RFC3339)
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, errorKey); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`, key, value)
	if err != nil {
		return fmt.Errorf("recording remote sync status: %w", err)
	}
	return tx.Commit()
}

// RemoteSyncStatuses returns all recorded remote host states.
func (db *DB) RemoteSyncStatuses(ctx context.Context) (map[string]RemoteSyncStatus, error) {
	statuses := make(map[string]RemoteSyncStatus)
	rows, err := db.getReader().QueryContext(ctx, `SELECT key, value FROM archive_metadata WHERE key GLOB 'remote_sync_ok:*' OR key GLOB 'remote_sync_error:*'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		prefix := remoteSyncErrorPrefix
		if strings.HasPrefix(key, remoteSyncOKPrefix) {
			prefix = remoteSyncOKPrefix
		}
		host := strings.TrimPrefix(key, prefix)
		status := statuses[host]
		if prefix == remoteSyncOKPrefix {
			status.LastSync = value
		} else {
			status.LastError = value
		}
		statuses[host] = status
	}
	return statuses, rows.Err()
}
