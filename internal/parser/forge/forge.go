package forge

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/stringutil"
)

// ForgeDBFilename is the Forge session store filename inside its data dir.
const ForgeDBFilename = ".forge.db"

// ForgeSessionMeta is lightweight metadata for a session,
// used to detect changes without parsing messages.
type ForgeSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
}

// forgeDBPath returns the Forge SQLite database path when present.
func forgeDBPath(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, ForgeDBFilename)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	return path
}

// ListForgeSessionMeta returns lightweight metadata for all
// conversations without parsing message bodies. Used by the sync
// engine to detect which sessions have changed.
func ListForgeSessionMeta(dbPath string) ([]ForgeSessionMeta, error) {
	var metas []ForgeSessionMeta
	err := ForEachForgeSessionMeta(
		context.Background(), dbPath, false,
		func(meta ForgeSessionMeta) error {
			metas = append(metas, meta)
			return nil
		},
	)
	return metas, err
}

func ForEachForgeSessionMeta(
	ctx context.Context, dbPath string, stableSnapshot bool, yield func(ForgeSessionMeta) error,
) error {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}

	db, err := openForgeDB(dbPath, stableSnapshot)
	if err != nil {
		return err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `
		SELECT conversation_id,
		       COALESCE(updated_at, created_at)
		FROM conversations
		WHERE context IS NOT NULL
	`)
	if err != nil {
		return fmt.Errorf("listing forge conversations: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var updatedAt string
		if err := rows.Scan(&id, &updatedAt); err != nil {
			return fmt.Errorf("scanning forge session meta: %w", err)
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(ForgeSessionMeta{
			SessionID:   id,
			VirtualPath: parser.VirtualSourcePath(dbPath, id),
			FileMtime:   parseForgeTimestamp(updatedAt).UnixNano(),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func forgeSessionMeta(
	ctx context.Context, dbPath, sessionID string, stableSnapshot bool,
) (ForgeSessionMeta, bool, error) {
	db, err := openForgeDB(dbPath, stableSnapshot)
	if err != nil {
		return ForgeSessionMeta{}, false, err
	}
	defer db.Close()
	var updatedAt string
	err = db.QueryRowContext(ctx, `
		SELECT COALESCE(updated_at, created_at)
		FROM conversations
		WHERE conversation_id = ? AND context IS NOT NULL
	`, sessionID).Scan(&updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ForgeSessionMeta{}, false, nil
	}
	if err != nil {
		return ForgeSessionMeta{}, false, err
	}
	return ForgeSessionMeta{
		SessionID: sessionID, VirtualPath: parser.VirtualSourcePath(dbPath, sessionID),
		FileMtime: parseForgeTimestamp(updatedAt).UnixNano(),
	}, true, nil
}

// parseForgeSession parses a single conversation by ID from the Forge database.
func parseForgeSession(
	ctx context.Context, dbPath, conversationID, machine string, stableSnapshot bool,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("forge db not found: %s", dbPath)
	}

	db, err := openForgeDB(dbPath, stableSnapshot)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	c, err := loadOneForgeConversation(ctx, db, conversationID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading forge conversation %s: %w", conversationID, err)
	}
	return buildForgeSession(ctx, c, dbPath, machine)
}

func openForgeDB(dbPath string, stableSnapshot bool) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{
		StableSnapshot: stableSnapshot,
		BusyTimeoutMS:  3000,
	})
	if err != nil {
		return nil, fmt.Errorf("opening forge db %s: %w", dbPath, err)
	}
	return db, nil
}

type forgeConversationRow struct {
	id        string
	title     string
	context   string
	createdAt string
	updatedAt string
	metrics   string
}

func loadOneForgeConversation(
	ctx context.Context, db *sql.DB, conversationID string,
) (forgeConversationRow, error) {
	row := db.QueryRowContext(ctx, `
		SELECT conversation_id,
		       COALESCE(title, ''),
		       COALESCE(context, ''),
		       created_at,
		       COALESCE(updated_at, created_at),
		       COALESCE(metrics, '')
		FROM conversations
		WHERE conversation_id = ?
	`, conversationID)

	var c forgeConversationRow
	err := row.Scan(&c.id, &c.title, &c.context, &c.createdAt, &c.updatedAt, &c.metrics)
	return c, err
}

func buildForgeSession(
	ctx context.Context, c forgeConversationRow, dbPath, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	root := gjson.Parse(c.context)
	messagesRoot := root.Get("messages")
	if !messagesRoot.IsArray() {
		return nil, nil, nil
	}

	var (
		messages      []parser.ParsedMessage
		ordinal       int
		realUserCount int
		firstMsg      string
		cwd           string
		usageErr      error
	)

	messagesRoot.ForEach(func(_, item gjson.Result) bool {
		if cwd == "" {
			cwd = extractForgeCurrentWorkingDirectory(item)
		}

		textMsg := item.Get("message.text")
		if textMsg.Exists() {
			role := strings.ToLower(textMsg.Get("role").Str)
			model := textMsg.Get("model").Str
			ts := parser.ParseTimestamp(textMsg.Get("timestamp").Str)
			usageRaw, ctxTokens, outTokens, hasCtx, hasOut, err := forgeUsageJSON(item.Get("usage"))
			if err != nil {
				usageErr = err
				return false
			}

			switch role {
			case "system":
				return true
			case "user":
				content := strings.TrimSpace(textMsg.Get("content").Str)
				if content == "" {
					content = strings.TrimSpace(textMsg.Get("raw_content.Text").Str)
				}
				if content == "" {
					return true
				}
				if isForgeSummary(content, textMsg) {
					msg := parser.CompactBoundary(content, ts)
					msg.Ordinal = ordinal
					msg.Role = parser.RoleSystem
					msg.Model = model
					// The usage adds up the replaced messages, so its input is
					// not the size of any context.
					msg.TokenUsage, msg.OutputTokens, msg.HasOutputTokens = usageRaw, outTokens, hasOut
					msg.TokenPresenceKnown = hasCtx || hasOut
					messages = append(messages, msg)
					ordinal++
					return true
				}
				if firstMsg == "" {
					firstMsg = parser.Truncate(strings.ReplaceAll(content, "\n", " "), 300)
				}
				messages = append(messages, parser.ParsedMessage{
					Ordinal:            ordinal,
					Role:               parser.RoleUser,
					Content:            content,
					Timestamp:          ts,
					ContentLength:      len(content),
					Model:              model,
					TokenUsage:         usageRaw,
					ContextTokens:      ctxTokens,
					OutputTokens:       outTokens,
					HasContextTokens:   hasCtx,
					HasOutputTokens:    hasOut,
					TokenPresenceKnown: hasCtx || hasOut,
				})
				ordinal++
				realUserCount++
			case "assistant":
				body := strings.TrimSpace(textMsg.Get("content").Str)
				if body == "" {
					body = strings.TrimSpace(textMsg.Get("raw_content.Text").Str)
				}
				thinking := collectForgeReasoning(textMsg.Get("reasoning_details"))
				hasThinking := thinking != ""
				toolCalls := collectForgeToolCalls(textMsg.Get("tool_calls"))
				display := body
				if hasThinking {
					display = "[Thinking]\n" + thinking + "\n[/Thinking]"
					if body != "" {
						display += "\n" + body
					}
				}
				msg := parser.ParsedMessage{
					Ordinal:            ordinal,
					Role:               parser.RoleAssistant,
					Content:            display,
					ThinkingText:       thinking,
					Timestamp:          ts,
					HasThinking:        hasThinking,
					HasToolUse:         len(toolCalls) > 0,
					ContentLength:      len(body) + len(thinking),
					ToolCalls:          toolCalls,
					Model:              model,
					TokenUsage:         usageRaw,
					ContextTokens:      ctxTokens,
					OutputTokens:       outTokens,
					HasContextTokens:   hasCtx,
					HasOutputTokens:    hasOut,
					TokenPresenceKnown: hasCtx || hasOut,
				}
				if display == "" && len(toolCalls) == 0 {
					var ok bool
					if msg, ok = parser.UsageOnlyMessage(msg); !ok {
						return true
					}
				}
				messages = append(messages, msg)
				ordinal++
			}
			return true
		}

		toolMsg := item.Get("message.tool")
		if toolMsg.Exists() {
			callID := toolMsg.Get("call_id").Str
			if callID == "" {
				return true
			}
			content := forgeToolOutputText(toolMsg.Get("output"))
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       "",
				ContentLength: len(content),
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID:     callID,
					ContentLength: len(content),
					ContentRaw:    stringutil.QuoteJSON(content),
				}},
			})
			ordinal++
		}
		return true
	})
	if usageErr != nil {
		return nil, nil, usageErr
	}

	if len(messages) == 0 {
		return nil, nil, nil
	}
	nameForgeSummaryModels(messages)

	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	startedAt := parseForgeTimestamp(c.createdAt)
	endedAt := parseForgeTimestamp(c.updatedAt)
	if endedAt.IsZero() {
		endedAt = startedAt
	}

	fileInfo := parser.FileInfo{
		Path:  parser.VirtualSourcePath(dbPath, c.id),
		Mtime: endedAt.UnixNano(),
	}
	if info, err := os.Stat(dbPath); err == nil {
		fileInfo.Size = info.Size()
		if fileInfo.Mtime == 0 {
			fileInfo.Mtime = info.ModTime().UnixNano()
		}
	}

	sess := &parser.ParsedSession{
		ID:               "forge:" + c.id,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentForge,
		Cwd:              cwd,
		SessionName:      c.title,
		FirstMessage:     firstMsg,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: realUserCount,
		File:             fileInfo,
	}
	// gjson reads a damaged context up to the damage, so a session built
	// from it can be missing its later messages. Report the row as malformed
	// rather than letting the partial transcript look complete.
	if !gjson.Valid(c.context) {
		sess.MalformedLines = 1
	}
	applyForgeMetrics(sess, c.metrics)
	if !sess.AggregateTokenPresenceKnown {
		parser.AccumulateMessageTokenUsage(sess, messages)
	}
	return sess, messages, nil
}

// nameForgeSummaryModels gives a summary that carries usage the model of the
// nearest reply, preferring a later one, because Forge stores none on it and
// usage without a model is not counted. If the replaced messages used several
// models, their tokens all go to this one.
func nameForgeSummaryModels(messages []parser.ParsedMessage) {
	isReply := func(m parser.ParsedMessage) bool { return m.Role == parser.RoleAssistant && m.Model != "" }
	for i := range messages {
		m := &messages[i]
		if !m.IsCompactBoundary || m.Model != "" || len(m.TokenUsage) == 0 {
			continue
		}
		if at := slices.IndexFunc(messages[i:], isReply); at >= 0 {
			m.Model = messages[i+at].Model
			continue
		}
		for _, earlier := range slices.Backward(messages[:i]) {
			if isReply(earlier) {
				m.Model = earlier.Model
				break
			}
		}
	}
}

// isForgeSummary reports whether a user message is the summary that Forge
// puts in place of the messages it compacted. Forge stores no flag for it; a
// typed prompt always has raw_content. The text comes from
// templates/forge-partial-summary-frame.md, which said "summary" instead of
// "summary frames" before 2025-11-07. Checked in the source, not in a real
// database:
// https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_app/src/compact.rs#L58-L176
func isForgeSummary(content string, textMsg gjson.Result) bool {
	return !textMsg.Get("raw_content").Exists() &&
		(strings.HasPrefix(content, "Use the following summary frames as the authoritative reference") ||
			strings.HasPrefix(content, "Use the following summary as the authoritative reference"))
}

func collectForgeReasoning(details gjson.Result) string {
	if !details.IsArray() {
		return ""
	}
	var parts []string
	details.ForEach(func(_, item gjson.Result) bool {
		if text := strings.TrimSpace(item.Get("text").Str); text != "" {
			parts = append(parts, text)
		}
		return true
	})
	return strings.Join(parts, "\n\n")
}

func collectForgeToolCalls(toolCalls gjson.Result) []parser.ParsedToolCall {
	if !toolCalls.IsArray() {
		return nil
	}
	var parsed []parser.ParsedToolCall
	toolCalls.ForEach(func(_, tc gjson.Result) bool {
		name := tc.Get("name").Str
		if name == "" {
			return true
		}
		ptc := parser.ParsedToolCall{
			ToolUseID: tc.Get("call_id").Str,
			ToolName:  name,
			Category:  parser.NormalizeToolCategory(name),
			InputJSON: tc.Get("arguments").Raw,
		}
		switch name {
		case "skill":
			ptc.SkillName = tc.Get("arguments.name").Str
			if ptc.SkillName == "" {
				ptc.SkillName = tc.Get("arguments.skill").Str
			}
		case "task":
			if rawSubID := tc.Get("arguments.session_id").Str; rawSubID != "" {
				ptc.SubagentSessionID = "forge:" + rawSubID
			}
		}
		parsed = append(parsed, ptc)
		return true
	})
	return parsed
}

func forgeUsageJSON(usage gjson.Result) ([]byte, int, int, bool, bool, error) {
	prompt := usage.Get("prompt_tokens.actual")
	completion := usage.Get("completion_tokens.actual")
	cached := usage.Get("cached_tokens.actual")

	hasContext := prompt.Exists() || cached.Exists()
	if !hasContext && !completion.Exists() {
		return nil, 0, 0, false, false, nil
	}

	contextTokens := int(prompt.Int())
	if usage.Get("total_tokens.actual").Int() == prompt.Int()+completion.Int()+cached.Int() {
		contextTokens += int(cached.Int()) // Bedrock excludes cache from the prompt.
	}
	payload := make(map[string]int)
	if prompt.Exists() {
		payload["input_tokens"] = parser.UncachedInput(contextTokens, int(cached.Int()), 0)
	}
	if cached.Exists() {
		payload["cache_read_input_tokens"] = int(cached.Int())
	}
	if completion.Exists() {
		payload["output_tokens"] = int(completion.Int())
	}
	raw, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return nil, 0, 0, false, false, fmt.Errorf("encode forge token usage: %w", err)
	}
	return raw, contextTokens, int(completion.Int()), hasContext, completion.Exists(), nil
}

func applyForgeMetrics(sess *parser.ParsedSession, metricsRaw string) {
	metrics := gjson.Parse(metricsRaw)
	if !metrics.Exists() {
		return
	}
	output := metrics.Get("output_tokens")
	input := metrics.Get("input_tokens")
	cached := metrics.Get("cached_input_tokens")
	if output.Exists() {
		sess.TotalOutputTokens = int(output.Int())
		sess.HasTotalOutputTokens = true
	}
	if input.Exists() || cached.Exists() {
		sess.PeakContextTokens = int(input.Int()) + int(cached.Int())
		sess.HasPeakContextTokens = true
	}
	sess.AggregateTokenPresenceKnown = sess.HasTotalOutputTokens || sess.HasPeakContextTokens
}

func forgeToolOutputText(output gjson.Result) string {
	var parts []string
	values := output.Get("values")
	if values.IsArray() {
		values.ForEach(func(_, item gjson.Result) bool {
			if text := item.Get("text").Str; text != "" {
				parts = append(parts, text)
			}
			return true
		})
	}
	if len(parts) > 0 {
		return strings.Join(parts, "")
	}
	if text := output.Get("text").Str; text != "" {
		return text
	}
	if raw := strings.TrimSpace(output.Raw); raw != "" && raw != "null" {
		return raw
	}
	return ""
}

func extractForgeCurrentWorkingDirectory(item gjson.Result) string {
	content := item.Get("message.text.content").Str
	if content == "" {
		content = item.Get("message.text.raw_content.Text").Str
	}
	if content == "" {
		return ""
	}
	startTag := "<current_working_directory>"
	endTag := "</current_working_directory>"
	start := strings.Index(content, startTag)
	if start < 0 {
		return ""
	}
	start += len(startTag)
	end := strings.Index(content[start:], endTag)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(content[start : start+end])
}

func parseForgeTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.DBBackedProviderFactory{
		Def:  parser.CloneAgentDef(def),
		Spec: forgeProviderSpec,
	}
}

func forgeProviderSpec(stableSnapshot bool) sourceset.DBBackedProviderSpec {
	return sourceset.DBBackedProviderSpec{
		Agent:  parser.AgentForge,
		DBName: ForgeDBFilename,
		FindDB: forgeDBPath,
		StreamMeta: func(
			ctx context.Context, dbPath string, yield func(sourceset.DBBackedSessionMeta) error,
		) error {
			return ForEachForgeSessionMeta(ctx, dbPath, stableSnapshot, func(meta ForgeSessionMeta) error {
				return yield(sourceset.DBBackedSessionMeta(meta))
			})
		},
		MetaForID: func(
			ctx context.Context, dbPath, id string,
		) (sourceset.DBBackedSessionMeta, bool, error) {
			meta, found, err := forgeSessionMeta(ctx, dbPath, id, stableSnapshot)
			return sourceset.DBBackedSessionMeta(meta), found, err
		},
		Parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]parser.ParseResult, error) {
			sess, msgs, err := parseForgeSession(ctx, dbPath, sessionID, machine, stableSnapshot)
			if err != nil || sess == nil {
				return nil, err
			}
			return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil
		},
		Caps: forgeProviderCapabilities(),
	}
}

func forgeProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: sourceset.DBBackedSourceCapabilities(parser.CapabilityNotApplicable),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
