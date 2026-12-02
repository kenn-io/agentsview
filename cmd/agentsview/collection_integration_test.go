package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestNoSyncDaemonReadWarnings(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	seedSessionArchiveRows(t, dataDir, sessionSeed{id: "codex:example", project: "project"})
	startRestartFixture(t, dataDir, "foreground", "--no-sync", "--require-auth=false")
	rt := waitForRestartRuntime(t, dataDir)
	warning := "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
	for _, tc := range []struct {
		args    []string
		missing bool
	}{
		{[]string{"session", "search", "example", "--json"}, false},
		{[]string{"session", "get", "codex:example", "--json"}, false},
		{[]string{"session", "get", "codex:missing", "--json"}, true},
	} {
		var out, stderr bytes.Buffer
		err := executeCLIWithLegacyFlagCompat(tc.args, &out, &stderr)
		if tc.missing {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		assert.Contains(t, stderr.String(), warning)
	}
	var out, stderr bytes.Buffer
	require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"daemon", "status"}, &out, &stderr))
	assert.Contains(t, out.String(), "sync:    off")
	resp, err := restartTestRequest(t, http.MethodGet, urlFromDaemonRuntime(rt)+"/api/v1/sync/status", "", "")
	require.NoError(t, err)
	defer resp.Body.Close()
	var status struct {
		CollectionOff bool `json:"collection_off"`
	}
	require.NoError(t, json.UnmarshalRead(resp.Body, &status))
	assert.True(t, status.CollectionOff)
	resp, err = restartTestRequest(t, http.MethodGet, urlFromDaemonRuntime(rt)+"/api/v1/sessions/codex:missing", "", "")
	require.NoError(t, err)
	assert.Equal(t, "true", resp.Header.Get("X-Agentsview-Not-Collecting"))
	resp.Body.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.CommandTransport{Command: exec.CommandContext(t.Context(), os.Args[0], "mcp")}
	cs, err := client.Connect(t.Context(), transport, nil)
	require.NoError(t, err)
	for _, call := range []struct {
		name    string
		args    map[string]any
		missing bool
	}{
		{"search_content", map[string]any{"pattern": "example"}, false},
		{"get_session_overview", map[string]any{"session_id": "codex:missing"}, true},
	} {
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: call.name, Arguments: call.args})
		require.NoError(t, err)
		assert.Equal(t, call.missing, result.IsError)
		var text strings.Builder
		for _, item := range result.Content {
			if item, ok := item.(*mcp.TextContent); ok {
				text.WriteString(item.Text)
			}
		}
		assert.Contains(t, text.String(), warning)
	}
	require.NoError(t, cs.Close())
	started := make(chan string, 1)
	var watchOut, watchErr bytes.Buffer
	previous := sessionWatchStarted
	sessionWatchStarted = func() { started <- watchErr.String() }
	t.Cleanup(func() { sessionWatchStarted = previous })
	done := make(chan error, 1)
	go func() {
		done <- executeCLIWithLegacyFlagCompat([]string{"session", "watch", "codex:example"}, &watchOut, &watchErr)
	}()
	select {
	case text := <-started:
		assert.Contains(t, text, warning)
	case <-time.After(10 * time.Second):
		assert.Fail(t, "watch did not start")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	_, err = stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir})
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watch did not stop")
	}
}
