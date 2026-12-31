package db_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestResolveRecordedPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ p, c, w string }{
		{"cfg.toml", "/w", "/w/cfg.toml"},
		{"./cfg.toml", "/w", "/w/cfg.toml"},
		{"../cfg.toml", "/w/sub", "/w/cfg.toml"},
		{"/w/./cfg.toml", "", "/w/cfg.toml"},
		{`/w/a\b`, "", `/w/a\b`},
		{`a\b`, `C:\w`, "c:/w/a/b"},
		{`C:\w\CFG.toml`, "", "c:/w/cfg.toml"},
		{`C:\w\..\..\cfg`, "", "c:/cfg"},
		{"cfg.toml", "", "cfg.toml"},
		{"//Tmp/Foo.txt", "/work", "//tmp/foo.txt"},
	} {
		assert.Equal(t, tc.w, db.ResolveRecordedPath(tc.p, tc.c), "%s", tc.p)
	}
}

func TestResolveRecordedPathDriveRoot(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "c:/src/app.py", db.ResolveRecordedPath(`\src\app.py`, "C:/work"))
}

func TestFileHistory(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedEdit(t, d, "project", "relative", 1, 0, "cfg.toml", "2024-01-01T10:00:05Z")
	_, err := d.Writer().Exec(t.Context(), `UPDATE sessions SET cwd='/w' WHERE id='relative'`)
	require.NoError(t, err)
	coretest.SeedEdit(t, d, "project", "failed", 1, 0, "/w/cfg.toml", "2024-01-01T10:00:05.25Z")
	_, err = d.Writer().Exec(t.Context(), `UPDATE tool_calls SET observed_outcome='errored' WHERE session_id='failed'`)
	require.NoError(t, err)
	coretest.SeedEdit(t, d, "other", "new", 1, 0, "/w/cfg.toml", "2024-01-01T10:00:05.5Z")
	coretest.SeedEdit(t, d, "other", "old", 1, 0, "/w/cfg.toml", "2024-01-01T12:00:04.5+02:00")
	coretest.SeedEdit(t, d, "other", "wrong", 1, 0, "/other/cfg.toml", "2024-01-01T12:00:00Z")
	coretest.SeedEdit(t, d, "other", "trashed", 1, 0, "/w/cfg.toml", "2024-01-01T12:00:00Z")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
	p := db.FileHistoryParams{Path: "/w/cfg.toml", Limit: 2}
	a, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 4, a.Total)
	assert.Equal(t, 3, a.EditCount)
	assert.True(t, a.HasMore)
	assert.Equal(t, "new", a.Calls[0].SessionID)
	p.Offset = 2
	b, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Len(t, b.Calls, 2)
	assert.False(t, b.HasMore)
	assert.Equal(t, "old", b.Calls[1].SessionID)
	p.Offset = 0
	p.Since = time.Date(2024, 1, 1, 10, 0, 5, 0, time.UTC)
	c, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 3, c.Total)
	p.Since = time.Time{}
	p.WritesOnly = true
	writes, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 4, writes.Total)
	assert.Equal(t, 3, writes.EditCount)
	assert.True(t, writes.HasMore)
	require.Len(t, writes.Calls, 2)
	assert.Equal(t, "new", writes.Calls[0].SessionID)
	assert.Equal(t, "relative", writes.Calls[1].SessionID)
	p.Offset = 2
	writes, err = d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, writes.Calls, 1)
	assert.Equal(t, "old", writes.Calls[0].SessionID)
	assert.False(t, writes.HasMore)
	p.Offset = 0
	p.WritesOnly = false
	p.Since = time.Date(2024, 1, 1, 10, 0, 5, 0, time.UTC)
	coretest.SeedEdit(t, d, "project", "recent-end", 1, 0, "/w/cfg.toml", "")
	coretest.SeedEdit(t, d, "project", "early-end", 1, 0, "/w/cfg.toml", "")
	_, err = d.Writer().Exec(t.Context(), `UPDATE sessions SET started_at='2023-12-01T00:00:00Z',
		ended_at=CASE id WHEN 'recent-end' THEN '2024-01-02T00:00:00Z' ELSE '2024-01-01T00:00:00Z' END
		WHERE id IN ('recent-end','early-end')`)
	require.NoError(t, err)
	filtered, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 4, filtered.Total)
	require.NotEmpty(t, filtered.Calls)
	assert.Equal(t, "recent-end", filtered.Calls[0].SessionID)
	assert.Empty(t, filtered.Calls[0].Timestamp)
}

func TestFileHistoryNetworkPaths(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedEdit(t, d, "project", "forward", 1, 0, "File.txt", "2024-01-01T10:00:00Z")
	_, err := d.Writer().Exec(t.Context(), `UPDATE sessions SET cwd='//Server/Share' WHERE id='forward'`)
	require.NoError(t, err)
	coretest.SeedEdit(t, d, "project", "local", 1, 0, "/server/share/file.txt", "2024-01-01T10:00:02Z")
	coretest.SeedEdit(t, d, "project", "backward", 1, 0, `\\Server\Share\File.txt`, "2024-01-01T10:00:01Z")
	for _, tc := range []struct {
		path string
		want []string
	}{
		{`\\server\share\file.txt`, []string{"backward", "forward"}},
		{"//server/share/file.txt", []string{"backward", "forward"}},
		{"//Server/Share/File.txt", []string{"backward", "forward"}},
	} {
		result, err := d.FileHistory(t.Context(), db.FileHistoryParams{Path: tc.path, Limit: 10})
		require.NoError(t, err)
		var got []string
		for _, call := range result.Calls {
			got = append(got, call.SessionID)
		}
		assert.Equal(t, tc.want, got, tc.path)
	}
}

func TestFileHistoryCodexPatchFailure(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedEdit(t, d, "project", "patch", 1, 0, "/w/cfg.toml", "2024-01-01T10:00:00Z")
	_, err := d.Writer().Exec(t.Context(), `INSERT INTO tool_calls(message_id, session_id, tool_name, category, file_path, call_index, observed_outcome) SELECT message_id, session_id, tool_name, category, '/w/other.toml', 1, observed_outcome FROM tool_calls WHERE session_id='patch'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `UPDATE sessions SET agent='codex' WHERE id='patch'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `UPDATE tool_calls SET tool_name='apply_patch', observed_outcome='content' WHERE session_id='patch'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, call_index, source, status, content, event_index) VALUES('patch', 1, 0, 'custom_tool_call_output', 'completed', 'Exit code: 1
Wall time: 0.1 seconds
Output:
patch failed', 0)`)
	require.NoError(t, err)
	for _, status := range []string{"completed", "errored", "cancelled", "denied"} {
		_, err = d.Writer().Exec(t.Context(), `UPDATE tool_result_events SET status=? WHERE session_id='patch'`, status)
		require.NoError(t, err)
		for _, file := range []string{"/w/cfg.toml", "/w/other.toml"} {
			p := db.FileHistoryParams{Path: file, Limit: 10}
			result, err := d.FileHistory(t.Context(), p)
			require.NoError(t, err)
			require.Len(t, result.Calls, 1)
			assert.Equal(t, "errored", result.Calls[0].Outcome)
			assert.Zero(t, result.EditCount)
			p.WritesOnly = true
			result, err = d.FileHistory(t.Context(), p)
			require.NoError(t, err)
			assert.Empty(t, result.Calls)
		}
	}
}

func TestFileHistoryLargePage(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedEdit(t, d, "project", "many", 1, 0, "/w/file.txt", "2024-01-01T10:00:00Z")
	_, err := d.Writer().Exec(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<4) INSERT INTO tool_calls(message_id, session_id, tool_name, category, file_path, call_index, input_json) SELECT message_id, session_id, tool_name, category, file_path, x, 'payload' FROM tool_calls, n WHERE session_id='many'`)
	require.NoError(t, err)
	result, err := d.FileHistoryForTest(t.Context(), db.FileHistoryParams{Path: "/w/file.txt", Limit: 5}, 2)
	require.NoError(t, err)
	require.Len(t, result.Calls, 5)
	for _, call := range result.Calls[:4] {
		assert.Equal(t, "payload", call.InputJSON)
	}
	assert.False(t, result.HasMore)
}

func TestFileHistoryIncrementalPatchFailure(t *testing.T) {
	d := coretest.Open(t)
	coretest.SeedEdit(t, d, "project", "patch", 1, 0, "/w/a", "2024-01-01T10:00:00Z")
	_, err := d.Writer().Exec(t.Context(), `UPDATE sessions SET agent='codex' WHERE id='patch'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `UPDATE tool_calls SET tool_name='apply_patch', tool_use_id='p', observed_outcome='errored' WHERE session_id='patch'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `INSERT INTO tool_calls(message_id, session_id, tool_name, tool_use_id, category, file_path, call_index) SELECT message_id, session_id, tool_name, tool_use_id, category, '/w/b', 1 FROM tool_calls WHERE session_id='patch'`)
	require.NoError(t, err)
	history, err := d.FileHistory(t.Context(), db.FileHistoryParams{Path: "/w/b", WritesOnly: true, Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, history.Total)
	assert.Empty(t, history.Calls)
}
