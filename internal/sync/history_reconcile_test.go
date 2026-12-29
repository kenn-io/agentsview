package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

// TestClaudeForcedReparseKeepsArchivedToolResultAfterSidecarDeleted covers a
// local Claude Code session whose large tool output moved to a tool-results
// side file: the first sync archives the real output, and a later forced
// full reparse, run after Claude Code deletes the side file, must keep the
// archived output rather than store the placeholder over it.
func TestClaudeForcedReparseKeepsArchivedToolResultAfterSidecarDeleted(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	sessionPath := filepath.Join(projectDir, "parent-session.jsonl")
	sidecarPath := filepath.Join(
		projectDir, "parent-session", "tool-results", "output.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecarPath), 0o755))
	require.NoError(t, os.WriteFile(
		sidecarPath, []byte("full persisted output\n"), 0o644,
	))

	placeholder := "<persisted-output>\nOutput too large. Full output saved to: " +
		sidecarPath + "\n</persisted-output>"
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` +
			syncfixture.JSONString(t, placeholder) +
			`}]},"toolUseResult":{"persistedOutputPath":` +
			syncfixture.JSONString(t, sidecarPath) + `}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	var sessionID string
	require.NoError(t, database.Reader().QueryRow(
		t.Context(), "SELECT id FROM sessions WHERE agent='claude'",
	).Scan(&sessionID))
	initialMessages, err := database.GetAllMessages(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.Len(t, initialMessages, 2)
	require.Len(t, initialMessages[1].ToolCalls, 1)
	require.Equal(t, "full persisted output\n",
		initialMessages[1].ToolCalls[0].ResultContent)

	require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(sidecarPath))))

	stats := engine.SyncAllForceParse(t.Context(), nil)
	require.Zero(t, stats.Failed)
	messages, err := database.GetAllMessages(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "full persisted output\n",
		messages[1].ToolCalls[0].ResultContent)
}
