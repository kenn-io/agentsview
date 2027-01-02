package freebuff

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codebuff"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	// FreebuffDesktopDBName is the per-project SQLite store written by Freebuff Desktop.
	FreebuffDesktopDBName = "desktop-v2.db"
	// FreebuffDesktopSourceVersion records the store format generation on parsed sessions.
	FreebuffDesktopSourceVersion = "freebuff-desktop-v2"

	freebuffDesktopDefaultTitle = "New thread"
	freebuffDesktopNameMaxRunes = 80
)

var freebuffDesktopDigestModelRE = regexp.MustCompile(`^m-[0-9a-f]{10}$`)

func openFreebuffDesktopDB(ctx context.Context, dbPath string, stableSnapshot bool) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{
		StableSnapshot: stableSnapshot,
		BusyTimeoutMS:  3000,
	})
	if err != nil {
		return nil, fmt.Errorf("opening freebuff desktop database %s: %w", dbPath, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("opening freebuff desktop database %s: %w", dbPath, err)
	}
	return db, nil
}

// freebuffDesktopHasTables reports whether the app has created its schema.
// The app creates desktop-v2.db before it runs its CREATE TABLE statements,
// so discovery can open a store that has no tables yet.
func freebuffDesktopHasTables(ctx context.Context, db *sql.DB) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		 WHERE type = 'table' AND name IN ('threads', 'messages')
	`).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("checking freebuff desktop schema: %w", err)
	}
	return count == 2, nil
}

// freebuffDesktopThreadRow holds the threads columns the parser reads. The
// app declares id, project_id, project_path, title, status, created_at, and
// updated_at NOT NULL, and rewrites every thread's project_path to the
// project root each time it opens the store. Thread IDs are UUIDs from
// crypto.randomUUID(), unique across every project store.
type freebuffDesktopThreadRow struct {
	id              string
	projectID       string
	projectPath     string
	title           string
	status          string
	model           string
	branch          string
	harnessState    string
	lastTurnOutcome string
	createdAt       int64
	updatedAt       int64
}

const freebuffDesktopThreadSelect = `
	SELECT t.id,
	       t.project_id,
	       t.project_path,
	       t.title,
	       t.status,
	       COALESCE(t.model, ''),
	       COALESCE(t.branch, ''),
	       COALESCE(t.harness_state, ''),
	       COALESCE(t.last_turn_outcome, ''),
	       t.created_at,
	       t.updated_at
	  FROM threads t`

func scanFreebuffDesktopThread(row interface{ Scan(...any) error }) (freebuffDesktopThreadRow, error) {
	var t freebuffDesktopThreadRow
	err := row.Scan(
		&t.id, &t.projectID, &t.projectPath, &t.title, &t.status, &t.model,
		&t.branch, &t.harnessState, &t.lastTurnOutcome, &t.createdAt, &t.updatedAt,
	)
	return t, err
}

// freebuffDesktopMessageRow holds one messages row. Every column is NOT NULL,
// and ts is epoch milliseconds from Date.now().
type freebuffDesktopMessageRow struct {
	seq             int64
	role            string
	partsJSON       string
	attachmentsJSON string
	metricsJSON     string
	ts              int64
}

const freebuffDesktopMessageSelect = `
	SELECT m.seq, m.role, m.parts_json, m.attachments_json, m.metrics_json, m.ts
	  FROM messages m`

type freebuffDesktopPart struct {
	Kind     string                           `json:"kind"`
	ID       jsonutil.StrictString            `json:"id"`
	Text     string                           `json:"text"`
	Notice   string                           `json:"notice"`
	ToolName string                           `json:"toolName"`
	Input    jsontext.Value                   `json:"input"`
	Files    jsontext.Value                   `json:"files"`
	Receipt  freebuffDesktopCompactionReceipt `json:"receipt"`
}

type freebuffDesktopCompactionReceipt struct {
	Trigger         string `json:"trigger"`
	ThresholdTokens int64  `json:"thresholdTokens"`
	PreTokens       int64  `json:"preTokens"`
	PostTokens      int64  `json:"postTokens"`
	DurationMS      int64  `json:"durationMs"`
}

type freebuffDesktopAttachment struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type freebuffDesktopMetrics struct {
	Usage           *freebuffDesktopUsage `json:"usage"`
	CostUSD         jsontext.Value        `json:"costUsd"`
	UsageIncomplete jsontext.Value        `json:"usageIncomplete"`
}

type freebuffDesktopUsage struct {
	InputTokens              int64 `json:"inputTokens"`
	CachedInputTokens        int64 `json:"cachedInputTokens"`
	CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	OutputTokens             int64 `json:"outputTokens"`
	ReasoningOutputTokens    int64 `json:"reasoningOutputTokens"`
}

type freebuffDesktopHistoryEntry struct {
	Role       string                `json:"role"`
	ToolCallID jsonutil.StrictString `json:"toolCallId"`
	Content    []jsontext.Value      `json:"content"`
}

type freebuffDesktopHarnessState struct {
	Inference    *codebuff.CodebuffWireInference `json:"inference"`
	SessionState *struct {
		MainAgentState *struct {
			AgentType      string                        `json:"agentType"`
			MessageHistory []freebuffDesktopHistoryEntry `json:"messageHistory"`
		} `json:"mainAgentState"`
		FileContext *codebuff.CodebuffWireFileContext `json:"fileContext"`
	} `json:"sessionState"`
}

func parseFreebuffDesktopSession(
	ctx context.Context, dbPath, threadID, machine string, stableSnapshot bool,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	if !parser.IsRegularFile(dbPath) {
		return nil, nil, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("reading freebuff desktop database %s: %w", dbPath, err)
	}
	defer func() { _ = tx.Rollback() }()

	thread, err := scanFreebuffDesktopThread(tx.QueryRowContext(
		ctx, freebuffDesktopThreadSelect+" WHERE t.id = ?", threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading freebuff desktop thread %s: %w", threadID, err)
	}

	messages, lastMsgTS, err := readFreebuffDesktopMessages(ctx, tx, threadID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("reading freebuff desktop thread %s: %w", threadID, err)
	}

	var fileSize int64
	if info, err := os.Stat(dbPath); err == nil {
		fileSize = info.Size()
	}

	harness, err := decodeFreebuffDesktopHarnessState(thread.harnessState)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding freebuff desktop harness state for %s: %w", threadID, err)
	}
	mergeFreebuffDesktopToolResults(messages, harness)

	model := freebuffDesktopModel(thread.model, harness)
	for i := range messages {
		if messages[i].Role == parser.RoleAssistant {
			messages[i].Model = model
		}
	}

	firstMessage, userMessages := freebuffDesktopCounts(messages)
	startedAt := time.UnixMilli(thread.createdAt).UTC()
	// End at the newest message rather than thread-row stamps, which the app
	// rewrites on store open/migration without a new turn. A thread with no
	// messages yet ends where it started.
	endedAt := startedAt
	if len(messages) > 0 {
		endedAt = time.UnixMilli(lastMsgTS).UTC()
	}
	projectPath := thread.projectPath

	session := parser.ParsedSession{
		// The thread ID is a UUID, so it needs no store qualifier.
		ID:                string(parser.AgentFreebuffDesktop) + ":" + thread.id,
		Project:           freebuffDesktopProjectHint(ctx, projectPath, thread.branch, dbPath),
		Machine:           machine,
		Agent:             parser.AgentFreebuffDesktop,
		AgentLabel:        "Freebuff Desktop",
		Cwd:               projectPath,
		GitBranch:         thread.branch,
		FirstMessage:      firstMessage,
		SessionName:       freebuffDesktopSessionName(thread.title, firstMessage, projectPath),
		StartedAt:         startedAt,
		EndedAt:           endedAt,
		MessageCount:      len(messages),
		UserMessageCount:  userMessages,
		SourceSessionID:   thread.id,
		SourceVersion:     FreebuffDesktopSourceVersion,
		TerminationStatus: freebuffDesktopTermination(thread.lastTurnOutcome, messages),
		File: parser.FileInfo{
			Path:  parser.VirtualSourcePath(dbPath, thread.id),
			Size:  fileSize,
			Mtime: freebuffDesktopMtimeNS(max(thread.updatedAt, lastMsgTS)),
		},
	}
	if err := parser.AccumulateMessageTokenUsageContext(ctx, &session, messages); err != nil {
		return nil, nil, err
	}
	return &session, messages, nil
}

func readFreebuffDesktopMessages(
	ctx context.Context, tx *sql.Tx, threadID string,
) ([]parser.ParsedMessage, int64, error) {
	rows, err := tx.QueryContext(
		ctx, freebuffDesktopMessageSelect+" WHERE m.thread_id = ? ORDER BY m.seq", threadID,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("reading freebuff desktop messages for %s: %w", threadID, err)
	}
	defer rows.Close()

	var (
		messages []parser.ParsedMessage
		lastTS   int64
	)
	for rows.Next() {
		var row freebuffDesktopMessageRow
		if err := rows.Scan(
			&row.seq, &row.role, &row.partsJSON,
			&row.attachmentsJSON, &row.metricsJSON, &row.ts,
		); err != nil {
			return nil, 0, fmt.Errorf("scanning freebuff desktop message for %s: %w", threadID, err)
		}
		if row.ts > lastTS {
			lastTS = row.ts
		}
		msg, err := buildFreebuffDesktopMessage(threadID, row, len(messages))
		if err != nil {
			return nil, 0, fmt.Errorf("decoding freebuff desktop message %d for %s: %w", row.seq, threadID, err)
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return messages, lastTS, rows.Close()
}

func freebuffDesktopProjectHint(ctx context.Context, projectPath, branch, dbPath string) string {
	if project := parser.ExtractProjectFromCwdWithBranchContext(ctx, projectPath, branch); project != "" {
		return project
	}
	return filepath.Base(filepath.Dir(dbPath))
}

func decodeFreebuffDesktopHarnessState(raw string) (*freebuffDesktopHarnessState, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var state freebuffDesktopHarnessState
	if err := jsonutil.Unmarshal([]byte(raw), &state); err != nil {
		if errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return nil, err
		}
		return nil, nil
	}
	return &state, nil
}

func mergeFreebuffDesktopToolResults(messages []parser.ParsedMessage, harness *freebuffDesktopHarnessState) {
	if harness == nil || harness.SessionState == nil || harness.SessionState.MainAgentState == nil {
		return
	}
	results := make(map[string]freebuffDesktopHistoryEntry)
	for _, entry := range harness.SessionState.MainAgentState.MessageHistory {
		if entry.Role == "tool" && entry.ToolCallID != "" {
			results[string(entry.ToolCallID)] = entry
		}
	}
	if len(results) == 0 {
		return
	}
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			entry, ok := results[call.ToolUseID]
			if !ok {
				continue
			}
			call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
				ToolUseID: call.ToolUseID,
				Source:    "session",
				Status:    "completed",
				Content:   freebuffDesktopToolResultContent(entry.Content),
				Timestamp: messages[i].Timestamp,
			})
		}
	}
}

func freebuffDesktopToolResultContent(content []jsontext.Value) string {
	blocks := make([]string, 0, len(content))
	for _, block := range content {
		text := strings.TrimSpace(string(block))
		if text == "" || text == "null" {
			continue
		}
		blocks = append(blocks, text)
	}
	return strings.Join(blocks, "\n")
}

// freebuffDesktopModel picks a readable model name from thread.model, BYOK
// inference, or the agent template catalog; falls back to an opaque gateway
// digest key (m-<hex>) when present, never an fbm1.* ciphertext blob; and
// finally falls back to the run state's agentType.
func freebuffDesktopModel(threadModel string, harness *freebuffDesktopHarnessState) string {
	var byokModel, templateModel, agentType string
	if harness != nil {
		if inf := harness.Inference; inf != nil && inf.Source == "byok" {
			byokModel = strings.TrimSpace(inf.Model)
		}
		if ss := harness.SessionState; ss != nil {
			if ss.MainAgentState != nil {
				agentType = strings.TrimSpace(ss.MainAgentState.AgentType)
			}
			if agentType != "" && ss.FileContext != nil {
				templateModel = strings.TrimSpace(ss.FileContext.AgentTemplates[agentType].Model)
			}
		}
	}
	candidates := []string{strings.TrimSpace(threadModel), byokModel, templateModel}
	for _, c := range candidates {
		if c != "" && !strings.HasPrefix(c, "fbm1.") && !freebuffDesktopDigestModelRE.MatchString(c) {
			return c
		}
	}
	for _, c := range candidates {
		if freebuffDesktopDigestModelRE.MatchString(c) {
			return c
		}
	}
	return agentType
}

// buildFreebuffDesktopMessage scopes SourceUUID to the thread because
// messages.seq restarts in each project's desktop-v2.db, while usage reports
// dedupe on agent and source ID across every session.
func buildFreebuffDesktopMessage(threadID string, row freebuffDesktopMessageRow, ordinal int) (parser.ParsedMessage, error) {
	msg := parser.ParsedMessage{
		Ordinal:    ordinal,
		Timestamp:  time.UnixMilli(row.ts).UTC(),
		SourceUUID: threadID + ":" + strconv.FormatInt(row.seq, 10),
	}
	switch row.role {
	case "user":
		msg.Role = parser.RoleUser
	case "assistant":
		msg.Role = parser.RoleAssistant
	default:
		msg.Role = parser.RoleSystem
		msg.IsSystem = true
	}

	var text, thinking strings.Builder
	var parts []freebuffDesktopPart
	if err := jsonutil.Unmarshal([]byte(row.partsJSON), &parts); errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return parser.ParsedMessage{}, err
	}
	for _, part := range parts {
		switch part.Kind {
		case "tool":
			// The app always sets id (the model's toolCallId, or a generated
			// one) and toolName on tool parts.
			msg.ToolCalls = append(msg.ToolCalls, parser.ParsedToolCall{
				ToolUseID: string(part.ID),
				ToolName:  part.ToolName,
				Category:  parser.NormalizeToolCategory(part.ToolName),
				InputJSON: freebuffDesktopRawJSON(part.Input),
			})
			msg.HasToolUse = true
		case "text":
			freebuffDesktopAppendBlock(&text, part.Text)
		case "reasoning":
			if strings.TrimSpace(part.Text) != "" {
				msg.HasThinking = true
				freebuffDesktopAppendBlock(&thinking, part.Text)
			}
		case "changes":
			freebuffDesktopAppendBlock(&text, freebuffDesktopChangeSummary(part.Files))
		case "compaction":
			msg.IsCompactBoundary = true
			freebuffDesktopAppendBlock(&text, freebuffDesktopCompactionSummary(part.Receipt))
		case "notice":
			msg.Role = parser.RoleSystem
			msg.IsSystem = true
			freebuffDesktopAppendBlock(&text, "[Freebuff notice: "+part.Notice+"] "+strings.TrimSpace(part.Text))
		case "ad":
			// Sponsored placement is omitted.
		}
	}
	for _, line := range freebuffDesktopAttachmentLines(row.attachmentsJSON) {
		freebuffDesktopAppendBlock(&text, line)
	}

	msg.Content = text.String()
	msg.ThinkingText = thinking.String()
	msg.ContentLength = len(msg.Content)

	if msg.Role == parser.RoleAssistant {
		applyFreebuffDesktopUsage(&msg, row.metricsJSON)
	}
	return msg, nil
}

func applyFreebuffDesktopUsage(msg *parser.ParsedMessage, metricsJSON string) {
	msg.TokenPresenceKnown = true
	var metrics freebuffDesktopMetrics
	if jsonutil.Unmarshal([]byte(metricsJSON), &metrics) != nil || metrics.Usage == nil {
		return
	}
	if incomplete := strings.TrimSpace(string(metrics.UsageIncomplete)); incomplete == "1" || incomplete == "true" {
		return
	}

	// inputTokens is inclusive of cachedInputTokens; split out the uncached remainder
	// so billable input + cache read recompose the prompt without double-counting.
	cached := int(metrics.Usage.CachedInputTokens)
	input := int(metrics.Usage.InputTokens) - cached
	cacheCreate := int(metrics.Usage.CacheCreationInputTokens)
	output := int(metrics.Usage.OutputTokens)
	reasoning := int(metrics.Usage.ReasoningOutputTokens)

	msg.ContextTokens = input + cached + cacheCreate
	msg.HasContextTokens = true
	msg.OutputTokens = output
	msg.HasOutputTokens = true

	normalized := map[string]int{
		"input_tokens":                input,
		"output_tokens":               output,
		"cache_read_input_tokens":     cached,
		"cache_creation_input_tokens": cacheCreate,
	}
	if reasoning > 0 {
		normalized["reasoning_tokens"] = reasoning
	}
	if encoded, err := jsonutil.Marshal(normalized, json.Deterministic(true)); err == nil {
		msg.TokenUsage = encoded
	}
	if cost, ok := parseFreebuffDesktopCost(metrics.CostUSD); ok {
		msg.SetRecordedCost(cost)
	}
}

func parseFreebuffDesktopCost(raw jsontext.Value) (money.Money, bool) {
	// The app writes costUsd as a non-negative number or null.
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return money.Money{}, false
	}
	microdollars, err := money.ParseScaledDecimal(text, 6)
	if err != nil {
		return money.Money{}, false
	}
	return money.Money{Microdollars: microdollars}, true
}

func freebuffDesktopRawJSON(raw jsontext.Value) string {
	text := jsonutil.SanitizeRawJSON(raw)
	if text == "" || text == "null" {
		return ""
	}
	return text
}

func freebuffDesktopAppendBlock(buf *strings.Builder, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if buf.Len() > 0 {
		buf.WriteString("\n\n")
	}
	buf.WriteString(text)
}

func freebuffDesktopChangeSummary(files jsontext.Value) string {
	raw := freebuffDesktopRawJSON(files)
	if raw == "" {
		return ""
	}
	var entries []struct {
		Path      string `json:"path"`
		Operation string `json:"operation"`
	}
	if jsonutil.Unmarshal([]byte(raw), &entries) != nil {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Path)
		if name == "" {
			continue
		}
		if op := strings.TrimSpace(entry.Operation); op != "" {
			name = op + " " + name
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	return "Changed files:\n" + strings.Join(names, "\n")
}

// freebuffDesktopCompactionSummary describes a compaction part. The app
// writes a receipt with a trigger on every compaction part.
func freebuffDesktopCompactionSummary(r freebuffDesktopCompactionReceipt) string {
	return fmt.Sprintf(
		"Context compacted (trigger %s, threshold %d tokens, %d tokens before, %d after, %d ms).",
		r.Trigger, r.ThresholdTokens, r.PreTokens, r.PostTokens, r.DurationMS,
	)
}

// freebuffDesktopAttachmentLines renders attachment markers. The app writes
// kind image, directory, or file, with name set to the path's base name.
func freebuffDesktopAttachmentLines(attachmentsJSON string) []string {
	var attachments []freebuffDesktopAttachment
	if jsonutil.Unmarshal([]byte(attachmentsJSON), &attachments) != nil {
		return nil
	}
	lines := make([]string, 0, len(attachments))
	for _, a := range attachments {
		switch a.Kind {
		case "image":
			lines = append(lines, "[Image: "+a.Name+"]")
		case "directory":
			lines = append(lines, "[Directory: "+a.Name+"]")
		default:
			lines = append(lines, "[File: "+a.Name+"]")
		}
	}
	return lines
}

func freebuffDesktopSessionName(title, firstMessage, projectPath string) string {
	if title == freebuffDesktopDefaultTitle {
		title = firstMessage
	}
	if title == "" {
		title = filepath.Base(projectPath)
	}
	return stringutil.TruncateRunes(
		strings.ReplaceAll(title, "\n", " "),
		freebuffDesktopNameMaxRunes, "...",
	)
}

func freebuffDesktopTermination(outcome string, messages []parser.ParsedMessage) parser.TerminationStatus {
	switch outcome {
	case "error", "stopped", "closed":
		return parser.TerminationTruncated
	}
	return parser.Classify(messages, "", false)
}

func freebuffDesktopCounts(messages []parser.ParsedMessage) (string, int) {
	first := ""
	count := 0
	for i := range messages {
		m := &messages[i]
		if m.Role != parser.RoleUser || m.IsSystem {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		count++
		if first == "" {
			first = parser.Truncate(strings.ReplaceAll(content, "\n", " "), 300)
		}
	}
	return first, count
}

func freebuffDesktopMtimeNS(ms int64) int64 {
	return ms * int64(time.Millisecond)
}
