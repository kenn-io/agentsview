package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

const conversationChurnScanKey = "conversation_churn_scan"
const conversationChurnRatio = 10
const conversationChurnPage = 10_000
const conversationChurnPageLimit = 1_000
const conversationChurnBatchLimit = 100
const conversationChurnVersion = 1

type conversationChurnScan struct {
	Version int    `json:"version"`
	Head    int64  `json:"head"`
	Scan    int64  `json:"scan"`
	Session string `json:"session"`
	Cutoff  int64  `json:"cutoff"`
}

// PruneChurnedConversationTombstones removes source-less tombstones from
// sessions whose deleted records far outnumber their live messages.
func (db *DB) PruneChurnedConversationTombstones(ctx context.Context) (int64, error) {
	return db.pruneChurnedConversationTombstones(ctx, conversationChurnRatio, conversationChurnPage)
}

func (db *DB) pruneChurnedConversationTombstones(ctx context.Context, ratio int64, pageSize int) (int64, error) {
	return db.pruneChurnedConversationTombstonesLimited(ctx, ratio, pageSize, conversationChurnPageLimit, conversationChurnBatchLimit)
}

func (db *DB) pruneChurnedConversationTombstonesLimited(ctx context.Context, ratio int64, pageSize, pageLimit, batchLimit int) (int64, error) {
	active, err := db.ConversationExportActive(ctx)
	if err != nil || !active {
		return 0, err
	}
	state, generation, head, err := db.readConversationChurnState(ctx)
	if err != nil {
		return 0, err
	}
	if state.Version == 0 {
		state = conversationChurnScan{Version: conversationChurnVersion, Head: head}
		return 0, db.saveConversationChurn(ctx, generation, state)
	}
	var pruned int64
	if state.Session != "" {
		n, done, err := db.deleteChurnedConversationTombstonesLimited(ctx, generation, state, &batchLimit)
		pruned += n
		if err != nil {
			return pruned, err
		}
		if !done {
			return pruned, nil
		}
		state.Session, state.Cutoff = "", 0
		if err := db.saveConversationChurn(ctx, generation, state); err != nil {
			return pruned, err
		}
	}
	seen := make(map[string]struct{})
	for pages := 0; state.Scan < state.Head && pages < pageLimit; pages++ {
		sessions, boundary, err := db.scanConversationChurnPage(ctx, generation, state.Scan, state.Head, pageSize)
		if err != nil {
			return pruned, err
		}
		for session := range sessions {
			if _, ok := seen[session]; ok {
				continue
			}
			if len(seen) == pageSize {
				clear(seen)
			}
			seen[session] = struct{}{}
			cutoff, err := db.conversationChurnCutoff(ctx, generation, session, state.Head, ratio)
			if err != nil {
				return pruned, err
			}
			if cutoff == 0 {
				continue
			}
			state.Session, state.Cutoff = session, cutoff
			if err := db.saveConversationChurn(ctx, generation, state); err != nil {
				return pruned, err
			}
			n, done, err := db.deleteChurnedConversationTombstonesLimited(ctx, generation, state, &batchLimit)
			pruned += n
			if err != nil {
				return pruned, err
			}
			if !done {
				return pruned, nil
			}
			state.Session, state.Cutoff = "", 0
			if err := db.saveConversationChurn(ctx, generation, state); err != nil {
				return pruned, err
			}
		}
		state.Scan = boundary
		if err := db.saveConversationChurn(ctx, generation, state); err != nil {
			return pruned, err
		}
	}
	if state.Scan == state.Head {
		state.Head = head
		if err := db.saveConversationChurn(ctx, generation, state); err != nil {
			return pruned, err
		}
	}
	return pruned, nil
}

func (db *DB) saveConversationChurn(ctx context.Context, generation string, state conversationChurnScan) error {
	return db.Update(ctx, func(tx *sql.Tx) error {
		if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
			return err
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, conversationChurnScanKey, string(raw))
		return err
	})
}

func (db *DB) deleteChurnedConversationTombstonesLimited(ctx context.Context, generation string, state conversationChurnScan, budget *int) (int64, bool, error) {
	var total int64
	for *budget > 0 {
		var count int64
		err := db.Update(ctx, func(tx *sql.Tx) error {
			if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
				return err
			}
			var floor, maxRowID int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(revision), 0), COALESCE(MAX(rowid), 0) FROM (
			 SELECT rowid, revision FROM conversation_messages INDEXED BY idx_conversation_messages_source
			 WHERE session_id = ? AND source_id = '' AND removed = 1 AND revision <= ? ORDER BY rowid LIMIT ?)`,
				state.Session, state.Cutoff, conversationPruneRowidBatch).Scan(&count, &floor, &maxRowID); err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
			if err := raiseConversationPrunedFloorTx(ctx, tx, floor); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM conversation_messages WHERE session_id = ? AND source_id = ''
			 AND removed = 1 AND revision <= ? AND rowid <= ?`, state.Session, state.Cutoff, maxRowID)
			return err
		})
		if err != nil {
			return total, false, err
		}
		*budget--
		total += count
		if count < conversationPruneRowidBatch {
			return total, true, nil
		}
	}
	return total, false, nil
}

func (db *DB) readConversationChurnState(ctx context.Context) (state conversationChurnScan, generation string, head int64, err error) {
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return
	}
	defer release()
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	generation, err = sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
	if err != nil {
		return
	}
	head, err = archiveJournalRevision(ctx, tx, conversationRevisionKey, "conversation publication")
	if err != nil {
		return
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, conversationChurnScanKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	} else if err != nil {
		return
	} else {
		var envelope struct {
			Version *int `json:"version"`
		}
		if json.Unmarshal([]byte(raw), &envelope) == nil && envelope.Version != nil && *envelope.Version != conversationChurnVersion {
			err = fmt.Errorf("unsupported conversation churn scan version %d", *envelope.Version)
			return
		}
		var saved struct {
			Version *int   `json:"version"`
			Head    *int64 `json:"head"`
			Scan    *int64 `json:"scan"`
			Session string `json:"session"`
			Cutoff  int64  `json:"cutoff"`
		}
		if decodeErr := json.Unmarshal([]byte(raw), &saved); decodeErr != nil {
			err = fmt.Errorf("invalid conversation churn scan: %w", decodeErr)
			return
		}
		if saved.Version == nil || saved.Head == nil || saved.Scan == nil {
			err = errors.New("invalid conversation churn scan: missing required fields")
			return
		}
		state = conversationChurnScan{Version: *saved.Version, Head: *saved.Head, Scan: *saved.Scan, Session: saved.Session, Cutoff: saved.Cutoff}
		if state.Scan < 0 || state.Head < state.Scan || state.Head > head || state.Cutoff < 0 || state.Cutoff > state.Head || (state.Session == "") != (state.Cutoff == 0) {
			err = errors.New("invalid conversation churn scan: inconsistent fields")
			return
		}
	}
	err = tx.Commit()
	return
}

func (db *DB) scanConversationChurnPage(ctx context.Context, generation string, after, head int64, pageSize int) (map[string]struct{}, int64, error) {
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT session_id, removed, source_id, revision FROM conversation_messages
	 WHERE revision > ? AND revision <= ? ORDER BY revision LIMIT ?`, after, head, pageSize)
	if err != nil {
		return nil, 0, err
	}
	sessions := make(map[string]struct{})
	var boundary int64
	var count int
	for rows.Next() {
		var session, sourceID string
		var removed bool
		if err = rows.Scan(&session, &removed, &sourceID, &boundary); err != nil {
			break
		}
		if removed && sourceID == "" {
			sessions[session] = struct{}{}
		}
		count++
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, 0, err
	}
	if count < pageSize {
		boundary = head
	}
	return sessions, boundary, tx.Commit()
}

func (db *DB) conversationChurnCutoff(ctx context.Context, generation, session string, head, ratio int64) (int64, error) {
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
		return 0, err
	}
	var live, removed, cutoff int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(removed = 0), 0),
	 COALESCE(SUM(removed = 1 AND source_id = '' AND revision <= ?), 0),
	 COALESCE(MAX(CASE WHEN removed = 1 AND source_id = '' AND revision <= ? THEN revision END), 0)
	 FROM conversation_messages WHERE session_id = ?`, head, head, session).Scan(&live, &removed, &cutoff)
	if err != nil {
		return 0, err
	}
	if removed == 0 || (live > 0 && removed/live < ratio) {
		cutoff = 0
	}
	return cutoff, tx.Commit()
}
