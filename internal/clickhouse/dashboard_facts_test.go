package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestDashboardFactsReplyCharacters(t *testing.T) {
	facts := computeDashboardFacts([]db.Message{
		{Role: "user", Timestamp: "2026-06-01T10:00:00Z"},
		{Ordinal: 1, Role: "assistant", IsSystem: true, Timestamp: "2026-06-01T10:00:02Z"},
		{Ordinal: 2, SessionID: "codebuddy:demo", Role: "assistant", Timestamp: "2026-06-01T10:01:00Z", Content: "晴天", ThinkingText: "考", ContentLength: 9},
	})
	assert.Equal(t, 3, facts.velocity.AssistantChars)
	assert.Equal(t, new(60.0), facts.velocity.FirstResponse)
}
