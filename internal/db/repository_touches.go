package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"reflect"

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
	saved, err := loadRepositoryTouchCalls(tx, sessionID)
	if err != nil {
		return err
	}
	attachRepositoryTouchCalls(saved, msgs)
	return saveObservedRepositoryTouches(tx, sessionID, msgs)
}

type repositoryTouchCallKey struct {
	id    string
	index int
}

type repositoryTouchCall struct {
	key     repositoryTouchCallKey
	ordinal int
	refs    []export.ProjectReference
}

func loadRepositoryTouchCalls(tx transactionQueries, sessionID string) ([]repositoryTouchCall, error) {
	rows, err := tx.Query(`SELECT COALESCE(t.tool_use_id,''), COALESCE(t.call_index,0), m.ordinal, COALESCE(t.repository_touches,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var saved []repositoryTouchCall
	for rows.Next() {
		var item repositoryTouchCall
		var raw string
		if err := rows.Scan(&item.key.id, &item.key.index, &item.ordinal, &raw); err != nil {
			return nil, err
		}
		item.refs, err = decodeRepositoryTouches(raw)
		if err != nil {
			return nil, err
		}
		saved = append(saved, item)
	}
	return saved, rows.Err()
}

func attachRepositoryTouchCalls(saved []repositoryTouchCall, msgs []Message) {
	type position struct {
		repositoryTouchCallKey
		ordinal int
	}
	byPosition := make(map[position][]export.ProjectReference)
	byID := make(map[repositoryTouchCallKey][]export.ProjectReference)
	oldCount, newCount := make(map[repositoryTouchCallKey]int), make(map[repositoryTouchCallKey]int)
	for _, item := range saved {
		byPosition[position{item.key, item.ordinal}] = item.refs
		oldCount[item.key]++
		byID[item.key] = item.refs
	}
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			newCount[repositoryTouchCallKey{call.ToolUseID, call.CallIndex}]++
		}
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			call := &msgs[i].ToolCalls[j]
			key := repositoryTouchCallKey{call.ToolUseID, call.CallIndex}
			refs := byPosition[position{key, msgs[i].Ordinal}]
			if refs == nil && key.id != "" && oldCount[key] == 1 && newCount[key] == 1 {
				refs = byID[key]
			}
			if refs != nil {
				call.RepositoryTouches = mergeRepositoryTouchEvidence(refs, call.RepositoryTouches)
			}
		}
	}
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
			result, err := tx.Exec(`UPDATE tool_calls SET repository_touches=? WHERE session_id=? AND message_id IN (SELECT id FROM messages WHERE session_id=? AND ordinal=?) AND COALESCE(tool_use_id,'')=? AND COALESCE(call_index,0)=? AND (repository_touches IS NULL OR repository_touches<>?)`, value, sessionID, sessionID, msg.Ordinal, call.ToolUseID, call.CallIndex, value)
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
	return copyRepositoryTouchRows(ctx, tx)
}

func copyRepositoryTouchRows(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT new.id, old.repository_touches, COALESCE(new.repository_touches,'')
 FROM old_db.tool_calls old LEFT JOIN _codex_session_ids map ON map.source_id=old.session_id
 JOIN tool_calls new ON new.session_id=COALESCE(map.target_id,old.session_id) AND COALESCE(new.tool_use_id,'')=COALESCE(old.tool_use_id,'') AND COALESCE(new.call_index,0)=COALESCE(old.call_index,0)
 JOIN messages newmsg ON newmsg.id=new.message_id JOIN old_db.messages oldmsg ON oldmsg.id=old.message_id
 WHERE old.repository_touches IS NOT NULL
 AND (oldmsg.ordinal=newmsg.ordinal OR (COALESCE(old.tool_use_id,'')<>''
  AND (SELECT count(*) FROM old_db.tool_calls o WHERE o.session_id=old.session_id AND o.tool_use_id=old.tool_use_id AND COALESCE(o.call_index,0)=COALESCE(old.call_index,0))=1
  AND (SELECT count(*) FROM tool_calls n WHERE n.session_id=new.session_id AND n.tool_use_id=new.tool_use_id AND COALESCE(n.call_index,0)=COALESCE(new.call_index,0))=1))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	changes := map[int64]any{}
	for rows.Next() {
		var id int64
		var oldRaw, newRaw string
		if err := rows.Scan(&id, &oldRaw, &newRaw); err != nil {
			return err
		}
		saved, err := decodeRepositoryTouches(oldRaw)
		if err != nil {
			return err
		}
		observed, err := decodeRepositoryTouches(newRaw)
		if err != nil {
			return err
		}
		changes[id], err = encodeRepositoryTouches(ToolCall{RepositoryTouches: mergeRepositoryTouchEvidence(saved, observed)})
		if err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for id, value := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, id); err != nil {
			return err
		}
	}
	return nil
}

// prepareIncrementalRepositoryTouchesTx validates the write and promotes
// saved local touches when newly appended calls observe the same checkout.
func (db *DB) prepareIncrementalRepositoryTouchesTx(ctx context.Context, tx *sql.Tx, sessionID string, msgs []Message) error {
	if err := db.checkArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: Session{ID: sessionID}}); err != nil {
		return err
	}
	return promoteIncrementalRepositoryTouches(contextTransaction{ctx, tx}, sessionID, msgs)
}

func promoteIncrementalRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	var observed []export.ProjectReference
	var roots []string
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			for _, ref := range call.RepositoryTouches {
				if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote && ref.Identity.RootKey != "" {
					observed = append(observed, ref)
					roots = append(roots, ref.Identity.RootKey)
				}
			}
		}
	}
	if len(observed) == 0 {
		return nil
	}
	rootJSON, err := json.Marshal(roots)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id,repository_touches FROM tool_calls WHERE session_id=? AND repository_touches IS NOT NULL AND EXISTS (
		SELECT 1 FROM json_each(repository_touches) touch JOIN json_each(?) root ON root.value=json_extract(touch.value,'$.identity.root_key')
		WHERE json_extract(touch.value,'$.resolution')='resolved' AND json_extract(touch.value,'$.identity.kind')='machine_root'
	)`, sessionID, string(rootJSON))
	if err != nil {
		return err
	}
	defer rows.Close()
	changes := map[int64]any{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		saved, err := decodeRepositoryTouches(raw)
		if err != nil {
			return err
		}
		merged := mergeRepositoryTouchEvidence(saved, observed)
		if reflect.DeepEqual(saved, merged) {
			continue
		}
		value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: merged})
		if err != nil {
			return err
		}
		changes[id] = value
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for id, value := range changes {
		if _, err := tx.Exec(`UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, id); err != nil {
			return err
		}
	}
	if len(changes) > 0 {
		return enqueueArtifactExportTx(tx, sessionID)
	}
	return nil
}
