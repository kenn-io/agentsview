package vibe

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestDiscoverVibeSessionsIntegration(t *testing.T) {
	t.Parallel()
	// Test discovery with testdata
	files := discoverVibeTestSessions(t, "../testdata/vibe")

	// Should find all session directories with messages.jsonl
	require.NotEmpty(t, files)

	// Verify all files are Vibe sessions
	for _, f := range files {
		assert.Equal(t, parser.AgentVibe, f.Agent)
		assert.Contains(t, f.Path, "messages.jsonl")
	}

	// Should find at least 3 sessions (basic, with_tools, empty)
	assert.GreaterOrEqual(t, len(files), 3)
}

func TestFindVibeSourceFileIntegration(t *testing.T) {
	t.Parallel()
	// Test with actual testdata
	sessionID := "session_basic"
	result := findVibeTestSourceFile(t, "../testdata/vibe", sessionID)

	expected := filepath.Join("..", "testdata", "vibe", sessionID, "messages.jsonl")
	assert.Equal(t, expected, result)
}
