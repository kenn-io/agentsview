package sync_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// A live sync reads only the new lines, so it can't tell whether every call has
// been answered. Tool results turn a stored "tool call pending" status unknown.
func TestIncrementalSync_ClaudePendingToolCalls(t *testing.T) {
	const (
		prompt      = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Read both files"}}`
		twoCalls    = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"a.txt"}},{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"b.txt"}}]}}`
		firstResult = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"}]}}`
		lastResult  = `{"type":"user","uuid":"r2","parentUuid":"r1","timestamp":"2024-01-01T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"beta"}]}}`
	)
	lines := func(l ...string) string { return strings.Join(l, "\n") + "\n" }

	env := setupTestEnv(t)
	path := env.writeClaudeSession(t, "proj", "pending.jsonl", lines(prompt, twoCalls))
	env.engine.SyncAll(t.Context(), nil)
	status := func() string {
		s, err := env.db.GetSessionFull(t.Context(), "pending")
		require.NoError(t, err)
		require.NotNil(t, s)
		if s.TerminationStatus == nil {
			return ""
		}
		return *s.TerminationStatus
	}
	require.Equal(t, "tool_call_pending", status(), "before any result")

	for _, chunk := range []string{lines(firstResult), lines(lastResult)} {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		env.engine.SyncPaths([]string{path})
		assert.Empty(t, status())
	}
}

// An assistant message with no stop reason is a turn still being written. The
// failed call before it must stay open, not read as an ended session.
func TestIncrementalSync_ClaudeMidTurnAppendStaysUnknown(t *testing.T) {
	const (
		prompt = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Read it"}}`
		call   = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"a.txt"}}]}}`
		failed = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"no such file"}]}}`
		text   = `{"type":"assistant","uuid":"a2","parentUuid":"r1","timestamp":"2024-01-01T10:00:03Z","message":{"id":"msg_a2","role":"assistant","model":"claude-x","stop_reason":null,"content":[{"type":"text","text":"Let me try another way"}]}}`
	)
	env := setupTestEnv(t)
	path := env.writeClaudeSession(t, "proj", "midturn.jsonl", prompt+"\n"+call+"\n"+failed+"\n")
	env.engine.SyncAll(t.Context(), nil)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(text + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	env.engine.SyncPaths([]string{path})

	s, err := env.db.GetSessionFull(t.Context(), "midturn")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.TerminationStatus)
	assert.Empty(t, *s.TerminationStatus)
	assert.False(t, parser.TerminationComplete(s.TerminationStatus))
}

// A transcript read mid-write is stored as truncated. A later append rewrites
// the tail past the cut, so a bookkeeping-only append must not keep that flag.
func TestIncrementalSync_ClaudeTruncatedClearedByBookkeepingAppend(t *testing.T) {
	const (
		prompt  = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Hi"}}`
		reply   = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"end_turn","content":[{"type":"text","text":"Hello"}]}}`
		partial = `{"type":"system","uuid":"s1","timestamp":"2024-01-01T10:00:02Z","subty`
		rest    = `pe":"info","content":"note"}`
		compact = `{"type":"system","uuid":"s2","parentUuid":"s1","timestamp":"2024-01-01T10:00:03Z","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`
	)

	env := setupTestEnv(t)
	path := env.writeClaudeSession(t, "proj", "truncated.jsonl", prompt+"\n"+reply+"\n"+partial)
	env.engine.SyncAll(t.Context(), nil)
	status := func() string {
		s, err := env.db.GetSessionFull(t.Context(), "truncated")
		require.NoError(t, err)
		require.NotNil(t, s)
		if s.TerminationStatus == nil {
			return ""
		}
		return *s.TerminationStatus
	}
	require.Equal(t, "truncated", status(), "after the full sync of a cut-off line")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(rest + "\n" + compact + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	env.engine.SyncPaths([]string{path})
	assert.Empty(t, status())
}

// A bookkeeping record keeps the stored status, unless a prompt is half written
// after it: that append can't be judged yet, so the stored status goes unknown.
func TestIncrementalSync_ClaudeBookkeepingBeforePartialPrompt(t *testing.T) {
	const (
		prompt  = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Hi"}}`
		reply   = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"end_turn","content":[{"type":"text","text":"Hello"}]}}`
		note    = `{"type":"system","uuid":"s1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","subtype":"info","content":"note"}`
		partial = `{"type":"user","uuid":"u2","parentUuid":"s1","timestamp":"2024-01-01T10:00:03Z","message":{"role":"user","con`
		rest    = `tent":"Next"}}`
	)
	sessionStatus := func(t *testing.T, env *testEnv, id string) string {
		s, err := env.db.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s)
		if s.TerminationStatus == nil {
			return ""
		}
		return *s.TerminationStatus
	}
	appendTo := func(t *testing.T, path, chunk string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	t.Run("partial prompt clears the status, then the prompt completes", func(t *testing.T) {
		env := setupTestEnv(t)
		path := env.writeClaudeSession(t, "proj", "partial.jsonl", prompt+"\n"+reply+"\n")
		env.engine.SyncAll(t.Context(), nil)
		require.Equal(t, "awaiting_user", sessionStatus(t, env, "partial"))

		appendTo(t, path, note+"\n"+partial)
		env.engine.SyncPaths([]string{path})
		assert.Empty(t, sessionStatus(t, env, "partial"))

		appendTo(t, path, rest+"\n")
		env.engine.SyncPaths([]string{path})
		assert.Equal(t, "clean", sessionStatus(t, env, "partial"))
	})

	t.Run("complete tail keeps the status", func(t *testing.T) {
		env := setupTestEnv(t)
		path := env.writeClaudeSession(t, "proj", "complete.jsonl", prompt+"\n"+reply+"\n")
		env.engine.SyncAll(t.Context(), nil)
		require.Equal(t, "awaiting_user", sessionStatus(t, env, "complete"))

		appendTo(t, path, note+"\n")
		env.engine.SyncPaths([]string{path})
		assert.Equal(t, "awaiting_user", sessionStatus(t, env, "complete"))
	})
}
