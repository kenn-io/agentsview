package parser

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

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	// FreebuffDesktopDBName is the per-project SQLite store written by Freebuff Desktop.
	FreebuffDesktopDBName = "desktop-v2.db"
	// FreebuffDesktopProjectFileName is the optional sibling sidecar holding projectPath.
	FreebuffDesktopProjectFileName = "project.json"
	// FreebuffDesktopSourceVersion records the store format generation on parsed sessions.
	FreebuffDesktopSourceVersion = "freebuff-desktop-v2"

	freebuffDesktopDefaultTitle        = "New thread"
	freebuffDesktopNameMaxRunes        = 80
	freebuffDesktopSecondsEpochCeiling = 10_000_000_000
)

var (
	freebuffDesktopDigestModelRE = regexp.MustCompile(`^m-[0-9a-f]{10}$`)
	errFreebuffDesktopSchema     = errors.New("freebuff desktop store missing threads or messages table")
)

type freebuffDesktopQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func openFreebuffDesktopDB(ctx context.Context, dbPath string, stableSnapshot bool) (*sql.DB, error) {
	db, err := openSQLiteReadOnly(dbPath, sqliteReadOptions{
		stableSnapshot: stableSnapshot,
		busyTimeoutMS:  3000,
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

func freebuffDesktopHasTables(ctx context.Context, q freebuffDesktopQuerier) (bool, error) {
	var count int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		 WHERE type = 'table' AND name IN ('threads', 'messages')
	`).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("checking freebuff desktop schema: %w", err)
	}
	return count == 2, nil
}

type freebuffDesktopProjectFile struct {
	ProjectPath string `json:"projectPath"`
}

func readFreebuffDesktopProjectFile(dbPath string) freebuffDesktopProjectFile {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(dbPath), FreebuffDesktopProjectFileName))
	if err != nil {
		return freebuffDesktopProjectFile{}
	}
	var file freebuffDesktopProjectFile
	if json.Unmarshal(data, &file) != nil {
		return freebuffDesktopProjectFile{}
	}
	return file
}

type freebuffDesktopThreadRow struct {
	id                 string
	projectID          string
	title              string
	status             string
	model              string
	branch             string
	harnessState       string
	lastTurnFinishedAt int64
	lastTurnOutcome    string
	createdAt          int64
	updatedAt          int64
}

const freebuffDesktopThreadSelect = `
	SELECT t.id,
	       COALESCE(t.project_id, ''),
	       COALESCE(t.title, ''),
	       COALESCE(t.status, ''),
	       COALESCE(t.model, ''),
	       COALESCE(t.branch, ''),
	       COALESCE(t.harness_state, ''),
	       COALESCE(t.last_turn_finished_at, 0),
	       COALESCE(t.last_turn_outcome, ''),
	       COALESCE(t.created_at, 0),
	       COALESCE(t.updated_at, 0)
	  FROM threads t`

func scanFreebuffDesktopThread(row interface{ Scan(...any) error }) (freebuffDesktopThreadRow, error) {
	var t freebuffDesktopThreadRow
	err := row.Scan(
		&t.id, &t.projectID, &t.title, &t.status, &t.model, &t.branch,
		&t.harnessState, &t.lastTurnFinishedAt, &t.lastTurnOutcome,
		&t.createdAt, &t.updatedAt,
	)
	return t, err
}

type freebuffDesktopMessageRow struct {
	seq             int64
	role            string
	partsJSON       string
	attachmentsJSON string
	metricsJSON     string
	ts              int64
}

const freebuffDesktopMessageSelect = `
	SELECT m.seq,
	       COALESCE(m.role, ''),
	       COALESCE(m.parts_json, '[]'),
	       COALESCE(m.attachments_json, '[]'),
	       COALESCE(m.metrics_json, '{}'),
	       COALESCE(m.ts, 0)
	  FROM messages m`

type freebuffDesktopPart struct {
	Kind     string                            `json:"kind"`
	ID       string                            `json:"id"`
	Text     string                            `json:"text"`
	Notice   string                            `json:"notice"`
	ToolName string                            `json:"toolName"`
	Input    jsontext.Value                    `json:"input"`
	Files    jsontext.Value                    `json:"files"`
	Receipt  *freebuffDesktopCompactionReceipt `json:"receipt"`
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
	Role       string           `json:"role"`
	ToolCallID string           `json:"toolCallId"`
	Content    []jsontext.Value `json:"content"`
}

type freebuffDesktopHarnessState struct {
	Inference    *codebuffWireInference `json:"inference"`
	SessionState *struct {
		MainAgentState *struct {
			AgentType      string                        `json:"agentType"`
			MessageHistory []freebuffDesktopHistoryEntry `json:"messageHistory"`
		} `json:"mainAgentState"`
		FileContext *codebuffWireFileContext `json:"fileContext"`
	} `json:"sessionState"`
}

func parseFreebuffDesktopSession(
	ctx context.Context, dbPath, threadID, machine string, stableSnapshot bool,
) (*ParsedSession, []ParsedMessage, error) {
	if !IsRegularFile(dbPath) {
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

	ok, err := freebuffDesktopHasTables(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%s: %w", dbPath, errFreebuffDesktopSchema)
	}

	thread, err := scanFreebuffDesktopThread(tx.QueryRowContext(
		ctx, freebuffDesktopThreadSelect+" WHERE t.id = ?", threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading freebuff desktop thread %s: %w", threadID, err)
	}

	projectPath := freebuffDesktopProjectPath(ctx, tx, dbPath, thread.projectID)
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

	harness := decodeFreebuffDesktopHarnessState(thread.harnessState)
	mergeFreebuffDesktopToolResults(messages, harness)

	model := freebuffDesktopModel(thread.model, harness)
	for i := range messages {
		if messages[i].Role == RoleAssistant {
			messages[i].Model = model
		}
	}

	firstMessage, userMessages := freebuffDesktopCounts(messages)
	startedAt := freebuffDesktopTimestamp(thread.createdAt)
	// End at the newest message rather than thread-row stamps, which the app
	// rewrites on store open/migration without a new turn.
	endedAt := freebuffDesktopTimestamp(lastMsgTS)
	if endedAt.IsZero() {
		endedAt = startedAt
	}
	if startedAt.IsZero() {
		startedAt = endedAt
	}

	session := ParsedSession{
		ID:                string(AgentFreebuffDesktop) + ":" + thread.id,
		Project:           freebuffDesktopProjectHint(ctx, projectPath, thread.branch, dbPath),
		Machine:           machine,
		Agent:             AgentFreebuffDesktop,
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
		File: FileInfo{
			Path:  VirtualSourcePath(dbPath, thread.id),
			Size:  fileSize,
			Mtime: freebuffDesktopMtimeNS(max(thread.updatedAt, lastMsgTS)),
		},
	}
	if err := accumulateMessageTokenUsageContext(ctx, &session, messages); err != nil {
		return nil, nil, err
	}
	return &session, messages, nil
}

func readFreebuffDesktopMessages(
	ctx context.Context, tx *sql.Tx, threadID string,
) ([]ParsedMessage, int64, error) {
	rows, err := tx.QueryContext(
		ctx, freebuffDesktopMessageSelect+" WHERE m.thread_id = ? ORDER BY m.seq", threadID,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("reading freebuff desktop messages for %s: %w", threadID, err)
	}
	defer rows.Close()

	var (
		messages []ParsedMessage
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
		messages = append(messages, buildFreebuffDesktopMessage(row, len(messages)))
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return messages, lastTS, rows.Close()
}

func freebuffDesktopProjectPath(
	ctx context.Context, q freebuffDesktopQuerier, dbPath, projectID string,
) string {
	if file := readFreebuffDesktopProjectFile(dbPath); file.ProjectPath != "" {
		return file.ProjectPath
	}
	if projectID == "" {
		return ""
	}
	var rootPath string
	if err := q.QueryRowContext(
		ctx, "SELECT root_path FROM projects WHERE id = ?", projectID,
	).Scan(&rootPath); err != nil {
		return ""
	}
	return rootPath
}

func freebuffDesktopProjectHint(ctx context.Context, projectPath, branch, dbPath string) string {
	if projectPath != "" {
		if project := ExtractProjectFromCwdWithBranchContext(ctx, projectPath, branch); project != "" {
			return project
		}
	}
	return filepath.Base(filepath.Dir(dbPath))
}

func decodeFreebuffDesktopHarnessState(raw string) *freebuffDesktopHarnessState {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var state freebuffDesktopHarnessState
	if json.Unmarshal([]byte(raw), &state) != nil {
		return nil
	}
	return &state
}

func mergeFreebuffDesktopToolResults(messages []ParsedMessage, harness *freebuffDesktopHarnessState) {
	if harness == nil || harness.SessionState == nil || harness.SessionState.MainAgentState == nil {
		return
	}
	results := make(map[string]freebuffDesktopHistoryEntry)
	for _, entry := range harness.SessionState.MainAgentState.MessageHistory {
		if entry.Role == "tool" && entry.ToolCallID != "" {
			results[entry.ToolCallID] = entry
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
			call.ResultEvents = append(call.ResultEvents, ParsedToolResultEvent{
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

func buildFreebuffDesktopMessage(row freebuffDesktopMessageRow, ordinal int) ParsedMessage {
	msg := ParsedMessage{
		Ordinal:    ordinal,
		Timestamp:  freebuffDesktopTimestamp(row.ts),
		SourceUUID: strconv.FormatInt(row.seq, 10),
	}
	switch strings.ToLower(strings.TrimSpace(row.role)) {
	case "user":
		msg.Role = RoleUser
	case "assistant":
		msg.Role = RoleAssistant
	default:
		msg.Role = RoleSystem
		msg.IsSystem = true
	}

	var text, thinking strings.Builder
	var parts []freebuffDesktopPart
	if strings.TrimSpace(row.partsJSON) != "" {
		_ = json.Unmarshal([]byte(row.partsJSON), &parts)
	}
	toolCalls := 0
	for _, part := range parts {
		switch part.Kind {
		case "tool":
			if part.ToolName == "" {
				continue
			}
			toolUseID := part.ID
			if toolUseID == "" {
				toolUseID = "part-" + strconv.FormatInt(row.seq, 10) + "-" + strconv.Itoa(toolCalls)
			}
			msg.ToolCalls = append(msg.ToolCalls, ParsedToolCall{
				ToolUseID: toolUseID,
				ToolName:  part.ToolName,
				Category:  NormalizeToolCategory(part.ToolName),
				InputJSON: freebuffDesktopRawJSON(part.Input),
			})
			toolCalls++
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
			msg.Role = RoleSystem
			msg.IsSystem = true
			notice := firstNonEmptyJSONLString(strings.TrimSpace(part.Notice), "notice")
			freebuffDesktopAppendBlock(&text, "[Freebuff notice: "+notice+"] "+strings.TrimSpace(part.Text))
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

	if msg.Role == RoleAssistant {
		applyFreebuffDesktopUsage(&msg, row.metricsJSON)
	}
	return msg
}

func applyFreebuffDesktopUsage(msg *ParsedMessage, metricsJSON string) {
	msg.tokenPresenceKnown = true
	if strings.TrimSpace(metricsJSON) == "" {
		return
	}
	var metrics freebuffDesktopMetrics
	if json.Unmarshal([]byte(metricsJSON), &metrics) != nil || metrics.Usage == nil {
		return
	}
	if incomplete := strings.TrimSpace(string(metrics.UsageIncomplete)); incomplete == "1" || incomplete == "true" {
		return
	}

	// inputTokens is inclusive of cachedInputTokens; split out the uncached remainder
	// so billable input + cache read recompose the prompt without double-counting.
	cached := int(max(metrics.Usage.CachedInputTokens, 0))
	input := int(max(metrics.Usage.InputTokens-int64(cached), 0))
	cacheCreate := int(max(metrics.Usage.CacheCreationInputTokens, 0))
	output := int(max(metrics.Usage.OutputTokens, 0))
	reasoning := int(max(metrics.Usage.ReasoningOutputTokens, 0))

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
	if encoded, err := json.Marshal(normalized, json.Deterministic(true)); err == nil {
		msg.TokenUsage = encoded
	}
	if cost, ok := parseFreebuffDesktopCost(metrics.CostUSD); ok {
		msg.SetRecordedCost(cost)
	}
}

func parseFreebuffDesktopCost(raw jsontext.Value) (money.Money, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || strings.HasPrefix(text, "-") {
		return money.Money{}, false
	}
	microdollars, err := money.ParseScaledDecimal(text, 6)
	if err != nil {
		return money.Money{}, false
	}
	return money.Money{Microdollars: microdollars}, true
}

func freebuffDesktopRawJSON(raw jsontext.Value) string {
	text := strings.TrimSpace(string(raw))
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
	if json.Unmarshal([]byte(raw), &entries) != nil {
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

func freebuffDesktopCompactionSummary(r *freebuffDesktopCompactionReceipt) string {
	if r == nil {
		return "Context compacted."
	}
	return fmt.Sprintf(
		"Context compacted (trigger %s, threshold %d tokens, %d tokens before, %d after, %d ms).",
		firstNonEmptyJSONLString(r.Trigger, "manual"),
		r.ThresholdTokens, r.PreTokens, r.PostTokens, r.DurationMS,
	)
}

func freebuffDesktopAttachmentLines(attachmentsJSON string) []string {
	raw := strings.TrimSpace(attachmentsJSON)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var attachments []freebuffDesktopAttachment
	if json.Unmarshal([]byte(raw), &attachments) != nil {
		return nil
	}
	lines := make([]string, 0, len(attachments))
	for _, a := range attachments {
		name := strings.TrimSpace(a.Name)
		switch strings.ToLower(strings.TrimSpace(a.Kind)) {
		case "image":
			if name == "" {
				lines = append(lines, "[Image attached]")
			} else {
				lines = append(lines, "[Image: "+name+"]")
			}
		case "text", "textattachment":
			lines = append(lines, "[Text attachment]")
		default:
			if name == "" {
				lines = append(lines, "[File attached]")
			} else {
				lines = append(lines, "[File: "+name+"]")
			}
		}
	}
	return lines
}

func freebuffDesktopSessionName(title, firstMessage, projectPath string) string {
	title = strings.TrimSpace(title)
	if title == "" || title == freebuffDesktopDefaultTitle {
		title = firstMessage
	}
	if title == "" && projectPath != "" {
		title = filepath.Base(projectPath)
	}
	return stringutil.TruncateRunes(
		strings.ReplaceAll(title, "\n", " "),
		freebuffDesktopNameMaxRunes, "...",
	)
}

func freebuffDesktopTermination(outcome string, messages []ParsedMessage) TerminationStatus {
	switch outcome {
	case "error", "stopped", "closed":
		return TerminationTruncated
	}
	return Classify(messages, "", false)
}

func freebuffDesktopCounts(messages []ParsedMessage) (string, int) {
	first := ""
	count := 0
	for i := range messages {
		m := &messages[i]
		if m.Role != RoleUser || m.IsSystem {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		count++
		if first == "" {
			first = truncate(strings.ReplaceAll(content, "\n", " "), 300)
		}
	}
	return first, count
}

func freebuffDesktopTimestamp(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	if value >= freebuffDesktopSecondsEpochCeiling {
		return time.UnixMilli(value).UTC()
	}
	return time.Unix(value, 0).UTC()
}

func freebuffDesktopMtimeNS(value int64) int64 {
	if value <= 0 {
		return 0
	}
	return freebuffDesktopTimestamp(value).UnixNano()
}
