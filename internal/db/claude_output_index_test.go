package db_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Both lookups run on every output-bearing append and replaced range, so
// they must seek the requested Claude responses through a covering index
// that also holds rows stored without usage details or a model.
func TestClaudeOutputLookupsUseCoveringIndex(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.InsertSession(t, d, "claude:index", "proj", func(s *db.Session) {
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d,
		db.Message{SessionID: "claude:index", Ordinal: 0, Role: "user", Content: "hi"},
		db.Message{
			SessionID: "claude:index", Ordinal: 1, Role: "assistant", Content: "a",
			HasOutputTokens: true, OutputTokens: 460,
			ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		db.Message{
			SessionID: "claude:index", Ordinal: 2, Role: "assistant", Content: "b",
			HasOutputTokens: true, OutputTokens: 465,
			ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		db.Message{
			SessionID: "claude:index", Ordinal: 3, Role: "assistant", Content: "c",
			HasOutputTokens: true, OutputTokens: 5,
			ClaudeMessageID: "msg-b", ClaudeRequestID: "req-2",
		},
	)
	require.NoError(t, d.RunDeferredMaintenance(ctx))
	_, err := d.Writer().ExecContext(ctx, "ANALYZE")
	require.NoError(t, err)

	var indexSQL string
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_claude_output'`,
	).Scan(&indexSQL), "idx_messages_claude_output must exist")

	maximaPlan := coretest.ExplainQueryPlan(t, d,
		db.ClaudeResponseOutputMaximaSelectForTest+"?,?"+db.ClaudeResponseOutputMaximaGroupForTest,
		"claude:index", "msg-a", "msg-b")
	assertCoveringClaudeOutputPlan(t, maximaPlan)

	beforePlan := coretest.ExplainQueryPlan(t, d,
		db.ClaudeOutputBeforeOrdinalSelectForTest+"(?,?)"+db.ClaudeOutputBeforeOrdinalGroupForTest,
		"claude:index", 3, "msg-a", "msg-b")
	assertCoveringClaudeOutputPlan(t, beforePlan)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:index", []db.ClaudeResponseUsageKey{
		{MessageID: "msg-a", RequestID: "req-1"},
		{MessageID: "msg-b", RequestID: "req-2"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[db.ClaudeResponseUsageKey]int{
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
