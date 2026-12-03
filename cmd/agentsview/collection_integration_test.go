package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
)

func TestNoSyncDaemonReadWarnings(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	seedSessionArchiveRows(t, dataDir, sessionSeed{id: "codex:example", project: "project"})
	startRestartFixture(t, dataDir, "foreground", "--no-sync", "--require-auth=false")
	rt := waitForRestartRuntime(t, dataDir)
	warning := "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
	for _, args := range [][]string{
		{"session", "search", "example", "--json"},
		{"session", "get", "codex:example", "--json"},
	} {
		var out, stderr bytes.Buffer
		require.NoError(t, executeCLIWithLegacyFlagCompat(args, &out, &stderr))
		assert.Contains(t, stderr.String(), warning)
	}
	var missingOut, missingErr bytes.Buffer
	require.Error(t, executeCLIWithLegacyFlagCompat([]string{"session", "get", "missing", "--json"}, &missingOut, &missingErr))
	assert.Contains(t, missingErr.String(), warning)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/v1/sync/status", rt.Port), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var status struct {
		CollectionOff bool `json:"collection_off"`
	}
	require.NoError(t, json.UnmarshalRead(resp.Body, &status))
	assert.True(t, status.CollectionOff)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := newRootCommand()
	var watchOut, watchErr bytes.Buffer
	ctx, _ = apiclient.TrackArchiveFreshness(ctx, func(warning string) { fmt.Fprintln(&watchErr, warning) })
	root.SetOut(&watchOut)
	root.SetErr(&watchErr)
	root.SetArgs([]string{"session", "watch", "codex:example"})
	previous := sessionWatchStarted
	sessionWatchStarted = cancel
	t.Cleanup(func() { sessionWatchStarted = previous })
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	select {
	case <-done:
		assert.Contains(t, watchErr.String(), warning)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watch did not start")
	}
	var out, stderr bytes.Buffer
	require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"daemon", "status"}, &out, &stderr))
	assert.Contains(t, out.String(), "sync:    off")
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.CommandTransport{Command: exec.CommandContext(t.Context(), os.Args[0], "mcp")}
	cs, err := client.Connect(t.Context(), transport, nil)
	require.NoError(t, err)
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_content", Arguments: map[string]any{"pattern": "example"}})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	var text strings.Builder
	for _, item := range result.Content {
		if item, ok := item.(*mcp.TextContent); ok {
			text.WriteString(item.Text)
		}
	}
	assert.Contains(t, text.String(), warning)
	require.NoError(t, cs.Close())
}
