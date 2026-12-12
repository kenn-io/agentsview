package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// IsRepositoryTouchAgent reports whether sync observes repository touches for agent.
func IsRepositoryTouchAgent(agent string) bool {
	switch agent {
	case string(parser.AgentClaude), string(parser.AgentCodex), string(parser.AgentAntigravityCLI):
		return true
	default:
		return false
	}
}

// IsReadOnlyRepositoryTouchCall reports whether a tool call only inspects files
// or directories without modifying a repository or executing commands.
func IsReadOnlyRepositoryTouchCall(category, toolName string) bool {
	if category == "" && toolName != "" {
		category = parser.NormalizeToolCategory(toolName)
	}
	switch category {
	case "Read", "Grep", "Glob":
		return true
	}
	switch toolName {
	case "view_image", "list_dir", "find_by_name":
		return true
	}
	return false
}

func markRepositoryTouchesReadOnly(refs []export.ProjectReference) []export.ProjectReference {
	if len(refs) == 0 {
		return refs
	}
	marked := slices.Clone(refs)
	for i := range marked {
		marked[i].ReadOnly = true
	}
	return marked
}

// repositoryTouchOrderSQL keeps first-touch order consistent across exports.
// Both callers join messages as m; the tool-call alias is supplied by the caller.
func repositoryTouchOrderSQL(callAlias string) string {
	return callAlias + ".session_id,m.ordinal,COALESCE(" + callAlias + ".call_index,0)," + callAlias + ".id"
}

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

// decodeArtifactRepositoryTouches removes local root keys from remote references
// and withholds the rest of their local evidence.
func decodeArtifactRepositoryTouches(raw string) ([]export.ProjectReference, error) {
	refs, err := decodeRepositoryTouches(raw)
	export.WithholdLocalTouchEvidence(refs)
	for i := range refs {
		refs[i].Identity = export.ProjectCatalogIdentity(refs[i].Identity)
		refs[i].LocalAncestorRootKeys = nil
	}
	return refs, err
}

func (db *DB) RepositoryTouchScope(ctx context.Context) (export.IdentityScope, error) {
	return loadExportArchiveScope(ctx, db.getReader())
}

// LoadCodexForkRepositoryTouches restores evidence only for retained fork history.
func (db *DB) LoadCodexForkRepositoryTouches(ctx context.Context, sessionID string, messages []Message, usageOnly bool) error {
	if len(messages) == 0 {
		return nil
	}
	scope, err := db.RepositoryTouchScope(ctx)
	if err != nil {
		return err
	}
	positions := make(map[int64]int, len(messages))
	ids := make([]int64, 0, len(messages))
	for i := range messages {
		positions[messages[i].ID] = i
		ids = append(ids, messages[i].ID)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT message_id,COALESCE(call_index,0),COALESCE(tool_use_id,''),repository_touches FROM tool_calls WHERE message_id IN (SELECT value FROM json_each(?)) AND session_id=? AND repository_touches IS NOT NULL`, string(encoded), sessionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var messageID int64
		var index int
		var id, raw string
		if err := rows.Scan(&messageID, &index, &id, &raw); err != nil {
			return err
		}
		i, ok := positions[messageID]
		if !ok {
			continue
		}
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.CallIndex != index || call.ToolUseID != id {
				continue
			}
			call.RepositoryTouches, err = decodeRepositoryTouches(raw)
			if err != nil {
				return err
			}
			if call.ToolName == "" && (id == "" || strings.HasPrefix(id, repositoryTouchKeyPrefix)) {
				call.usageTouchCandidate = true
			} else if usageOnly {
				PrepareUsageRepositoryTouchKey(call, sessionID, scope.ArchiveSalt)
			}
		}
	}
	return rows.Err()
}

// carryRepositoryTouches keeps observations captured while a checkout existed.
func carryRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	saved, err := loadRepositoryTouchCalls(tx, sessionID)
	if err == nil {
		saved, err = normalizeSavedTouchKeys(tx, sessionID, saved, msgs)
	}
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
	call    ToolCall
}

func loadRepositoryTouchCalls(tx transactionQueries, sessionID string) ([]repositoryTouchCall, error) {
	rows, err := tx.Query(`SELECT COALESCE(t.tool_use_id,''), COALESCE(t.call_index,0), m.ordinal, COALESCE(t.repository_touches,''),t.tool_name,t.category,COALESCE(t.subagent_session_id,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var saved []repositoryTouchCall
	for rows.Next() {
		var item repositoryTouchCall
		var raw string
		if err := rows.Scan(&item.key.id, &item.key.index, &item.ordinal, &raw, &item.call.ToolName, &item.call.Category, &item.call.SubagentSessionID); err != nil {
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

func normalizeSavedTouchKeys(tx transactionQueries, sessionID string, saved []repositoryTouchCall, msgs []Message) ([]repositoryTouchCall, error) {
	var projected bool
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			projected = projected || call.usageTouchCandidate
		}
	}
	if !projected {
		return normalizeUnprojectedTouchKeys(tx, sessionID, saved, msgs)
	}
	var salt string
	if err := tx.QueryRow(`SELECT value FROM archive_metadata WHERE key=?`, archiveMetadataArchiveSaltKey).Scan(&salt); err != nil {
		return nil, err
	}
	result := append([]repositoryTouchCall(nil), saved...)
	for _, call := range saved {
		if call.key.id != "" && !usageOnlySubagentCallRequired(call.call) {
			call.key.id = usageRepositoryTouchKey(call.key.id, sessionID, salt)
			result = append(result, call)
		}
	}
	return result, nil
}

func normalizeUnprojectedTouchKeys(tx transactionQueries, sessionID string, saved []repositoryTouchCall, msgs []Message) ([]repositoryTouchCall, error) {
	var hasOpaque bool
	for _, call := range saved {
		hasOpaque = hasOpaque || call.call.ToolName == "" && strings.HasPrefix(call.key.id, repositoryTouchKeyPrefix)
	}
	if !hasOpaque {
		return saved, nil
	}
	var salt string
	if err := tx.QueryRow(`SELECT value FROM archive_metadata WHERE key=?`, archiveMetadataArchiveSaltKey).Scan(&salt); err != nil {
		return nil, err
	}
	byOpaque := make(map[repositoryTouchCallKey]string)
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			if call.ToolUseID != "" && !usageOnlySubagentCallRequired(call) {
				byOpaque[repositoryTouchCallKey{usageRepositoryTouchKey(call.ToolUseID, sessionID, salt), call.CallIndex}] = call.ToolUseID
			}
		}
	}
	result := append([]repositoryTouchCall(nil), saved...)
	for _, call := range saved {
		if call.call.ToolName == "" {
			if id, ok := byOpaque[call.key]; ok {
				call.key.id = id
				result = append(result, call)
			}
		}
	}
	return result, nil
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
				if call.usageTouchReadOnly {
					refs = markRepositoryTouchesReadOnly(refs)
				}
				call.RepositoryTouches = MergeRepositoryTouchEvidence(refs, call.RepositoryTouches)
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

// MergeRepositoryTouchEvidence keeps saved checkouts unless fresh evidence
// identifies the same checkout or a more specific nested checkout.
func MergeRepositoryTouchEvidence(saved, observed []export.ProjectReference) []export.ProjectReference {
	matched := make([]int, len(observed))
	replaced := make([]bool, len(saved))
	for i, old := range saved {
		if old.Identity == nil || old.Identity.RootKey == "" {
			continue
		}
		for _, exact := range []bool{true, false} {
			for j, fresh := range observed {
				if matched[j] != 0 || fresh.Identity == nil || fresh.Identity.RootKey == "" {
					continue
				}
				same := fresh.Identity.RootKey == old.Identity.RootKey
				if exact && same || !exact && slices.Contains(fresh.LocalAncestorRootKeys, old.Identity.RootKey) {
					matched[j], replaced[i] = i+1, true
					break
				}
			}
			if replaced[i] {
				break
			}
		}
	}
	return mergeOrderedRepositoryTouches(saved, observed, matched, replaced)
}

func mergeOrderedRepositoryTouches(saved, observed []export.ProjectReference, matched []int, replaced []bool) []export.ProjectReference {
	var result []export.ProjectReference
	next := 0
	if !slices.ContainsFunc(matched, func(index int) bool { return index != 0 }) {
		result = append(result, saved...)
		next = len(saved)
	}
	for i, fresh := range observed {
		if fresh.Identity == nil || fresh.Identity.RootKey == "" {
			continue
		}
		parentOfSaved := slices.ContainsFunc(saved, func(old export.ProjectReference) bool {
			return slices.Contains(old.LocalAncestorRootKeys, fresh.Identity.RootKey)
		})
		if matched[i] != 0 || !parentOfSaved {
			for next < len(saved) && next < matched[i]-1 {
				if !replaced[next] {
					result = append(result, saved[next])
				}
				next++
			}
			result = append(result, fresh)
		}
	}
	for ; next < len(saved); next++ {
		if !replaced[next] {
			result = append(result, saved[next])
		}
	}
	return result
}

// copyRepositoryTouchEvidence preserves saved identities during a rebuild,
// upgrading a local identity only when the same checkout now has a remote.
func copyRepositoryTouchEvidence(ctx context.Context, tx *sql.Tx, usageOnly bool) error {
	hasTouches := oldDBHasColumn(ctx, tx, "tool_calls", "repository_touches")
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
	scope, err := loadExportArchiveScope(ctx, tx)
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
		usageRebuildReadOnlyCategory, call.ordinal, call.sessionID, id, call.index, call.role, usageRebuildReadOnlyCategory, call.sessionID, call.ordinal, call.role, call.index, id)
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
	if call.toolName != "" && !usageOnlySubagentCallRequired(ToolCall{ToolName: call.toolName, Category: call.category, SubagentSessionID: call.subagent}) {
		return usageRepositoryTouchKey(call.oldID, call.sessionID, salt)
	}
	return call.oldID
}

func removeUsageRebuildTouches(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE tool_name='' AND repository_touches IS NULL`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET category='' WHERE category=?`, usageRebuildReadOnlyCategory); err != nil {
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
	value, err := mergeRepositoryTouchValues(call.oldRaw, call.newRaw, call.newReadOnly || IsReadOnlyRepositoryTouchCall(call.category, call.toolName))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, value, call.rowID)
	return err
}

// mergeRepositoryTouchValues merges stored evidence with a fresh observation.
func mergeRepositoryTouchValues(savedRaw, observedRaw string, savedReadOnly bool) (any, error) {
	saved, err := decodeRepositoryTouches(savedRaw)
	if err != nil {
		return nil, err
	}
	if savedReadOnly {
		saved = markRepositoryTouchesReadOnly(saved)
	}
	observed, err := decodeRepositoryTouches(observedRaw)
	if err != nil {
		return nil, err
	}
	return encodeRepositoryTouches(ToolCall{RepositoryTouches: MergeRepositoryTouchEvidence(saved, observed)})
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
	scope, err := loadExportArchiveScope(ctx, tx)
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
		if call.toolName != "" || !strings.HasPrefix(call.oldID, repositoryTouchKeyPrefix) {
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
		var tool ToolCall
		if err := rows.Scan(&item.id, &item.key.session, &item.key.id, &item.key.index, &item.ordinal, &item.key.role, &tool.ToolName, &tool.Category, &tool.SubagentSessionID, &item.raw); err != nil {
			return err
		}
		if usageOnlySubagentCallRequired(tool) {
			continue
		}
		item.key.id = usageRepositoryTouchKey(item.key.id, item.key.session, salt)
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

// promoteIncrementalRepositoryTouches upgrades saved local touches when newly
// appended calls observe the same checkout.
func promoteIncrementalRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	var observed []export.ProjectReference
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			for _, ref := range call.RepositoryTouches {
				if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote && ref.Identity.RootKey != "" {
					observed = append(observed, ref)
				}
			}
		}
	}
	return promoteSessionRepositoryTouches(tx, sessionID, observed, false, false, "")
}

func promoteSessionRepositoryTouches(
	tx transactionQueries,
	sessionID string,
	observed []export.ProjectReference,
	preserveTouchLabel bool,
	matchRemote bool,
	onlyRemote string,
) error {
	var roots []string
	for _, ref := range observed {
		if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote && ref.Identity.RootKey != "" {
			roots = append(roots, ref.Identity.RootKey)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	rootJSON, err := json.Marshal(roots)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id,repository_touches FROM tool_calls WHERE session_id=? AND repository_touches IS NOT NULL AND EXISTS (
		SELECT 1 FROM json_each(repository_touches) touch JOIN json_each(?) root ON root.value=json_extract(touch.value,'$.identity.root_key')
		WHERE json_extract(touch.value,'$.resolution')='resolved' AND json_extract(touch.value,'$.identity.kind') IN ('machine_root','git_remote')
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
		if !promoteRepositoryTouchReferences(saved, observed, preserveTouchLabel, matchRemote, onlyRemote) {
			continue
		}
		value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: saved})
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

// savedTouchKeyIsEvidence reports whether a saved touch's root key is known to
// belong to the folder its call ran in. A key saved by an earlier build may
// stand for several spellings of a folder, and nothing stored with a touch
// tells them apart, so no saved key claims a remote found today.
func savedTouchKeyIsEvidence(export.ProjectReference) bool { return false }

func promoteRepositoryTouchReferences(
	saved, observed []export.ProjectReference,
	preserveTouchLabel bool,
	matchRemote bool,
	onlyRemote string,
) bool {
	changed := false
	for i, old := range saved {
		if old.Resolution != export.ProjectResolutionResolved || old.Identity == nil || old.Identity.RootKey == "" {
			continue
		}
		if old.Identity.Kind != export.ProjectKindMachineRoot && old.Identity.Kind != export.ProjectKindGitRemote {
			continue
		}
		if !savedTouchKeyIsEvidence(old) {
			continue
		}
		if matchRemote {
			if onlyRemote == "" {
				if old.Identity.Kind != export.ProjectKindMachineRoot {
					continue
				}
			} else if old.Identity.Kind != export.ProjectKindGitRemote || old.Identity.NormalizedRemote != onlyRemote {
				continue
			}
		}
		for _, fresh := range slices.Backward(observed) {
			if fresh.Identity != nil && fresh.Identity.RootKey == old.Identity.RootKey {
				next := fresh
				next.ReadOnly = old.ReadOnly
				if preserveTouchLabel &&
					old.DisplayLabel != "" &&
					old.DisplayLabel != export.LocalRepositoryLabel {
					next.DisplayLabel = old.DisplayLabel
				}
				if len(next.LocalAncestorRootKeys) == 0 && len(old.LocalAncestorRootKeys) > 0 {
					next.LocalAncestorRootKeys = slices.Clone(old.LocalAncestorRootKeys)
				}
				if old.Identity.Kind != next.Identity.Kind ||
					old.Identity.Key != next.Identity.Key ||
					old.DisplayLabel != next.DisplayLabel ||
					!slices.Equal(old.LocalAncestorRootKeys, next.LocalAncestorRootKeys) {
					saved[i], changed = next, true
				}
				break
			}
		}
	}
	return changed
}
