package sync_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A live sync reads only the new lines, so it can't tell whether every call has
// been answered. A tool result must carry the parser's unknown status through
// to the stored session, replacing a stored "tool call pending".
func TestIncrementalSync_ClaudePendingToolCalls(t *testing.T) {
	const (
		prompt = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Read it"}}` + "\n"
		call   = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"a.txt"}}]}}` + "\n"
		result = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"}]}}` + "\n"
	)
	env := setupTestEnv(t)
	path := env.writeClaudeSession(t, "proj", "pending.jsonl", prompt+call)
	env.engine.SyncAll(t.Context(), nil)
	status := func() string {
		s, err := env.db.GetSessionFull(t.Context(), "pending")
		require.NoError(t, err)
		require.NotNil(t, s)
		require.NotNil(t, s.TerminationStatus)
		return *s.TerminationStatus
	}
	require.Equal(t, "tool_call_pending", status(), "before the result")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(result)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	env.engine.SyncPaths([]string{path})
	assert.Empty(t, status())
}
