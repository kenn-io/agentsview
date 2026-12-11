package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestAcceptedPlanSessionsStayVisible(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prompt := func(extra, plan string) string {
		return `{"type":"user","uuid":"u1","parentUuid":"a0","timestamp":"2026-10-01T10:00:00Z",` + extra +
			`"message":{"role":"user","content":"Implement the following plan:\n\n` + plan + `"}}` + "\n"
	}
	accepted := `"entrypoint":"cli","planContent":"# Add dark mode",`
	sessions := []struct {
		id, content, kind string
		automated         bool
	}{
		{id: "accepted", content: prompt(accepted, "# Add dark mode")},
		{id: "same-opening", content: prompt(`"entrypoint":"cli",`, "# Add dark mode"), automated: true},
		{id: "roborev-entrypoint", content: prompt(`"entrypoint":"roborev","planContent":"# Add dark mode",`, "# Add dark mode"), automated: true},
		{id: "background-fork", content: prompt(accepted+`"sessionKind":"bg",`, "# Add dark mode"), kind: "bg"},
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	path := func(id string) string { return filepath.Join(root, "project", id+".jsonl") }
	require.NoError(t, os.MkdirAll(filepath.Join(root, "project"), 0o700))
	for _, session := range sessions {
		require.NoError(t, os.WriteFile(path(session.id), []byte(session.content), 0o600))
	}
	require.Equal(t, len(sessions), engine.SyncAll(t.Context(), nil).Synced)
	for _, session := range sessions {
		stored, err := database.GetSession(t.Context(), session.id)
		require.NoError(t, err)
		require.NotNil(t, stored, session.id)
		assert.Equal(t, session.automated, stored.IsAutomated, session.id)
		assert.Equal(t, session.kind, stored.SessionKind, session.id)
	}
}
