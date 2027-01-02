package openhands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	openHandsMessageEvent          = "MessageEvent"
	openHandsActionEvent           = "ActionEvent"
	openHandsObservationEvent      = "ObservationEvent"
	openHandsAgentErrorEvent       = "AgentErrorEvent"
	openHandsUserRejectObservation = "UserRejectObservation"
)

// OpenHandsSnapshot computes synthetic file metadata for an
// OpenHands conversation directory by hashing the relevant
// metadata of base_state.json, TASKS.json, and events/*.json.
func OpenHandsSnapshot(path string) (parser.FileInfo, error) {
	sessionDir, err := normalizeOpenHandsSessionPath(path)
	if err != nil {
		return parser.FileInfo{}, err
	}

	rootInfo, err := os.Stat(sessionDir)
	if err != nil {
		return parser.FileInfo{}, fmt.Errorf("stat %s: %w", sessionDir, err)
	}

	var (
		totalSize int64
		maxMtime  = rootInfo.ModTime().UnixNano()
		manifest  []string
	)

	addFile := func(rel string) error {
		full := filepath.Join(sessionDir, rel)
		info, err := os.Stat(full)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		mtime := info.ModTime().UnixNano()
		totalSize += info.Size()
		if mtime > maxMtime {
			maxMtime = mtime
		}
		manifest = append(manifest, fmt.Sprintf(
			"%s:%d:%d:%x", rel, info.Size(), mtime, sum,
		))
		return nil
	}

	for _, rel := range []string{
		"base_state.json",
		"TASKS.json",
	} {
		if err := addFile(rel); err != nil {
			return parser.FileInfo{}, fmt.Errorf(
				"stat %s: %w", filepath.Join(sessionDir, rel), err,
			)
		}
	}

	eventsDir := filepath.Join(sessionDir, "events")
	eventEntries, err := os.ReadDir(eventsDir)
	if err != nil {
		return parser.FileInfo{}, fmt.Errorf("read %s: %w", eventsDir, err)
	}
	for _, entry := range eventEntries {
		if entry.IsDir() ||
			!strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := addFile(filepath.Join(
			"events", entry.Name(),
		)); err != nil {
			return parser.FileInfo{}, fmt.Errorf(
				"stat %s: %w",
				filepath.Join(eventsDir, entry.Name()), err,
			)
		}
	}

	// Nested subagents inherit parent ID and fallback cwd from enclosing
	// parent base_state.json files; fold ancestor base_state.json content
	// into the fingerprint so backfilling, editing, or removing older
	// ancestor metadata always refreshes descendants.
	for depth, cur := 1, sessionDir; filepath.Base(filepath.Dir(cur)) == "subagents"; depth++ {
		parentDir := filepath.Dir(filepath.Dir(cur))
		parentBase := filepath.Join(parentDir, "base_state.json")
		if info, err := os.Stat(parentBase); err == nil && !info.IsDir() {
			mtime := info.ModTime().UnixNano()
			if mtime > maxMtime {
				maxMtime = mtime
			}
			data, _ := os.ReadFile(parentBase)
			sum := sha256.Sum256(data)
			manifest = append(manifest, fmt.Sprintf(
				"ancestor%d/base_state.json:%d:%d:%x", depth, info.Size(), mtime, sum,
			))
		} else {
			manifest = append(manifest, fmt.Sprintf("ancestor%d/base_state.json:absent", depth))
		}
		cur = parentDir
	}

	h := sha256.New()
	for _, line := range manifest {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}

	return parser.FileInfo{
		Path:  sessionDir,
		Size:  totalSize,
		Mtime: maxMtime,
		Hash:  hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// parseSession parses a single OpenHands CLI conversation
// directory into a session and messages.
func (p *openHandsProvider) parseSession(
	ctx context.Context,
	path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	sessionDir, err := normalizeOpenHandsSessionPath(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	snapshot, err := OpenHandsSnapshot(sessionDir)
	if err != nil {
		return nil, nil, err
	}

	baseState := readOpenHandsJSON(filepath.Join(
		sessionDir, "base_state.json",
	))
	sessionID := baseState.Get("id").Str
	if sessionID == "" {
		sessionID = normalizeOpenHandsSessionID(
			filepath.Base(sessionDir),
		)
	}

	model := baseState.Get("agent.llm.model").Str
	cwd := openHandsBaseStateCwd(baseState)

	eventEntries, err := os.ReadDir(
		filepath.Join(sessionDir, "events"),
	)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"read %s: %w",
			filepath.Join(sessionDir, "events"), err,
		)
	}

	var (
		messages      []parser.ParsedMessage
		firstMessage  string
		startedAt     time.Time
		endedAt       time.Time
		ordinal       int
		realUserCount int
	)

	for _, entry := range eventEntries {
		if entry.IsDir() ||
			!strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		eventPath := filepath.Join(
			sessionDir, "events", entry.Name(),
		)
		data, err := os.ReadFile(eventPath)
		if err != nil {
			return nil, nil, fmt.Errorf(
				"read %s: %w", eventPath, err,
			)
		}
		if !gjson.ValidBytes(data) {
			return nil, nil, fmt.Errorf(
				"invalid JSON in %s", eventPath,
			)
		}

		ev := gjson.ParseBytes(data)
		ts := parser.ParseHermesTimestamp(
			ev.Get("timestamp").Str,
		)
		if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if ts.After(endedAt) {
				endedAt = ts
			}
		}

		var (
			msg        parser.ParsedMessage
			ok         bool
			discovered string
		)
		switch ev.Get("kind").Str {
		case openHandsMessageEvent:
			msg, ok, discovered = parseOpenHandsMessageEvent(
				ctx, ev, ordinal, model, ts,
			)
			if ok && msg.Role == parser.RoleUser &&
				strings.TrimSpace(msg.Content) != "" {
				realUserCount++
				if firstMessage == "" {
					firstMessage = parser.Truncate(
						strings.ReplaceAll(
							msg.Content, "\n", " ",
						),
						300,
					)
				}
			}
		case openHandsActionEvent:
			msg, ok, discovered = parseOpenHandsActionEvent(
				ctx, ev, ordinal, model, ts,
			)
		case openHandsObservationEvent, openHandsAgentErrorEvent, openHandsUserRejectObservation:
			msg, ok, discovered = parseOpenHandsObservationEvent(
				ev, ordinal, ts,
			)
		}
		if !ok {
			continue
		}
		if cwd == "" && discovered != "" {
			cwd = discovered
		}

		messages = append(messages, msg)
		ordinal++
	}

	if len(messages) == 0 {
		return nil, nil, nil
	}

	var parentSessionID string
	var relationshipType parser.RelationshipType
	for cur := sessionDir; filepath.Base(filepath.Dir(cur)) == "subagents"; {
		parentDir := filepath.Dir(filepath.Dir(cur))
		parentBase := readOpenHandsJSON(filepath.Join(parentDir, "base_state.json"))
		if parentSessionID == "" {
			parentID := parentBase.Get("id").Str
			if parentID == "" {
				parentID = normalizeOpenHandsSessionID(filepath.Base(parentDir))
			}
			if parentID != "" && parentID != sessionID {
				parentSessionID = "openhands:" + parentID
				relationshipType = parser.RelSubagent
			}
		}
		if cwd == "" {
			cwd = openHandsBaseStateCwd(parentBase)
		}
		if parentSessionID != "" && cwd != "" {
			break
		}
		cur = parentDir
	}

	project := ""
	if cwd != "" {
		project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	}
	if project == "" {
		project = "openhands"
	}

	sess := &parser.ParsedSession{
		ID:               "openhands:" + sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentOpenHands,
		ParentSessionID:  parentSessionID,
		RelationshipType: relationshipType,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: realUserCount,
		File:             snapshot,
	}
	return sess, messages, nil
}

func parseOpenHandsMessageEvent(
	ctx context.Context,
	ev gjson.Result,
	ordinal int,
	model string,
	ts time.Time,
) (parser.ParsedMessage, bool, string) {
	llmMessage := ev.Get("llm_message")
	role := parser.RoleType(llmMessage.Get("role").Str)
	if role != parser.RoleUser && role != parser.RoleAssistant {
		return parser.ParsedMessage{}, false, ""
	}

	content, thinking, dialogue, blockThinking, _, toolCalls, toolResults := parser.ExtractTextContent(ctx, llmMessage.Get("content"))
	eventThinking := openHandsThinkingText(ev)
	content, hasThinking := openHandsAppendThinking(
		content, eventThinking,
	)
	content = strings.TrimSpace(content)
	if content == "" &&
		len(toolCalls) == 0 &&
		len(toolResults) == 0 {
		return parser.ParsedMessage{}, false, ""
	}

	msg := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		DialogueText:  new(strings.TrimSpace(dialogue)),
		ThinkingText:  parser.JoinNonEmpty(thinking, eventThinking),
		Timestamp:     ts,
		HasThinking:   hasThinking || blockThinking,
		HasToolUse:    len(toolCalls) > 0,
		ContentLength: len(content),
		ToolCalls:     toolCalls,
		ToolResults:   toolResults,
	}
	if role == parser.RoleAssistant {
		msg.Model = model
	}
	return msg, true, ""
}

func parseOpenHandsActionEvent(
	ctx context.Context,
	ev gjson.Result,
	ordinal int,
	model string,
	ts time.Time,
) (parser.ParsedMessage, bool, string) {
	toolName := ev.Get("tool_name").Str
	if toolName == "" {
		toolName = ev.Get("tool_call.name").Str
	}
	if toolName == "" {
		return parser.ParsedMessage{}, false, ""
	}

	action := ev.Get("action")
	inputJSON := strings.TrimSpace(
		ev.Get("tool_call.arguments").Str,
	)
	if inputJSON == "" {
		inputJSON = action.Raw
	}

	content, thinking, dialogue, blockThinking, _, _, _ := parser.ExtractTextContent(ctx, ev.Get("thought"))
	rendering := parser.FormatOpenHandsAction(
		toolName, action, ev.Get("summary").Str,
	)
	content = joinOpenHandsParts(content, rendering)
	eventThinking := openHandsThinkingText(ev)
	content, hasThinking := openHandsAppendThinking(
		content, eventThinking,
	)
	content = strings.TrimSpace(content)
	if content == "" {
		return parser.ParsedMessage{}, false, ""
	}

	msg := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          parser.RoleAssistant,
		Content:       content,
		DialogueText:  new(strings.TrimSpace(dialogue)),
		ThinkingText:  parser.JoinNonEmpty(thinking, eventThinking),
		Timestamp:     ts,
		HasThinking:   hasThinking || blockThinking,
		HasToolUse:    true,
		ContentLength: len(content),
		Model:         model,
		ToolCalls: []parser.ParsedToolCall{{
			ToolUseID: ev.Get("tool_call_id").Str,
			ToolName:  toolName,
			Category:  openHandsToolCategory(toolName, action),
			InputJSON: inputJSON,
			Rendering: strings.TrimSpace(rendering),
		}},
	}
	return msg, true, openHandsActionCwd(toolName, action)
}

func parseOpenHandsObservationEvent(
	ev gjson.Result,
	ordinal int,
	ts time.Time,
) (parser.ParsedMessage, bool, string) {
	observation := ev.Get("observation")
	var raw, display, status, source string
	switch ev.Get("kind").Str {
	case openHandsAgentErrorEvent:
		display, status, source = ev.Get("error").Str, "errored", openHandsAgentErrorEvent
		if ev.Get("cancelled").Bool() {
			status = "cancelled"
		}
	case openHandsUserRejectObservation:
		display, status, source = ev.Get("rejection_reason").Str, "denied", openHandsUserRejectObservation
	default:
		raw, display = openHandsObservationContent(observation)
		display = strings.TrimSpace(display)
	}
	workingDir := observation.Get(
		"metadata.working_dir",
	).Str

	toolUseID := ev.Get("tool_call_id").Str
	if toolUseID == "" {
		if display == "" {
			return parser.ParsedMessage{}, false, ""
		}
		return parser.ParsedMessage{
			Ordinal:       ordinal,
			Role:          parser.RoleUser,
			Content:       display,
			SourceSubtype: parser.SourceSubtypeToolResult,
			Timestamp:     ts,
			ContentLength: len(display),
		}, true, workingDir
	}

	if raw == "" {
		raw = stringutil.QuoteJSON(display)
	}
	contentLength := len(display)
	if contentLength == 0 {
		contentLength = parser.ToolResultContentLength(
			gjson.Parse(raw),
		)
	}

	return parser.ParsedMessage{
		Ordinal:   ordinal,
		Role:      parser.RoleUser,
		Timestamp: ts,
		ToolResults: []parser.ParsedToolResult{{
			ToolUseID:     toolUseID,
			Source:        source,
			Status:        status,
			ContentLength: contentLength,
			ContentRaw:    raw,
		}},
	}, true, workingDir
}

func openHandsBaseStateCwd(base gjson.Result) string {
	for _, path := range []string{
		"workspace.cwd",
		"workspace.path",
		"workspace.mount_path",
		"workspace.root",
		"workspace.repo_path",
		"workspace.repo_root",
		"workspace.working_dir",
	} {
		if value := strings.TrimSpace(
			base.Get(path).Str,
		); value != "" {
			return value
		}
	}
	return ""
}

func openHandsAppendThinking(
	content, thinking string,
) (string, bool) {
	if thinking == "" {
		return content, false
	}
	block := "[Thinking]\n" + thinking + "\n[/Thinking]"
	if strings.TrimSpace(content) == "" {
		return block, true
	}
	return content + "\n" + block, true
}

func openHandsThinkingText(ev gjson.Result) string {
	var parts []string
	ev.Get("thinking_blocks").ForEach(func(_, block gjson.Result) bool {
		if t := strings.TrimSpace(
			block.Get("thinking").Str,
		); t != "" {
			parts = append(parts, t)
		}
		return true
	})
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n")
	}
	return strings.TrimSpace(
		ev.Get("reasoning_content").Str,
	)
}

func openHandsToolCategory(
	toolName string, action gjson.Result,
) string {
	switch toolName {
	case "file_editor":
		switch action.Get("command").Str {
		case "view":
			return "Read"
		case "create", "write":
			return "Write"
		case "str_replace", "insert", "append", "edit":
			return "Edit"
		default:
			return "Tool"
		}
	case "delegate":
		return "Task"
	case "task_tracker":
		return "Tool"
	}
	return parser.NormalizeToolCategory(toolName)
}

func openHandsObservationContent(
	observation gjson.Result,
) (string, string) {
	content := observation.Get("content")
	if content.Exists() {
		raw := content.Raw
		return raw, parser.DecodeContent(raw)
	}

	parts := []string{}
	if cmd := observation.Get("command").Str; cmd != "" {
		parts = append(parts, cmd)
	}
	if detail := observation.Get("detail").Str; detail != "" {
		parts = append(parts, detail)
	}
	display := strings.TrimSpace(strings.Join(parts, "\n"))
	if display == "" {
		display = strings.TrimSpace(observation.Raw)
	}
	if display == "" {
		return "", ""
	}
	return stringutil.QuoteJSON(display), display
}

func openHandsActionCwd(
	toolName string, action gjson.Result,
) string {
	if toolName != "file_editor" {
		return ""
	}
	path := strings.TrimSpace(action.Get("path").Str)
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Dir(path)
}

func joinOpenHandsParts(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "\n")
}

func readOpenHandsJSON(path string) gjson.Result {
	data, err := os.ReadFile(path)
	if err != nil || !gjson.ValidBytes(data) {
		return gjson.Result{}
	}
	return gjson.ParseBytes(data)
}

func normalizeOpenHandsSessionPath(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return path, nil
	}
	name := filepath.Base(path)
	switch name {
	case "base_state.json", "TASKS.json":
		return filepath.Dir(path), nil
	}
	if filepath.Base(filepath.Dir(path)) == "events" {
		return filepath.Dir(filepath.Dir(path)), nil
	}
	return "", fmt.Errorf("openhands path is not a session dir: %s", path)
}

func isOpenHandsSessionDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	eventsDir := filepath.Join(path, "events")
	eventsInfo, err := os.Stat(eventsDir)
	if err != nil || eventsInfo == nil {
		return false
	}
	return eventsInfo.IsDir()
}

func normalizeOpenHandsSessionID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) != 32 || !isHexString(id) {
		return id
	}
	return fmt.Sprintf(
		"%s-%s-%s-%s-%s",
		id[0:8], id[8:12], id[12:16], id[16:20], id[20:32],
	)
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}
