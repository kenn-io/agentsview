package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RemoteSyncStatus records the last successful pass and the latest failure.
type RemoteSyncStatus struct {
	LastSync  string `json:"last_sync"`
	LastError string `json:"last_error"`
}

func remoteSyncStatusKey(host string) (string, error) {
	return remoteHostMetadataKey("remote_sync_status:", host, "remote sync host is empty")
}

// RecordRemoteSyncOutcome retains the last success when a pass fails.
func (db *DB) RecordRemoteSyncOutcome(ctx context.Context, host string, at time.Time, summary string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	key, err := remoteSyncStatusKey(host)
	if err != nil {
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, key).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var status RemoteSyncStatus
	if err == nil {
		if err := json.Unmarshal([]byte(raw), &status); err != nil {
			return err
		}
	}
	status.LastError = summary
	if summary == "" {
		status.LastSync = at.UTC().Format(time.RFC3339)
	}
	value, err := json.Marshal(status)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`, key, string(value))
	if err != nil {
		return fmt.Errorf("recording remote sync status: %w", err)
	}
	return tx.Commit()
}

// RemoteSyncStatuses returns the recorded state for the requested hosts.
func (db *DB) RemoteSyncStatuses(ctx context.Context, hosts []string) (map[string]RemoteSyncStatus, error) {
	statuses := make(map[string]RemoteSyncStatus, len(hosts))
	keys := make([]string, 0, len(hosts))
	keyHosts := make(map[string][]string, len(hosts))
	for _, host := range hosts {
		key, err := remoteSyncStatusKey(host)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
		keyHosts[key] = append(keyHosts[key], host)
	}
	if len(keys) == 0 {
		return statuses, nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT key, value FROM archive_metadata WHERE key IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		var status RemoteSyncStatus
		if err := json.Unmarshal([]byte(raw), &status); err != nil {
			return nil, err
		}
		for _, host := range keyHosts[key] {
			statuses[host] = status
		}
	}
	return statuses, rows.Err()
}
