package db

import (
	"context"
	"encoding/json"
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
	okKey, err := remoteHostMetadataKey(remoteSyncOKPrefix, host, "remote sync host is empty")
	if err != nil {
		return err
	}
	errorKey, err := remoteHostMetadataKey(remoteSyncErrorPrefix, host, "remote sync host is empty")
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

// RemoteSyncStatuses returns the recorded state for the requested hosts.
func (db *DB) RemoteSyncStatuses(ctx context.Context, hosts []string) (map[string]RemoteSyncStatus, error) {
	statuses := make(map[string]RemoteSyncStatus, len(hosts))
	keys := make([]string, 0, len(hosts)*2)
	keyHosts := make(map[string][]string, len(hosts)*2)
	for _, host := range hosts {
		for _, prefix := range []string{remoteSyncOKPrefix, remoteSyncErrorPrefix} {
			key, err := remoteHostMetadataKey(prefix, host, "remote sync host is empty")
			if err != nil {
				return nil, err
			}
			keys = append(keys, key)
			keyHosts[key] = append(keyHosts[key], host)
		}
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
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		for _, host := range keyHosts[key] {
			status := statuses[host]
			if strings.HasPrefix(key, remoteSyncOKPrefix) {
				status.LastSync = value
			} else {
				status.LastError = value
			}
			statuses[host] = status
		}
	}
	return statuses, rows.Err()
}
