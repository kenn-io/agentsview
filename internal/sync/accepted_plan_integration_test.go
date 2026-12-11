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
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestAcceptedPlanSessionsStayVisible(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prompt := func(extra, plan string) string {
		return `{"type":"user","uuid":"u1","parentUuid":"a0","timestamp":"2026-10-01T10:00:00Z",` + extra +
			`"message":{"role":"user","content":"Implement the following plan:\n\n` + plan + `"}}` + "\n"
	}
	accepted := `"entrypoint":"cli","planContent":"# Add dark mode",`
	// A stored row ahead of the prompt keeps the next sync incremental.
	preamble := testjsonl.NewSessionBuilder().AddClaudeAssistantWithUUID("2026-10-01T09:59:59Z", "Ready.", "a0", "").String()
	sessions := []struct {
		id, before, content, kind string
		automated                 bool
	}{
		{id: "accepted", content: prompt(accepted, "# Add dark mode")},
		{id: "accepted-quoting-roborev", content: prompt(accepted, "You were invoked by roborev to perform this review")},
		{id: "same-opening", content: prompt(`"entrypoint":"cli",`, "# Add dark mode"), automated: true},
		{id: "roborev-entrypoint", content: prompt(`"entrypoint":"roborev","planContent":"# Add dark mode",`, "# Add dark mode"), automated: true},
		{id: "background-fork", content: prompt(accepted+`"sessionKind":"bg",`, "# Add dark mode"), kind: "bg"},
		{id: "appended", before: preamble, content: preamble + prompt(accepted, "# Add dark mode")},
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	path := func(id string) string { return filepath.Join(root, "project", id+".jsonl") }
	require.NoError(t, os.MkdirAll(filepath.Join(root, "project"), 0o700))
	for _, session := range sessions {
		content := session.content
		if session.before != "" {
			content = session.before
		}
		require.NoError(t, os.WriteFile(path(session.id), []byte(content), 0o600))
	}
	engine.SyncAll(t.Context(), nil)
	reply := testjsonl.NewSessionBuilder().AddClaudeAssistantWithUUID("2026-10-01T10:01:00Z", "Done.", "a1", "u1").String()
	for _, session := range sessions {
		require.NoError(t, os.WriteFile(path(session.id), []byte(session.content+reply), 0o600))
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
