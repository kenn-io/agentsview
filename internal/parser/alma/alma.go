// ABOUTME: Parser for Alma's chat_threads.db: one session per thread plus one
// ABOUTME: per subagent task stored inside the thread.
package alma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	// DBName is Alma's shared SQLite database, directly inside its data folder.
	DBName = "chat_threads.db"

	idPrefix       = "alma:"
	subagentMarker = ":subagent:"
)

// querier is a database or a transaction on it.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryAll[T any](
	ctx context.Context, conn querier, query string, args []any,
	scan func(*sql.Rows, *T) error,
) ([]T, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var item T
		if err := scan(rows, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type thread struct {
	ID       string
	Title    string
	Model    string
	Effort   string
	Metadata string
	Updated  time.Time
	Path     string
	Branch   string

	Generating bool // a turn is running
}

func sessionID(threadID, taskID string) string {
	if taskID == "" {
		return idPrefix + threadID
	}
	return idPrefix + threadID + subagentMarker + taskID
}

type message struct {
	ID               string
	Body             string
	Metadata         string
	TimestampRaw     string
	ParentToolCallID string

	Timestamp time.Time
	Meta      messageMetadata
	Role      string
	Parts     []messagePart
}

type messageMetadata struct {
	SubagentTaskID        jsonutil.StrictString `json:"subagentTaskId"`
	SubagentModel         string                `json:"subagentModel"`
	SubagentEffort        string                `json:"subagentEffort"`
	IsCompactionIndicator bool                  `json:"isCompactionIndicator"`
	CompactionSummary     string                `json:"compactionSummary"`
	IsRecoveryInjected    bool                  `json:"isRecoveryInjected"`
	Source                string                `json:"source"`
	Usage                 struct {
		InputTokens int `json:"inputTokens"`
	} `json:"usage"`
}

type messagePart struct {
	Type                string                `json:"type"`
	Text                string                `json:"text"`
	MediaType           string                `json:"mediaType"`
	Filename            string                `json:"filename"`
	ToolName            string                `json:"toolName"`
	ToolCallID          jsonutil.StrictString `json:"toolCallId"`
	State               string                `json:"state"`
	Input               jsontext.Value        `json:"input"`
	Output              jsontext.Value        `json:"output"`
	ErrorText           string                `json:"errorText"`
	ExecutionStartedAt  int64                 `json:"executionStartedAt"`
	ExecutionDurationMS int64                 `json:"executionDurationMs"`
}

func (p messagePart) isTool() bool {
	return p.Type == "dynamic-tool" || strings.HasPrefix(p.Type, "tool-")
}

// usageRow holds one usage_records or aux_usage_records row. Input includes
// the cached and cache-write tokens.
type usageRow struct {
	Key          string // message ID, or the row ID for auxiliary usage
	Model        string
	TimestampRaw string
	Input        int
	Output       int
	CacheRead    int
	CacheWrite   int
	Reasoning    int
}

type threadData struct {
	thread

	Messages []message
	Usage    map[string]usageRow
	AuxUsage []usageRow
}

// loadThread returns nil when the thread is gone. Alma moves a deleted thread to
// thread_trash.
func loadThread(ctx context.Context, conn *sql.DB, threadID string) (*threadData, error) {
	// One transaction, so that a turn cannot start or end between the queries and
	// make a partial reply look complete.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("reading Alma thread: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	args := []any{threadID}
	threads, err := queryAll(ctx, tx, `
		SELECT t.id, t.title, COALESCE(t.model, ''), COALESCE(t.reasoning_effort, ''),
		       COALESCE(t.metadata, ''), t.updated_at,
		       COALESCE(w.path, ''), COALESCE(w.worktree_branch, ''),
		       COALESCE(t.is_generating, 0)
		FROM chat_threads t LEFT JOIN workspaces w ON w.id = t.workspace_id
		WHERE t.id = ? AND COALESCE(t.is_incognito, 0) = 0`, args,
		func(rows *sql.Rows, t *thread) error {
			var updated string
			err := rows.Scan(&t.ID, &t.Title, &t.Model, &t.Effort, &t.Metadata, &updated,
				&t.Path, &t.Branch, &t.Generating)
			t.Updated = parser.ParseTimestamp(updated)
			return err
		})
	if err != nil {
		return nil, fmt.Errorf("loading Alma thread: %w", err)
	}
	if len(threads) == 0 {
		return nil, nil
	}
	data := &threadData{thread: threads[0], Usage: make(map[string]usageRow)}
	data.Messages, err = queryAll(ctx, tx, `
		SELECT id, message, metadata, timestamp, COALESCE(parent_tool_call_id, '')
		FROM chat_messages WHERE thread_id = ? ORDER BY timestamp, rowid`, args,
		func(rows *sql.Rows, m *message) error {
			return rows.Scan(&m.ID, &m.Body, &m.Metadata, &m.TimestampRaw, &m.ParentToolCallID)
		})
	if err != nil {
		return nil, fmt.Errorf("loading Alma messages: %w", err)
	}
	for i := range data.Messages {
		if err := data.Messages[i].decode(); err != nil {
			return nil, err
		}
	}

	scanUsage := func(rows *sql.Rows, u *usageRow) error {
		return rows.Scan(&u.Key, &u.Model, &u.TimestampRaw, &u.Input, &u.Output,
			&u.CacheRead, &u.CacheWrite, &u.Reasoning)
	}
	usage, err := queryAll(ctx, tx, `
		SELECT message_id, COALESCE(model, ''), '', input_tokens, output_tokens,
		       cached_input_tokens, cache_write_input_tokens, reasoning_tokens
		FROM usage_records WHERE thread_id = ?`, args, scanUsage)
	if err != nil {
		return nil, fmt.Errorf("loading Alma usage: %w", err)
	}
	for _, row := range usage {
		data.Usage[row.Key] = row
	}
	data.dropUnfinishedReply()
	data.AuxUsage, err = queryAll(ctx, tx, `
		SELECT id, COALESCE(model, ''), timestamp, input_tokens, output_tokens,
		       cached_input_tokens, cache_write_input_tokens, reasoning_tokens
		FROM aux_usage_records WHERE thread_id = ? ORDER BY timestamp, id`,
		args, scanUsage)
	if err != nil {
		return nil, fmt.Errorf("loading Alma auxiliary usage: %w", err)
	}
	return data, nil
}

// dropUnfinishedReply removes the reply Alma is still writing, and the subagent
// runs it started. Its usage row is added when the reply is complete.
func (d *threadData) dropUnfinishedReply() {
	if !d.Generating {
		return
	}
	for i, m := range slices.Backward(d.Messages) {
		if m.Meta.SubagentTaskID != "" {
			continue
		}
		if _, complete := d.Usage[m.ID]; m.Role == "assistant" && !complete {
			d.Messages = d.Messages[:i]
		}
		return
	}
}

func (m *message) decode() error {
	m.Timestamp = parser.ParseTimestamp(m.TimestampRaw)
	if err := jsonutil.Unmarshal([]byte(m.Metadata), &m.Meta); errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return fmt.Errorf("decoding Alma message %s metadata: %w", m.ID, err)
	}
	var stored struct {
		Role  string        `json:"role"`
		Parts []messagePart `json:"parts"`
	}
	if err := jsonutil.Unmarshal([]byte(m.Body), &stored); err == nil {
		m.Role, m.Parts = stored.Role, stored.Parts
	} else if errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return fmt.Errorf("decoding Alma message %s body: %w", m.ID, err)
	}
	return nil
}

// splitMessages returns the thread's own messages on the selected branch and
// each subagent task's messages.
func (d *threadData) splitMessages() (active []message, tasks map[string][]message, err error) {
	var own []message
	byID := make(map[string]message)
	tasks = make(map[string][]message)
	for _, m := range d.Messages {
		if taskID := string(m.Meta.SubagentTaskID); taskID != "" {
			tasks[taskID] = append(tasks[taskID], m)
			continue
		}
		own = append(own, m)
		byID[m.ID] = m
	}
	// Like Alma, skip path entries without a message, and use timestamp order
	// when a thread has no path yet.
	var meta struct {
		ActivePath []jsonutil.StrictString `json:"activePath"`
	}
	if err := jsonutil.Unmarshal([]byte(d.Metadata), &meta); errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return nil, nil, fmt.Errorf("decoding Alma thread %s metadata: %w", d.ID, err)
	}
	for _, id := range meta.ActivePath {
		if m, ok := byID[string(id)]; ok {
			active = append(active, m)
		}
	}
	if len(active) == 0 {
		return own, tasks, nil
	}
	return active, tasks, nil
}

// taskCall is the Task tool call that started a subagent run.
type taskCall struct {
	OwnerTaskID string // the subagent that made the call, empty for the thread
	Description string
	Prompt      string
}

func (d *threadData) taskCalls() map[string]taskCall {
	calls := make(map[string]taskCall)
	for _, m := range d.Messages {
		for _, part := range m.Parts {
			if !part.isTool() || part.ToolCallID == "" {
				continue
			}
			if name, _ := toolIdentity(part); name != "Task" {
				continue
			}
			calls[string(part.ToolCallID)] = taskCall{
				OwnerTaskID: string(m.Meta.SubagentTaskID),
				Description: gjson.GetBytes(part.Input, "description").String(),
				Prompt:      gjson.GetBytes(part.Input, "prompt").String(),
			}
		}
	}
	return calls
}

// parseThread returns the thread's session and one session per subagent task.
func parseThread(
	ctx context.Context, dbPath, threadID, machine string, stableSnapshot bool,
) ([]parser.ParseResult, error) {
	conn, err := openDB(dbPath, stableSnapshot)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	data, err := loadThread(ctx, conn, threadID)
	if err != nil || data == nil {
		return nil, err
	}

	active, tasks, err := data.splitMessages()
	if err != nil {
		return nil, err
	}
	calls := data.taskCalls()
	taskByCall := make(map[string]string)
	for taskID, rows := range tasks {
		for _, m := range rows {
			if m.ParentToolCallID != "" {
				taskByCall[m.ParentToolCallID] = taskID
			}
		}
	}

	var results []parser.ParseResult
	add := func(session parser.ParsedSession, messages []parser.ParsedMessage) error {
		if len(messages) == 0 {
			return nil
		}
		session.Agent, session.Machine = parser.AgentAlma, machine
		session.Cwd, session.GitBranch = data.Path, data.Branch
		session.Project = parser.ExtractProjectFromCwdWithBranchContext(ctx, data.Path, data.Branch)
		session.File = parser.FileInfo{
			Path: parser.VirtualSourcePath(dbPath, threadID), Mtime: data.Updated.UnixNano(),
		}
		session.SessionNamePresent = session.SessionName != ""
		for i := range messages {
			messages[i].Ordinal = i
		}
		session.StartedAt, session.EndedAt = parser.CursorSessionBounds(messages, data.Updated)
		session.MessageCount = len(messages)
		var err error
		session.FirstMessage, session.UserMessageCount, err = parser.FirstMessageAndUserCountContext(ctx, messages)
		if err != nil {
			return err
		}
		if err := parser.AccumulateMessageTokenUsageContext(ctx, &session, messages); err != nil {
			return err
		}
		// The events hold all of the session's usage, including the messages'
		// own. Counting them keeps the total the same after Alma deletes a row
		// and the archive adds it back.
		session.TotalOutputTokens, session.HasTotalOutputTokens, _, _ = parser.UsageEventTokenAggregate(session.UsageEvents)
		results = append(results, parser.ParseResult{
			Session: session, Messages: messages, UsageEvents: session.UsageEvents,
		})
		return nil
	}

	session := parser.ParsedSession{ID: sessionID(threadID, ""), SessionName: data.Title}
	session.UsageEvents = data.usageEvents(session.ID)
	var messages []parser.ParsedMessage
	for _, m := range active {
		messages = data.appendMessage(messages, m, taskByCall)
	}
	if err := add(session, messages); err != nil {
		return nil, err
	}
	for _, taskID := range slices.Sorted(maps.Keys(tasks)) {
		session := parser.ParsedSession{
			ID:               sessionID(threadID, taskID),
			ParentSessionID:  sessionID(threadID, ""),
			RelationshipType: parser.RelSubagent,
		}
		var messages []parser.ParsedMessage
		for _, m := range tasks[taskID] {
			// Alma stores each run as one assistant message and keeps the prompt
			// only on the Task call that started it.
			if call, ok := calls[m.ParentToolCallID]; ok {
				if session.SessionName == "" {
					session.SessionName = call.Description
					session.ParentSessionID = sessionID(threadID, call.OwnerTaskID)
				}
				if call.Prompt != "" {
					messages = append(messages, parser.ParsedMessage{
						Role: parser.RoleUser, Content: call.Prompt,
						ContentLength: len(call.Prompt), Timestamp: m.Timestamp,
						SourceUUID: m.ID + ":prompt",
					})
				}
			}
			messages = data.appendMessage(messages, m, taskByCall)
		}
		if err := add(session, messages); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (d *threadData) appendMessage(
	messages []parser.ParsedMessage, m message, taskByCall map[string]string,
) []parser.ParsedMessage {
	if m.Meta.IsCompactionIndicator {
		// The visible text only counts the folded messages. A compaction whose
		// summary call failed has no summary.
		text := m.Meta.CompactionSummary
		if text == "" {
			text = partsText(m.Parts)
		}
		boundary := parser.CompactBoundary(text, m.Timestamp)
		boundary.SourceUUID = m.ID
		return append(messages, boundary)
	}
	msg := parser.ParsedMessage{SourceUUID: m.ID, Timestamp: m.Timestamp}
	switch m.Role {
	case "user":
		msg.Role = parser.RoleUser
	case "assistant":
		msg.Role = parser.RoleAssistant
	default:
		return messages
	}
	msg.Content = partsText(m.Parts)
	msg.IsSystem = isRecoveryPrompt(m, msg.Content)
	var thinking []string
	for _, part := range m.Parts {
		switch {
		case part.Type == "reasoning" && part.Text != "":
			thinking = append(thinking, part.Text)
		case part.isTool():
			call := parseToolCall(part, m.Timestamp)
			if taskID := taskByCall[string(part.ToolCallID)]; taskID != "" {
				call.SubagentSessionID = sessionID(d.ID, taskID)
			}
			msg.ToolCalls = append(msg.ToolCalls, call)
		}
	}
	msg.ContentLength = len(msg.Content)
	msg.ThinkingText = strings.Join(thinking, "\n")
	msg.HasThinking = msg.ThinkingText != ""
	msg.HasToolUse = len(msg.ToolCalls) > 0
	if msg.Role == parser.RoleAssistant {
		d.applyUsage(&msg, m)
	}
	if msg.Content == "" && !msg.HasThinking && !msg.HasToolUse {
		return messages
	}
	return append(messages, msg)
}

func partsText(parts []messagePart) string {
	var out []string
	for _, part := range parts {
		switch {
		case part.Type == "text" && part.Text != "":
			out = append(out, part.Text)
		case part.Type == "file" && strings.HasPrefix(part.MediaType, "image/"):
			out = append(out, parser.ImageUnavailable)
		case part.Type == "file":
			name := part.Filename
			if name == "" {
				name = part.MediaType
			}
			out = append(out, "[Attached file: "+name+"]")
		}
	}
	return strings.Join(out, "\n")
}

// recoveryPrefixes open the prompts Alma injects to resume a turn that a
// restart cut off. Older versions wrote them without a metadata mark.
var recoveryPrefixes = []string{
	"[System: The app was restarted while you were in the middle of a task",
	"[System: The app was restarted mid-task",
}

func isRecoveryPrompt(m message, text string) bool {
	return m.Role == "user" && (m.Meta.IsRecoveryInjected || m.Meta.Source == "recovery" ||
		slices.ContainsFunc(recoveryPrefixes, func(prefix string) bool {
			return strings.HasPrefix(text, prefix)
		}))
}

func (d *threadData) applyUsage(msg *parser.ParsedMessage, m message) {
	msg.Model, msg.ReasoningEffort = d.Model, d.Effort
	if m.Meta.SubagentTaskID != "" {
		if m.Meta.SubagentModel != "" {
			msg.Model = m.Meta.SubagentModel
		}
		// Alma leaves the effort out when the model provider picks its own.
		msg.ReasoningEffort = m.Meta.SubagentEffort
	}
	usage, ok := d.Usage[m.ID]
	if ok && usage.Model != "" {
		msg.Model = usage.Model
	}
	msg.Model = bareModel(msg.Model)
	if !ok {
		return
	}
	// The usage row sums every model call of the turn, so usageEvents bills it.
	// The message keeps only the last call's input, which is the size of the
	// context, and the turn's output.
	msg.ContextTokens = usage.Input
	if m.Meta.Usage.InputTokens > 0 {
		msg.ContextTokens = m.Meta.Usage.InputTokens
	}
	msg.HasContextTokens = msg.ContextTokens > 0
	msg.OutputTokens = usage.Output
	msg.HasOutputTokens = true
	msg.TokenPresenceKnown = true
}

// bareModel removes the ID of the user's provider entry from Alma's
// "providerId:modelId" form. The ID names a settings row, not a vendor.
func bareModel(model string) string {
	if _, bare, ok := strings.Cut(model, ":"); ok {
		return bare
	}
	return model
}

// usageEvents returns the thread's whole usage: one event per message, whether
// or not its branch is selected, and one per auxiliary row, such as a subagent
// run, a stopped turn, or a title. Each row can sum many model calls, so the
// events use the "session" source, which price tiers and limits meant for one
// request do not apply to.
func (d *threadData) usageEvents(session string) []parser.ParsedUsageEvent {
	events := make([]parser.ParsedUsageEvent, 0, len(d.Usage)+len(d.AuxUsage))
	add := func(row usageRow, key, model, occurredAt string) {
		events = append(events, parser.ParsedUsageEvent{
			SessionID:                session,
			Source:                   "session",
			Model:                    bareModel(model),
			InputTokens:              parser.UncachedInput(row.Input, row.CacheRead, row.CacheWrite),
			OutputTokens:             row.Output,
			CacheCreationInputTokens: row.CacheWrite,
			CacheReadInputTokens:     row.CacheRead,
			ReasoningTokens:          row.Reasoning,
			OccurredAt:               occurredAt,
			DedupKey:                 key + row.Key,
		})
	}
	for _, m := range d.Messages {
		if row, ok := d.Usage[m.ID]; ok {
			add(row, "turn:", cmp.Or(row.Model, d.Model), m.TimestampRaw)
		}
	}
	for _, row := range d.AuxUsage {
		add(row, "aux:", row.Model, row.TimestampRaw)
	}
	return events
}

func parseToolCall(part messagePart, fallback time.Time) parser.ParsedToolCall {
	name, category := toolIdentity(part)
	call := parser.ParsedToolCall{
		ToolUseID: string(part.ToolCallID),
		ToolName:  name,
		Category:  category,
		InputJSON: jsonutil.SanitizeRawJSON(part.Input),
	}
	event := parser.ParsedToolResultEvent{
		ToolUseID: string(part.ToolCallID),
		Source:    "tool_result",
		Timestamp: fallback,
	}
	switch part.State {
	case "output-available":
		event.Status, event.Content = "completed", outputText(part.Output)
	case "output-error":
		event.Status, event.Content = "errored", part.ErrorText
	default:
		return call
	}
	if part.ExecutionStartedAt > 0 {
		event.Timestamp = time.UnixMilli(part.ExecutionStartedAt + part.ExecutionDurationMS).UTC()
	}
	call.ResultEvents = []parser.ParsedToolResultEvent{event}
	return call
}

// toolIdentity returns a part's tool name and category. Agents that Alma runs
// over ACP report a title such as "Read main.go" or a bare shell command
// instead of a tool name.
func toolIdentity(part messagePart) (name, category string) {
	name = part.ToolName
	if name == "" {
		name = strings.TrimPrefix(part.Type, "tool-")
	}
	category = parser.NormalizeToolCategory(name)
	if category != "Other" {
		return name, category
	}
	if first, _, ok := strings.Cut(name, " "); ok {
		if category := parser.NormalizeToolCategory(first); category != "Other" {
			return first, category
		}
	}
	if gjson.GetBytes(part.Input, "command").String() != "" {
		return "Bash", "Bash"
	}
	return name, category
}

func outputText(raw jsontext.Value) string {
	var text string
	if jsonutil.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}
