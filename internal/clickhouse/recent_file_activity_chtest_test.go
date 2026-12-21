//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestRecentFileActivityOutcomes(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	for i, id := range []string{"first", "second"} {
		ts := []string{"2026-06-24T10:00:00Z", "2026-06-24T10:01:00Z"}[i]
		edit := db.ToolCall{ToolName: "Edit", Category: "Edit", FilePath: "ticket.txt"}
		read := db.ToolCall{ToolName: "Read", Category: "Read", FilePath: "ticket.txt", CallIndex: 1}
		event := db.ToolResultEvent{Source: "tool_result"}
		if id == "second" {
			event.Status = "errored"
			event.Content = "Cannot edit"
		}
		edit.ResultEvents = []db.ToolResultEvent{event}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session:     fixtureSession(id, "proj", "Edit ticket", ts, 1),
			Messages:    []db.Message{fixtureMessage(id, 0, "assistant", "Edit ticket", ts, edit, read)},
			DataVersion: db.CurrentDataVersion(), ReplaceMessages: true,
		}})
		require.NoError(t, err)
	}

	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	edits, err := store.RecentFileActivity(ctx, db.RecentFileActivityParams{Project: "proj", MaxCallsPerFile: 1})
	require.NoError(t, err)
	require.Len(t, edits.Files, 1)
	f := edits.Files[0]
	require.Len(t, f.Calls, 1)
	assert.Equal(t, "errored", f.Calls[0].Outcome)
	assert.Equal(t, "errored", f.LastOutcome)
	assert.Equal(t, "first", f.LastCompletedSessionID)
	assert.NotEmpty(t, f.LastCompletedAt)

	reads, err := store.RecentFileActivity(ctx, db.RecentFileActivityParams{Project: "proj", Category: "Read"})
	require.NoError(t, err)
	require.Len(t, reads.Files, 1)
	assert.Equal(t, "unknown", reads.Files[0].LastOutcome)
	assert.Empty(t, reads.Files[0].LastCompletedSessionID)
}

func TestRecentFileActivityCodexPatchProjections(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	for i, id := range []string{"old", "new"} {
		ts := []string{"2026-06-24T10:00:00Z", "2026-06-24T10:01:00Z"}[i]
		session := fixtureSession(id, "proj", "Patch", ts, 1)
		session.Agent = "codex"
		calls := []db.ToolCall{
			{ToolName: "apply_patch", Category: "Edit", ToolUseID: "patch", FilePath: "ticket.txt", ResultEvents: []db.ToolResultEvent{{Source: "custom_tool_call_output", Status: "completed", Content: []string{"Exit code: 0\n", "Exit code: 1\nWall time: 1.0 seconds\nOutput:\n"}[i]}}},
			{ToolName: "apply_patch", Category: "Edit", ToolUseID: "patch", FilePath: "other.txt", CallIndex: 1},
			{ToolName: "apply_patch", Category: "Edit", ToolUseID: "patch#2", FilePath: "distinct.txt", CallIndex: 2, ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "completed"}}},
		}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, Messages: []db.Message{fixtureMessage(id, 0, "assistant", "Patch", ts, calls...)}, DataVersion: db.CurrentDataVersion(), ReplaceMessages: true}})
		require.NoError(t, err)
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	res, err := store.RecentFileActivity(ctx, db.RecentFileActivityParams{Project: "proj"})
	require.NoError(t, err)
	require.Len(t, res.Files, 3)
	for _, f := range res.Files {
		if f.FilePath == "distinct.txt" {
			assert.Equal(t, "completed", f.LastOutcome)
			continue
		}
		assert.Equal(t, "errored", f.LastOutcome, f.FilePath)
		assert.Equal(t, "old", f.LastCompletedSessionID, f.FilePath)
	}
}
