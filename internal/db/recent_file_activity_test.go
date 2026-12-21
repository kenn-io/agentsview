package db

import (
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/signals"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecentFileActivityCoveringIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tc := range []struct{ name, category string }{
		{"edits", ""},
		{"reads", "Read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NormalizeRecentFileActivityParams(RecentFileActivityParams{Category: tc.category})
			b := NewQueryBuilder(SQLiteQueryDialect(), 0)
			query := BuildRecentFileActivityQuery(p, b, b.Add(`[["","a","a","a"]]`))
			plan := queryPlanOf(t, d, query, b.Args()...)
			assert.Regexp(t, `SEARCH paths USING AUTOMATIC .*INDEX .*recorded=\?`, plan)
			assert.Contains(t, plan, "USING COVERING INDEX idx_tool_calls_category_file_path")
		})
	}
}

func TestRecentFileActivityPathJoinWithStaleStats(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	// Before importing many folders with shared filenames, most names were unique.
	_, err := d.getWriter().Exec(ctx, `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE idx = 'idx_tool_calls_category_file_path';
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('tool_calls', 'idx_tool_calls_category_file_path', '400000 80000 2 1 1 1 1 1'),
			('sessions', 'idx_sessions_project', '16000 4000');
		ANALYZE sqlite_schema;`)
	require.NoError(t, err)
	reader, err := OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })

	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	p := NormalizeRecentFileActivityParams(RecentFileActivityParams{})
	query := BuildRecentFileActivityQuery(p, b, b.Add(`[["p","/a","main.go","/a/main.go","/a/main.go"]]`))
	plan := queryPlanOf(t, reader, query, b.Args()...)
	assert.Regexp(t, `SEARCH paths USING AUTOMATIC .*INDEX .*cwd=\?`, plan)
}

// seedEdit inserts a session (project, deleted_at NULL), a message (ordinal,
// timestamp), and one Edit tool_call (filePath, callIndex) using the real
// insert paths.
func seedEdit(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
	events ...ToolResultEvent,
) {
	t.Helper()
	// UpsertSession is idempotent; call for every seedEdit so the same
	// sessionID can accumulate multiple messages across calls.
	s := Session{
		ID:           sessionID,
		Project:      project,
		Machine:      defaultMachine,
		Agent:        defaultAgent,
		MessageCount: 1,
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "seedEdit upsertSession %s", sessionID)

	msg := Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       "[Edit: " + filePath + "]",
		ContentLength: 10,
		Timestamp:     ts,
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID:    sessionID,
				ToolName:     "Edit",
				Category:     "Edit",
				FilePath:     filePath,
				CallIndex:    callIndex,
				ResultEvents: events,
			},
		},
	}
	require.NoError(t, d.InsertMessages(t.Context(), []Message{msg}), "seedEdit insertMessages %s/%d", sessionID, ordinal)
}

// seedEditTrashed is like seedEdit but marks the session as deleted.
func seedEditTrashed(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	seedEdit(t, d, project, sessionID, ordinal, callIndex, filePath, ts)
	_, err := d.getWriter().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339), sessionID,
	)
	require.NoError(t, err, "seedEditTrashed mark deleted %s", sessionID)
}

func TestRecentFileActivityGroupingAndOrdering(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// projA: edits config.go twice (newer ts), projB: edits config.go once.
	seedEdit(t, d, "projA", "sA1", 1, 0, "config.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "projA", "sA1", 2, 0, "config.go", "2026-06-24T12:00:00Z")
	seedEdit(t, d, "projB", "sB1", 1, 0, "config.go", "2026-06-24T11:00:00Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "same relative path in two projects = 2 rows")
	// Most recent group first: projA (12:00) before projB (11:00).
	assert.Equal(t, "projA", res.Files[0].Project)
	assert.Equal(t, "config.go", res.Files[0].FilePath)
	assert.Equal(t, 2, res.Files[0].CallCount)
	assert.Equal(t, "projB", res.Files[1].Project)
	assert.Equal(t, "config.go", res.Files[1].FilePath)
	assert.Equal(t, 1, res.Files[1].CallCount)
	assert.False(t, res.HasMore)
}

func TestRecentFileActivityOrdersWithinOneSecond(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "proj", "s000", 1, 0, "shared.go", "2026-06-24T10:00:02Z")
	seedEdit(t, d, "proj", "s310", 1, 0, "shared.go", "2026-06-24T10:00:02.31Z")
	seedEdit(t, d, "proj", "s319", 1, 0, "shared.go", "2026-06-24T10:00:02.319Z")
	seedEdit(t, d, "proj", "s500", 1, 0, "shared.go", "2026-06-24T10:00:02.5Z")
	seedEdit(t, d, "proj", "other", 1, 0, "other.go", "2026-06-24T10:00:02.4Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	shared := res.Files[0]
	assert.Equal(t, "shared.go", shared.FilePath)
	assert.Equal(t, "s500", shared.LastSessionID)
	assert.Equal(t, "2026-06-24T10:00:02.5Z", shared.LastActivityAt)
	var order []string
	for _, c := range shared.Calls {
		order = append(order, c.SessionID)
	}
	assert.Equal(t, []string{"s500", "s319", "s310", "s000"}, order)
}

func TestRecentFileActivityMixedOutcomes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedEdit(t, d, "proj", "sA", 1, 0, "ticket.txt", "2026-06-24T10:00:00Z",
		ToolResultEvent{Source: "tool_result", Content: "Saved"})
	seedEdit(t, d, "proj", "sB", 1, 0, "ticket.txt", "2026-06-24T10:01:00Z",
		ToolResultEvent{Source: "tool_result", Status: "errored", Content: "Cannot edit: No matching text"})

	res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{Search: "ticket"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	file := res.Files[0]
	assert.Equal(t, 2, file.CallCount)
	assert.Equal(t, "sB", file.LastSessionID)
	assert.Equal(t, "errored", file.LastOutcome)
	assert.Equal(t, "sA", file.LastCompletedSessionID)
	assert.Equal(t, "2026-06-24T10:00:00Z", file.LastCompletedAt)
	require.Len(t, file.Calls, 2)
	assert.Equal(t, "errored", file.Calls[0].Outcome)
	assert.Equal(t, "completed", file.Calls[1].Outcome)
}

func TestRecentFileActivityCodexPatchProjections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, agent, tool, firstID, secondID, secondStatus, want string }{
		{"shared", "codex", "apply_patch", "patch", "patch", "", "errored"},
		{"distinct missing", "codex", "apply_patch", "patch#1", "patch#2", "", "unknown"},
		{"distinct result", "codex", "apply_patch", "patch#1", "patch#2", "completed", "completed"},
		{"noncodex", "claude", "apply_patch", "same", "same", "", "unknown"},
		{"other", "codex", "Edit", "same", "same", "", "unknown"},
		{"blank", "codex", "apply_patch", "", "", "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "s", Project: "proj", Machine: defaultMachine, Agent: tc.agent}))
			calls := []ToolCall{
				{ToolName: "apply_patch", Category: "Edit", ToolUseID: tc.firstID, FilePath: "first.txt", ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "errored"}}},
				{ToolName: tc.tool, Category: "Edit", ToolUseID: tc.secondID, FilePath: "second.txt", CallIndex: 1},
			}
			if tc.secondStatus != "" {
				calls[1].ResultEvents = []ToolResultEvent{{Source: "tool_result", Status: tc.secondStatus}}
			}
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: calls}}))
			res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{Search: "second.txt"})
			require.NoError(t, err)
			require.Len(t, res.Files, 1)
			assert.Equal(t, tc.want, res.Files[0].LastOutcome)
		})
	}
}

func TestRecentFileActivityRecordedSuccessIgnoresAnalysis(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedEdit(t, d, "proj", "old", 1, 0, "ticket.txt", "2026-06-24T10:00:00Z", ToolResultEvent{Source: "tool_result", Content: "Saved"})
	seedEdit(t, d, "proj", "failed", 1, 0, "ticket.txt", "2026-06-24T10:01:00Z", ToolResultEvent{Source: "tool_result", Content: "FAILED"})
	_, err := d.getWriter().Exec(t.Context(), `UPDATE tool_calls SET observed_outcome = 'errored' WHERE session_id = 'failed'`)
	require.NoError(t, err)
	res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "completed", res.Files[0].LastOutcome)
	assert.Equal(t, "failed", res.Files[0].LastCompletedSessionID)
	assert.Equal(t, 2, res.Files[0].CallCount)
}

func TestRecentFileActivityPagedCompletion(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedEdit(t, d, "proj", "old", 1, 0, "page.txt", "2026-06-24T10:00:00Z", ToolResultEvent{Source: "tool_result", Status: "completed"})
	seedEdit(t, d, "proj", "new", 1, 0, "page.txt", "2026-06-24T10:01:00Z", ToolResultEvent{Source: "tool_result", Status: "errored"})
	seedEdit(t, d, "proj", "newer", 1, 0, "other.txt", "2026-06-24T10:02:00Z")
	res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{Limit: 1, Offset: 1, MaxCallsPerFile: 1})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	f := res.Files[0]
	assert.Equal(t, "page.txt", f.FilePath)
	assert.Equal(t, 2, f.CallCount)
	assert.Equal(t, 2, f.SessionCount)
	assert.Equal(t, "errored", f.LastOutcome)
	assert.Equal(t, "old", f.LastCompletedSessionID)
	assert.Equal(t, "2026-06-24T10:00:00Z", f.LastCompletedAt)
	require.Len(t, f.Calls, 1)
	assert.Equal(t, "new", f.Calls[0].SessionID)
}

func TestRecentFileActivityTerminalEvent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tc := range []struct {
		name     string
		statuses []string
		want     string
		content  string
	}{
		{"missing", nil, "unknown", ""},
		{"pending", []string{"running"}, "unknown", ""},
		{"failed", []string{"denied"}, "errored", ""},
		{"retried", []string{"errored", "completed"}, "completed", ""},
		{"success", []string{"success"}, "completed", ""},
		{"failure text", []string{""}, "completed", "FAILED"},
	} {
		var events []ToolResultEvent
		for _, status := range tc.statuses {
			events = append(events, ToolResultEvent{Source: "tool_result", Status: status, Content: tc.content})
		}
		seedEdit(t, d, "proj", tc.name, 1, 0, tc.name, "", events...)
		res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{Search: tc.name})
		require.NoError(t, err)
		require.Len(t, res.Files, 1)
		f := res.Files[0]
		require.Len(t, f.Calls, 1)
		assert.Equal(t, tc.want, f.Calls[0].Outcome, tc.name)
		assert.Equal(t, tc.want, f.LastOutcome, tc.name)
		if tc.want == "completed" {
			assert.Empty(t, f.LastCompletedAt)
			assert.Equal(t, tc.name, f.LastCompletedSessionID)
		} else {
			assert.Empty(t, f.LastCompletedSessionID)
		}
	}
	// Independent calls in one message retain their own result events.
	insertSession(t, d, "sTie", "proj")
	msg := Message{
		SessionID:     "sTie",
		Ordinal:       1,
		Role:          "assistant",
		Content:       "[Edit: tie.go x2]",
		ContentLength: 17,
		Timestamp:     "2026-06-24T10:00:00Z",
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 0,
				ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "success"}},
			},
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 1,
				ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "error"}},
			},
		},
	}
	require.NoError(t, d.InsertMessages(t.Context(), []Message{msg}), "insert tie message")

	res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{Search: "tie.go", MaxCallsPerFile: 5})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2, "both edits inlined")
	assert.Equal(t, "errored", res.Files[0].LastOutcome)
	assert.Equal(t, "completed", res.Files[0].Calls[1].Outcome)
}

func TestRecentFileActivityExcludesTrash(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "proj", "sLive", 1, 0, "main.go", "2026-06-24T10:00:00Z")
	seedEditTrashed(t, d, "proj", "sDead", 1, 0, "deleted.go", "2026-06-24T11:00:00Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "trashed session's edits must be excluded")
	assert.Equal(t, "main.go", res.Files[0].FilePath)
}

func TestRecentFileActivityProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "alpha", "sAlpha", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "beta", "sBeta", 1, 0, "b.go", "2026-06-24T10:00:00Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project filter should narrow to alpha only")
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha,beta"})
	require.NoError(t, err)
	assert.Len(t, res.Files, 2)

	seedEdit(t, d, ",", "sComma", 1, 0, "comma.go", "2026-06-24T10:00:00Z")
	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: ","})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, ",", res.Files[0].Project)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: " "})
	require.NoError(t, err)
	assert.Len(t, res.Files, 3)
}

func TestRecentFileActivitySearchFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	for i, path := range []string{
		"internal/db/Recent.go", "internal/server/handler.go",
		"docs/café.md", "docs/cafe.md", "docs/κόσμος.md", "docs/Kelvin.md",
		"été/report_12%.csv", "été/reporta12%.csv", "été/report_129.csv",
		"docs/ſet.md", "docs/key.md",
	} {
		seedEdit(t, d, "proj", "s1", i, 0, path, "2026-06-24T10:00:00Z")
	}

	for _, tc := range []struct{ search, want string }{
		{"recent", "internal/db/Recent.go"},
		{"server/", "internal/server/handler.go"},
		{"café", "docs/café.md"},
		{"CAFé", "docs/café.md"},
		{"CAFÉ", "docs/café.md"},
		{"ΚΌΣΜΟΣ", "docs/κόσμος.md"},
		{"KELVIN", "docs/Kelvin.md"},
		{"set", "docs/ſet.md"},
		{"Key", "docs/key.md"},
		{"report_12%", "été/report_12%.csv"},
		{"ÉTÉ/report_12%", "été/report_12%.csv"},
	} {
		t.Run(tc.search, func(t *testing.T) {
			res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: tc.search})
			require.NoError(t, err)
			require.Len(t, res.Files, 1)
			assert.Equal(t, tc.want, res.Files[0].FilePath)
		})
	}

	// Project and search compose.
	seedEdit(t, d, "other", "s5", 1, 0, "internal/db/Recent.go", "2026-06-24T06:00:00Z")
	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "proj", Search: "recent"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project and search both apply")
	assert.Equal(t, "proj", res.Files[0].Project)
}

func TestRecentFileActivityTruncationAndHasMore(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Three distinct files in same project.
	seedEdit(t, d, "proj", "s1", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "s2", 1, 0, "b.go", "2026-06-24T09:00:00Z")
	seedEdit(t, d, "proj", "s3", 1, 0, "c.go", "2026-06-24T08:00:00Z")

	// Limit=2: HasMore should be true, only 2 files returned.
	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, res.Files, 2, "only Limit files should be returned")
	assert.True(t, res.HasMore, "HasMore should be true when more files exist")

	// MaxCallsPerFile=1 with a file that has 2 edits => CallsTruncated.
	seedEdit(t, d, "proj", "s1", 2, 0, "a.go", "2026-06-24T11:00:00Z")
	res2, err := d.RecentFileActivity(ctx, RecentFileActivityParams{MaxCallsPerFile: 1})
	require.NoError(t, err)
	var found bool
	for _, f := range res2.Files {
		if f.FilePath == "a.go" {
			assert.True(t, f.CallsTruncated, "a.go has 2 edits, MaxCallsPerFile=1 => truncated")
			assert.Len(t, f.Calls, 1, "only 1 edit inlined")
			found = true
		}
	}
	assert.True(t, found, "a.go should appear in result")
}

func TestRecentFileActivityNullTimestampsSortLast(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// File with a real timestamp.
	seedEdit(t, d, "proj", "sReal", 1, 0, "real.go", "2026-06-24T10:00:00Z")
	// File with a null timestamp (empty string maps to NULL in INSERT path).
	seedEdit(t, d, "proj", "sNull", 1, 0, "null.go", "")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "both files should appear")
	// real.go (has timestamp) should sort before null.go (NULL timestamp).
	assert.Equal(t, "real.go", res.Files[0].FilePath, "timestamped file first")
	assert.Equal(t, "null.go", res.Files[1].FilePath, "null-timestamp file last")
}

func TestRecentFileActivityTieByCallIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Same session, same ordinal, two Edit calls: callIndex 1 and 0.
	// Higher call_index (1) should rank first (rn=1).
	insertSession(t, d, "sTie", "proj")
	msg := Message{
		SessionID:     "sTie",
		Ordinal:       1,
		Role:          "assistant",
		Content:       "[Edit: tie.go x2]",
		ContentLength: 17,
		Timestamp:     "2026-06-24T10:00:00Z",
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 0,
			},
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 1,
			},
		},
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{msg}), "insert tie message")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{MaxCallsPerFile: 5})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2, "both edits inlined")
	// The first entry in Calls must have the higher call_index.
	assert.Equal(t, 1, res.Files[0].Calls[0].CallIndex, "higher call_index ranks first")
	assert.Equal(t, 0, res.Files[0].Calls[1].CallIndex)
}

func TestRecentFileActivityFileGroupTieByCallIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// One message edits two files at the same timestamp/ordinal. The later
	// tool call (call_index 1) must rank its file ahead, even though its path
	// sorts lexically lower. Guards the file_page last_call_index tie-breaker.
	insertSession(t, d, "sGroup", "proj")
	msg := Message{
		SessionID:     "sGroup",
		Ordinal:       1,
		Role:          "assistant",
		Content:       "[Edit: zzz.go then aaa.go]",
		ContentLength: 26,
		Timestamp:     "2026-06-24T10:00:00Z",
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: "sGroup", ToolName: "Edit", Category: "Edit",
				FilePath: "zzz.go",
			},
			{
				SessionID: "sGroup", ToolName: "Edit", Category: "Edit",
				FilePath: "aaa.go",
			},
		},
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{msg}), "insert group message")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	assert.Equal(t, "aaa.go", res.Files[0].FilePath, "later call_index file first")
	assert.Equal(t, "zzz.go", res.Files[1].FilePath)
}

func TestRecentFileActivityFingerprint(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedEdit(t, d, "proj", "s1", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "s1", 2, 0, "a.go", "2026-06-24T11:00:00Z")
	_, err := d.getWriter().Exec(t.Context(), `UPDATE tool_calls SET tool_use_id = 'same', input_json = CASE WHEN message_id = (SELECT id FROM messages WHERE session_id = 's1' AND ordinal = 1) THEN '{"text":"one"}' ELSE '{"text":"two"}' END`)
	require.NoError(t, err)
	res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2)
	calls := res.Files[0].Calls
	assert.Equal(t, "same", calls[0].ToolUseID)
	assert.Equal(t, calls[0].ToolUseID, calls[1].ToolUseID)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"two"}`}).Fingerprint(), calls[0].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"one"}`}).Fingerprint(), calls[1].CallFingerprint)
	assert.NotEqual(t, calls[0].CallFingerprint, calls[1].CallFingerprint)
}

func TestRecentFileActivityRecordedDirectories(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "proj", "one", 1, 0, "package.json", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "two", 1, 0, "package.json", "2026-06-24T11:00:00Z")
	seedEdit(t, d, "proj", "absolute", 1, 0, "/proj/one/package.json", "2026-06-24T12:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = '/proj/' || id")
	require.NoError(t, err)

	page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.True(t, page.HasMore)
	file := page.Files[0]
	assert.Equal(t, "/proj/one/package.json", file.FilePath)
	assert.Equal(t, 2, file.CallCount)
	assert.Equal(t, 2, file.SessionCount)
	require.Len(t, file.Calls, 2)
	assert.Equal(t, "absolute", file.Calls[0].SessionID)
	assert.Equal(t, "one", file.Calls[1].SessionID)

	page, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Search: "/proj/two/"})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "/proj/two/package.json", page.Files[0].FilePath)
	assert.Equal(t, 1, page.Files[0].CallCount)
}

func TestRecentFileActivityFullWindowsSearch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "proj", "win", 1, 0, "src/App.tsx", "2026-06-24T11:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = ? WHERE id = 'win'", `C:\Work`)
	require.NoError(t, err)

	page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: `c:\work\src\app.tsx`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "C:/Work/src/App.tsx", page.Files[0].FilePath)
}

func TestRecentFileActivityWindowsPath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "proj", "older", 1, 0, "c:/work/src/app.tsx", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "newer", 1, 0, `src\App.tsx`, "2026-06-24T11:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = ? WHERE id = 'newer'", `C:\Work`)
	require.NoError(t, err)

	page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: `src\App.tsx`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "C:/Work/src/App.tsx", page.Files[0].FilePath)
	assert.Equal(t, 2, page.Files[0].CallCount)
	assert.Len(t, page.Files[0].Calls, 2)
}

func TestRecentFileActivityLiteralBackslash(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "proj", "unix", 1, 0, `a\b.go`, "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "unix", 2, 0, "a/b.go", "2026-06-24T11:00:00Z")
	seedEdit(t, d, "proj", "unknown", 1, 0, `src\app.py`, "2026-06-24T12:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = '/repo' WHERE id = 'unix'")
	require.NoError(t, err)
	page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: `a\b.go`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, `/repo/a\b.go`, page.Files[0].FilePath)
	page, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Search: `src\app.py`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, `src\app.py`, page.Files[0].FilePath)
}

func TestRecentFileActivitySearchIncludesAbsoluteEdits(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "other", "other-absolute", 1, 0, "/proj/a.go", "2026-06-24T12:00:00Z")
	seedEdit(t, d, "proj", "relative", 1, 0, "../a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "absolute", 1, 0, "/proj/a.go", "2026-06-24T11:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = '/proj/sub' WHERE id = 'relative'")
	require.NoError(t, err)

	page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: "../"})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	file := page.Files[0]
	assert.Equal(t, "/proj/a.go", file.FilePath)
	assert.Equal(t, 2, file.CallCount)
	assert.Equal(t, 2, file.SessionCount)
	assert.Equal(t, "2026-06-24T11:00:00Z", file.LastActivityAt)
	require.Len(t, file.Calls, 2)
	assert.Equal(t, "absolute", file.Calls[0].SessionID)
	assert.Equal(t, "relative", file.Calls[1].SessionID)
}

func TestResolveRecordedPathLiteralTilde(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/repo/~/.config/app", ResolveRecordedPath("~/.config/app", "/repo"))
	assert.Equal(t, "c:/repo/~/.config/app", ResolveRecordedPath("~/.config/app", "C:/repo"))
}

func TestRecentFileActivityArchivedCodexOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, agent, tool, source, status, content, want string }{
		{"verification", "codex", "apply_patch", "custom_tool_call_output", "completed", "apply_patch verification failed: missing", "errored"},
		{"exit one", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 1\nWall time: 1\nOutput:\n", "errored"},
		{"exit zero", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 0\n", "completed"},
		{"empty failure", "codex", "apply_patch", "custom_tool_call_output", "", "Exit code: 1", "errored"},
		{"empty success", "codex", "apply_patch", "custom_tool_call_output", "", "ok", "completed"},
		{"not prefix", "codex", "apply_patch", "custom_tool_call_output", "completed", "prefix Exit code: 1", "completed"},
		{"wrong agent", "claude", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 1", "completed"},
		{"wrong tool", "codex", "Edit", "custom_tool_call_output", "completed", "Exit code: 1", "completed"},
		{"wrong source", "codex", "apply_patch", "tool_result", "completed", "Exit code: 1", "completed"},
		{"explicit failure", "codex", "apply_patch", "custom_tool_call_output", "errored", "ok", "errored"},
		{"garbage", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 1garbage", "errored"},
		{"truncated", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 1\nWall", "errored"},
		{"zero zero", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 00\n", "completed"},
		{"zero one", "codex", "apply_patch", "custom_tool_call_output", "completed", "Exit code: 01\n", "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "archived", Project: "proj", Machine: defaultMachine, Agent: tc.agent}))
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "archived", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolName: tc.tool, Category: "Edit", FilePath: "file.txt", ResultEvents: []ToolResultEvent{{Source: tc.source, Status: tc.status, Content: tc.content}}}}}}))
			res, err := d.RecentFileActivity(t.Context(), RecentFileActivityParams{})
			require.NoError(t, err)
			require.Len(t, res.Files, 1)
			assert.Equal(t, tc.want, res.Files[0].LastOutcome)
		})
	}
}

func TestRecentFileActivityEventIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	query := BuildRecentFileActivityQuery(NormalizeRecentFileActivityParams(RecentFileActivityParams{}), b, b.Add(`[["","a","a","a","a"]]`))
	rows, err := d.getReader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, b.Args()...)
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "idx_tool_result_events_call")
}
