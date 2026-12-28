package usagedb

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestGetSessionUsageStopsDuringInMemoryAggregation(t *testing.T) {
	database := testDB(t)
	coretest.InsertSession(t, database.DB, "usage-context", "project", func(session *db.Session) {
		session.Agent = "claude"
	})
	messages := make([]db.Message, 512)
	for i := range messages {
		messages[i] = db.Message{
			SessionID: "usage-context", Ordinal: i, Role: "assistant",
			Timestamp: "2026-08-19T12:00:00Z", Model: "test-model",
			TokenUsage: json.RawMessage(`{"input_tokens":1,"output_tokens":1}`),
		}
	}
	coretest.InsertMessages(t, database.DB, messages...)

	usage, err := database.GetSessionUsage(
		coretest.NewUsageCountdownContext(32), "usage-context", true,
	)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, usage)
}
