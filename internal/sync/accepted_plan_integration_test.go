package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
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
		{id: "accepted-quoting-roborev", content: prompt(accepted, "You were invoked by roborev to perform this review"), automated: true},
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

// Not parallel: it sets the process-wide user automation rules.
func TestAcceptedPlanSessionHiddenByWrapperRules(t *testing.T) {
	cases := []struct {
		name                         string
		prefixes, substrings, exacts []string
	}{
		{name: "built-in equal prefix", prefixes: []string{"Implement the following plan:"}},
		{name: "wrapper prefix", prefixes: []string{"Implement the following"}},
		{name: "wrapper substring", substrings: []string{"following plan:"}},
		{name: "heading substring", substrings: []string{"Add dark mode"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db.SetUserAutomationPrefixes(tc.prefixes)
			db.SetUserAutomationSubstrings(tc.substrings)
			t.Cleanup(func() {
				db.SetUserAutomationPrefixes(nil)
				db.SetUserAutomationSubstrings(nil)
			})
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "project"), 0o700))
			line := `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","entrypoint":"cli","planContent":"# Add dark mode","message":{"role":"user","content":"Implement the following plan:\n\n# Add dark mode"}}` + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "project", "plan.jsonl"), []byte(line), 0o600))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			stored, err := database.GetSession(t.Context(), "plan")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.True(t, stored.IsAutomated)
		})
	}
}

func TestAcceptedPlanAppendedIncrementally(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "project"), 0o700))
	path := filepath.Join(root, "project", "appended.jsonl")
	first := `{"type":"user","uuid":"u0","timestamp":"2026-10-01T09:59:00Z","message":{"role":"user","content":"Plan a dark mode."}}` + "\n"
	plan := `{"type":"user","uuid":"u1","parentUuid":"u0","timestamp":"2026-10-01T10:00:00Z","planContent":"# Add dark mode","message":{"role":"user","content":"Implement the following plan:\n\n# Add dark mode"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(first), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(plan)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	stored, err := database.GetSessionFull(t.Context(), "appended")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, stored.LastWriteIncremental, "append must take the incremental path")
	assert.False(t, stored.IsAutomated)
	msgs, err := database.GetAllMessages(t.Context(), "appended")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.SourceSubtypeAcceptedPlan, msgs[1].SourceSubtype)
}
