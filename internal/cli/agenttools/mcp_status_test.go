package agenttools

import (
	"bytes"
	"encoding/json/v2"
	"path/filepath"
	"runtime"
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

	command := newMCPStatusCommand()
	command.SetArgs([]string{"--json"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	var rows []mcpdiscovery.Endpoint
	require.NoError(t, json.Unmarshal(output.Bytes(), &rows))
	require.Len(t, rows, 1)
	assert.Equal(t, "http://127.0.0.1:9876/mcp", rows[0].URL)
	assert.Equal(t, "http://127.0.0.1:4321", rows[0].BackendURL)

	hostOS := "darwin"
	if runtime.GOOS == "darwin" {
		hostOS = "linux"
	}
	store := daemon.RuntimeStore{Dir: dir, Prefix: "mcp"}
	_, err = store.Write(daemon.RuntimeRecord{
		Service: "agentsview-mcp", PID: 1073741823,
		Network: "tcp", Address: "127.0.0.1:4321",
		Metadata: map[string]string{"url": "http://127.0.0.1:4321/mcp", "goos": hostOS},
	})
	require.NoError(t, err)

	output.Reset()
	command = newMCPStatusCommand()
	command.SetArgs([]string{})
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	assert.Contains(t, output.String(), "(pid 1073741823, unchecked)")
}
