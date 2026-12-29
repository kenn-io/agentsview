// ABOUTME: Parser for Alma's chat_threads.db: one session per thread plus one
// ABOUTME: per subagent task stored inside the thread.
package alma

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	// DBName is Alma's shared SQLite database, directly inside its data folder.
	DBName = "chat_threads.db"

	idPrefix       = "alma:"
	subagentMarker = ":subagent:"
	hashVersion    = "alma1"
)

var errUnsupportedSchema = errors.New("unsupported Alma database schema")

// requiredColumns are the columns the parser reads. Alma adds the later ones
// with ALTER TABLE at startup, so a database last opened by an old version may
// lack some.
var requiredColumns = map[string][]string{
	"chat_threads": {
		"id", "title", "model", "reasoning_effort", "metadata",
		"created_at", "updated_at", "is_incognito", "workspace_id",
	},
	"chat_messages": {
		"id", "thread_id", "message", "timestamp", "metadata", "updated_at",
		"parent_tool_call_id",
	},
	"usage_records": {
		"message_id", "thread_id", "model", "input_tokens", "output_tokens",
		"cached_input_tokens", "cache_write_input_tokens", "reasoning_tokens",
	},
	"aux_usage_records": {
		"id", "thread_id", "model", "input_tokens", "output_tokens",
		"cached_input_tokens", "cache_write_input_tokens", "reasoning_tokens",
		"timestamp",
	},
	"workspaces": {"id", "path", "worktree_branch"},
}

func checkSchema(ctx context.Context, tx *sql.Tx) error {
	for table, want := range requiredColumns {
		have, err := queryAll(ctx, tx,
			`SELECT name FROM pragma_table_info(?)`, []any{table},
			func(rows *sql.Rows, name *string) error { return rows.Scan(name) })
		if err != nil {
			return fmt.Errorf("reading Alma columns of %s: %w", table, err)
		}
		for _, column := range want {
			if !slices.Contains(have, column) {
				return fmt.Errorf("%w: no column %s.%s", errUnsupportedSchema, table, column)
			}
		}
	}
	return nil
}

func queryAll[T any](
	ctx context.Context, tx *sql.Tx, query string, args []any,
	scan func(*sql.Rows, *T) error,
) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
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

// withSnapshot runs read against one consistent view of the database, so a
// thread's rows and usage never mix two of Alma's commits.
func withSnapshot(
	ctx context.Context, conn *sql.DB, read func(*sql.Tx) error,
) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("reading Alma database: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return read(tx)
}

type thread struct {
	ID         string
	Title      string
	Model      string
	Effort     string
	Metadata   string
	CreatedRaw string
	UpdatedRaw string
	Path       string
	Branch     string
}

// loadThreads reads the threads that may be archived. Incognito threads are
// left out. A deleted thread has no row here: Alma moves it to thread_trash in
// the same transaction.
func loadThreads(ctx context.Context, tx *sql.Tx, threadID string) ([]thread, error) {
	where, args := threadFilter("t.id", threadID)
	threads, err := queryAll(ctx, tx, `
		SELECT t.id, t.title, COALESCE(t.model, ''),
		       COALESCE(t.reasoning_effort, ''), COALESCE(t.metadata, ''),
		       t.created_at, t.updated_at,
		       COALESCE(w.path, ''), COALESCE(w.worktree_branch, '')
		FROM chat_threads t LEFT JOIN workspaces w ON w.id = t.workspace_id
		WHERE COALESCE(t.is_incognito, 0) = 0`+where+`
		ORDER BY t.id`, args,
		func(rows *sql.Rows, t *thread) error {
			return rows.Scan(&t.ID, &t.Title, &t.Model, &t.Effort, &t.Metadata,
				&t.CreatedRaw, &t.UpdatedRaw, &t.Path, &t.Branch)
		})
	if err != nil {
		return nil, fmt.Errorf("loading Alma threads: %w", err)
	}
	return threads, nil
}

func threadFilter(column, threadID string) (string, []any) {
	if threadID == "" {
		return "", nil
	}
	return " AND " + column + " = ?", []any{threadID}
}

// member is one session inside the database: a thread, or one subagent task of
// a thread when TaskID is set.
type member struct {
	ThreadID string
	TaskID   string
	// Token changes when the member's rows change. It is built from row counts,
	// sizes, and update times, so listing it never reads a transcript.
	Token   string
	Updated time.Time
}

func (m member) id() string { return memberID(m.ThreadID, m.TaskID) }

func memberID(threadID, taskID string) string {
	if taskID == "" {
		return threadID
	}
	return threadID + subagentMarker + taskID
}

func sessionID(threadID, taskID string) string {
	return idPrefix + memberID(threadID, taskID)
}

func parseMemberID(id string) (threadID, taskID string, ok bool) {
	threadID, taskID, isSubagent := strings.Cut(id, subagentMarker)
	if !parser.IsValidSessionID(threadID) ||
		(isSubagent && !parser.IsValidSessionID(taskID)) {
		return "", "", false
	}
	return threadID, taskID, true
}

// listMembers returns the members of one thread, or of every thread when
// threadID is empty, ordered by member ID.
func listMembers(ctx context.Context, tx *sql.Tx, threadID string) ([]member, error) {
	threads, err := loadThreads(ctx, tx, threadID)
	if err != nil {
		return nil, err
	}

	type messageGroup struct{ threadID, taskID, updated, stamp, calls string }
	where, args := threadFilter("thread_id", threadID)
	// Alma does not touch the update time in every message write, so the byte
	// sizes are part of the stamp. octet_length reads them from row headers.
	groups, err := queryAll(ctx, tx, `
		SELECT thread_id, COALESCE(json_extract(metadata, '$.subagentTaskId'), '') AS task,
		       MAX(updated_at),
		       COUNT(*) || ':' || SUM(octet_length(message)) || ':' ||
		       SUM(octet_length(metadata)) || ':' || MAX(updated_at),
		       COALESCE(group_concat(parent_tool_call_id, ' ' ORDER BY id), '')
		FROM chat_messages WHERE TRUE`+where+`
		GROUP BY thread_id, task ORDER BY thread_id, task`, args,
		func(rows *sql.Rows, g *messageGroup) error {
			return rows.Scan(&g.threadID, &g.taskID, &g.updated, &g.stamp, &g.calls)
		})
	if err != nil {
		return nil, fmt.Errorf("listing Alma messages: %w", err)
	}

	usage := make(map[string]string)
	for _, table := range []string{"usage_records", "aux_usage_records"} {
		type usageGroup struct{ threadID, stamp string }
		rows, err := queryAll(ctx, tx, `
			SELECT thread_id, COUNT(*) || ':' || SUM(input_tokens + output_tokens)
			FROM `+table+` WHERE thread_id IS NOT NULL`+where+`
			GROUP BY thread_id`, args,
			func(rows *sql.Rows, g *usageGroup) error {
				return rows.Scan(&g.threadID, &g.stamp)
			})
		if err != nil {
			return nil, fmt.Errorf("listing Alma %s: %w", table, err)
		}
		for _, row := range rows {
			usage[row.threadID] += table + ":" + row.stamp + ";"
		}
	}

	byThread := make(map[string][]messageGroup)
	for _, group := range groups {
		byThread[group.threadID] = append(byThread[group.threadID], group)
	}
	var out []member
	for _, t := range threads {
		if !parser.IsValidSessionID(t.ID) {
			continue
		}
		main := newDigest("thread", t.ID, t.Title, t.Model, t.Effort, t.Metadata,
			t.CreatedRaw, t.UpdatedRaw, t.Path, t.Branch, usage[t.ID])
		// Any member can hold the Task call that starts another one, and links to
		// it, so the links are part of every token.
		var links []string
		for _, group := range byThread[t.ID] {
			if group.taskID != "" {
				links = append(links, group.taskID, group.calls)
			}
		}
		main.add(links...)
		var children []member
		for _, group := range byThread[t.ID] {
			if group.taskID == "" {
				main.add("messages", group.stamp)
				continue
			}
			if !parser.IsValidSessionID(group.taskID) {
				continue
			}
			token := newDigest("task", t.Model, t.Effort, t.Path, t.Branch, group.stamp)
			token.add(links...)
			children = append(children, member{
				ThreadID: t.ID, TaskID: group.taskID,
				Updated: parser.ParseTimestamp(group.updated),
				Token:   token.sum(),
			})
		}
		if len(byThread[t.ID]) == 0 && usage[t.ID] == "" {
			continue
		}
		out = append(out, member{
			ThreadID: t.ID, Updated: parser.ParseTimestamp(t.UpdatedRaw), Token: main.sum(),
		})
		out = append(out, children...)
	}
	slices.SortFunc(out, func(a, b member) int { return strings.Compare(a.id(), b.id()) })
	return out, nil
}

type digest struct{ hash.Hash }

func newDigest(fields ...string) digest {
	d := digest{sha256.New()}
	d.add(fields...)
	return d
}

func (d digest) add(fields ...string) {
	for _, field := range fields {
		_, _ = fmt.Fprintf(d, "%d:%s\n", len(field), field)
	}
}

func (d digest) sum() string { return hex.EncodeToString(d.Sum(nil)) }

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
	SubagentTaskID        string `json:"subagentTaskId"`
	SubagentModel         string `json:"subagentModel"`
	SubagentEffort        string `json:"subagentEffort"`
	IsCompactionIndicator bool   `json:"isCompactionIndicator"`
	CompactionSummary     string `json:"compactionSummary"`
	IsRecoveryInjected    bool   `json:"isRecoveryInjected"`
	Source                string `json:"source"`
	Usage                 struct {
		InputTokens int `json:"inputTokens"`
	} `json:"usage"`
}

type messagePart struct {
	Type                string         `json:"type"`
	Text                string         `json:"text"`
	MediaType           string         `json:"mediaType"`
	Filename            string         `json:"filename"`
	ToolName            string         `json:"toolName"`
	ToolCallID          string         `json:"toolCallId"`
	State               string         `json:"state"`
	Input               jsontext.Value `json:"input"`
	Output              jsontext.Value `json:"output"`
	ErrorText           string         `json:"errorText"`
	ExecutionStartedAt  int64          `json:"executionStartedAt"`
	ExecutionDurationMS int64          `json:"executionDurationMs"`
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

func loadThread(ctx context.Context, tx *sql.Tx, t thread) (*threadData, error) {
	data := &threadData{thread: t, Usage: make(map[string]usageRow)}
	var err error
	data.Messages, err = queryAll(ctx, tx, `
		SELECT id, message, metadata, timestamp, COALESCE(parent_tool_call_id, '')
		FROM chat_messages WHERE thread_id = ? ORDER BY timestamp, rowid`, []any{t.ID},
		func(rows *sql.Rows, m *message) error {
			return rows.Scan(&m.ID, &m.Body, &m.Metadata, &m.TimestampRaw, &m.ParentToolCallID)
		})
	if err != nil {
		return nil, fmt.Errorf("loading Alma messages: %w", err)
	}
	for i := range data.Messages {
		data.Messages[i].decode()
	}

	scanUsage := func(rows *sql.Rows, u *usageRow) error {
		return rows.Scan(&u.Key, &u.Model, &u.TimestampRaw, &u.Input, &u.Output,
			&u.CacheRead, &u.CacheWrite, &u.Reasoning)
	}
	usage, err := queryAll(ctx, tx, `
		SELECT message_id, COALESCE(model, ''), '', input_tokens, output_tokens,
		       cached_input_tokens, cache_write_input_tokens, reasoning_tokens
		FROM usage_records WHERE thread_id = ?`, []any{t.ID}, scanUsage)
	if err != nil {
		return nil, fmt.Errorf("loading Alma usage: %w", err)
	}
	for _, row := range usage {
		data.Usage[row.Key] = row
	}
	data.AuxUsage, err = queryAll(ctx, tx, `
		SELECT id, COALESCE(model, ''), timestamp, input_tokens, output_tokens,
		       cached_input_tokens, cache_write_input_tokens, reasoning_tokens
		FROM aux_usage_records WHERE thread_id = ? ORDER BY timestamp, id`,
		[]any{t.ID}, scanUsage)
	if err != nil {
		return nil, fmt.Errorf("loading Alma auxiliary usage: %w", err)
	}
	return data, nil
}

func (m *message) decode() {
	m.Timestamp = parser.ParseTimestamp(m.TimestampRaw)
	_ = json.Unmarshal([]byte(m.Metadata), &m.Meta)
	var stored struct {
		Role  string        `json:"role"`
		Parts []messagePart `json:"parts"`
	}
	if json.Unmarshal([]byte(m.Body), &stored) == nil {
		m.Role, m.Parts = stored.Role, stored.Parts
	}
}

// splitMessages returns the thread's own messages on the selected branch, the
// messages of other branches, and each subagent task's messages.
func (d *threadData) splitMessages() (
	active, inactive []message, tasks map[string][]message,
) {
	var own []message
	tasks = make(map[string][]message)
	for _, m := range d.Messages {
		switch taskID := m.Meta.SubagentTaskID; {
		case taskID == "":
			own = append(own, m)
		case parser.IsValidSessionID(taskID):
			tasks[taskID] = append(tasks[taskID], m)
		}
	}
	// Like Alma, skip path entries without a message, and use timestamp order
	// when a thread has no path yet.
	var meta struct {
		ActivePath []string `json:"activePath"`
	}
	_ = json.Unmarshal([]byte(d.Metadata), &meta)
	remaining := make(map[string]message, len(own))
	for _, m := range own {
		remaining[m.ID] = m
	}
	for _, id := range meta.ActivePath {
		if m, ok := remaining[id]; ok {
			active = append(active, m)
			delete(remaining, id)
		}
	}
	if len(active) == 0 {
		return own, nil, tasks
	}
	for _, m := range own {
		if _, ok := remaining[m.ID]; ok {
			inactive = append(inactive, m)
		}
	}
	return active, inactive, tasks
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
			calls[part.ToolCallID] = taskCall{
				OwnerTaskID: m.Meta.SubagentTaskID,
				Description: gjson.GetBytes(part.Input, "description").String(),
				Prompt:      gjson.GetBytes(part.Input, "prompt").String(),
			}
		}
	}
	return calls
}

// buildSessions turns one thread into its session and subagent sessions.
func buildSessions(
	ctx context.Context, dbPath string, dbInfo os.FileInfo, machine string,
	data *threadData, members []member,
) []parser.ParseResult {
	active, inactive, tasks := data.splitMessages()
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
	for _, item := range members {
		session := parser.ParsedSession{
			ID:        sessionID(item.ThreadID, item.TaskID),
			Agent:     parser.AgentAlma,
			Machine:   machine,
			Cwd:       data.Path,
			GitBranch: data.Branch,
			Project:   parser.ExtractProjectFromCwdWithBranchContext(ctx, data.Path, data.Branch),
			File: parser.FileInfo{
				Path:  parser.VirtualSourcePath(dbPath, item.id()),
				Size:  dbInfo.Size(),
				Mtime: item.Updated.UnixNano(),
				Hash:  data.fingerprint(item, active, inactive, tasks, calls, taskByCall),
			},
		}
		var messages []parser.ParsedMessage
		if item.TaskID == "" {
			session.SessionName = data.Title
			for _, m := range active {
				messages = data.appendMessage(messages, m, taskByCall)
			}
			session.UsageEvents = data.usageEvents(session.ID)
		} else {
			session.RelationshipType = parser.RelSubagent
			session.ParentSessionID = sessionID(item.ThreadID, "")
			for _, m := range tasks[item.TaskID] {
				// Alma stores each run as one assistant message and keeps the
				// prompt only on the Task call that started it.
				if call, ok := calls[m.ParentToolCallID]; ok {
					if session.SessionName == "" {
						session.SessionName = call.Description
						session.ParentSessionID = sessionID(item.ThreadID, call.OwnerTaskID)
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
		}
		if len(messages) == 0 && len(session.UsageEvents) == 0 {
			continue
		}
		session.SessionNamePresent = session.SessionName != ""
		summarize(&session, messages, data.thread)
		results = append(results, parser.ParseResult{
			Session: session, Messages: messages, UsageEvents: session.UsageEvents,
		})
	}
	return results
}

func summarize(session *parser.ParsedSession, messages []parser.ParsedMessage, t thread) {
	for i := range messages {
		m := &messages[i]
		m.Ordinal = i
		if session.StartedAt.IsZero() || m.Timestamp.Before(session.StartedAt) {
			session.StartedAt = m.Timestamp
		}
		if m.Timestamp.After(session.EndedAt) {
			session.EndedAt = m.Timestamp
		}
		if m.Role != parser.RoleUser || m.IsSystem {
			continue
		}
		session.UserMessageCount++
		if session.FirstMessage == "" {
			session.FirstMessage = parser.Truncate(strings.ReplaceAll(m.Content, "\n", " "), 300)
		}
	}
	if session.StartedAt.IsZero() {
		session.StartedAt = parser.ParseTimestamp(t.CreatedRaw)
	}
	if session.EndedAt.IsZero() {
		session.EndedAt = parser.ParseTimestamp(t.UpdatedRaw)
	}
	session.MessageCount = len(messages)
	parser.AccumulateMessageTokenUsage(session, messages)
	// The events hold all of the session's usage, including the messages' own.
	// Counting them keeps the total the same after Alma deletes a row and the
	// archive adds it back.
	session.TotalOutputTokens, session.HasTotalOutputTokens, _, _ = parser.UsageEventTokenAggregate(session.UsageEvents)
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
			if taskID := taskByCall[part.ToolCallID]; taskID != "" {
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
		ToolUseID: part.ToolCallID,
		ToolName:  name,
		Category:  category,
		InputJSON: string(part.Input),
	}
	event := parser.ParsedToolResultEvent{
		ToolUseID: part.ToolCallID,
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
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

// fingerprint combines the member's cheap token with a digest of everything
// its session is built from. The digest catches the edits a token cannot see.
func (d *threadData) fingerprint(
	item member, active, inactive []message, tasks map[string][]message,
	calls map[string]taskCall, taskByCall map[string]string,
) string {
	h := newDigest(d.Model, d.Effort, d.Path, d.Branch)
	rows := tasks[item.TaskID]
	if item.TaskID == "" {
		h.add(d.Title, d.Metadata, fmt.Sprint(d.AuxUsage))
		rows = slices.Concat(active, inactive)
	}
	for _, m := range rows {
		call := calls[m.ParentToolCallID]
		usage := d.Usage[m.ID]
		h.add(m.ID, m.Body, m.Metadata, m.TimestampRaw, m.ParentToolCallID,
			call.OwnerTaskID, call.Description, call.Prompt, fmt.Sprint(usage))
		for _, part := range m.Parts {
			if taskID := taskByCall[part.ToolCallID]; part.isTool() && taskID != "" {
				h.add(part.ToolCallID, taskID)
			}
		}
	}
	return hashVersion + ":" + item.Token + ":" + h.sum()
}

func storedToken(fileHash string) (string, bool) {
	parts := strings.Split(fileHash, ":")
	if len(parts) != 3 || parts[0] != hashVersion {
		return "", false
	}
	return parts[1], true
}
