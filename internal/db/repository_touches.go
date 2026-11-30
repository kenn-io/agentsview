package db

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/export"
)

func encodeRepositoryTouches(call ToolCall) (any, error) {
	if len(call.RepositoryTouches) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(call.RepositoryTouches)
	if err != nil {
		return nil, fmt.Errorf("encoding repository touches: %w", err)
	}
	return string(data), nil
}

func decodeRepositoryTouches(raw string) ([]export.ProjectReference, error) {
	if raw == "" {
		return nil, nil
	}
	var refs []export.ProjectReference
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return nil, fmt.Errorf("decoding repository touches: %w", err)
	}
	return refs, nil
}

func (db *DB) RepositoryTouchScope(ctx context.Context) (export.IdentityScope, error) {
	id, salt, err := reportingArchiveScope(ctx, db.getReader())
	return export.IdentityScope{ArchiveID: id, ArchiveSalt: salt}, err
}

// carryRepositoryTouches keeps observations captured while a checkout existed.
func carryRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	rows, err := tx.Query(`SELECT tool_use_id, COALESCE(call_index,0), repository_touches FROM tool_calls WHERE session_id=? AND tool_use_id IS NOT NULL AND tool_use_id<>'' AND repository_touches IS NOT NULL`, sessionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type key struct {
		id    string
		index int
	}
	saved := map[key][]export.ProjectReference{}
	for rows.Next() {
		var k key
		var raw string
		if err := rows.Scan(&k.id, &k.index, &raw); err != nil {
			return err
		}
		refs, err := decodeRepositoryTouches(raw)
		if err != nil {
			return err
		}
		saved[k] = refs
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			call := &msgs[i].ToolCalls[j]
			if call.ToolUseID == "" {
				continue
			}
			if refs := saved[key{call.ToolUseID, call.CallIndex}]; refs != nil {
				call.RepositoryTouches = refs
			}
		}
	}
	return saveObservedRepositoryTouches(tx, sessionID, msgs)
}

// saveObservedRepositoryTouches stores new evidence without replacing message rows.
func saveObservedRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	changed := false
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			if len(call.RepositoryTouches) == 0 {
				continue
			}
			value, err := encodeRepositoryTouches(call)
			if err != nil {
				return err
			}
			result, err := tx.Exec(`UPDATE tool_calls SET repository_touches=? WHERE session_id=? AND message_id IN (SELECT id FROM messages WHERE session_id=? AND ordinal=?) AND COALESCE(tool_use_id,'')=? AND COALESCE(call_index,0)=? AND repository_touches IS NULL`, value, sessionID, sessionID, msg.Ordinal, call.ToolUseID, call.CallIndex)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			changed = changed || count > 0
		}
	}
	if changed {
		return enqueueArtifactExportTx(tx, sessionID)
	}
	return nil
}
