package analyticsdb

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// TestAssembleTiming_HermesBackfilledEndedAtStopsReportingRunning is proof
// row 9, a named intended consequence of the hermes state.db EndedAt
// back-fill (internal/parser/hermes/hermes.go): AssembleTiming reads sess.EndedAt
// straight off the archive row, so a live hermes session that used to
// publish a nil EndedAt and now publishes the newest message time stops
// reporting Running: true and starts reporting a bounded duration, matching
// what every other provider's live sessions already do.
func TestAssembleTiming_HermesBackfilledEndedAtStopsReportingRunning(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 8, 18, 0, 0, 0, time.UTC)
	startedAt := "2026-09-08T14:39:23Z"
	newestMessage := "2026-09-08T17:00:00Z"

	live := &db.Session{ID: "hermes:open1", StartedAt: &startedAt}
	liveTiming := AssembleTiming(live, nil, nil, now)
	assert.True(t, liveTiming.Running,
		"today's shape: a nil EndedAt reports Running true")
	assert.Equal(t, millisBetween(startedAt, now.Format(time.RFC3339)),
		liveTiming.TotalDurationMs)

	backfilled := &db.Session{ID: "hermes:open1", StartedAt: &startedAt, EndedAt: &newestMessage}
	backfilledTiming := AssembleTiming(backfilled, nil, nil, now)
	assert.False(t, backfilledTiming.Running,
		"head's shape: EndedAt back-filled to the newest message time reports Running false")
	assert.Equal(t, millisBetween(startedAt, newestMessage),
		backfilledTiming.TotalDurationMs)
}

func TestAssembleTimingExcludesWithdrawnCalls(t *testing.T) {
	t.Parallel()
	start, end := "2026-04-26T10:00:00Z", "2026-04-26T10:00:10Z"
	sess := &db.Session{StartedAt: &start, EndedAt: &end}
	turns := []db.TurnRow{
		{MessageID: 1, Role: "user", ContentLength: 3, Timestamp: start},
		{MessageID: 2, Ordinal: 1, Role: "assistant", HasToolUse: true, Timestamp: start, IsSystem: true, SourceSubtype: "withdrawn"},
	}
	calls := []db.CallRow{{MessageID: 2, Category: "Bash", ToolName: "Bash", ExecutionStart: start, ExecutionEnd: end}}
	got := AssembleTiming(sess, turns, calls, time.Now())
	assert.Empty(t, got.Turns)
	assert.Zero(t, got.TurnCount)
	assert.Zero(t, got.ToolCallCount)
	assert.Zero(t, got.ToolDurationMs)
	assert.Empty(t, got.ByCategory)
	assert.Nil(t, got.SlowestCall)
}

func TestGetSessionTiming_ReadOnlyFixture(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	timingInsertSession(t, d, "solo",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:31Z")
	timingInsertMessage(t, d, "solo", 0, "user",
		"go", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "solo", 1, "assistant",
		"running test", "2026-04-26T10:00:01Z", true)
	timingInsertToolCall(t, d, "solo", timingMsgID(t, d, "solo", 1),
		"tu_1", "Bash", "Bash", "")
	timingInsertMessage(t, d, "solo", 2, "user",
		"PreToolUse hook output", "2026-04-26T10:00:02Z", false)
	_, err := d.Writer().ExecContext(ctx,
		`UPDATE messages SET is_system = 1, source_type = 'attachment', source_subtype = 'hook_success' WHERE session_id = 'solo' AND ordinal = 2`)
	require.NoError(t, err)
	timingInsertMessage(t, d, "solo", 3, "user",
		"ok", "2026-04-26T10:00:31Z", false)

	timingInsertSession(t, d, "completed-call",
		"2026-04-26T10:00:00Z", "2026-04-26T22:38:05Z")
	timingInsertMessage(t, d, "completed-call", 0, "user",
		"run", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "completed-call", 1, "assistant",
		"finishing", "2026-04-26T10:00:01Z", true)
	completedCallMsgID := timingMsgID(t, d, "completed-call", 1)
	timingInsertToolCall(t, d, "completed-call", completedCallMsgID,
		"tu_done", "task_complete", "Other", "")
	timingInsertToolResultEvent(t, d, "completed-call", 1, 0,
		"tu_done", "started", "2026-04-26T10:00:01.100Z", 0)
	timingInsertToolResultEvent(t, d, "completed-call", 1, 0,
		"tu_done", "completed", "2026-04-26T10:00:04.825Z", 1)
	timingInsertMessage(t, d, "completed-call", 2, "user",
		"next request", "2026-04-26T22:38:05Z", false)

	timingInsertSession(t, d, "fallback",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:30Z")
	timingInsertMessage(t, d, "fallback", 0, "user",
		"run", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "fallback", 1, "assistant",
		"doing", "2026-04-26T10:00:10Z", true)
	timingInsertToolCall(t, d, "fallback",
		timingMsgID(t, d, "fallback", 1),
		"tu_1", "Bash", "Bash", "")

	timingInsertSession(t, d, "running",
		"2026-04-26T10:00:00Z", "")
	timingInsertMessage(t, d, "running", 0, "user",
		"run", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "running", 1, "assistant",
		"doing", "2026-04-26T10:00:10Z", true)
	timingInsertToolCall(t, d, "running",
		timingMsgID(t, d, "running", 1),
		"tu_1", "Bash", "Bash", "")

	timingInsertSession(t, d, "non-monotonic",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:30Z")
	timingInsertMessage(t, d, "non-monotonic", 0, "user",
		"run", "2026-04-26T10:00:20Z", false)
	timingInsertMessage(t, d, "non-monotonic", 1, "assistant",
		"broken", "2026-04-26T10:00:25Z", true)
	timingInsertToolCall(t, d, "non-monotonic",
		timingMsgID(t, d, "non-monotonic", 1),
		"tu_1", "Bash", "Bash", "")
	timingInsertMessage(t, d, "non-monotonic", 2, "user",
		"ok", "2026-04-26T10:00:00Z", false)

	timingInsertSession(t, d, "no-tool-duration",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:30Z")
	timingInsertMessage(t, d, "no-tool-duration", 0, "user",
		"hi", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "no-tool-duration", 1, "assistant",
		"hi back", "2026-04-26T10:00:01Z", false)

	timingInsertSession(t, d, "notool",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:30Z")
	timingInsertMessage(t, d, "notool", 0, "user",
		"hi", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "notool", 1, "assistant",
		"hi back", "2026-04-26T10:00:01Z", false)

	noTool, err := d.GetSessionTiming(ctx, "notool")
	require.NoError(t, err, "GetSessionTiming(notool)")
	require.NotNil(t, noTool.ByCategory, "ByCategory is nil, want empty slice")
	require.NotNil(t, noTool.Turns, "Turns is nil, want empty slice")

	timingInsertSession(t, d, "missing-calls",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:30Z")
	timingInsertMessage(t, d, "missing-calls", 0, "user",
		"go", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "missing-calls", 1, "assistant",
		"legacy tool marker", "2026-04-26T10:00:01Z", true)
	timingInsertMessage(t, d, "missing-calls", 2, "user",
		"done", "2026-04-26T10:00:30Z", false)

	timingInsertSession(t, d, "parent",
		"2026-04-26T10:00:00Z", "2026-04-26T10:05:00Z")
	timingInsertSession(t, d, "child",
		"2026-04-26T10:00:01Z", "2026-04-26T10:02:15Z")
	timingInsertMessage(t, d, "parent", 0, "user",
		"go", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "parent", 1, "assistant",
		"spawning", "2026-04-26T10:00:01Z", true)
	timingInsertToolCall(t, d, "parent",
		timingMsgID(t, d, "parent", 1),
		"tu_a", "Agent", "Task", "child")
	timingInsertMessage(t, d, "parent", 2, "user",
		"done", "2026-04-26T10:02:16Z", false)

	t.Run("solo", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "solo")
		require.NoError(t, err, "GetSessionTiming")
		assert.Equal(t, 1, got.TurnCount, "TurnCount")
		assert.Equal(t, 1, got.ToolCallCount, "ToolCallCount")
		assert.False(t, got.Running, "Running")
		require.Len(t, got.Turns, 1, "len(Turns)")
		require.NotNil(t, got.Turns[0].DurationMs, "turn duration")
		assert.Equal(t, int64(30_000), *got.Turns[0].DurationMs, "hook output must not end the tool turn")
		assert.Nil(t, got.Turns[0].Calls[0].DurationMs, "execution was not measured")
		assert.Zero(t, got.ToolDurationMs)
	})

	t.Run("completed call excludes idle time before next user message", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "completed-call")
		require.NoError(t, err, "GetSessionTiming")
		require.Len(t, got.Turns, 1)
		require.Len(t, got.Turns[0].Calls, 1)
		require.NotNil(t, got.Turns[0].DurationMs)
		assert.Equal(t, int64(3_825), *got.Turns[0].DurationMs)
		require.NotNil(t, got.Turns[0].Calls[0].DurationMs)
		assert.Equal(t, int64(3_725), *got.Turns[0].Calls[0].DurationMs)
		assert.Equal(t, int64(3_725), got.ToolDurationMs)
		require.NotNil(t, got.SlowestCall)
		assert.Equal(t, "task_complete", got.SlowestCall.ToolName)
		assert.Equal(t, int64(3_725), *got.SlowestCall.DurationMs)
		require.Len(t, got.ByCategory, 1)
		assert.Equal(t, int64(3_725), got.ByCategory[0].DurationMs)
	})

	t.Run("last message falls back to session end", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "fallback")
		require.NoError(t, err, "GetSessionTiming")
		require.NotNil(t, got.Turns[0].DurationMs,
			"turn duration nil, want 20000 (fallback to ended_at)")
		assert.Equal(t, int64(20_000), *got.Turns[0].DurationMs,
			"turn duration (fallback to ended_at)")
		assert.Nil(t, got.Turns[0].Calls[0].DurationMs, "session end does not prove execution")
	})

	t.Run("running session last turn null", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "running")
		require.NoError(t, err, "GetSessionTiming")
		assert.True(t, got.Running, "Running")
		assert.Nil(t, got.Turns[0].DurationMs, "turn duration (running)")
	})

	t.Run("non-monotonic timestamp clamps null", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "non-monotonic")
		require.NoError(t, err, "GetSessionTiming")
		assert.Nil(t, got.Turns[0].DurationMs, "turn duration (clamp)")
	})

	t.Run("no tool use has no turn duration", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "no-tool-duration")
		require.NoError(t, err, "GetSessionTiming")
		assert.Equal(t, 0, got.TurnCount, "TurnCount")
	})

	t.Run("marshals empty collections as arrays", func(t *testing.T) {
		noTool, err := d.GetSessionTiming(ctx, "notool")
		require.NoError(t, err, "GetSessionTiming(notool)")
		require.NotNil(t, noTool.ByCategory, "ByCategory is nil, want empty slice")
		require.NotNil(t, noTool.Turns, "Turns is nil, want empty slice")

		missingCalls, err := d.GetSessionTiming(ctx, "missing-calls")
		require.NoError(t, err, "GetSessionTiming(missing-calls)")
		require.Len(t, missingCalls.Turns, 1, "len(Turns)")
		require.NotNil(t, missingCalls.Turns[0].Calls,
			"Turn Calls is nil, want empty slice")

		payload, err := json.Marshal(missingCalls)
		require.NoError(t, err, "Marshal timing")
		body := string(payload)
		for _, field := range []string{
			`"by_category":null`,
			`"turns":null`,
			`"calls":null`,
		} {
			assert.NotContains(t, body, field, "timing JSON contains %s", field)
		}
	})

	t.Run("closed child timestamps provide measured execution", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "parent")
		require.NoError(t, err, "GetSessionTiming")
		dms := got.Turns[0].Calls[0].DurationMs
		require.NotNil(t, dms, "closed subagent execution")
		assert.Equal(t, int64(134_000), *dms)
		assert.Equal(t, "child", *got.Turns[0].Calls[0].SubagentSessionID)
		assert.Equal(t, int64(134_000), got.ToolDurationMs)
		require.Len(t, got.ByCategory, 1)
		assert.Equal(t, db.CategoryTotal{Category: "Task", DurationMs: 134_000, CallCount: 1}, got.ByCategory[0])
		assert.Equal(t, 1, got.SubagentCount, "SubagentCount")
	})

	t.Run("missing session returns nil", func(t *testing.T) {
		got, err := d.GetSessionTiming(ctx, "no-such")
		require.NoError(t, err, "GetSessionTiming")
		assert.Nil(t, got, "GetSessionTiming")
	})
}

func TestGetSessionTiming_LegacyPrefixAndChildPrecedence(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	timingInsertSession(t, d, "prefix-child",
		"2026-04-26T10:00:00Z", "2026-04-26T10:00:06Z")
	timingInsertSession(t, d, "prefix-child-child",
		"2026-04-26T10:00:02Z", "2026-04-26T10:00:04Z")
	timingInsertMessage(t, d, "prefix-child", 0, "user",
		"run", "2026-04-26T10:00:00Z", false)
	timingInsertMessage(t, d, "prefix-child", 1, "assistant",
		"spawning", "2026-04-26T10:00:01Z", true)
	callMessageID := timingMsgID(t, d, "prefix-child", 1)
	timingInsertToolCall(t, d, "prefix-child", callMessageID,
		"tu_child", "Agent", "Task", "prefix-child-child")
	timingInsertToolResultEvent(t, d, "prefix-child", 1, 0,
		"tu_child", "started", "2026-04-26T10:00:01Z", 0)
	timingInsertToolResultEvent(t, d, "prefix-child", 1, 0,
		"tu_child", "completed", "2026-04-26T10:00:01.500Z", 1)
	timingInsertMessage(t, d, "prefix-child", 2, "user",
		"This session is being continued from another session.",
		"2026-04-26T10:00:05Z", false)

	got, err := d.GetSessionTiming(ctx, "prefix-child")
	require.NoError(t, err)
	require.Len(t, got.Activity, 1,
		"the legacy system-prefixed row must not open an activity window")
	require.Len(t, got.Turns, 1)
	require.Len(t, got.Turns[0].Calls, 1)
	require.NotNil(t, got.Turns[0].Calls[0].DurationMs)
	assert.Equal(t, int64(2000), *got.Turns[0].Calls[0].DurationMs)
	assert.Equal(t, int64(2000), got.ToolDurationMs)
	assert.Equal(t, db.ActivityTotals{ToolMs: 2000, UnattributedMs: 4000}, got.ActivityTotals)
	assert.Equal(t, db.CategoryTotal{Category: "Task", DurationMs: 2000, CallCount: 1}, got.ByCategory[0])
	require.NotNil(t, got.SlowestCall)
	assert.Equal(t, int64(2000), *got.SlowestCall.DurationMs)
}

// TestActiveGapCapConstantsAgree guards the two spellings of the active
// gap cap against drifting apart: the velocity metric uses the seconds
// form and the active-duration SQL uses the milliseconds form.
func TestActiveGapCapConstantsAgree(t *testing.T) {
	t.Parallel()
	assert.Equal(
		t, ActiveGapCapMs, int(db.ActiveGapCapSec*1000),
		"ActiveGapCapMs must equal ActiveGapCapSec in milliseconds",
	)
}

func TestMakeInputPreview(t *testing.T) {
	cases := []struct {
		name      string
		category  string
		toolName  string
		inputJSON string
		filePath  string
		want      string
	}{
		{
			name:      "stored path identifies the file in a shared patch",
			category:  "Edit",
			toolName:  "apply_patch",
			inputJSON: `{"patchText":"*** Begin Patch\n*** Delete File: a.go\n*** Delete File: b.go\n*** End Patch"}`,
			filePath:  "b.go",
			want:      "b.go",
		},
		{
			name:      "claude bash uses command key",
			category:  "Bash",
			toolName:  "Bash",
			inputJSON: `{"command":"ls -la"}`,
			want:      "ls -la",
		},
		{
			name:      "non-string value falls through to the next key",
			category:  "Read",
			toolName:  "Read",
			inputJSON: `{"file_path":{"uri":"x"},"path":"main.go","content":[1,2]}`,
			want:      "main.go",
		},
		{
			name:      "codex exec_command uses cmd key via category",
			category:  "Bash",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"nl -ba file.md","workdir":"/x"}`,
			want:      "nl -ba file.md",
		},
		{
			name:      "bash trims to first line",
			category:  "Bash",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"echo a\necho b"}`,
			want:      "echo a",
		},
		{
			name:      "codex apply_patch falls through to category Edit",
			category:  "Edit",
			toolName:  "apply_patch",
			inputJSON: `{"file_path":"/tmp/foo.go"}`,
			want:      "/tmp/foo.go",
		},
		{
			name:      "skill prefers tool name over Tool category",
			category:  "Tool",
			toolName:  "Skill",
			inputJSON: `{"skill":"using-superpowers"}`,
			want:      "using-superpowers",
		},
		{
			name:      "unknown tool with Other category falls back to common keys",
			category:  "Other",
			toolName:  "weird_tool",
			inputJSON: `{"cmd":"do thing"}`,
			want:      "do thing",
		},
		{
			name:      "empty input returns empty",
			category:  "Bash",
			toolName:  "Bash",
			inputJSON: "",
			want:      "",
		},
		{
			name:      "invalid json returns empty",
			category:  "Bash",
			toolName:  "Bash",
			inputJSON: `{not json`,
			want:      "",
		},
		{
			name:     "long value is truncated with ellipsis",
			category: "Read",
			toolName: "Read",
			inputJSON: `{"file_path":"` +
				strings.Repeat("a", 150) + `"}`,
			want: strings.Repeat("a", 100) + "…",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := makeInputPreview(
				tc.category, tc.toolName, tc.inputJSON, tc.filePath,
			)
			assert.Equal(t, tc.want, got)
		})
	}
}

// --- helpers -----------------------------------------------------------
//
// Names are prefixed with "timing" to avoid colliding with the existing
// insertSession/insertMessage helpers in db_test.go, which take very
// different parameter shapes.

func timingInsertSession(t *testing.T, d *Analytics, id, started, ended string) {
	t.Helper()
	var endedAt any = nil
	if ended != "" {
		endedAt = ended
	}
	_, err := d.Writer().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, project, machine, agent, message_count,
			 started_at, ended_at)
		VALUES (?, '', 'local', 'claude', 1, ?, ?)
	`, id, started, endedAt)
	require.NoError(t, err, "timingInsertSession %s", id)
}

func timingInsertMessage(
	t *testing.T, d *Analytics,
	sessionID string, ordinal int,
	role, content, ts string, hasToolUse bool,
) {
	t.Helper()
	flag := 0
	if hasToolUse {
		flag = 1
	}
	_, err := d.Writer().ExecContext(t.Context(), `
		INSERT INTO messages
			(session_id, ordinal, role, content, timestamp,
			 has_tool_use, content_length)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, sessionID, ordinal, role, content, ts, flag, len(content))
	require.NoError(t, err, "timingInsertMessage %s/%d", sessionID, ordinal)
}

func timingMsgID(
	t *testing.T, d *Analytics, sessionID string, ordinal int,
) int64 {
	t.Helper()
	var id int64
	err := d.Reader().QueryRowContext(t.Context(),
		`SELECT id FROM messages
		 WHERE session_id = ? AND ordinal = ?`,
		sessionID, ordinal,
	).Scan(&id)
	require.NoError(t, err, "timingMsgID %s/%d", sessionID, ordinal)
	return id
}

func timingInsertToolCall(
	t *testing.T, d *Analytics,
	sessionID string, messageID int64,
	toolUseID, toolName, category, subagentSessionID string,
) {
	t.Helper()
	var sub any = nil
	if subagentSessionID != "" {
		sub = subagentSessionID
	}
	_, err := d.Writer().ExecContext(t.Context(), `
		INSERT INTO tool_calls
			(session_id, message_id, tool_use_id, tool_name,
			 category, input_json, subagent_session_id, call_index)
		VALUES (?, ?, ?, ?, ?, '{}', ?, 0)
	`, sessionID, messageID, toolUseID, toolName, category, sub)
	require.NoError(t, err, "timingInsertToolCall %s/%d", sessionID, messageID)
}

func timingInsertToolResultEvent(
	t *testing.T, d *Analytics, sessionID string, messageOrdinal, callIndex int,
	toolUseID, status, timestamp string, eventIndex int,
) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, source, status, content, timestamp, event_index)
		VALUES (?, ?, ?, ?, 'tool_execution', ?, '', ?, ?)
	`, sessionID, messageOrdinal, callIndex, toolUseID, status, timestamp,
		eventIndex)
	require.NoError(t, err, "timingInsertToolResultEvent %s/%d", sessionID,
		eventIndex)
}

func TestAssembleTimingPatchPaths(t *testing.T) {
	t.Parallel()
	turns := []db.TurnRow{{MessageID: 1, HasToolUse: true}}
	calls := make([]db.CallRow, 2)
	for i := range calls {
		calls[i] = db.CallRow{MessageID: 1, ToolName: "apply_patch", Category: "Edit", ToolUseID: fmt.Sprintf("patch#%d", i), FilePath: fmt.Sprintf("file%d.go", i)}
	}
	got := AssembleTiming(&db.Session{}, turns, calls, time.Now())
	assert.Equal(t, 1, got.ToolCallCount)
	require.Len(t, got.ByCategory, 1)
	assert.Equal(t, db.CategoryTotal{Category: "Edit", CallCount: 1}, got.ByCategory[0])
	require.Len(t, got.Turns, 1)
	require.Len(t, got.Turns[0].Calls, 1)
	assert.False(t, got.Turns[0].Calls[0].IsParallel)
	assert.Equal(t, "file0.go, file1.go", got.Turns[0].Calls[0].InputPreview)
}
