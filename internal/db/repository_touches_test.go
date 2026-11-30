package db

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestRepositoryReferenceAcceptsNormalizedRemotePorts(t *testing.T) {
	for _, remote := range []string{"example.com/app", "example.com:22/app", "example.com:443/app"} {
		ref := &export.ProjectReference{DisplayLabel: "app", Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + strings.Repeat("a", 64), RepositoryKey: "repo1:sha256:" + strings.Repeat("b", 64), Kind: export.ProjectKindGitRemote, NormalizedRemote: remote}}
		require.NoError(t, ValidateRepositoryReference(ref), remote)
	}
}

// testTouch returns a valid catalog-safe reference for a remote repository.
func testTouch(name string) []export.ProjectReference {
	digest := sha256.Sum256([]byte(name))
	key := hex.EncodeToString(digest[:])
	return []export.ProjectReference{{DisplayLabel: name, Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + key, RepositoryKey: "repo1:sha256:" + key, Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/" + name}}}
}

// savedTouchLabels returns the final touch label of each call with evidence,
// keyed by message ordinal.
func savedTouchLabels(t *testing.T, d *DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := d.getReader().QueryContext(t.Context(), `SELECT m.ordinal,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	labels := map[int]string{}
	for rows.Next() {
		var ordinal int
		var call ToolCall
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw))
		refs, err := decodeRepositoryTouches(raw, call)
		require.NoError(t, err)
		if len(refs) > 0 {
			labels[ordinal] = refs[len(refs)-1].DisplayLabel
		}
	}
	require.NoError(t, rows.Err())
	return labels
}

func TestRepositoryTouchesFollowUniqueCalls(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "session", Agent: "codex", Machine: "local"}))
	original := []Message{{SessionID: "session", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("app")}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", original))
	assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, d, "session"))
	moved := []Message{{SessionID: "session", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Equal(t, map[int]string{3: "app"}, savedTouchLabels(t, d, "session"))
	// A changed call reusing the tool ID at the same position inherits nothing.
	moved[0].ToolCalls[0].InputJSON = `{"path":"other"}`
	moved[0].ToolCalls[0].RepositoryTouches = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Empty(t, savedTouchLabels(t, d, "session"))
}

func TestRepositoryTouchKeepsOriginalIdentity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("child")}
	msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	msgs[0].ToolCalls[0].RepositoryTouches = testTouch("parent")
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	assert.Equal(t, map[int]string{1: "child"}, savedTouchLabels(t, d, "s"))
}

func TestRepositoryTouchWithoutToolIDSurvivesUniqueReparse(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: testTouch("app")}
	msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	msgs[0].Ordinal = 2
	msgs[0].ToolCalls[0].RepositoryTouches = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	assert.Equal(t, map[int]string{2: "app"}, savedTouchLabels(t, d, "s"))
	msgs[0].ToolCalls[0].RepositoryTouches = nil
	msgs[0].ToolCalls = append(msgs[0].ToolCalls, msgs[0].ToolCalls[0])
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	assert.Empty(t, savedTouchLabels(t, d, "s"))
}

func TestRepositoryTouchReplacementRollsBackWithMessages(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "before", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: testTouch("app")}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	_, err := d.getWriter().ExecContext(ctx, `CREATE TRIGGER fail_repository_touch BEFORE INSERT ON tool_calls WHEN NEW.repository_touches IS NOT NULL BEGIN SELECT RAISE(FAIL, 'touch failed'); END`)
	require.NoError(t, err)
	msgs[0].Content = "after"
	msgs[0].ToolCalls[0].RepositoryTouches = nil
	require.ErrorContains(t, d.ReplaceSessionMessages(ctx, "s", msgs), "touch failed")
	var content string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT content FROM messages WHERE session_id='s'`).Scan(&content))
	assert.Equal(t, "before", content)
	assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, d, "s"))
}

func TestRepositoryTouchSurvivesTranscriptOnlyReparse(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file", InputJSON: `{"path":"/workspace/app/file"}`, RepositoryTouches: testTouch("app")}
	msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	msgs[0].ToolCalls[0].RepositoryTouches = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, d, "s"))
}

func TestCopyRepositoryTouchesAfterReparse(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("app")}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, source.Close())
	dest := testDBAtPath(t, filepath.Join(dir, "dest.db"), "destination")
	t.Cleanup(func() { _ = dest.Close() })
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call.RepositoryTouches = testTouch("other")
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	assert.Equal(t, map[int]string{3: "app"}, savedTouchLabels(t, dest, "s"))
}

func TestFutureRepositoryTouchesFailRebuildCopy(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	call := ToolCall{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("app")}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	_, err := source.getWriter().ExecContext(ctx, `UPDATE tool_calls SET repository_touches=json_set(repository_touches,'$.version',2), input_json='{"path":"changed"}'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	dest := testDBAtPath(t, filepath.Join(dir, "dest.db"), "destination")
	t.Cleanup(func() { _ = dest.Close() })
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	require.ErrorContains(t, dest.CopySessionMetadataFrom(ctx, sourcePath), "unsupported repository touches version 2")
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
	calls[0].Call.RepositoryTouches = testTouch("app")
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET input_json='changed' WHERE id=?`, calls[0].ID)
	require.NoError(t, err)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_calls WHERE repository_touches IS NOT NULL`).Scan(&count))
	assert.Zero(t, count)
	calls, err = d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	assert.Empty(t, calls)
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
	var cursor string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, repositoryBackfillCursorKey).Scan(&cursor))
	assert.Equal(t, "done", cursor)
}

func TestRepositoryTouchBackfillQueuesArtifactRepublish(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedArtifactOrigin(t, d)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file"}}}}))
	clearArtifactExportQueue(t, d)
	_, err := d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, repositoryBackfillCursorKey)
	require.NoError(t, err)
	calls, err := d.RepositoryBackfillCalls(ctx)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	calls[0].Call.RepositoryTouches = testTouch("app")
	require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
	assert.Equal(t, []string{"s"}, artifactExportQueueIDs(t, d))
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

func TestRepositoryBackfillDoesNotChangeIdentityReadiness(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes"}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{SessionID: "s", Project: "notes", Machine: "local", RootPath: "/workspace/notes"}))
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO background_migrations(name,state,total_items,completed_items) VALUES (?, 'completed',1,1) ON CONFLICT(name) DO UPDATE SET state='completed'`, ProjectIdentityBackfillName)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO stats(key,value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value='1'`, projectIdentityBackfillVerifiedKey)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, repositoryBackfillCursorKey)
	require.NoError(t, err)
	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "completed", status.State)
}

func TestReviewSchema8PreviousArchive(t *testing.T) {
	ctx := t.Context()
	path := createClosedTestDB(t, tempDBPath(t, "sessions.db"), func(d *DB) {
		require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
		insertSession(t, d, "s", "notes", func(s *Session) {
			s.Agent, s.Machine = "codex", "local"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", FilePath: "/workspace/app/file"}}},
		}))
	})
	execRawSQLite(t, path, "ALTER TABLE tool_calls DROP COLUMN repository_touches")
	execRawSQLite(t, path, "DELETE FROM stats WHERE key=?", repositoryBackfillCursorKey)
	requireOpenReadOnlyFails(t, path, "schema missing tool_calls.repository_touches")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	_, err = d.ExportReportingDay(ctx, opts)
	require.ErrorIs(t, err, ErrRepositoryTouchesPending)
	for {
		calls, err := d.RepositoryBackfillCalls(ctx)
		require.NoError(t, err)
		require.NoError(t, d.ApplyRepositoryBackfill(ctx, calls))
		if len(calls) == 0 {
			break
		}
	}
	_, err = d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
}
