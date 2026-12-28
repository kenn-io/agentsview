package main

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db"
)

func TestFileHistoryCommand(t *testing.T) {
	dir := clitest.NewAgentDataDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteDaemonRuntime(t, dir, host, port, "test", false)
	archive, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dir, "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	for _, v := range []struct{ id, cat, path, ts, input string }{
		{"codex:read", "Read", "C:/w/cfg.toml", "2024-01-01T00:00:00Z", ""},
		{"codex:edit", "Edit", "cfg.toml", "2024-01-02T00:00:00Z", `{"old_string":"AKIA7QHWN2DKR4FYPLJM","new_string":"new"}`},
		{"codex:read-only", "Read", "C:/w/read-only", "2024-01-03T00:00:00Z", ""},
		{"codex:unc", "Read", `\\server\share\cfg.toml`, "2024-01-03T00:00:00Z", ""},
		{"codex:patch", "Edit", "C:/w/patch", "2024-01-03T00:00:00Z", "*** Begin Patch\n*** Update File: C:/w/other\n+private hunk\n*** Update File: C:/w/patch\n+requested hunk\n*** End Patch"},
	} {
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: v.id, Project: "project", Machine: "m2", Agent: "codex", Cwd: "C:/w"}))
		tool := v.cat
		if v.id == "codex:patch" {
			tool = "apply_patch"
		}
		require.NoError(t, archive.InsertMessages(t.Context(), []db.Message{{SessionID: v.id, Ordinal: 1, Role: "assistant", Timestamp: v.ts, HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: v.id, ToolName: tool, Category: v.cat, FilePath: v.path, InputJSON: v.input}}}}))
	}
	out, err := clitest.ExecuteCommand(newRootCommand(), "file", "history", `//Server/Share/CFG.toml`, "--json")
	require.NoError(t, err)
	result := clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
	require.Len(t, result.Calls, 1)
	assert.Equal(t, "codex:unc", result.Calls[0].SessionID)
	assert.Equal(t, "http://"+host+":"+strconv.Itoa(port)+"/sessions/codex/unc?msg=1", result.Calls[0].WebURL)
	for _, tc := range []struct {
		name     string
		write    func(*testing.T, string, string, int, string, bool)
		readOnly bool
		want     string
	}{
		{"replica", runtimetest.WriteDaemonRuntime, true, "http://127.0.0.1:8080"},
		{"different API version", runtimetest.WriteIncompatibleDaemonRuntime, false, "http://" + host + ":" + strconv.Itoa(port)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimestate.RemoveDaemonRuntime(dir)
			tc.write(t, dir, host, port, "test", tc.readOnly)
			out, err := clitest.ExecuteCommand(newRootCommand(), "file", "history", `//Server/Share/CFG.toml`, "--json")
			require.NoError(t, err)
			result := clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
			require.Len(t, result.Calls, 1)
			assert.Equal(t, tc.want+"/sessions/codex/unc?msg=1", result.Calls[0].WebURL)
		})
	}
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/cfg.toml", "--writes-only", "--json")
	require.NoError(t, err)
	result = clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
	assert.Equal(t, 1, result.Total)
	require.Len(t, result.Calls, 1)
	assert.NotContains(t, out, "AKIA7QHWN2DKR4FYPLJM")
	assert.Contains(t, out, "AKIA…PLJM")
	assert.Contains(t, out, "+new")
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/cfg.toml", "--limit", "1", "--offset", "1", "--json")
	require.NoError(t, err)
	result = clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
	assert.Equal(t, "codex:read", result.Calls[0].SessionID)
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/cfg.toml", "--writes-only")
	require.NoError(t, err)
	assert.Contains(t, out, "Edit\tunknown")
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/read-only", "--writes-only", "--offset", "10")
	require.NoError(t, err)
	assert.Contains(t, out, "No successful edit or write call for c:/w/read-only")
	assert.Contains(t, out, "1 other calls (reads or failed edits)")
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/patch", "--json")
	require.NoError(t, err)
	assert.NotContains(t, out, "private hunk")
	assert.Contains(t, out, "requested hunk")
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/cfg.toml", "--since", "2024-01-02T00:00:00Z", "--json")
	require.NoError(t, err)
	assert.Equal(t, 1, clitest.DecodeCLIJSON[fileHistoryOutput](t, out).Total)
	for _, tc := range []struct{ tool, category, input, diff string }{
		{"edit_file", "Edit", `{"old_string":"before","new_string":"after"}`, "+after"},
		{"replace", "Edit", `{"old_string":"before","new_string":"after"}`, "+after"},
		{"write_file", "Write", `{"content":"written"}`, "+written"},
	} {
		id := "codex:" + tc.tool
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: id, Project: "project", Machine: "m2", Agent: "codex", Cwd: "C:/w"}))
		require.NoError(t, archive.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: "2024-01-03T00:00:00Z", HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: id, ToolName: tc.tool, Category: tc.category, FilePath: "C:/w/" + tc.tool, InputJSON: tc.input}}}}))
		out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "C:/w/"+tc.tool, "--json")
		require.NoError(t, err)
		assert.Contains(t, out, tc.diff)
	}
}

func TestFileHistoryCommandMachinesAndOutcomes(t *testing.T) {
	archive, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(clitest.NewAgentDataDir(t), "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	for _, tc := range []struct{ id, machine, outcome string }{
		{"successful", "machine-a", "content"},
		{"failed", "machine-b", "errored"},
	} {
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: tc.id, Project: "project", Machine: tc.machine, Agent: "claude", Cwd: "/work"}))
		require.NoError(t, archive.InsertMessages(t.Context(), []db.Message{{SessionID: tc.id, Ordinal: 1, Role: "assistant", Timestamp: "2024-01-01T00:00:00Z", HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: tc.id, ToolName: "Edit", Category: "Edit", FilePath: "/work/file.txt", ObservedOutcome: &tc.outcome}}}}))
	}
	out, err := clitest.ExecuteCommand(newRootCommand(), "file", "history", "/work/file.txt", "--json")
	require.NoError(t, err)
	result := clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
	require.Len(t, result.Calls, 2)
	assert.Equal(t, 1, result.EditCount)
	assert.Equal(t, "machine-b", result.Calls[0].Machine)
	assert.Equal(t, "errored", result.Calls[0].Outcome)
	assert.Equal(t, "machine-a", result.Calls[1].Machine)
	assert.Equal(t, "content", result.Calls[1].Outcome)
	out, err = clitest.ExecuteCommand(newRootCommand(), "file", "history", "/work/file.txt", "--writes-only", "--json")
	require.NoError(t, err)
	result = clitest.DecodeCLIJSON[fileHistoryOutput](t, out)
	require.Len(t, result.Calls, 1)
	assert.Equal(t, "successful", result.Calls[0].SessionID)
}
