package skills

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func memoryPluginRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..",
		"plugins", "agentsview-memory"))
	require.NoError(t, err)
	return root
}

func TestMemoryPluginHookMissingBinaryDoesNotBlockSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh script behavior test")
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(
		memoryPluginRoot(t), "scripts", "session-start.sh"))
	cmd.Env = []string{"PATH="}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, string(output), "agentsview is not installed")
}

func TestMemoryPluginGeneratedArtifactsAreCurrent(t *testing.T) {
	artifacts, err := RenderPluginPackage(MemoryPluginVersion)
	require.NoError(t, err)
	for _, artifact := range artifacts {
		body, readErr := os.ReadFile(filepath.Join(
			memoryPluginRoot(t), artifact.RelativePath))
		require.NoError(t, readErr)
		assert.Equal(t, artifact.Content, string(body), artifact.RelativePath)
	}
}

func TestMemoryPluginManifestsRunFullMCP(t *testing.T) {
	root := memoryPluginRoot(t)
	for _, relative := range []string{
		".claude-plugin/plugin.json", ".codex-plugin/plugin.json", ".mcp.json",
		"hooks/hooks.json",
	} {
		body, err := os.ReadFile(filepath.Join(root, relative))
		require.NoError(t, err)
		var parsed any
		require.NoError(t, json.Unmarshal(body, &parsed), relative)
	}

	type server struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		EnvVars []string `json:"env_vars"`
	}
	read := func(relative string) server {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(root, relative))
		require.NoError(t, err)
		var manifest struct {
			MCPServers map[string]server `json:"mcpServers"`
		}
		require.NoError(t, json.Unmarshal(body, &manifest), relative)
		require.Contains(t, manifest.MCPServers, pluginServer, relative)
		return manifest.MCPServers[pluginServer]
	}
	// Both clients run the full tool set, so the search agent can call
	// resolve_project; the memory variables still select the hosted archive.
	shared, claude := read(".mcp.json"), read(".claude-plugin/plugin.json")
	assert.Equal(t, server{Command: "agentsview", Args: []string{"mcp"}}, claude)
	assert.Equal(t, []string{"mcp"}, shared.Args)
	assert.Equal(t, []string{
		"AGENTSVIEW_MEMORY_SERVER", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE", "AGENTSVIEW_MEMORY_PG",
	}, shared.EnvVars)
}

func TestMemoryPluginAgentToolsMatchPluginServer(t *testing.T) {
	root := memoryPluginRoot(t)
	manifest, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "plugin.json"))
	require.NoError(t, err)
	var plugin struct {
		Name       string                     `json:"name"`
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(manifest, &plugin))
	assert.Equal(t, pluginName, plugin.Name)
	assert.Contains(t, plugin.MCPServers, pluginServer)
}

func TestMemoryPluginSearchRelease(t *testing.T) {
	for _, dir := range []string{".claude-plugin", ".codex-plugin"} {
		body, err := os.ReadFile(filepath.Join(memoryPluginRoot(t), dir, "plugin.json"))
		require.NoError(t, err)
		var manifest struct{ Version string }
		require.NoError(t, json.Unmarshal(body, &manifest))
		assert.NotEqual(t, "0.1.6", manifest.Version, dir)
		assert.Equal(t, MemoryPluginVersion, manifest.Version, dir)
	}
}
