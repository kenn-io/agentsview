package db

import (
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/signals"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedEdit inserts a session (project, deleted_at NULL), a message (ordinal,
// timestamp), and one Edit tool_call (filePath, callIndex) using the real
// insert paths.
func seedEdit(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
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
				SessionID: sessionID,
				ToolName:  "Edit",
				Category:  "Edit",
				FilePath:  filePath,
				CallIndex: callIndex,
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

func TestRecentFileActivityExcludesTrash(t *testing.T) {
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
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "alpha", "sAlpha", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "beta", "sBeta", 1, 0, "b.go", "2026-06-24T10:00:00Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project filter should narrow to alpha only")
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)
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

func TestMultiFilePatchActivity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "patch", "project", func(s *Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 1
	})
	msg := asstMsgAt("patch", 0, "[Patch]", "2024-06-01T09:00:00Z")
	msg.HasToolUse = true
	msg.ToolCalls = []ToolCall{
		{SessionID: "patch", ToolName: "apply_patch", Category: "Edit", FilePath: "/w/a"},
		{SessionID: "patch", ToolName: "apply_patch", Category: "PatchFile", FilePath: "/w/b", CallIndex: 1},
	}
	insertMessages(t, d, msg)
	hidden, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Category: "PatchFile"})
	require.NoError(t, err)
	assert.Empty(t, hidden.Files)
	for _, category := range []string{"", "Edit"} {
		activity, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Category: category})
		require.NoError(t, err)
		require.Len(t, activity.Files, 2)
		for _, file := range activity.Files {
			require.Len(t, file.Calls, 1)
			assert.Equal(t, "Edit", file.Calls[0].Category)
		}
	}
	history, err := d.FileHistory(ctx, FileHistoryParams{Path: "/w/b", WritesOnly: true, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, history.EditCount)
	tools, err := d.GetAnalyticsTools(ctx, AnalyticsFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 1, tools.TotalCalls)
}

func TestFailedPatchFileHistory(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "failed", "project")
	msg := asstMsgAt("failed", 0, "[Patch]", "2024-06-01T09:00:00Z")
	msg.HasToolUse = true
	msg.ToolCalls = []ToolCall{
		{SessionID: "failed", ToolName: "apply_patch", Category: "Edit", FilePath: "/w/a", ObservedOutcome: new("errored")},
		{SessionID: "failed", ToolName: "apply_patch", Category: "PatchFile", FilePath: "/w/b", CallIndex: 1},
	}
	insertMessages(t, d, msg)
	history, err := d.FileHistory(t.Context(), FileHistoryParams{Path: "/w/b", WritesOnly: true, Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, history.EditCount)
	assert.Empty(t, history.Calls)
}
