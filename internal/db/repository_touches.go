package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"go.kenn.io/agentsview/internal/export"
)

type repositoryCallKey struct {
	id, name, digest string
}

type repositoryCall struct {
	ordinal, index int
	key            repositoryCallKey
	observation    *export.ProjectIdentityObservation
}

func repositoryCallDigest(input, path string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s%d:%s", len(input), input, len(path), path)
	return hex.EncodeToString(h.Sum(nil))
}

// reconcileRepositoryTouchesTx carries evidence only across uniquely matched
// tool calls. Freshly discovered evidence takes precedence over saved evidence.
func reconcileRepositoryTouchesTx(tx transactionQueries, sessionID string, msgs []Message, from int, replace bool) error {
	if !replace {
		for _, m := range msgs {
			for i, tc := range m.ToolCalls {
				if tc.RepositoryTouch == nil {
					continue
				}
				data, err := json.Marshal(tc.RepositoryTouch)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT OR REPLACE INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?)`, sessionID, m.Ordinal, i, tc.ToolUseID, tc.ToolName, repositoryCallDigest(tc.InputJSON, tc.FilePath), string(data)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	rows, err := tx.Query(`SELECT m.ordinal, COALESCE(t.call_index, 0), COALESCE(t.tool_use_id, ''), t.tool_name, COALESCE(t.input_json, ''), COALESCE(t.file_path, ''), COALESCE(r.observation, ''), COALESCE(r.call_digest, '')
		FROM messages m JOIN tool_calls t ON t.message_id = m.id
		LEFT JOIN session_repository_touches r ON r.session_id=m.session_id AND r.message_ordinal=m.ordinal AND r.call_index=COALESCE(t.call_index,0)
		WHERE m.session_id=?`, sessionID)
	if err != nil {
		return err
	}
	var old []repositoryCall
	for rows.Next() {
		var c repositoryCall
		var input, path, observation, digest string
		if err := rows.Scan(&c.ordinal, &c.index, &c.key.id, &c.key.name, &input, &path, &observation, &digest); err != nil {
			rows.Close()
			return err
		}
		c.key.digest = repositoryCallDigest(input, path)
		if observation != "" && digest == c.key.digest {
			var obs export.ProjectIdentityObservation
			if err := json.Unmarshal([]byte(observation), &obs); err != nil {
				rows.Close()
				return err
			}
			c.observation = &obs
		}
		old = append(old, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	oldCount := make(map[repositoryCallKey]int)
	oldEvidence := make(map[repositoryCallKey]*export.ProjectIdentityObservation)
	var next []repositoryCall
	for _, c := range old {
		oldCount[c.key]++
		if c.observation != nil {
			oldEvidence[c.key] = c.observation
		}
		if !replace || c.ordinal < from {
			next = append(next, c)
		}
	}
	for _, m := range msgs {
		for i, tc := range m.ToolCalls {
			next = append(next, repositoryCall{ordinal: m.Ordinal, index: i, key: repositoryCallKey{tc.ToolUseID, tc.ToolName, repositoryCallDigest(tc.InputJSON, tc.FilePath)}, observation: tc.RepositoryTouch})
		}
	}
	counts := make(map[repositoryCallKey]int)
	for _, c := range next {
		counts[c.key]++
	}
	if _, err := tx.Exec(`DELETE FROM session_repository_touches WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	for _, c := range next {
		obs := c.observation
		if obs == nil && c.key.id != "" && oldCount[c.key] == 1 && counts[c.key] == 1 {
			obs = oldEvidence[c.key]
		}
		if obs == nil {
			continue
		}
		data, err := json.Marshal(obs)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?)`, sessionID, c.ordinal, c.index, c.key.id, c.key.name, c.key.digest, string(data)); err != nil {
			return err
		}
	}
	return nil
}

type repositoryCopyKey struct {
	session string
	call    repositoryCallKey
}

// copyRepositoryTouchesTx maps saved evidence onto uniquely matching calls in
// the rebuilt transcript. The attached old archive stays authoritative when a
// checkout vanished before the rebuild.
func copyRepositoryTouchesTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasTable(ctx, tx, "session_repository_touches") {
		return nil
	}
	type saved struct {
		count       int
		observation string
	}
	old := make(map[repositoryCopyKey]saved)
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(map.target_id,t.session_id),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),COALESCE(r.observation,''),COALESCE(r.call_digest,'')
		FROM old_db.tool_calls t JOIN old_db.messages m ON m.id=t.message_id
		LEFT JOIN _codex_session_ids map ON map.source_id=t.session_id
		LEFT JOIN old_db.session_repository_touches r ON r.session_id=t.session_id AND r.message_ordinal=m.ordinal AND r.call_index=COALESCE(t.call_index,0)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key repositoryCopyKey
		var input, path, observation, digest string
		if err := rows.Scan(&key.session, &key.call.id, &key.call.name, &input, &path, &observation, &digest); err != nil {
			rows.Close()
			return err
		}
		if key.call.id == "" {
			continue
		}
		key.call.digest = repositoryCallDigest(input, path)
		value := old[key]
		value.count++
		if observation != "" && digest == key.call.digest {
			value.observation = observation
		}
		old[key] = value
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	type destination struct{ ordinal, index, count int }
	dest := make(map[repositoryCopyKey]destination)
	rows, err = tx.QueryContext(ctx, `SELECT t.session_id,m.ordinal,COALESCE(t.call_index,0),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key repositoryCopyKey
		var input, path string
		var ordinal, index int
		if err := rows.Scan(&key.session, &ordinal, &index, &key.call.id, &key.call.name, &input, &path); err != nil {
			rows.Close()
			return err
		}
		if key.call.id == "" {
			continue
		}
		key.call.digest = repositoryCallDigest(input, path)
		if _, ok := old[key]; !ok {
			continue
		}
		value := dest[key]
		value.count++
		value.ordinal, value.index = ordinal, index
		dest[key] = value
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for key, evidence := range old {
		to := dest[key]
		if evidence.count != 1 || to.count != 1 || evidence.observation == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation) VALUES (?,?,?,?,?,?,?)`, key.session, to.ordinal, to.index, key.call.id, key.call.name, key.call.digest, evidence.observation); err != nil {
			return err
		}
	}
	return nil
}

const repositoryBackfillCursorKey = "repository_touches_backfill_v1"

type RepositoryBackfillCall struct {
	ID      int64
	Session Session
	Ordinal int
	Call    ToolCall
}

// RepositoryBackfillCalls reads a bounded keyset of retained tool inputs.
func (db *DB) RepositoryBackfillCalls(ctx context.Context) ([]RepositoryBackfillCall, error) {
	var cursor string
	err := db.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&cursor)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if cursor == "done" {
		return nil, nil
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT t.id,s.id,s.agent,s.machine,s.cwd,m.ordinal,COALESCE(t.call_index,0),COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,'') FROM tool_calls t JOIN sessions s ON s.id=t.session_id JOIN messages m ON m.id=t.message_id WHERE t.id > CAST(? AS INTEGER) AND s.agent IN ('claude','codex') ORDER BY t.id LIMIT 100`, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []RepositoryBackfillCall
	for rows.Next() {
		var c RepositoryBackfillCall
		if err := rows.Scan(&c.ID, &c.Session.ID, &c.Session.Agent, &c.Session.Machine, &c.Session.Cwd, &c.Ordinal, &c.Call.CallIndex, &c.Call.ToolUseID, &c.Call.ToolName, &c.Call.InputJSON, &c.Call.FilePath); err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

// ApplyRepositoryBackfill persists only calls that still match the captured
// tuple and advances the cursor in the same transaction.
func (db *DB) ApplyRepositoryBackfill(ctx context.Context, calls []RepositoryBackfillCall) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cursor := "done"
	for _, c := range calls {
		cursor = fmt.Sprint(c.ID)
		if c.Call.RepositoryTouch == nil {
			continue
		}
		data, err := json.Marshal(c.Call.RepositoryTouch)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_repository_touches (session_id,message_ordinal,call_index,tool_use_id,tool_name,call_digest,observation)
			SELECT t.session_id,m.ordinal,COALESCE(t.call_index,0),?,?,?,? FROM tool_calls t JOIN messages m ON m.id=t.message_id
			WHERE t.id=? AND t.session_id=? AND m.ordinal=? AND COALESCE(t.call_index,0)=? AND COALESCE(t.tool_use_id,'')=? AND t.tool_name=? AND COALESCE(t.input_json,'')=? AND COALESCE(t.file_path,'')=?`, c.Call.ToolUseID, c.Call.ToolName, repositoryCallDigest(c.Call.InputJSON, c.Call.FilePath), string(data), c.ID, c.Session.ID, c.Ordinal, c.Call.CallIndex, c.Call.ToolUseID, c.Call.ToolName, c.Call.InputJSON, c.Call.FilePath)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO stats (key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, repositoryBackfillCursorKey, cursor)
	if err != nil {
		return err
	}
	return tx.Commit()
}
