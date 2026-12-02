package parser

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVirtualSourcePathRoundTripAllowsHashInContainerPath(t *testing.T) {
	container := filepath.Join("/tmp", "work#1", "sessions.db")
	virtual := VirtualSourcePath(container, "session-1")

	gotContainer, gotSourceID, ok := ParseVirtualSourcePath(virtual)

	require.True(t, ok, "expected virtual source path to parse")
	assert.Equal(t, container, gotContainer)
	assert.Equal(t, "session-1", gotSourceID)
}

func TestSourcePhysicalPath(t *testing.T) {
	for _, tc := range []struct {
		agent     AgentType
		container string
		member    string
	}{
		{AgentOpenCode, "opencode.db", "session"},
		{AgentKilo, "kilo.db", "session"},
		{AgentMiMoCode, "mimocode.db", "session"},
		{AgentIcodemate, "icodemate.db", "session"},
		{AgentKiro, "data.sqlite3", "session"},
		{AgentZed, "threads.db", "session"},
		{AgentShelley, "shelley.db", "session"},
		{AgentCursorIDE, "state.vscdb", "session"},
		{AgentTrae, "state.vscdb", "session"},
		{AgentWindsurf, "state.vscdb", "session"},
		{AgentOpenClaw, "openclaw-agent.sqlite", "agent:session"},
		{AgentOmnigent, "chat.db", "session"},
		{AgentDevin, "sessions.db", "session"},
		{AgentHermes, "state.db", "session"},
		{AgentAugureDesktop, "state.db", "session"},
		{AgentGoose, GooseDBName, "session"},
		{AgentCrush, CrushDBName, "session"},
		{AgentForge, ForgeDBFilename, "session"},
		{AgentPiebald, PiebaldDBFilename, "session"},
		{AgentWarp, WarpDBFilename, "session"},
		{AgentZCode, ZCodeDBName, "session"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			container := filepath.Join(t.TempDir(), "project#scratch", tc.container)
			assert.Equal(t, container, SourcePhysicalPath(tc.agent, VirtualSourcePath(container, tc.member)))
		})
	}
	path := filepath.Join(t.TempDir(), "project#scratch", "private.jsonl")
	assert.Equal(t, path, SourcePhysicalPath(AgentPi, path))
	assert.Equal(t, path, SourcePhysicalPath(AgentKiro, path))
}

func TestParseVirtualSourcePathRejectsMalformedPaths(t *testing.T) {
	tests := []string{
		"",
		"/tmp/sessions.db",
		"/tmp/sessions.db#",
		"#session-1",
	}

	for _, path := range tests {
		t.Run(path, func(t *testing.T) {
			container, sourceID, ok := ParseVirtualSourcePath(path)

			assert.False(t, ok)
			assert.Empty(t, container)
			assert.Empty(t, sourceID)
		})
	}
}

func TestParseVirtualSourcePathForBase(t *testing.T) {
	path := VirtualSourcePath(filepath.Join("/tmp", "sessions.db"), "session-1")

	container, sourceID, ok := ParseVirtualSourcePathForBase(path, "sessions.db")

	require.True(t, ok, "expected base name to match")
	assert.Equal(t, filepath.Join("/tmp", "sessions.db"), container)
	assert.Equal(t, "session-1", sourceID)

	container, sourceID, ok = ParseVirtualSourcePathForBase(path, "other.db")
	assert.False(t, ok)
	assert.Empty(t, container)
	assert.Empty(t, sourceID)
}
