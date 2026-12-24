package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both lookups run on every output-bearing append and replaced range, so
// they must seek the requested Claude responses through a covering index
// that also holds rows stored without usage details or a model.
func TestClaudeOutputLookupsUseCoveringIndex(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "claude:index", "proj", func(s *Session) {
		s.Agent = "claude"
	})
	insertMessages(t, d,
		Message{SessionID: "claude:index", Ordinal: 0, Role: "user", Content: "hi"},
		Message{
			SessionID: "claude:index", Ordinal: 1, Role: "assistant", Content: "a",
			HasOutputTokens: true, OutputTokens: 460,
			ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		Message{
			SessionID: "claude:index", Ordinal: 2, Role: "assistant", Content: "b",
			HasOutputTokens: true, OutputTokens: 465,
			ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		Message{
			SessionID: "claude:index", Ordinal: 3, Role: "assistant", Content: "c",
			HasOutputTokens: true, OutputTokens: 5,
			ClaudeMessageID: "msg-b", ClaudeRequestID: "req-2",
		},
	)
	require.NoError(t, d.RunDeferredMaintenance(ctx))
	_, err := d.getWriter().ExecContext(ctx, "ANALYZE")
	require.NoError(t, err)

	var indexSQL string
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_claude_output'`,
	).Scan(&indexSQL), "idx_messages_claude_output must exist")

	maximaPlan := explainQueryPlan(t, d,
		claudeResponseOutputMaximaSelect+"?,?"+claudeResponseOutputMaximaGroup,
		"claude:index", "msg-a", "msg-b")
	assertCoveringClaudeOutputPlan(t, maximaPlan)

	beforePlan := explainQueryPlan(t, d,
		claudeOutputBeforeOrdinalSelect+"(?,?)"+claudeOutputBeforeOrdinalGroup,
		"claude:index", 3, "msg-a", "msg-b")
	assertCoveringClaudeOutputPlan(t, beforePlan)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:index", []ClaudeResponseUsageKey{
		{MessageID: "msg-a", RequestID: "req-1"},
		{MessageID: "msg-b", RequestID: "req-2"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[ClaudeResponseUsageKey]int{
		{MessageID: "msg-a", RequestID: "req-1"}: 465,
		{MessageID: "msg-b", RequestID: "req-2"}: 5,
	}, got)
}

func assertCoveringClaudeOutputPlan(t *testing.T, plan []string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	assert.Contains(t, joined, "USING COVERING INDEX idx_messages_claude_output", joined)
	assert.NotContains(t, joined, "SCAN", joined)
	assert.NotContains(t, joined, "TEMP B-TREE", joined)
}
