// Package octop reads Octop conversations from its shared octop.db database.
package octop

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/parser"
)

const (
	// DBName is Octop's database file inside OCTOP_HOME.
	DBName = "octop.db"

	idPrefix = "octop:"
	project  = "octop"
)

// inlineThinking matches the reasoning some model routers return inside the
// reply text. Octop stores it unchanged and splits it out for display.
var inlineThinking = regexp.MustCompile(`(?is)<think>(.*?)</think>\s*`)

// thread is one conversation with a published history and at least one message.
type thread struct {
	id         string
	title      string
	createdAt  int64
	lastActive int64
	// publishedAt is when Octop last finished importing the history.
	publishedAt int64
	lastRowID   int64
	lastSeq     int64
	// lastMessageAt is the time of the newest message. Channel and scheduled
	// deliveries can append messages without moving lastActive.
	lastMessageAt int64
}

func (t thread) updatedAt() time.Time {
	return time.Unix(max(t.lastActive, t.lastMessageAt), 0).UTC()
}

// token changes whenever the parsed session would. Octop appends message rows,
// replaces them all with new AUTOINCREMENT ids, or publishes an import, so the
// newest row and the publish time identify the transcript.
func (t thread) token() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q|%d|%d|%d|%d|%d|%d",
		t.title, t.createdAt, t.lastActive, t.publishedAt, t.lastRowID, t.lastSeq, t.lastMessageAt))
	return hex.EncodeToString(sum[:])
}

func openDB(path string) (*sql.DB, error) {
	conn, err := parser.OpenSQLiteReadOnly(path, parser.LiveStoreBusyTimeoutMS)
	if err != nil {
		return nil, fmt.Errorf("opening Octop database %s: %w", path, err)
	}
	return conn, nil
}

// forEachThread yields threads in ascending ID order, or only threadID when it
// is set. Octop publishes a thread's messages by marking its projection ready.
// Until then the rows are absent or part of an unfinished copy.
func forEachThread(
	ctx context.Context, conn *sql.DB, threadID string, yield func(thread) error,
) error {
	// Octop releases before schema version 10 have no message table.
	var hasMessages bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'thread_messages')`,
	).Scan(&hasMessages); err != nil {
		return fmt.Errorf("inspecting Octop database: %w", err)
	}
	if !hasMessages {
		return nil
	}
	query := `
		SELECT t.thread_id, COALESCE(t.title, ''), t.created_at, t.last_active,
		       p.updated_at, m.id, m.seq, m.created_at
		  FROM threads t
		  JOIN thread_history_projection p
		    ON p.thread_id = t.thread_id AND p.status = 'ready'
		  JOIN thread_messages m
		    ON m.id = (SELECT id FROM thread_messages
		                WHERE thread_id = t.thread_id ORDER BY seq DESC LIMIT 1)`
	var args []any
	if threadID != "" {
		query += ` WHERE t.thread_id = ?`
		args = append(args, threadID)
	}
	rows, err := conn.QueryContext(ctx, query+` ORDER BY t.thread_id`, args...)
	if err != nil {
		return fmt.Errorf("listing Octop threads: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t thread
		if err := rows.Scan(&t.id, &t.title, &t.createdAt, &t.lastActive,
			&t.publishedAt, &t.lastRowID, &t.lastSeq, &t.lastMessageAt); err != nil {
			return fmt.Errorf("scanning Octop thread: %w", err)
		}
		if !parser.IsValidSessionID(t.id) {
			continue
		}
		if err := yield(t); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("listing Octop threads: %w", err)
	}
	return nil
}

func listThreads(ctx context.Context, conn *sql.DB) ([]thread, error) {
	var threads []thread
	err := forEachThread(ctx, conn, "", func(t thread) error {
		threads = append(threads, t)
		return nil
	})
	return threads, err
}

func findThread(ctx context.Context, dbPath, threadID string) (thread, bool, error) {
	conn, err := openDB(dbPath)
	if err != nil {
		return thread{}, false, err
	}
	defer conn.Close()
	return loadThread(ctx, conn, threadID)
}

func loadThread(ctx context.Context, conn *sql.DB, threadID string) (thread, bool, error) {
	var found thread
	if threadID == "" {
		return thread{}, false, nil
	}
	err := forEachThread(ctx, conn, threadID, func(t thread) error {
		found = t
		return nil
	})
	return found, found.id != "", err
}

func parseThread(
	ctx context.Context, conn *sql.DB, dbPath string, dbInfo os.FileInfo,
	t thread, machine string,
) (*parser.ParseResult, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT COALESCE(message_id, ''), role, message_json, created_at
		  FROM thread_messages
		 WHERE thread_id = ?
		 ORDER BY seq`, t.id)
	if err != nil {
		return nil, fmt.Errorf("listing Octop messages for %s: %w", t.id, err)
	}
	defer rows.Close()
	var messages []parser.ParsedMessage
	for rows.Next() {
		var id, role, raw string
		var createdAt int64
		if err := rows.Scan(&id, &role, &raw, &createdAt); err != nil {
			return nil, fmt.Errorf("scanning Octop message for %s: %w", t.id, err)
		}
		message, ok := parseMessage(ctx, id, role, raw)
		if !ok {
			continue
		}
		message.Ordinal = len(messages)
		message.SourceUUID = id
		message.Timestamp = time.Unix(createdAt, 0).UTC()
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing Octop messages for %s: %w", t.id, err)
	}
	if len(messages) == 0 {
		return nil, nil
	}

	session := parser.ParsedSession{
		ID:                 idPrefix + t.id,
		Agent:              parser.AgentOctop,
		Machine:            machine,
		Project:            project,
		SessionName:        t.title,
		SessionNamePresent: true,
		StartedAt:          time.Unix(t.createdAt, 0).UTC(),
		EndedAt:            t.updatedAt(),
		MessageCount:       len(messages),
		File: parser.FileInfo{
			Path:  parser.VirtualSourcePath(dbPath, t.id),
			Size:  dbInfo.Size(),
			Mtime: t.updatedAt().UnixNano(),
			Hash:  t.token(),
		},
	}
	for _, message := range messages {
		if message.Role != parser.RoleUser || len(message.ToolResults) > 0 {
			continue
		}
		session.UserMessageCount++
		if text, _ := parser.SplitUserImageLines(message.Content); session.FirstMessage == "" {
			session.FirstMessage = parser.Truncate(strings.ReplaceAll(text, "\n", " "), 300)
		}
	}
	if err := parser.AccumulateMessageTokenUsageContext(ctx, &session, messages); err != nil {
		return nil, err
	}
	return &parser.ParseResult{Session: session, Messages: messages}, nil
}

// parseMessage decodes one LangChain message_to_dict document.
func parseMessage(ctx context.Context, id, role, raw string) (parser.ParsedMessage, bool) {
	if !gjson.Valid(raw) {
		return parser.ParsedMessage{}, false
	}
	data := gjson.Get(raw, "data")
	switch role {
	case "human":
		return parseUserMessage(id, data)
	case "ai":
		return parseAssistantMessage(ctx, data)
	case "tool":
		return parseToolResult(data)
	default:
		return parser.ParsedMessage{}, false
	}
}

func parseUserMessage(id string, data gjson.Result) (parser.ParsedMessage, bool) {
	content := readContent(data.Get("content"))
	message := parser.ParsedMessage{
		Role:    parser.RoleUser,
		Content: strings.Join(content.text, "\n"),
	}
	// A scheduled delivery writes its own announcement as the user turn.
	if strings.HasPrefix(id, "cron:") {
		message.Role = parser.RoleSystem
		message.IsSystem = true
	}
	message.ContentLength = len(message.Content)
	// Octop stores attached images in the agent workspace, not in the database.
	images := parser.PromptImages{}
	for range content.images {
		images.Lines = append(images.Lines, parser.ImageUnavailable)
	}
	images.AppendTo(&message)
	return message, message.Content != ""
}

func parseAssistantMessage(
	ctx context.Context, data gjson.Result,
) (parser.ParsedMessage, bool) {
	content := readContent(data.Get("content"))
	var thinking, text []string
	if reasoning := strings.TrimSpace(data.Get("additional_kwargs.reasoning_content").Str); reasoning != "" {
		thinking = append(thinking, reasoning)
	}
	thinking = append(thinking, content.thinking...)
	for _, part := range content.text {
		for _, match := range inlineThinking.FindAllStringSubmatch(part, -1) {
			if inline := strings.TrimSpace(match[1]); inline != "" {
				thinking = append(thinking, inline)
			}
		}
		if visible := strings.TrimSpace(inlineThinking.ReplaceAllString(part, "")); visible != "" {
			text = append(text, visible)
		}
	}
	message := parser.ParsedMessage{
		Role:         parser.RoleAssistant,
		Model:        data.Get("response_metadata.model_name").Str,
		ThinkingText: strings.Join(thinking, "\n\n"),
		HasThinking:  len(thinking) > 0,
	}
	if message.HasThinking {
		text = append([]string{"[Thinking]\n" + message.ThinkingText + "\n[/Thinking]"}, text...)
	}
	message.Content = strings.Join(text, "\n")
	message.ContentLength = len(message.Content)
	data.Get("tool_calls").ForEach(func(_, call gjson.Result) bool {
		name, input := call.Get("name").Str, call.Get("args").Raw
		message.ToolCalls = append(message.ToolCalls, parser.ParsedToolCall{
			ToolUseID: call.Get("id").Str,
			ToolName:  name,
			Category:  toolCategory(name),
			InputJSON: input,
			SkillName: parser.InferToolSkillName(ctx, name, input),
		})
		return true
	})
	message.HasToolUse = len(message.ToolCalls) > 0
	applyUsage(&message, data.Get("usage_metadata"))
	if message.Content == "" && !message.HasToolUse {
		return parser.UsageOnlyMessage(message)
	}
	return message, true
}

func toolCategory(name string) string {
	switch name {
	case "execute":
		return "Bash"
	case "delete":
		return "Edit"
	case "ask_agent":
		return "Task"
	default:
		return parser.NormalizeToolCategory(name)
	}
}

func parseToolResult(data gjson.Result) (parser.ParsedMessage, bool) {
	content := data.Get("content")
	result := parser.ParsedToolResult{
		ToolUseID:     data.Get("tool_call_id").Str,
		Source:        "tool_result",
		ContentRaw:    content.Raw,
		ContentLength: parser.ToolResultContentLength(content),
	}
	if data.Get("status").Str == "error" {
		result.Status = "errored"
	}
	return parser.ParsedMessage{
		Role:          parser.RoleUser,
		ContentLength: result.ContentLength,
		ToolResults:   []parser.ParsedToolResult{result},
	}, result.ToolUseID != ""
}

type messageContent struct {
	text     []string
	thinking []string
	images   int
}

// readContent splits LangChain content, which is a string or a list of strings
// and typed blocks. Assistant tool_use blocks repeat data.tool_calls.
func readContent(content gjson.Result) messageContent {
	var out messageContent
	add := func(dst *[]string, value string) {
		if value = strings.TrimSpace(value); value != "" {
			*dst = append(*dst, value)
		}
	}
	if content.Type == gjson.String {
		add(&out.text, content.Str)
		return out
	}
	if !content.IsArray() {
		return out
	}
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Type == gjson.String {
			add(&out.text, block.Str)
			return true
		}
		switch block.Get("type").Str {
		case "text":
			add(&out.text, block.Get("text").Str)
		case "thinking":
			add(&out.thinking, block.Get("thinking").Str)
		case "reasoning":
			add(&out.thinking, block.Get("reasoning").Str)
		case "image", "image_url":
			out.images++
		}
		return true
	})
	return out
}

// applyUsage maps LangChain usage_metadata, whose input_tokens covers cache
// reads and writes as well as fresh input.
func applyUsage(message *parser.ParsedMessage, usage gjson.Result) {
	if !usage.IsObject() {
		return
	}
	input := int(usage.Get("input_tokens").Int())
	output := int(usage.Get("output_tokens").Int())
	cacheRead := detailTokens(usage.Get("input_token_details"), "cache_read")
	cacheWrite := detailTokens(usage.Get("input_token_details"), "cache_creation")
	encoded, err := json.Marshal(struct {
		Input      int `json:"input_tokens"`
		Output     int `json:"output_tokens"`
		Reasoning  int `json:"reasoning_tokens"`
		CacheRead  int `json:"cache_read_input_tokens"`
		CacheWrite int `json:"cache_creation_input_tokens"`
	}{
		Input:      parser.UncachedInput(input, cacheRead, cacheWrite),
		Output:     output,
		Reasoning:  detailTokens(usage.Get("output_token_details"), "reasoning"),
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
	}, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return
	}
	message.TokenUsage = jsontext.Value(encoded)
	message.ContextTokens = input
	message.OutputTokens = output
	message.HasContextTokens = true
	message.HasOutputTokens = true
	message.TokenPresenceKnown = true
}

// detailTokens sums a token subdivision. LangChain prefixes the key with the
// service tier for priority and flex requests, as in "priority_cache_read".
func detailTokens(details gjson.Result, name string) int {
	var total int64
	details.ForEach(func(key, value gjson.Result) bool {
		if key.Str == name || strings.HasSuffix(key.Str, "_"+name) {
			total += value.Int()
		}
		return true
	})
	return int(total)
}
