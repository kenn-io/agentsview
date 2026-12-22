package dbtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

// SeedAdvisorUsage stores a blank executor reply and its consultation under
// the usage-only policy, which strips transcript visibility flags.
func SeedAdvisorUsage(t *testing.T, local *db.DB) string {
	t.Helper()
	ctx := t.Context()
	local.SetArchiveContent(config.ArchiveContentUsage)
	const id = "advisor-resume"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "project", Machine: "test-machine", MessageCount: 2}))
	executor := db.Message{SessionID: id, Role: "assistant", IsSystem: true, Timestamp: "2026-01-10T11:00:00Z", Model: "sonnet", ClaudeMessageID: "msg", ClaudeRequestID: "req", TokenUsage: []byte(`{"output_tokens":2}`), OutputTokens: 2, HasOutputTokens: true}
	advisor := executor
	advisor.Ordinal, advisor.Model, advisor.ClaudeRequestID = 1, "opus", "req/advisor/1"
	require.NoError(t, local.ReplaceSessionMessages(ctx, id, []db.Message{executor, advisor}))
	stored, err := local.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	return id
}
