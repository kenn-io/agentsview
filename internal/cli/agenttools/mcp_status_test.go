package agenttools

import (
	"bytes"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/mcpdiscovery"
	"go.kenn.io/kit/daemon"
)

func TestMCPStatusOmitsReusedPIDAndMarksUncheckedPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", home)
	store := daemon.RuntimeStore{Dir: filepath.Join(home, "mcp"), Prefix: "mcp"}
	rec := daemon.NewRuntimeRecord("agentsview-mcp", "", daemon.Endpoint{Network: daemon.NetworkTCP, Address: "127.0.0.1:9876"})
	rec.Metadata = map[string]string{"url": "http://127.0.0.1:9876/mcp"}
	if rec.ProcessIdentityV2 != "" {
		rec.ProcessIdentityV2 += "0"
	} else {
		rec.ProcessIdentity += "0"
	}
	_, err := store.Write(rec)
	require.NoError(t, err)
	rec.PID = 1073741823
	rec.ProcessIdentityV2 = "future-v1:unavailable"
	rec.Metadata["url"] = "http://127.0.0.1:4321/mcp"
	_, err = store.Write(rec)
	require.NoError(t, err)

	command := newMCPStatusCommand()
	command.SetArgs([]string{})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	assert.Equal(t, "MCP http://127.0.0.1:4321/mcp (pid 1073741823, unchecked)\n", output.String())

	output.Reset()
	command.SetArgs([]string{"--json"})
	require.NoError(t, command.Execute())
	assert.JSONEq(t, `[{"pid":1073741823,"transport":"http","url":"http://127.0.0.1:4321/mcp","pid_unchecked":true}]`, output.String())
}

func TestMCPStatusEmptyRelativeDataDir(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AGENTSVIEW_DATA_DIR", "./data")
	command := newMCPStatusCommand()
	command.SetArgs([]string{"--json"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	assert.JSONEq(t, "[]", output.String())
}

func TestMCPStatusJSONReportsPublishedListener(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", home)
	cleanup, err := mcpdiscovery.Publish(filepath.Join(home, "mcp"), "127.0.0.1:9876", "", "http://127.0.0.1:4321")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	command := newMCPStatusCommand()
	command.SetArgs([]string{"--json"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	assert.NotContains(t, output.String(), "pid_unchecked")
	var rows []mcpdiscovery.Endpoint
	require.NoError(t, json.Unmarshal(output.Bytes(), &rows))
	require.Len(t, rows, 1)
	assert.Equal(t, "http://127.0.0.1:9876/mcp", rows[0].URL)
	assert.Equal(t, "http://127.0.0.1:4321", rows[0].BackendURL)
}
