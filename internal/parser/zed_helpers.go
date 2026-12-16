package parser

import (
	"context"
	"encoding/json/v2"
	"sort"
	"strings"
)

type zedDocMeta struct {
	model             string
	totalInputTokens  int
	totalOutputTokens int
	peakContextTokens int
	hasTokenUsage     bool
}

// zedSubagentParentThreadID returns the parent thread id from the payload's
// subagent_context of a subagent run: a first-level subagent thread carries
// {"subagent_context": {"parent_thread_id": <parent id>, "depth": 1}} while
// root and forked threads carry null or omit it. The column parent_id alone
// is shared by forked threads, so the payload context is what separates a
// spawned subagent from a fork.
func zedSubagentParentThreadID(doc map[string]any) string {
	raw, ok := doc["subagent_context"].(map[string]any)
	if !ok {
		return ""
	}
	parentID, _ := raw["parent_thread_id"].(string)
	return parentID
}

func extractZedDocMeta(doc map[string]any) zedDocMeta {
	var meta zedDocMeta
	if modelObj, ok := doc["model"].(map[string]any); ok {
		meta.model, _ = modelObj["model"].(string)
	}
	if requestUsage, ok := doc["request_token_usage"].(map[string]any); ok {
		for _, v := range requestUsage {
			entry, ok := v.(map[string]any)
			if !ok {
				continue
			}
			meta.hasTokenUsage = true
			if in, ok := entry["input_tokens"].(float64); ok {
				meta.totalInputTokens += int(in)
				if int(in) > meta.peakContextTokens {
					meta.peakContextTokens = int(in)
				}
			}
			if out, ok := entry["output_tokens"].(float64); ok {
				meta.totalOutputTokens += int(out)
			}
		}
	}
	return meta
}

func zedExtractText(v any) string {
	var parts []string
	zedWalk(v, func(obj map[string]any) {
		if text, ok := obj["Text"].(string); ok {
			parts = append(parts, text)
			return
		}
		if text, ok := obj["Text"].(map[string]any); ok {
			if value, ok := text["text"].(string); ok {
				parts = append(parts, value)
			}
		}
	})
	return strings.Join(parts, "\n")
}

func zedExtractThinking(v any) string {
	var parts []string
	zedWalk(v, func(obj map[string]any) {
		thinking, ok := obj["Thinking"].(map[string]any)
		if !ok {
			return
		}
		if text, ok := thinking["text"].(string); ok {
			parts = append(parts, text)
		}
	})
	return strings.Join(parts, "\n")
}

func zedExtractToolCalls(v any) []ParsedToolCall {
	var calls []ParsedToolCall
	zedWalk(v, func(obj map[string]any) {
		tool, ok := obj["ToolUse"].(map[string]any)
		if !ok {
			return
		}
		input := tool["input"]
		if input == nil {
			input = tool["raw_input"]
		}
		inputJSON := zedMarshalRaw(input)
		name, _ := tool["name"].(string)
		id, _ := tool["id"].(string)
		call := ParsedToolCall{
			ToolUseID: id,
			ToolName:  name,
			Category:  NormalizeToolCategory(name),
			InputJSON: inputJSON,
		}
		if name == "spawn_agent" {
			// The parent thread's tool result carries the subagent's
			// session id as a JSON string; recording it makes the
			// archive's spawn-edge linker re-derive the parent link
			// authoritatively instead of trusting the child row alone.
			call.SubagentSessionID = zedSpawnAgentSessionID(v, id)
		}
		calls = append(calls, call)
	})
	return calls
}

// zedSpawnAgentSessionID recovers the subagent session id from the tool
// result matching a spawn_agent call. Zed strips the runtime subagent
// metadata before persisting (the blob only keeps the result payload), so
// the id is read from the result's output or content JSON object.
func zedSpawnAgentSessionID(agent any, toolUseID string) string {
	obj, ok := agent.(map[string]any)
	if !ok || toolUseID == "" {
		return ""
	}
	results, ok := obj["tool_results"].(map[string]any)
	if !ok {
		return ""
	}
	entry, ok := results[toolUseID]
	if !ok {
		return ""
	}
	for _, text := range zedToolResultTexts(entry) {
		if sessionID := zedSubagentSessionIDFromText(text); sessionID != "" {
			return sessionID
		}
	}
	return ""
}

func zedSubagentSessionIDFromText(text string) string {
	if text == "" {
		return ""
	}
	var info struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal([]byte(text), &info) != nil || info.SessionID == "" {
		return ""
	}
	if !IsValidSessionID(info.SessionID) {
		return ""
	}
	return zedIDPrefix + info.SessionID
}

func zedExtractToolResults(v any) []ParsedToolResult {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	agent, ok := obj["tool_results"].(map[string]any)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(agent))
	for key := range agent {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	results := make([]ParsedToolResult, 0, len(keys))
	for _, key := range keys {
		text := zedToolResultText(agent[key])
		quoted, _ := json.Marshal(text)
		results = append(results, ParsedToolResult{
			ToolUseID:     key,
			ContentRaw:    string(quoted),
			ContentLength: len(text),
		})
	}
	return results
}

// zedToolResultText extracts plain text from a Zed tool result entry.
// Zed stores results as objects with an "output" string or a "content" array
// of {"Text":"..."} blocks; either is normalised to a string that
// DecodeContent can decode via its gjson.String branch.
func zedToolResultText(v any) string {
	entry, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if out, ok := entry["output"].(string); ok && out != "" {
		return out
	}
	if content, ok := entry["content"]; ok {
		if text := strings.TrimSpace(zedExtractText(content)); text != "" {
			return text
		}
	}
	return ""
}

// zedToolResultTexts returns the candidate text payloads of a tool result:
// the "output" string when present, then the joined "content" text blocks.
// Spawn-agent results put the JSON session payload in one of the two, so
// both are probed when recovering a subagent session id.
func zedToolResultTexts(v any) []string {
	entry, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	var texts []string
	if out, ok := entry["output"].(string); ok && out != "" {
		texts = append(texts, out)
	}
	if content, ok := entry["content"]; ok {
		if text := strings.TrimSpace(zedExtractText(content)); text != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

func zedWalk(v any, visit func(map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		visit(x)
		for _, child := range x {
			zedWalk(child, visit)
		}
	case []any:
		for _, child := range x {
			zedWalk(child, visit)
		}
	}
}

func zedMarshalRaw(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func zedProjectFromFolderPaths(ctx context.Context, paths string) string {
	if cwd := zedFirstFolderPath(paths); cwd != "" {
		if project := ExtractProjectFromCwdWithBranchContext(ctx, cwd, ""); project != "" {
			return project
		}
	}
	return "unknown"
}

func zedFirstFolderPath(paths string) string {
	paths = strings.TrimSpace(paths)
	if paths == "" {
		return ""
	}
	for _, sep := range []string{"\n", "\x00"} {
		if before, _, ok := strings.Cut(paths, sep); ok {
			return strings.TrimSpace(before)
		}
	}
	return paths
}

func zedParentSessionID(parentID string) string {
	if parentID == "" {
		return ""
	}
	return zedIDPrefix + parentID
}

func zedRelationshipType(parentID, subagentParentID string) RelationshipType {
	if parentID == "" {
		return RelNone
	}
	if subagentParentID == parentID {
		return RelSubagent
	}
	return RelContinuation
}

// ZedSQLiteVirtualPath identifies one thread row inside a shared
// Zed threads.db file.
func ZedSQLiteVirtualPath(dbPath, sessionID string) string {
	return dbPath + "#" + sessionID
}
