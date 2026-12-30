package projectdb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// RepositoryTouchOrderSQL keeps first-touch order consistent across exports.
// Both callers join messages as m; the tool-call alias is supplied by the caller.
func RepositoryTouchOrderSQL(callAlias string) string {
	return callAlias + ".session_id,m.ordinal,COALESCE(" + callAlias + ".call_index,0)," + callAlias + ".id"
}

// DecodeArtifactRepositoryTouches removes local root keys from remote references
// and withholds the rest of their local evidence.
func DecodeArtifactRepositoryTouches(raw string) ([]export.ProjectReference, error) {
	refs, err := db.DecodeRepositoryTouches(raw)
	for i := range refs {
		refs[i].PathExact = false
	}
	export.WithholdLocalTouchEvidence(refs)
	for i := range refs {
		refs[i].Identity = export.ProjectCatalogIdentity(refs[i].Identity)
		refs[i].LocalAncestorRootKeys = nil
	}
	return refs, err
}

// CopyRepositoryTouchEvidence preserves saved identities during a rebuild,
// upgrading a local identity only when the same checkout now has a remote.
func CopyRepositoryTouchEvidence(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	hasTouches := db.OldDBHasColumn(ctx, tx, "tool_calls", "repository_touches")
	switch {
	case usageOnly && !hasTouches:
		return removeUsageRebuildTouches(ctx, tx)
	case usageOnly:
		return copyUsageRepositoryTouchRows(ctx, tx)
	case hasTouches:
		return copyRepositoryTouchRows(ctx, tx)
	}
	return nil
}

type usageTouchCopy struct {
	oldID, toolName, category, subagent, sessionID, newID, oldRaw, newRaw, role string
	rowID                                                                       int64
	index, oldCount, oldPositionCount, ordinal                                  int
	sameOrdinal, newReadOnly                                                    bool
}

func copyUsageRepositoryTouchRows(ctx context.Context, tx *sql.Tx) error {
	calls, err := loadSavedUsageTouches(ctx, tx)
	if err != nil {
		return err
	}
	if len(calls) == 0 {
		return removeUsageRebuildTouches(ctx, tx)
	}
	scope, err := db.LoadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	for _, call := range calls {
		if err := restoreUsageTouchCandidates(ctx, tx, scope.ArchiveSalt, call); err != nil {
			return err
		}
	}
	return removeUsageRebuildTouches(ctx, tx)
}

func loadSavedUsageTouches(ctx context.Context, tx *sql.Tx) ([]usageTouchCopy, error) {
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(old.tool_use_id,''),old.tool_name,old.category,COALESCE(old.subagent_session_id,''),COALESCE(map.target_id,old.session_id),old.repository_touches,COALESCE(old.call_index,0),oldmsg.ordinal,oldmsg.role,
 (SELECT count(*) FROM old_db.tool_calls o WHERE o.session_id=old.session_id AND o.tool_use_id=old.tool_use_id AND COALESCE(o.call_index,0)=COALESCE(old.call_index,0)),
 (SELECT count(*) FROM old_db.tool_calls o WHERE o.message_id=old.message_id AND COALESCE(o.call_index,0)=COALESCE(old.call_index,0))
 FROM old_db.tool_calls old JOIN old_db.messages oldmsg ON oldmsg.id=old.message_id
 LEFT JOIN _codex_session_ids map ON map.source_id=old.session_id
 WHERE old.repository_touches IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []usageTouchCopy
	for rows.Next() {
		var call usageTouchCopy
		if err := rows.Scan(&call.oldID, &call.toolName, &call.category, &call.subagent, &call.sessionID, &call.oldRaw, &call.index, &call.ordinal, &call.role, &call.oldCount, &call.oldPositionCount); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, errors.Join(rows.Err(), rows.Close())
}

func restoreUsageTouchCandidates(ctx context.Context, tx *sql.Tx, salt string, call usageTouchCopy) error {
	id := usageTouchCopyID(call, salt)
	rows, err := tx.QueryContext(ctx, `SELECT new.id,COALESCE(new.tool_use_id,''),COALESCE(new.repository_touches,''),new.category=?,newmsg.ordinal=?
 FROM tool_calls new JOIN messages newmsg ON newmsg.id=new.message_id
 WHERE new.session_id=? AND new.tool_use_id=? AND new.tool_use_id<>'' AND COALESCE(new.call_index,0)=? AND newmsg.role=?
 UNION ALL
 SELECT new.id,COALESCE(new.tool_use_id,''),COALESCE(new.repository_touches,''),new.category=?,1
 FROM messages newmsg JOIN tool_calls new ON new.message_id=newmsg.id
 WHERE newmsg.session_id=? AND newmsg.ordinal=? AND newmsg.role=? AND COALESCE(new.call_index,0)=? AND (?='' OR COALESCE(new.tool_use_id,'')='')`,
		db.UsageRebuildReadOnlyCategory, call.ordinal, call.sessionID, id, call.index, call.role, db.UsageRebuildReadOnlyCategory, call.sessionID, call.ordinal, call.role, call.index, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var candidates []usageTouchCopy
	matchedID := false
	for rows.Next() {
		candidate := call
		if err := rows.Scan(&candidate.rowID, &candidate.newID, &candidate.newRaw, &candidate.newReadOnly, &candidate.sameOrdinal); err != nil {
			return err
		}
		matchedID = matchedID || (id != "" && candidate.newID == id)
		candidates = append(candidates, candidate)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !matchedID && (len(candidates) != 1 || call.oldPositionCount != 1) {
		return nil
	}
	for _, candidate := range candidates {
		if matchedID && candidate.newID == "" {
			continue
		}
		if err := restoreUsageRepositoryTouch(ctx, tx, salt, candidate); err != nil {
			return err
		}
	}
	return nil
}

func usageTouchCopyID(call usageTouchCopy, salt string) string {
	if call.toolName != "" && !db.UsageOnlySubagentCallRequired(db.ToolCall{ToolName: call.toolName, Category: call.category, SubagentSessionID: call.subagent}) {
		return db.UsageRepositoryTouchKey(call.oldID, call.sessionID, salt)
	}
	return call.oldID
}

func removeUsageRebuildTouches(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE tool_name='' AND repository_touches IS NULL`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET category='' WHERE category=?`, db.UsageRebuildReadOnlyCategory); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE messages SET has_tool_use=0 WHERE has_tool_use<>0 AND NOT EXISTS(SELECT 1 FROM tool_calls WHERE message_id=messages.id)`)
	return err
}

func restoreUsageRepositoryTouch(ctx context.Context, tx *sql.Tx, salt string, call usageTouchCopy) error {
	oldID := usageTouchCopyID(call, salt)
	if call.newID != "" && oldID != "" && call.newID != oldID {
		return nil
	}
	if !call.sameOrdinal {
		var count int
		if oldID == "" || call.oldCount != 1 || call.newID != oldID {
			return nil
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_calls WHERE session_id=? AND tool_use_id=? AND COALESCE(call_index,0)=?`, call.sessionID, oldID, call.index).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return nil
		}
	}
	value, err := mergeRepositoryTouchValues(call.oldRaw, call.newRaw, call.newReadOnly || db.IsReadOnlyRepositoryTouchCall(call.category, call.toolName))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, call.rowID)
	return err
}

// mergeRepositoryTouchValues merges stored evidence with a fresh observation.
func mergeRepositoryTouchValues(savedRaw, observedRaw string, savedReadOnly bool) (any, error) {
	saved, err := db.DecodeRepositoryTouches(savedRaw)
	if err != nil {
		return nil, err
	}
	if savedReadOnly {
		saved = db.MarkRepositoryTouchesReadOnly(saved)
	}
	observed, err := db.DecodeRepositoryTouches(observedRaw)
	if err != nil {
		return nil, err
	}
	return db.EncodeRepositoryTouches(db.ToolCall{RepositoryTouches: db.MergeRepositoryTouchEvidence(saved, observed)})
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
		changes[id], err = mergeRepositoryTouchValues(oldRaw, newRaw, false)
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
	return copyUsageTouchesToFullRows(ctx, tx)
}

func copyUsageTouchesToFullRows(ctx context.Context, tx *sql.Tx) error {
	saved, err := loadSavedUsageTouches(ctx, tx)
	if err != nil {
		return err
	}
	scope, err := db.LoadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	salt := scope.ArchiveSalt
	type key struct {
		session, id, role string
		index             int
	}
	type position struct {
		key
		ordinal int
	}
	byPosition := map[position]usageTouchCopy{}
	byID := map[key]usageTouchCopy{}
	sessions := map[string]bool{}
	for _, call := range saved {
		if call.toolName != "" || !strings.HasPrefix(call.oldID, db.RepositoryTouchKeyPrefix) {
			continue
		}
		k := key{call.sessionID, call.oldID, call.role, call.index}
		byPosition[position{k, call.ordinal}] = call
		byID[k] = call
		sessions[call.sessionID] = true
	}
	if len(byID) == 0 {
		return nil
	}
	ids := make([]string, 0, len(sessions))
	for sessionID := range sessions {
		ids = append(ids, sessionID)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.id,t.session_id,t.tool_use_id,COALESCE(t.call_index,0),m.ordinal,m.role,t.tool_name,t.category,COALESCE(t.subagent_session_id,''),COALESCE(t.repository_touches,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id IN (SELECT value FROM json_each(?)) AND COALESCE(t.tool_use_id,'')<>''`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	type candidate struct {
		key     key
		id      int64
		ordinal int
		raw     string
	}
	var candidates []candidate
	counts := map[key]int{}
	positionCounts := map[position]int{}
	for rows.Next() {
		var item candidate
		var tool db.ToolCall
		if err := rows.Scan(&item.id, &item.key.session, &item.key.id, &item.key.index, &item.ordinal, &item.key.role, &tool.ToolName, &tool.Category, &tool.SubagentSessionID, &item.raw); err != nil {
			return err
		}
		if db.UsageOnlySubagentCallRequired(tool) {
			continue
		}
		item.key.id = db.UsageRepositoryTouchKey(item.key.id, item.key.session, salt)
		if _, ok := byID[item.key]; ok {
			candidates = append(candidates, item)
			counts[item.key]++
			positionCounts[position{item.key, item.ordinal}]++
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, item := range candidates {
		old, ok := byPosition[position{item.key, item.ordinal}]
		ok = ok && old.oldPositionCount == 1 && positionCounts[position{item.key, item.ordinal}] == 1
		if !ok {
			old, ok = byID[item.key]
			ok = ok && old.oldCount == 1 && counts[item.key] == 1
		}
		if !ok {
			continue
		}
		value, err := mergeRepositoryTouchValues(old.oldRaw, item.raw, false)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, item.id); err != nil {
			return err
		}
	}
	return nil
}
