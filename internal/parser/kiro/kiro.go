package kiro

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// Kiro JSONL message kinds.
const (
	kiroKindPrompt    = "Prompt"
	kiroKindAssistant = "AssistantMessage"
	kiroKindToolRes   = "ToolResults"
)

// kiroMeta holds fields from the companion .json metadata file.
type kiroMeta struct {
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// discoverLegacyJSONL finds all .jsonl session files under a Kiro
// CLI sessions directory. Layout:
// <sessionsDir>/<uuid>.jsonl  (with companion <uuid>.json)
func (s kiroSourceSet) discoverLegacyJSONL(sessionsDir string) ([]parser.DiscoveredFile, error) {
	var files []parser.DiscoveredFile
	for _, dir := range []string{sessionsDir, filepath.Join(sessionsDir, "cli")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("read Kiro legacy directory %s: %w", dir, err)
			}
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(dir, e.Name())
			if _, err := loadKiroMetaStrict(path); err != nil {
				return nil, err
			}
			regular, err := kiroRegularFileUnderRootChecked(sessionsDir, path)
			if err != nil {
				return nil, fmt.Errorf("probe Kiro legacy transcript %s: %w", path, err)
			}
			if regular {
				files = append(files, parser.DiscoveredFile{Path: path, Agent: parser.AgentKiro})
			}
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files, nil
}

// legacySourceFile locates a legacy Kiro JSONL session file by its raw
// session ID (without the "kiro:" prefix).
func (s kiroSourceSet) legacySourceFile(sessionsDir, rawID string) string {
	if sessionsDir == "" || !parser.IsValidSessionID(rawID) {
		return ""
	}
	for _, dir := range []string{sessionsDir, filepath.Join(sessionsDir, "cli")} {
		candidate := filepath.Join(dir, rawID+".jsonl")
		if _, err := os.Stat(candidate); err == nil && kiroRegularFileUnderRoot(sessionsDir, candidate) {
			return candidate
		}
	}
	return ""
}

// KiroSessionIDFromPath returns the logical raw session ID for a
// legacy JSONL-backed Kiro session, preferring companion metadata
// when present because the filename is only a storage detail.
func KiroSessionIDFromPath(jsonlPath string) string {
	if meta := loadKiroMeta(jsonlPath); meta != nil &&
		meta.SessionID != "" {
		return meta.SessionID
	}
	return strings.TrimSuffix(filepath.Base(jsonlPath), ".jsonl")
}

// loadKiroMeta reads the companion .json metadata file for a
// session JSONL file.
func loadKiroMeta(jsonlPath string) *kiroMeta {
	meta, _ := loadKiroMetaStrict(jsonlPath)
	return meta
}

func loadKiroMetaStrict(jsonlPath string) (*kiroMeta, error) {
	jsonPath := strings.TrimSuffix(jsonlPath, ".jsonl") + ".json"
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read Kiro legacy metadata %s: %w", jsonPath, err)
	}
	var m kiroMeta
	if err := json.Unmarshal(data, &m, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, fmt.Errorf("decode Kiro legacy metadata %s: %w", jsonPath, err)
	}
	return &m, nil
}

// parseLegacySessionContext parses a Kiro CLI session from its JSONL file.
// Returns (nil, nil, nil) if the file doesn't exist or contains
// no user/assistant messages.
func (p *kiroProvider) parseLegacySessionContext(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	var messages []parser.ParsedMessage
	var firstMessage string
	ordinal := 0

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}

		kind := gjson.Get(line, "kind").Str
		data := gjson.Get(line, "data")

		switch kind {
		case kiroKindPrompt:
			content := kiroExtractText(data)
			if content == "" {
				continue
			}
			if firstMessage == "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(content, "\n", " "), 300,
				)
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       content,
				ContentLength: len(content),
			})
			ordinal++

		case kiroKindAssistant:
			text, toolCalls := kiroExtractAssistant(data)
			hasToolUse := len(toolCalls) > 0

			displayContent := text
			if hasToolUse && text == "" {
				displayContent = kiroFormatToolCalls(toolCalls)
			}
			if displayContent == "" && !hasToolUse {
				continue
			}

			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleAssistant,
				Content:       displayContent,
				ContentLength: len(displayContent),
				HasToolUse:    hasToolUse,
				ToolCalls:     toolCalls,
			})
			ordinal++

		case kiroKindToolRes:
			results := kiroExtractToolResults(data)
			if len(results) == 0 {
				continue
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:     ordinal,
				Role:        parser.RoleUser,
				ToolResults: results,
			})
			ordinal++
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil,
			fmt.Errorf("reading kiro %s: %w", path, err)
	}

	// Require at least one message with content.
	hasContent := false
	for _, m := range messages {
		if m.Content != "" {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return nil, nil, nil
	}

	// Extract metadata from companion .json file.
	meta, err := loadKiroMetaStrict(path)
	if err != nil {
		return nil, nil, err
	}

	sessionID := strings.TrimSuffix(
		filepath.Base(path), ".jsonl",
	)

	var project, cwd, sessionName string
	var startedAt, endedAt time.Time

	if meta != nil {
		if meta.SessionID != "" {
			sessionID = meta.SessionID
		}
		cwd = meta.Cwd
		if cwd != "" {
			project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		}
		sessionName = strings.TrimSpace(meta.Title)
		if firstMessage == "" {
			firstMessage = sessionName
		}
		startedAt = parser.ParseTimestamp(meta.CreatedAt)
		endedAt = parser.ParseTimestamp(meta.UpdatedAt)
	}

	if project == "" {
		project = "unknown"
	}

	sessionID = "kiro:" + sessionID

	userCount := 0
	for _, m := range messages {
		if m.Role == parser.RoleUser && m.Content != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		MalformedLines:   lr.SkippedLines(),
		ID:               sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentKiro,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	return sess, messages, nil
}

type kiroCurrentMeta struct {
	Title          string   `json:"title"`
	CreatedAt      string   `json:"createdAt"`
	LastModifiedAt string   `json:"lastModifiedAt"`
	WorkspacePaths []string `json:"workspacePaths"`
}

func (m kiroCurrentMeta) cwd() string {
	if len(m.WorkspacePaths) > 0 {
		return m.WorkspacePaths[0]
	}
	return ""
}

// readKiroCurrentMeta reads the session.json beside a session transcript. A
// session without one has empty metadata.
func readKiroCurrentMeta(roots []string, transcript string) (kiroCurrentMeta, error) {
	meta := kiroCurrentMeta{}
	sidecar, ok := kiroCurrentSidecarPath(roots, transcript)
	if !ok {
		return meta, nil
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		return meta, fmt.Errorf("read Kiro current metadata %s: %w", sidecar, err)
	}
	if err := json.Unmarshal(data, &meta, jsontext.AllowInvalidUTF8(true)); err != nil {
		return meta, fmt.Errorf("decode Kiro current metadata %s: %w", sidecar, err)
	}
	return meta, nil
}

// kiroSubagentToolName is the Task tool name recorded for a kiro-cli
// subagent spawn. kiro-cli writes the spawn as sub_agent_start and
// sub_agent_complete records instead of a tool_call/tool_result pair.
const kiroSubagentToolName = "invoke_subagent"

// kiroSubagentInput is the Task tool input recorded for a subagent spawn,
// using the field names the session viewer reads for Task calls.
type kiroSubagentInput struct {
	SubagentType string `json:"subagent_type,omitempty"`
	Description  string `json:"description,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
}

// isKiroSubagentID reports whether id can name a subagent session. A
// subagent is stored as kiro:<id> beside top-level sessions, so an ID shaped
// like a session directory (sess_<id>) is rejected: it would collide with
// that session.
func isKiroSubagentID(id string) bool {
	return parser.IsValidSessionID(id) && !isKiroCurrentSessionDir(id)
}

// parseCurrentSessionContext parses a session's messages.jsonl or one of its
// subagent transcripts. A subagent takes its project and working directory
// from its session's session.json and is linked to that session; the
// subagent linker re-parents a nested subagent onto the subagent whose Task
// call spawned it.
func (p *kiroProvider) parseCurrentSessionContext(
	ctx context.Context, src kiroSource, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	path, sessionID := src.Path, src.SessionID
	sessionTranscript, parentSessionID := path, ""
	if src.Kind == kiroSourceSubagentJSONL {
		transcript, sessionDir, ok := kiroSubagentPathUnderRoot(src.Root, path)
		if !ok {
			return nil, nil, fmt.Errorf("kiro subagent transcript outside a session: %s", path)
		}
		sessionTranscript, parentSessionID = transcript, "kiro:"+sessionDir
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	var messages []parser.ParsedMessage
	firstMessage := ""
	ordinal := 0
	var earliestMessage, latestMessage time.Time
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}
		payload := gjson.Get(line, "payload")
		timestamp := kiroCurrentMessageTimestamp(gjson.Get(line, "timestamp"))
		typ := payload.Get("type").Str
		content := strings.TrimSpace(payload.Get("content").Str)
		accepted := false
		switch typ {
		case "user", "assistant":
			if content == "" {
				continue
			}
			role := parser.RoleUser
			if typ == "assistant" {
				role = parser.RoleAssistant
			}
			if role == parser.RoleUser && firstMessage == "" {
				firstMessage = parser.Truncate(strings.ReplaceAll(content, "\n", " "), 300)
			}
			messages = append(messages, parser.ParsedMessage{Ordinal: ordinal, Role: role, Content: content, Timestamp: timestamp, ContentLength: len(content), Model: payload.Get("reasoningModelId").Str})
			accepted = true
			ordinal++
		case "tool_call":
			name, id := payload.Get("toolName").Str, payload.Get("toolCallId").Str
			if name == "" || id == "" {
				continue
			}
			call := parser.ParsedToolCall{ToolUseID: id, ToolName: name, Category: parser.NormalizeToolCategory(name), InputJSON: payload.Get("args").Raw}
			display := kiroFormatToolCalls([]parser.ParsedToolCall{call})
			messages = append(messages, parser.ParsedMessage{Ordinal: ordinal, Role: parser.RoleAssistant, Content: display, Timestamp: timestamp, ContentLength: len(display), HasToolUse: true, ToolCalls: []parser.ParsedToolCall{call}})
			accepted = true
			ordinal++
		case "tool_result":
			id := payload.Get("toolCallId").Str
			if id == "" {
				continue
			}
			raw := payload.Get("content").Raw
			result := parser.ParsedToolResult{ToolUseID: id, ContentRaw: raw, ContentLength: len(raw)}
			if payload.Get("success").Type == gjson.False {
				result.Source, result.Status = "tool_result", "errored"
			}
			messages = append(messages, parser.ParsedMessage{Ordinal: ordinal, Role: parser.RoleUser, Timestamp: timestamp, ToolResults: []parser.ParsedToolResult{result}})
			accepted = true
			ordinal++
		case "sub_agent_start":
			// Record ids repeat in real kiro-cli output, so the subagent's
			// session ID is the only reliable key pairing start, complete,
			// and the subagent's own transcript.
			subID := payload.Get("subSessionId").Str
			if !isKiroSubagentID(subID) {
				continue
			}
			input, err := json.Marshal(kiroSubagentInput{SubagentType: payload.Get("subAgentName").Str, Description: payload.Get("explanation").Str, Prompt: payload.Get("prompt").Str})
			if err != nil {
				return nil, nil, fmt.Errorf("encode Kiro subagent input in %s: %w", path, err)
			}
			call := parser.ParsedToolCall{ToolUseID: subID, ToolName: kiroSubagentToolName, Category: parser.NormalizeToolCategory(kiroSubagentToolName), InputJSON: string(input), SubagentSessionID: "kiro:" + subID}
			display := kiroFormatToolCalls([]parser.ParsedToolCall{call})
			messages = append(messages, parser.ParsedMessage{Ordinal: ordinal, Role: parser.RoleAssistant, Content: display, Timestamp: timestamp, ContentLength: len(display), HasToolUse: true, ToolCalls: []parser.ParsedToolCall{call}})
			accepted = true
			ordinal++
		case "sub_agent_complete":
			subID := payload.Get("subSessionId").Str
			if !isKiroSubagentID(subID) {
				continue
			}
			// A failed spawn reports an errorMessage and may leave response
			// empty; any non-empty response is kept as the result.
			response := payload.Get("response")
			raw := response.Raw
			if !response.Exists() || response.Type == gjson.Null || (response.Type == gjson.String && response.Str == "") {
				if errRaw := payload.Get("errorMessage").Raw; errRaw != "" {
					raw = errRaw
				}
			}
			status := ""
			switch payload.Get("status").Str {
			case "success":
				status = "completed"
			case "error":
				status = "errored"
			}
			messages = append(messages, parser.ParsedMessage{Ordinal: ordinal, Role: parser.RoleUser, Timestamp: timestamp, ToolResults: []parser.ParsedToolResult{{ToolUseID: subID, Source: "tool_result", Status: status, ContentRaw: raw, ContentLength: len(raw)}}})
			accepted = true
			ordinal++
		}
		if accepted && !timestamp.IsZero() {
			if earliestMessage.IsZero() || timestamp.Before(earliestMessage) {
				earliestMessage = timestamp
			}
			if latestMessage.IsZero() || timestamp.After(latestMessage) {
				latestMessage = timestamp
			}
		}
	}
	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading kiro %s: %w", path, err)
	}
	if len(messages) == 0 {
		return nil, nil, nil
	}
	meta, err := readKiroCurrentMeta(p.sources.roots, sessionTranscript)
	if err != nil {
		return nil, nil, err
	}
	cwd := meta.cwd()
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = "unknown"
	}
	var startedAt, endedAt time.Time
	sessionName, relationship := meta.Title, parser.RelationshipType("")
	if parentSessionID == "" {
		startedAt, endedAt = parser.ParseTimestamp(meta.CreatedAt), parser.ParseTimestamp(meta.LastModifiedAt)
	} else {
		// session.json describes the spawning session, not the subagent.
		sessionName, relationship = "", parser.RelSubagent
	}
	if startedAt.IsZero() {
		startedAt = earliestMessage
		if startedAt.IsZero() {
			startedAt = info.ModTime()
		}
	}
	if endedAt.IsZero() {
		endedAt = latestMessage
		if endedAt.IsZero() {
			endedAt = info.ModTime()
		}
	}
	userCount := 0
	for _, msg := range messages {
		if msg.Role == parser.RoleUser && msg.Content != "" {
			userCount++
		}
	}
	return &parser.ParsedSession{ID: "kiro:" + sessionID, Project: project, Machine: machine, Agent: parser.AgentKiro, Cwd: cwd, FirstMessage: firstMessage, StartedAt: startedAt, EndedAt: endedAt, MessageCount: len(messages), UserMessageCount: userCount, SessionName: sessionName, ParentSessionID: parentSessionID, RelationshipType: relationship, MalformedLines: lr.SkippedLines(), File: parser.FileInfo{Path: path, Size: info.Size(), Mtime: info.ModTime().UnixNano()}}, messages, nil
}

func kiroCurrentMessageTimestamp(value gjson.Result) time.Time {
	if ts := parser.ParseTimestamp(value.Str); !ts.IsZero() {
		return ts
	}
	if value.Type == gjson.Number {
		millis := value.Int()
		if millis != 0 {
			return time.UnixMilli(millis).UTC()
		}
	}
	return time.Time{}
}

// kiroExtractText extracts concatenated text from a Kiro message's
// content array.
func kiroExtractText(data gjson.Result) string {
	var parts []string
	data.Get("content").ForEach(func(_, block gjson.Result) bool {
		if block.Get("kind").Str == "text" {
			if t := strings.TrimSpace(block.Get("data").Str); t != "" {
				parts = append(parts, t)
			}
		}
		return true
	})
	return strings.Join(parts, "\n\n")
}

// kiroExtractAssistant extracts text and tool calls from an
// AssistantMessage's content array.
func kiroExtractAssistant(
	data gjson.Result,
) (string, []parser.ParsedToolCall) {
	var textParts []string
	var toolCalls []parser.ParsedToolCall

	data.Get("content").ForEach(func(_, block gjson.Result) bool {
		switch block.Get("kind").Str {
		case "text":
			if t := strings.TrimSpace(block.Get("data").Str); t != "" {
				textParts = append(textParts, t)
			}
		case "toolUse":
			tu := block.Get("data")
			name := tu.Get("name").Str
			if name == "" {
				return true
			}
			inputJSON := tu.Get("input").Raw
			cat := parser.NormalizeToolCategory(name)
			displayName := name
			// Normalize kiro-cli "write" tool to Edit/Write based on command
			if name == "write" {
				cmd := tu.Get("input.command").Str
				if cmd == "strReplace" {
					displayName = "Edit"
					cat = "Edit"
				} else {
					displayName = "Write"
				}
			}
			toolCalls = append(toolCalls, parser.ParsedToolCall{
				ToolUseID: tu.Get("toolUseId").Str,
				ToolName:  displayName,
				Category:  cat,
				InputJSON: inputJSON,
			})
		}
		return true
	})

	return strings.Join(textParts, "\n\n"), toolCalls
}

// kiroExtractToolResults extracts tool results from a ToolResults
// message's content array.
func kiroExtractToolResults(
	data gjson.Result,
) []parser.ParsedToolResult {
	var results []parser.ParsedToolResult
	data.Get("content").ForEach(func(_, block gjson.Result) bool {
		if block.Get("kind").Str != "toolResult" {
			return true
		}
		tr := block.Get("data")
		toolUseID := tr.Get("toolUseId").Str
		if toolUseID == "" {
			return true
		}
		content := tr.Get("content")
		result := parser.ParsedToolResult{
			ToolUseID:     toolUseID,
			ContentLength: len(content.Raw),
			ContentRaw:    content.Raw,
		}
		// Successful results stay without a status: their output is not decoded,
		// so a completed one would count as empty.
		failed := tr.Get("status").Str == "error"
		content.ForEach(func(_, block gjson.Result) bool {
			// A command that ran is a success to Kiro, whatever its exit status.
			exit := block.Get("data.exit_status").Str
			failed = failed || exit != "" && exit != "exit status: 0"
			return true
		})
		if failed {
			result.Source, result.Status = "tool_result", "errored"
		}
		results = append(results, result)
		return true
	})
	return results
}

// kiroFormatToolCalls formats tool calls for display when there
// is no accompanying text.
func kiroFormatToolCalls(calls []parser.ParsedToolCall) string {
	var parts []string
	for _, tc := range calls {
		parts = append(parts,
			parser.FormatToolHeader(tc.Category, tc.ToolName))
	}
	return strings.Join(parts, "\n")
}
