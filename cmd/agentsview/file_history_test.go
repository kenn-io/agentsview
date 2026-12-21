package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestFileHistoryCommand(t *testing.T) {
	archive, err := db.Open(t.Context(), filepath.Join(newAgentDataDir(t), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	for _, v := range []struct{ id, cat, path, ts, input string }{
		{"codex:read", "Read", "/w/cfg.toml", "2024-01-01T00:00:00Z", ""},
		{"codex:edit", "Edit", "cfg.toml", "2024-01-02T00:00:00Z", `{"old_string":"AKIA7QHWN2DKR4FYPLJM","new_string":"new"}`},
		{"codex:other", "Edit", "/other/cfg.toml", "2024-01-03T00:00:00Z", ""},
		{"codex:read-only", "Read", "/w/read-only", "2024-01-03T00:00:00Z", ""},
		{"codex:patch", "Edit", "/w/patch", "2024-01-03T00:00:00Z", "*** Begin Patch\n*** Update File: /w/other\n+private hunk\n*** Update File: /w/patch\n+requested hunk\n*** End Patch"},
	} {
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: v.id, Project: "project", Machine: "m2", Agent: "codex", Cwd: "/w"}))
		require.NoError(t, archive.InsertMessages(t.Context(), []db.Message{{SessionID: v.id, Ordinal: 1, Role: "assistant", Timestamp: v.ts, HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: v.id, ToolName: v.cat, Category: v.cat, FilePath: v.path, InputJSON: v.input}}}}))
	}
	out, err := executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--writes-only", "--json")
	require.NoError(t, err)
	result := decodeCLIJSON[fileHistoryOutput](t, out)
	assert.Equal(t, 1, result.Total)
	assert.Equal(t, 1, result.EditCount)
	require.Len(t, result.Calls, 1)
	assert.Equal(t, "m2", result.Calls[0].Machine)
	assert.Contains(t, result.Calls[0].WebURL, "http://127.0.0.1:")
	assert.Contains(t, result.Calls[0].Diff, "+new")
	assert.NotContains(t, out, "AKIA7QHWN2DKR4FYPLJM")
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--limit", "1", "--offset", "1", "--json")
	require.NoError(t, err)
	result = decodeCLIJSON[fileHistoryOutput](t, out)
	assert.Equal(t, "codex:read", result.Calls[0].SessionID)
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--writes-only")
	require.NoError(t, err)
	assert.Contains(t, out, "CATEGORY\tOUTCOME\tRECORDED PATH")
	assert.Contains(t, out, "Edit\tunknown\tcfg.toml")
	assert.Contains(t, out, "+new")
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/read-only", "--writes-only", "--offset", "10")
	require.NoError(t, err)
	assert.Contains(t, out, "No recorded edit or write call for /w/read-only")
	assert.Contains(t, out, "1 other call on it")
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/patch", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, "requested hunk")
	assert.NotContains(t, out, "private hunk")
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--since", "2024-01-02T00:00:00Z", "--json")
	require.NoError(t, err)
	assert.Equal(t, 1, decodeCLIJSON[fileHistoryOutput](t, out).Total)
	for _, flag := range []string{"--pg", "--server=https://example.invalid"} {
		_, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", flag)
		require.ErrorContains(t, err, "unknown flag")
	}
}

func TestFileHistoryFailedWrites(t *testing.T) {
	archive, err := db.Open(t.Context(), filepath.Join(newAgentDataDir(t), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	for _, v := range []struct{ id, outcome string }{{"success", "content"}, {"failed", "errored"}} {
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: v.id, Project: "project", Agent: "codex", Cwd: "/w"}))
		require.NoError(t, archive.InsertMessages(t.Context(), []db.Message{{SessionID: v.id, Ordinal: 1, Role: "assistant", Timestamp: "2024-01-01T00:00:00Z", HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: v.id, ToolName: "Edit", Category: "Edit", FilePath: "/w/cfg.toml", ObservedOutcome: &v.outcome}}}}))
	}
	out, err := executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--json")
	require.NoError(t, err)
	result := decodeCLIJSON[map[string]any](t, out)
	assert.EqualValues(t, 1, result["edit_count"])
	assert.Contains(t, out, `"outcome":"errored"`)
	assert.Contains(t, out, `"outcome":"content"`)
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml", "--writes-only", "--json")
	require.NoError(t, err)
	result = decodeCLIJSON[map[string]any](t, out)
	assert.EqualValues(t, 1, result["total"])
	assert.NotContains(t, out, `"session_id":"failed"`)
	out, err = executeCommand(newRootCommand(), "file", "history", "/w/cfg.toml")
	require.NoError(t, err)
	assert.Contains(t, out, "OUTCOME")
	assert.Contains(t, out, "errored")
}
