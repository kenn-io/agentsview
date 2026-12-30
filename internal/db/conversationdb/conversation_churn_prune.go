package conversationdb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

const (
	ConversationChurnScanKey   = "conversation_churn_scan"
	conversationChurnRatio     = 10
	conversationChurnPageLimit = 1_000
	conversationChurnVersion   = 1
)

// conversationChurnPage and conversationChurnBatchLimit are package variables
// so serial unit tests can exercise page and batch boundaries on small
// fixtures. Tests overriding them must not call t.Parallel().
var (
	conversationChurnPage       = 10_000
	conversationChurnBatchLimit = 1_000
)

type conversationChurnScan struct {
	Version int    `json:"version"`
	Head    int64  `json:"head"`
	Scan    int64  `json:"scan"`
	Session string `json:"session"`
}

// PruneChurnedConversationTombstones removes source-less tombstones from
// sessions whose deleted records far outnumber their live messages.
func (store *Conversation) PruneChurnedConversationTombstones(ctx context.Context) (int64, error) {
	active, err := store.ConversationExportActive(ctx)
	if err != nil || !active {
		return 0, err
	}
	state, generation, head, err := store.readConversationChurnState(ctx)
	if err != nil {
		return 0, err
	}
	if state.Version == 0 {
		state = conversationChurnScan{Version: conversationChurnVersion, Head: head}
		return 0, store.saveConversationChurn(ctx, generation, state)
	}
	var pruned int64
	var batches int
	drain := func() (bool, error) {
		for batches < conversationChurnBatchLimit {
			n, err := store.deleteChurnedConversationBatch(ctx, generation, state)
			if err != nil {
				return false, err
			}
			batches++
			pruned += n
			if n < conversationPruneRowidBatch {
				state.Session = ""
				return true, store.saveConversationChurn(ctx, generation, state)
			}
		}
		return false, nil
	}
	if state.Session != "" {
		done, err := drain()
		if err != nil || !done {
			return pruned, err
		}
	}
	seen := make(map[string]struct{})
	for pages := 0; state.Scan < state.Head && pages < conversationChurnPageLimit; pages++ {
		sessions, boundary, err := store.scanConversationChurnPage(ctx, state.Scan, state.Head)
		if err != nil {
			return pruned, err
		}
		for session := range sessions {
			if _, ok := seen[session]; ok {
				continue
			}
			if len(seen) == conversationChurnPage {
				clear(seen)
			}
			seen[session] = struct{}{}
			eligible, err := store.conversationChurnEligible(ctx, session, state.Head)
			if err != nil {
				return pruned, err
			}
			if !eligible {
				continue
			}
			state.Session = session
			if err := store.saveConversationChurn(ctx, generation, state); err != nil {
				return pruned, err
			}
			done, err := drain()
			if err != nil || !done {
				return pruned, err
			}
		}
		state.Scan = boundary
		if err := store.saveConversationChurn(ctx, generation, state); err != nil {
			return pruned, err
		}
	}
	if state.Scan == state.Head {
		state.Head = head
		if err := store.saveConversationChurn(ctx, generation, state); err != nil {
			return pruned, err
		}
	}
	return pruned, nil
}

func (store *Conversation) saveConversationChurn(ctx context.Context, generation string, state conversationChurnScan) error {
	return store.Update(ctx, func(tx *sql.Tx) error {
		if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
			return err
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ConversationChurnScanKey, string(raw))
		return err
	})
}

func (store *Conversation) deleteChurnedConversationBatch(ctx context.Context, generation string, state conversationChurnScan) (int64, error) {
	var count int64
	err := store.Update(ctx, func(tx *sql.Tx) error {
		if err := requireConversationGenerationTx(ctx, tx, generation); err != nil {
			return err
		}
		var floor, maxRowID int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(revision), 0), COALESCE(MAX(rowid), 0) FROM (
		 SELECT rowid, revision FROM conversation_messages INDEXED BY idx_conversation_messages_source
		 WHERE session_id = ? AND source_id = '' AND removed = 1 AND revision <= ? ORDER BY rowid LIMIT ?)`,
			state.Session, state.Head, conversationPruneRowidBatch).Scan(&count, &floor, &maxRowID); err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		if err := raiseConversationPrunedFloorTx(ctx, tx, floor); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM conversation_messages WHERE session_id = ? AND source_id = ''
		 AND removed = 1 AND revision <= ? AND rowid <= ?`, state.Session, state.Head, maxRowID)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (store *Conversation) readConversationChurnState(ctx context.Context) (state conversationChurnScan, generation string, head int64, err error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	generation, err = db.SessionExportMetadataValue(ctx, tx, db.ArchiveMetadataDatabaseIDKey, db.ErrDatabaseIDMissing, "database id")
	if err != nil {
		return
	}
	head, err = db.ArchiveJournalRevision(ctx, tx, db.ConversationRevisionKey, "conversation publication")
	if err != nil {
		return
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, ConversationChurnScanKey).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		decodeErr := json.Unmarshal([]byte(raw), &state)
		if state.Version != 0 && state.Version != conversationChurnVersion {
			err = fmt.Errorf("unsupported conversation churn scan version %d", state.Version)
			return
		}
		if decodeErr != nil || state.Version == 0 {
			err = errors.New("invalid conversation churn scan")
			return
		}
	}
	err = tx.Commit()
	return
}

func (store *Conversation) scanConversationChurnPage(ctx context.Context, after, head int64) (map[string]struct{}, int64, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, `SELECT session_id, removed, revision FROM conversation_messages
	 WHERE revision > ? AND revision <= ? ORDER BY revision LIMIT ?`, after, head, conversationChurnPage)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	sessions := make(map[string]struct{})
	var boundary int64
	var count int
	for rows.Next() {
		var session string
		var removed bool
		if err := rows.Scan(&session, &removed, &boundary); err != nil {
			return nil, 0, err
		}
		if removed {
			sessions[session] = struct{}{}
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if count < conversationChurnPage {
		boundary = head
	}
	return sessions, boundary, nil
}

func (store *Conversation) conversationChurnEligible(ctx context.Context, session string, head int64) (bool, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	var live, removed int64
	err = store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(removed = 0), 0),
	 COALESCE(SUM(removed = 1 AND source_id = '' AND revision <= ?), 0)
	 FROM conversation_messages WHERE session_id = ?`, head, session).Scan(&live, &removed)
	if err != nil {
		return false, err
	}
	return live > 0 && removed/live >= conversationChurnRatio, nil
}
