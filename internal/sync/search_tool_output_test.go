package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSearchTermsSkipsToolOutput(t *testing.T) {
	t.Parallel()
	gptme, aider := t.TempDir(), t.TempDir()
	write := func(path, body string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	for role, prefix := range map[string]string{"assistant": "", "tool": "> "} {
		write(filepath.Join(gptme, "2026-10-19-"+role, "conversation.jsonl"), `{"role":"user","content":"amber","timestamp":"2026-10-19T10:00:00.000000"}
{"role":"`+role+`","content":"Decision: approved","timestamp":"2026-10-19T10:00:01.000000"}
{"role":"tool","content":"blue","timestamp":"2026-10-19T10:00:02.000000"}
`)
		write(filepath.Join(aider, role, parser.AiderHistoryFileName()), "# aider chat started at 2026-06-09 14:01:00\n#### amber\n"+prefix+"Decision: approved\n> blue\n")
	}
	d := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {gptme}, parser.AgentAider: {aider}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 4, engine.SyncAll(t.Context(), nil).Synced)
	for pattern, want := range map[string]int{"amber approved": 2, "amber blue": 0} {
		page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: "all", IncludeOneShot: true, ExcludeSystem: true, Limit: 10})
		require.NoError(t, err)
		assert.Len(t, page.Matches, want, pattern)
		for _, match := range page.Matches {
			assert.NotContains(t, match.Snippet, "blue")
		}
	}
}
