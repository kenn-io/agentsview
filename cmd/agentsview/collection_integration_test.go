package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoSyncDaemonReadWarnings(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	seedSessionArchiveRows(t, dataDir, sessionSeed{id: "codex:example", project: "project"})
	startRestartFixture(t, dataDir, "foreground", "--no-sync", "--require-auth=false")
	waitForRestartRuntime(t, dataDir)
	warning := "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
	for _, args := range [][]string{
		{"session", "search", "example", "--json"},
		{"session", "get", "codex:example", "--json"},
	} {
		var out, stderr bytes.Buffer
		require.NoError(t, executeCLIWithLegacyFlagCompat(args, &out, &stderr))
		assert.Contains(t, stderr.String(), warning)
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
