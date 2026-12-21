package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestSessionSearchFailedToolFilter(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSessionWithOpts(t, dataDir, "build", "p", nil)
	d, err := db.Open(t.Context(), sessionsDBPath(dataDir))
	require.NoError(t, err)
	call := func(useID, tool, status, content string) db.ToolCall {
		return db.ToolCall{
			ToolName: tool, ToolUseID: useID, InputJSON: `{}`,
			ResultEvents: []db.ToolResultEvent{{ToolUseID: useID, Source: "stdout", Status: status, Content: content}},
		}
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "build", []db.Message{{
		SessionID: "build", Ordinal: 1, Role: "assistant", Content: "building",
		Timestamp: "2026-04-01T00:00:00Z",
		ToolCalls: []db.ToolCall{
			call("a", "Bash", "errored", "main.ts:3:5: error TS2322"),
			call("b", "Bash", "completed", "grep found TS2322 in notes"),
			call("c", "Read", "errored", "TS2322 while reading"),
		},
	}}))
	require.NoError(t, d.Close())

	out, err := executeCommand(newRootCommand(),
		"session", "search", "TS2322", "--failed", "--tool", "Bash", "--json")
	require.NoError(t, err)
	got := decodeCLIJSON[service.ContentSearchResult](t, out)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "build", got.Matches[0].SessionID)
	assert.Equal(t, "tool_result", got.Matches[0].Location)
	assert.Contains(t, got.Matches[0].Snippet, "main.ts:3:5")
}

func TestSessionSearchToolFilterOldServer(t *testing.T) {
	var searches atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/version" {
			searches.Add(1)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"api_version":%d,"data_version":1}`, service.ToolSearchFilterAPIVersion-1)
	}))
	t.Cleanup(ts.Close)
	root := newRootCommand()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"session", "search", "--server", ts.URL, "--failed", "TS2322"})
	require.ErrorContains(t, root.ExecuteContext(t.Context()), "restart or upgrade the server")
	assert.Zero(t, searches.Load(), "an older server would ignore the filter, so the search must not run")
}

func TestSessionSearchOperationOldServer(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/version", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"api_version":%d,"data_version":1}`, service.OperationSearchFilterAPIVersion-1)
	}))
	t.Cleanup(ts.Close)
	_, err := executeCommand(newRootCommand(), "session", "search", "key", "--operation", "write", "--server", ts.URL)
	require.ErrorContains(t, err, "restart or upgrade the server")
}

func TestSessionSearchOperation(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSessionWithOpts(t, dataDir, "operation-session", "example", nil)
	d, err := db.Open(t.Context(), sessionsDBPath(dataDir))
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "operation-session", []db.Message{
		{SessionID: "operation-session", Ordinal: 0, Role: "user", Content: "change settings"},
		{SessionID: "operation-session", Ordinal: 1, Role: "assistant", Content: "editing", ToolCalls: []db.ToolCall{{ToolName: "Edit", Category: "Edit", InputJSON: `{"new_string":"model_reasoning_effort"}`, FilePath: "settings.toml", ObservedOutcome: new("success")}}},
	}))
	require.NoError(t, d.Close())
	out, err := executeCommand(newRootCommand(), "session", "search", "model_reasoning_effort", "--operation", "write", "--json")
	require.NoError(t, err)
	got := decodeCLIJSON[service.ContentSearchResult](t, out)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "settings.toml", got.Matches[0].FilePath)
	assert.Equal(t, "Edit", got.Matches[0].ToolName)
	assert.Equal(t, "success", got.Matches[0].Outcome)
	_, err = executeCommand(newRootCommand(), "session", "search", "key", "--operation", "write", "--failed")
	require.ErrorContains(t, err, "--operation matches tool input")
}
