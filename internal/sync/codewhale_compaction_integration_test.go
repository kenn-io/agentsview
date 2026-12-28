package sync_test

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/deepseektui"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func codeWhaleText(role, text string) map[string]any {
	return map[string]any{"role": role, "content": []map[string]any{{"type": "text", "text": text}}}
}

func codeWhaleCheckpoint(summary string) map[string]any {
	return map[string]any{"role": "user", "content": []map[string]any{
		{"type": "text", "text": summary}, {"type": "text", "text": deepseektui.CodeWhaleCheckpointMark},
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
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}}, Machine: "local",
	})
	t.Cleanup(env.Engine.Close)
	check := func(prompts int, want ...string) {
		t.Helper()
		var got []string
		for i, m := range syncenv.FetchMessages(t, env.DB, id) {
			got = append(got, m.Content)
			assert.Equal(t, i, m.Ordinal)
			assert.Equal(t, m.Content == summaryOne || m.Content == summaryTwo, m.IsCompactBoundary)
		}
		assert.Equal(t, want, got)
		session, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, prompts, session.UserMessageCount, "a checkpoint is not a prompt")
	}
	syncAll := func() {
		t.Helper()
		require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	}
	resync := func() {
		t.Helper()
		require.False(t, env.Engine.ResyncAll(t.Context(), nil).Aborted)
	}

	first, next := codeWhaleText("user", "Plant marigolds."), codeWhaleText("user", "continue")
	dig := map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "dig", "name": "exec_shell", "input": map[string]any{}}}}
	writeCodeWhaleSession(t, dir, first, codeWhaleText("assistant", "In the sun."), next, dig)
	syncAll()
	call := syncenv.FetchMessages(t, env.DB, id)[3].Content

	// The tool finished, and one more turn ran, before the compaction. The
	// kept copies are all that shows either.
	dug := map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "dig", "content": "a hole"}}}
	last := codeWhaleText("assistant", "Planted.")
	writeCodeWhaleSession(t, dir, first, next, dig, dug, next, last, codeWhaleCheckpoint(summaryOne), codeWhaleText("user", "Now the roses."))
	syncAll()
	afterOne := []string{"Plant marigolds.", "In the sun.", "continue", call, "continue", "Planted.", summaryOne, "Now the roses."}
	check(4, afterOne...)
	messages := syncenv.FetchMessages(t, env.DB, id)
	require.Len(t, messages[3].ToolCalls, 1)
	assert.Equal(t, "a hole", messages[3].ToolCalls[0].ResultContent)
	resync()
	check(4, afterOne...)

	// The next checkpoint takes the place of the first one.
	writeCodeWhaleSession(t, dir, first, codeWhaleText("user", "Now the roses."), codeWhaleText("assistant", "Pruned."),
		codeWhaleCheckpoint(summaryTwo), codeWhaleText("user", "And the lawn?"), codeWhaleText("assistant", "Mowed."))
	syncAll()
	afterTwo := slices.Concat(afterOne, []string{"Pruned.", summaryTwo, "And the lawn?", "Mowed."})
	check(5, afterTwo...)
	resync()
	check(5, afterTwo...)

	// An undo behind the checkpoint still takes the messages back.
	writeCodeWhaleSession(t, dir, first, codeWhaleText("user", "Now the roses."), codeWhaleText("assistant", "Pruned."),
		codeWhaleCheckpoint(summaryTwo), codeWhaleText("user", "And the pond?"))
	syncAll()
	check(5, slices.Concat(afterOne, []string{"Pruned.", summaryTwo, "And the pond?"})...)
}

func TestCodeWhaleCompactionPreservesRepeatedTurnsAndReplies(t *testing.T) {
	t.Parallel()
	const (
		id         = "deepseek-tui:garden"
		summaryOne = "Codewhale handoff note. First pass."
		summaryTwo = "Codewhale handoff note. Second pass."
	)
	dir := t.TempDir()
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}}, Machine: "local",
	})
	t.Cleanup(env.Engine.Close)
	check := func(prompts int, want ...string) {
		t.Helper()
		var got []string
		for i, m := range syncenv.FetchMessages(t, env.DB, id) {
			got = append(got, m.Content)
			assert.Equal(t, i, m.Ordinal)
		}
		assert.Equal(t, want, got)
		session, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, prompts, session.UserMessageCount)
	}

	first := codeWhaleText("user", "Plant marigolds.")
	cont := codeWhaleText("user", "continue")
	done := codeWhaleText("assistant", "Done.")
	writeCodeWhaleSession(t, dir, first, cont, done)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Retained copies omit "continue" and "Done.", and "Done." repeats right
	// after the new summary at the same ordinal.
	writeCodeWhaleSession(t, dir, first, codeWhaleCheckpoint(summaryOne), codeWhaleText("user", "Now the roses."), done)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	afterOne := []string{"Plant marigolds.", "continue", "Done.", summaryOne, "Now the roses.", "Done."}
	check(3, afterOne...)

	// A second summary repeats an earlier prompt and reply from before the
	// first summary; neither must be consumed by the earlier occurrence.
	writeCodeWhaleSession(t, dir, first, codeWhaleText("user", "Now the roses."), done, cont, done,
		codeWhaleCheckpoint(summaryTwo), codeWhaleText("user", "And the lawn?"))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	afterTwo := slices.Concat(afterOne, []string{"continue", "Done.", summaryTwo, "And the lawn?"})
	check(5, afterTwo...)

	require.False(t, env.Engine.ResyncAll(t.Context(), nil).Aborted)
	check(5, afterTwo...)
}

func TestCodeWhaleUpgradeFillsToolResultBeforePromptCheckpoint(t *testing.T) {
	t.Parallel()
	const (
		id         = "deepseek-tui:garden"
		summaryOne = "Codewhale handoff note. Dug the bed."
	)
	dir := t.TempDir()
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}}, Machine: "local",
	})
	t.Cleanup(env.Engine.Close)

	first := codeWhaleText("user", "Plant marigolds.")
	dig := map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "dig", "name": "exec_shell", "input": map[string]any{}}}}
	writeCodeWhaleSession(t, dir, first, codeWhaleText("assistant", "In the sun."), dig)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Simulate an older pre-286 archive where the checkpoint was saved as a
	// user prompt after an unfinished tool call.
	storedSession, err := env.DB.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, storedSession)
	priorMsgs := syncenv.FetchMessages(t, env.DB, id)
	require.Len(t, priorMsgs, 3)
	callContent := priorMsgs[2].Content
	legacyMsgs := append(slices.Clone(priorMsgs),
		db.Message{
			SessionID:     id,
			Ordinal:       3,
			Role:          "user",
			Content:       summaryOne + "\n" + deepseektui.CodeWhaleCheckpointMark,
			ContentLength: len(summaryOne + "\n" + deepseektui.CodeWhaleCheckpointMark),
		},
		db.Message{
			SessionID:     id,
			Ordinal:       4,
			Role:          "user",
			Content:       "Old follow-up.",
			ContentLength: len("Old follow-up."),
		},
		db.Message{
			SessionID:     id,
			Ordinal:       5,
			Role:          "assistant",
			Content:       "Old reply.",
			ContentLength: len("Old reply."),
		},
	)
	storedSession.MessageCount = len(legacyMsgs)
	storedSession.UserMessageCount = 3
	_, err = env.DB.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session:         *storedSession,
		Messages:        legacyMsgs,
		DataVersion:     db.CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	// The source file now holds the completed tool output in retained copies
	// (omitting "In the sun.") and an edited follow-up after the checkpoint.
	dug := map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "dig", "content": "a hole"}}}
	writeCodeWhaleSession(t, dir, first, dig, dug, codeWhaleCheckpoint(summaryOne), codeWhaleText("user", "Edited follow-up."))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	verify := func() {
		t.Helper()
		msgs := syncenv.FetchMessages(t, env.DB, id)
		var got []string
		for i, m := range msgs {
			got = append(got, m.Content)
			assert.Equal(t, i, m.Ordinal)
		}
		assert.Equal(t, []string{"Plant marigolds.", "In the sun.", callContent, summaryOne, "Edited follow-up."}, got)
		require.Len(t, msgs[2].ToolCalls, 1)
		assert.Equal(t, "a hole", msgs[2].ToolCalls[0].ResultContent)
		assert.Equal(t, len("a hole"), msgs[2].ToolCalls[0].ResultContentLength)
		assert.True(t, msgs[3].IsCompactBoundary)
		session, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, 2, session.UserMessageCount)
	}
	verify()

	require.False(t, env.Engine.ResyncAll(t.Context(), nil).Aborted)
	verify()
}
