package sync_test

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func codeWhaleText(role, text string) map[string]any {
	return map[string]any{"role": role, "content": []map[string]any{{"type": "text", "text": text}}}
}

func codeWhaleCheckpoint(summary string) map[string]any {
	return map[string]any{"role": "user", "content": []map[string]any{
		{"type": "text", "text": summary}, {"type": "text", "text": parser.CodeWhaleCheckpointMark},
	}}
}

func writeCodeWhaleSession(t *testing.T, dir string, messages ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"id": "garden", "model": "deepseek-chat", "created_at": "2026-05-02T09:00:00Z"},
		"messages": messages,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), raw, 0o600))
}

func TestCodeWhaleCompactionKeepsArchivedMessages(t *testing.T) {
	t.Parallel()
	const (
		id         = "deepseek-tui:garden"
		summaryOne = "Codewhale handoff note. Planted the marigolds."
		summaryTwo = "Codewhale handoff note. Pruned the roses."
	)
	dir := t.TempDir()
	env := &testEnv{db: dbtest.OpenTestDB(t)}
	env.engine = sync.NewEngine(t.Context(), env.db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}}, Machine: "local",
	})
	t.Cleanup(env.engine.Close)
	check := func(prompts int, want ...string) {
		t.Helper()
		var got []string
		for i, m := range fetchMessages(t, env.db, id) {
			got = append(got, m.Content)
			assert.Equal(t, i, m.Ordinal)
			assert.Equal(t, m.Content == summaryOne || m.Content == summaryTwo, m.IsCompactBoundary)
		}
		assert.Equal(t, want, got)
		session, err := env.db.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, prompts, session.UserMessageCount, "a checkpoint is not a prompt")
	}
	syncAll := func() {
		t.Helper()
		require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
	}
	resync := func() {
		t.Helper()
		require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
	}

	first, next := codeWhaleText("user", "Plant marigolds."), codeWhaleText("user", "continue")
	dig := map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "dig", "name": "exec_shell", "input": map[string]any{}}}}
	writeCodeWhaleSession(t, dir, first, codeWhaleText("assistant", "In the sun."), next, dig)
	syncAll()
	call := fetchMessages(t, env.db, id)[3].Content

	// The tool finished, and one more turn ran, before the compaction. The
	// kept copies are all that shows either.
	dug := map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "dig", "content": "a hole"}}}
	last := codeWhaleText("assistant", "Planted.")
	writeCodeWhaleSession(t, dir, first, next, dig, dug, next, last, codeWhaleCheckpoint(summaryOne), codeWhaleText("user", "Now the roses."))
	syncAll()
	afterOne := []string{"Plant marigolds.", "In the sun.", "continue", call, "continue", "Planted.", summaryOne, "Now the roses."}
	check(4, afterOne...)
	messages := fetchMessages(t, env.db, id)
	require.Len(t, messages[3].ToolCalls, 1)
	assert.Equal(t, "a hole", messages[3].ToolCalls[0].ResultContent)
	resync()
	check(4, afterOne...)

	// The next checkpoint takes the place of the first one.
	writeCodeWhaleSession(t, dir, first, codeWhaleText("user", "Now the roses."), codeWhaleText("assistant", "Pruned."),
		codeWhaleCheckpoint(summaryTwo), codeWhaleText("user", "And the lawn?"), codeWhaleText("assistant", "Mowed."))
	syncAll()
	afterTwo := append(afterOne[:len(afterOne):len(afterOne)], "Pruned.", summaryTwo, "And the lawn?", "Mowed.")
	check(5, afterTwo...)
	resync()
	check(5, afterTwo...)

	// An undo behind the checkpoint still takes the messages back.
	writeCodeWhaleSession(t, dir, first, codeWhaleText("user", "Now the roses."), codeWhaleText("assistant", "Pruned."),
		codeWhaleCheckpoint(summaryTwo), codeWhaleText("user", "And the pond?"))
	syncAll()
	check(5, append(afterOne[:len(afterOne):len(afterOne)], "Pruned.", summaryTwo, "And the pond?")...)
}
