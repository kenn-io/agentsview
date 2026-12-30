package rebuilddb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

func TestToolPayloadRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project")
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.AddDate(0, 0, -30)
	old := cutoff.Add(-time.Hour).Format(time.RFC3339)
	call := func(i int, stamp string) db.Message {
		return db.Message{
			SessionID: "session", Ordinal: i, Timestamp: stamp, Role: "assistant", Content: "Checking", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "exec_command", ToolUseID: "reused", Category: "Bash", InputJSON: `{"cmd":"echo example"}`,
				ResultContent: "output", ResultEvents: []db.ToolResultEvent{{Content: "output", Status: "success", Timestamp: now.Format(time.RFC3339)}},
			}},
		}
	}
	msgs := []db.Message{
		call(0, old), call(1, cutoff.In(time.FixedZone("west", -7*3600)).Format(time.RFC3339)), call(2, ""),
		{SessionID: "session", Ordinal: 3, Role: "tool", Content: "old standalone result", Timestamp: old},
		{SessionID: "session", Ordinal: 4, Role: "user", Content: "keep this prompt", Timestamp: old},
	}
	msgs[0].Content = "Checking\n[Bash]\n$ echo historicalargument"
	msgs[0].ToolCalls[0].InputJSON = `{"command":"echo historicalargument"}`
	msgs[0].ToolCalls[0].ToolName = "Bash"
	coretest.InsertMessages(t, d.DB, msgs...)
	search := searchdb.New(d.DB)
	matches := func() int {
		t.Helper()
		page, err := search.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "historicalargument", Mode: "substring", Sources: []string{"messages", "tool_input"},
			SessionID: "session", IncludeOneShot: true, IncludeAutomated: true, IncludeChildren: true,
		})
		require.NoError(t, err)
		return len(page.Matches)
	}
	require.Positive(t, matches())
	n, err := d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	require.Zero(t, n)
	before, err := d.GetAllMessages(ctx, "session")
	require.NoError(t, err)
	require.NotEmpty(t, before[0].ToolCalls[0].ResultContent)
	beforeRevision, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	d.ToolPayloadRetentionDays = 30
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	check := func() {
		t.Helper()
		got, err := d.GetAllMessages(ctx, "session")
		require.NoError(t, err)
		require.Len(t, got, len(msgs))
		assert.Equal(t, "Checking\n[Bash]", got[0].Content)
		assert.Zero(t, matches())
		require.Len(t, got[0].ToolCalls, 1)
		tc := got[0].ToolCalls[0]
		assert.Equal(t, "Bash", tc.ToolName)
		assert.Empty(t, tc.InputJSON)
		assert.Empty(t, tc.ResultContent)
		assert.Equal(t, len("output"), tc.ResultContentLength)
		require.Len(t, tc.ResultEvents, 1)
		assert.Equal(t, "success", tc.ResultEvents[0].Status)
		assert.Empty(t, tc.ResultEvents[0].Content)
		assert.Equal(t, len("output"), tc.ResultEvents[0].ContentLength)
		for _, i := range []int{1, 2} {
			assert.Equal(t, "output", got[i].ToolCalls[0].ResultContent)
			assert.NotEmpty(t, got[i].ToolCalls[0].InputJSON)
		}
		assert.Empty(t, got[3].Content)
		assert.Equal(t, "keep this prompt", got[4].Content)
	}
	check()
	after, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	assert.NotEqual(t, beforeRevision, after)
	n, err = d.ExpireToolPayloads(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, n)
	repeat, err := d.TranscriptRevision(ctx, "session")
	require.NoError(t, err)
	assert.Equal(t, after, repeat)
	// The exact boundary above has since passed. Move that call inside the
	// window to exercise reimport without relying on wall-clock precision.
	msgs[1].Timestamp = now.Format(time.RFC3339)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", msgs))
	check()
	_, err = d.WriteSessionIncremental(ctx, "session", nil, db.IncrementalSessionUpdate{ToolCallResultUpdates: []db.ToolCallResultUpdate{{
		ToolUseID: "reused", Position: db.ToolCallPosition{MessageOrdinal: 0}, Events: []db.ToolResultEvent{{Content: "late output", Timestamp: now.Format(time.RFC3339)}},
	}}})
	require.NoError(t, err)
	got, err := d.GetAllMessages(ctx, "session")
	require.NoError(t, err)
	require.Len(t, got[0].ToolCalls[0].ResultEvents, 2)
	assert.Empty(t, got[0].ToolCalls[0].ResultEvents[1].Content)
	assert.Empty(t, got[0].ToolCalls[0].ResultContent)
}

func TestToolPayloadRetentionStaging(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.ToolPayloadRetentionDays = 30
	coretest.InsertSession(t, d.DB, "staged", "project")
	stage := coretest.NewScratchStagedResults(t)
	stage.AddEvent(t, "call", "staged output")
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged", []db.Message{{
		SessionID: "staged", Role: "assistant", Timestamp: time.Now().AddDate(0, 0, -40).Format(time.RFC3339), HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", InputJSON: "input"}},
	}}, stage, nil, nil))
	got, err := d.GetAllMessages(t.Context(), "staged")
	require.NoError(t, err)
	require.Len(t, got[0].ToolCalls[0].ResultEvents, 1)
	assert.Empty(t, got[0].ToolCalls[0].InputJSON)
	assert.Empty(t, got[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, len("staged output"), got[0].ToolCalls[0].ResultEvents[0].ContentLength)
}
