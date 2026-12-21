//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
)

func TestHostedAntigravityRetryPreservesArchivedHistory(t *testing.T) {
	f := newProjectionFixture(t)
	original, receipt := f.acceptScoped(t, "device-a", "full", "", parser.AgentAntigravityCLI, "root", "/instances/a/conversations/conv.db")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, original), original, antigravityOutcome("conv", "original prompt")))
	fallback, _ := f.acceptScoped(t, "device-a", "fallback", receipt.Receipt, parser.AgentAntigravityCLI, "root", original.Manifest.SourceKey)
	out := antigravityOutcome("conv", "original prompt")
	out.Outcome.Results[0].Result.Messages = out.Outcome.Results[0].Result.Messages[:1]
	out.Outcome.Results[0].Result.UsageEvents = nil
	out.Outcome.Results[0].DataVersion = parser.DataVersionNeedsRetry
	require.ErrorIs(t, f.sink.Project(t.Context(), f.lease(t, fallback), fallback, out), rawderive.ErrProjectionRetrying)
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	alias := rawBaseAlias(original, db.Session{ID: "antigravity-cli:conv", Agent: string(parser.AgentAntigravityCLI)})
	messages, err := h.GetMessages(t.Context(), alias, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 2, "retry must retain the archived assistant reply")
	assert.Equal(t, "checking", messages[1].Content)
	var usageCount int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_events`).Scan(&usageCount))
	assert.Equal(t, 1, usageCount, "retry must retain archived usage")
}
