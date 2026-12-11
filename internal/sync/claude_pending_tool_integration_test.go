package sync_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
