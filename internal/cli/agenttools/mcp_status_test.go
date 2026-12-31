package agenttools

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/mcpdiscovery"
	"go.kenn.io/kit/daemon"
)

func TestMCPStatusReportsPublishedAndUncheckedListeners(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", home)
	dir := filepath.Join(home, "mcp")
	cleanup, err := mcpdiscovery.Publish(dir, "127.0.0.1:9876", "", "http://127.0.0.1:4321")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })

	store := daemon.RuntimeStore{Dir: dir, Prefix: "mcp"}
	_, err = store.Write(daemon.RuntimeRecord{
		Service: "agentsview-mcp", PID: 1073741823,
		Network: "tcp", Address: "127.0.0.1:4321",
		ProcessIdentityV2: "future-v1:unavailable",
		Metadata:          map[string]string{"url": "http://127.0.0.1:4321/mcp"},
	})
	require.NoError(t, err)

	command := newMCPStatusCommand()
	command.SetArgs([]string{})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("MCP http://127.0.0.1:9876/mcp (pid %d)", os.Getpid()),
		"MCP http://127.0.0.1:4321/mcp (pid 1073741823, unchecked)",
	}, strings.Split(strings.TrimSpace(output.String()), "\n"))

	output.Reset()
	command.SetArgs([]string{"--json"})
	require.NoError(t, command.Execute())
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &rows))
	assert.ElementsMatch(t, []map[string]any{
		{"pid": float64(os.Getpid()), "transport": "http", "url": "http://127.0.0.1:9876/mcp", "backend_url": "http://127.0.0.1:4321"},
		{"pid": float64(1073741823), "transport": "http", "url": "http://127.0.0.1:4321/mcp", "pid_unchecked": true},
	}, rows)
}
