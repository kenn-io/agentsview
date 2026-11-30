package db

import (
	"context"
	"database/sql"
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

// decodeArtifactRepositoryTouches removes local root keys from remote references.
func decodeArtifactRepositoryTouches(raw string) ([]export.ProjectReference, error) {
	refs, err := decodeRepositoryTouches(raw)
	for i := range refs {
		refs[i].Identity = export.ProjectCatalogIdentity(refs[i].Identity)
	}
	return refs, err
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
				call.RepositoryTouches = mergeRepositoryTouchEvidence(refs, call.RepositoryTouches)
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
			result, err := tx.Exec(`UPDATE tool_calls SET repository_touches=? WHERE session_id=? AND message_id IN (SELECT id FROM messages WHERE session_id=? AND ordinal=?) AND COALESCE(tool_use_id,'')=? AND COALESCE(call_index,0)=? AND (repository_touches IS NULL OR (COALESCE(tool_use_id,'')<>'' AND repository_touches<>?))`, value, sessionID, sessionID, msg.Ordinal, call.ToolUseID, call.CallIndex, value)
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

// mergeRepositoryTouchEvidence only upgrades a local checkout when fresh
// evidence names a remote for that same opaque checkout root.
func mergeRepositoryTouchEvidence(saved, observed []export.ProjectReference) []export.ProjectReference {
	result := append([]export.ProjectReference(nil), saved...)
	for i, old := range result {
		if old.Resolution != export.ProjectResolutionResolved || old.Identity == nil || old.Identity.Kind != export.ProjectKindMachineRoot || old.Identity.RootKey == "" {
			continue
		}
		for _, fresh := range observed {
			if fresh.Resolution == export.ProjectResolutionResolved && fresh.Identity != nil && fresh.Identity.Kind == export.ProjectKindGitRemote && fresh.Identity.RootKey == old.Identity.RootKey {
				result[i] = fresh
				break
			}
		}
	}
	return result
}

// copyRepositoryTouchEvidence preserves saved identities during a rebuild,
// upgrading a local identity only when the same checkout now has a remote.
func copyRepositoryTouchEvidence(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasColumn(ctx, tx, "tool_calls", "repository_touches") {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE tool_calls AS new SET repository_touches=(
  SELECT json_group_array(json(COALESCE((SELECT observed.value FROM json_each(new.repository_touches) observed
   WHERE json_extract(saved.value,'$.resolution')='resolved' AND json_extract(saved.value,'$.identity.kind')='machine_root'
   AND json_extract(observed.value,'$.resolution')='resolved' AND json_extract(observed.value,'$.identity.kind')='git_remote'
   AND json_extract(saved.value,'$.identity.root_key')<>'' AND json_extract(saved.value,'$.identity.root_key')=json_extract(observed.value,'$.identity.root_key') LIMIT 1),saved.value)))
  FROM json_each(old.repository_touches) saved)
  FROM old_db.tool_calls AS old LEFT JOIN _codex_session_ids map ON map.source_id=old.session_id
  WHERE new.session_id=COALESCE(map.target_id,old.session_id) AND new.tool_use_id=old.tool_use_id
  AND new.tool_use_id IS NOT NULL AND new.tool_use_id<>'' AND COALESCE(new.call_index,0)=COALESCE(old.call_index,0)
  AND old.repository_touches IS NOT NULL`)
	return err
}
