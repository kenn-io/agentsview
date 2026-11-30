package db

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestRepositoryTouchesFollowUniqueCalls(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "session", Agent: "codex", Machine: "local"}))
	obs := &export.ProjectIdentityObservation{Project: "app", RootPath: "/workspace/app"}
	original := []Message{{SessionID: "session", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouch: obs}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", original))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches WHERE session_id='session' AND message_ordinal=1`).Scan(&count))
	assert.Equal(t, 1, count)
	moved := []Message{{SessionID: "session", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches WHERE session_id='session' AND message_ordinal=3`).Scan(&count))
	assert.Equal(t, 1, count)
	moved[0].ToolCalls[0].InputJSON = `{"path":"other"}`
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches WHERE session_id='session'`).Scan(&count))
	assert.Zero(t, count)
}

func TestRepositoryTouchSurvivesTranscriptOnlyReparse(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file", InputJSON: `{"path":"/workspace/app/file"}`, RepositoryTouch: &export.ProjectIdentityObservation{Project: "app"}}
	msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	msgs[0].ToolCalls[0].RepositoryTouch = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches WHERE session_id='s'`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestCopyRepositoryTouchesAfterReparse(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouch: &export.ProjectIdentityObservation{Project: "app", RootPath: "/workspace/app"}}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, source.Close())
	dest := testDBAtPath(t, filepath.Join(dir, "dest.db"), "destination")
	t.Cleanup(func() { _ = dest.Close() })
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call.RepositoryTouch = nil
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	var count int
	require.NoError(t, dest.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches WHERE session_id='s' AND message_ordinal=3`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestRepositoryTouchBackfillRechecksCall(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "read", InputJSON: `{"path":"file"}`}}}}))
	_, err := d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, repositoryBackfillCursorKey)
	require.NoError(t, err)
	calls, err := d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	calls[0].Call.RepositoryTouch = &export.ProjectIdentityObservation{Project: "app"}
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET input_json='changed' WHERE id=?`, calls[0].ID)
	require.NoError(t, err)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_repository_touches`).Scan(&count))
	assert.Zero(t, count)
	calls, err = d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	assert.Empty(t, calls)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
	var cursor string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&cursor))
	assert.Equal(t, "done", cursor)
}

func TestRepositoryTouchBackfillResumesAtNextBatch(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	message := Message{SessionID: "s", Ordinal: 1, Role: "assistant"}
	for i := 0; i < 101; i++ {
		message.ToolCalls = append(message.ToolCalls, ToolCall{ToolName: "Read"})
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{message}))
	_, err := d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, repositoryBackfillCursorKey)
	require.NoError(t, err)
	first, err := d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	require.Len(t, first, 100)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, first))
	last, err := d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	require.Len(t, last, 1)
	assert.Greater(t, last[0].ID, first[99].ID)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, last))
	empty, err := d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	assert.Empty(t, empty)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, empty))
}
