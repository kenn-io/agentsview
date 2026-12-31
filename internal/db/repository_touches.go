package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"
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

func MarkRepositoryTouchesReadOnly(refs []export.ProjectReference) []export.ProjectReference {
	if len(refs) == 0 {
		return refs
	}
	marked := slices.Clone(refs)
	for i := range marked {
		marked[i].ReadOnly = true
	}
	return marked
}

func EncodeRepositoryTouches(call ToolCall) (any, error) {
	if len(call.RepositoryTouches) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(call.RepositoryTouches)
	if err != nil {
		return nil, fmt.Errorf("encoding repository touches: %w", err)
	}
	return string(data), nil
}

func DecodeRepositoryTouches(raw string) ([]export.ProjectReference, error) {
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
	return LoadExportArchiveScope(ctx, db.Reader())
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
	rows, err := db.Reader().QueryContext(ctx, `SELECT message_id,COALESCE(call_index,0),COALESCE(tool_use_id,''),repository_touches FROM tool_calls WHERE message_id IN (SELECT value FROM json_each(?)) AND session_id=? AND repository_touches IS NOT NULL`, string(encoded), sessionID)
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
			call.RepositoryTouches, err = DecodeRepositoryTouches(raw)
			if err != nil {
				return err
			}
			if call.ToolName == "" && (id == "" || strings.HasPrefix(id, RepositoryTouchKeyPrefix)) {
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
	return SaveObservedRepositoryTouches(tx, sessionID, msgs)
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
		item.refs, err = DecodeRepositoryTouches(raw)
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
	if err := tx.QueryRow(`SELECT value FROM archive_metadata WHERE key=?`, ArchiveMetadataArchiveSaltKey).Scan(&salt); err != nil {
		return nil, err
	}
	result := append([]repositoryTouchCall(nil), saved...)
	for _, call := range saved {
		if call.key.id != "" && !UsageOnlySubagentCallRequired(call.call) {
			call.key.id = UsageRepositoryTouchKey(call.key.id, sessionID, salt)
			result = append(result, call)
		}
	}
	return result, nil
}

func normalizeUnprojectedTouchKeys(tx transactionQueries, sessionID string, saved []repositoryTouchCall, msgs []Message) ([]repositoryTouchCall, error) {
	var hasOpaque bool
	for _, call := range saved {
		hasOpaque = hasOpaque || call.call.ToolName == "" && strings.HasPrefix(call.key.id, RepositoryTouchKeyPrefix)
	}
	if !hasOpaque {
		return saved, nil
	}
	var salt string
	if err := tx.QueryRow(`SELECT value FROM archive_metadata WHERE key=?`, ArchiveMetadataArchiveSaltKey).Scan(&salt); err != nil {
		return nil, err
	}
	byOpaque := make(map[repositoryTouchCallKey]string)
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			if call.ToolUseID != "" && !UsageOnlySubagentCallRequired(call) {
				byOpaque[repositoryTouchCallKey{UsageRepositoryTouchKey(call.ToolUseID, sessionID, salt), call.CallIndex}] = call.ToolUseID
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
					refs = MarkRepositoryTouchesReadOnly(refs)
				}
				call.RepositoryTouches = MergeRepositoryTouchEvidence(refs, call.RepositoryTouches)
			}
		}
	}
}

// SaveObservedRepositoryTouches stores new evidence without replacing message rows.
func SaveObservedRepositoryTouches(tx transactionQueries, sessionID string, msgs []Message) error {
	changed := false
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			if len(call.RepositoryTouches) == 0 {
				continue
			}
			value, err := EncodeRepositoryTouches(call)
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
	// Command-only references come last and must never replace chargeable evidence.
	saved, savedShell := SplitShellTouches(saved)
	observed, observedShell := SplitShellTouches(observed)
	return append(mergeTouchGroup(saved, observed), mergeTouchGroup(savedShell, observedShell)...)
}

// SplitShellTouches separates references that prove work in a repository from
// those that only a shell command names. The latter must come last in refs.
func SplitShellTouches(refs []export.ProjectReference) (charged, shell []export.ProjectReference) {
	if refs == nil {
		return nil, nil
	}
	i := sort.Search(len(refs), func(i int) bool { return refs[i].Shell })
	return refs[:i], refs[i:]
}

func mergeTouchGroup(saved, observed []export.ProjectReference) []export.ProjectReference {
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

// distrustReplacedCheckout marks fresh evidence unknown when it names another
// remote than the saved one at its root, or one no fresh evidence matched: the
// folder was found on disk later, and nothing shows the transcript recorded it.
func distrustReplacedCheckout(saved []export.ProjectReference, replaced []bool, match int, fresh export.ProjectReference) export.ProjectReference {
	for i, old := range saved {
		same := i == match-1 && old.Identity.RootKey == fresh.Identity.RootKey
		moved := match == 0 && !replaced[i] && old.Identity != nil && old.Identity.RootKey != "" && fresh.Identity.Kind == export.ProjectKindGitRemote
		if i == match-1 && old.Resolution == export.ProjectResolutionUnknown || (same || moved) && old.Identity.Kind == export.ProjectKindGitRemote && old.Identity.Key != fresh.Identity.Key {
			fresh.Resolution = export.ProjectResolutionUnknown
		}
	}
	return fresh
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
			result = append(result, distrustReplacedCheckout(saved, replaced, matched[i], fresh))
		}
	}
	for ; next < len(saved); next++ {
		if !replaced[next] {
			result = append(result, saved[next])
		}
	}
	return result
}
