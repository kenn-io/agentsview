package db_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestWriteSessionBatchContextStopsDuringMessagePreparation(t *testing.T) {
	database := coretest.Open(t)
	messages := make([]db.Message, 100)
	for i := range messages {
		messages[i] = coretest.UserMsg("message-cancel", i, "prompt")
	}

	result, err := database.WriteSessionBatchContext(
		coretest.NewUsageCountdownContext(10), []db.SessionBatchWrite{{
			Session: db.Session{
				ID: "message-cancel", Project: "project-a",
				Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent,
			},
			Messages: messages, DataVersion: db.CurrentDataVersion(),
		}},
	)

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, result.WrittenSessions)
	session, readErr := database.GetSessionFull(t.Context(), "message-cancel")
	require.NoError(t, readErr)
	assert.Nil(t, session)
}

func TestWriteSessionBatchContextStopsDuringUsagePreparation(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	events := make([]db.UsageEvent, 100)
	for i := range events {
		events[i] = db.UsageEvent{
			SessionID: "usage-cancel", Source: "message",
			OutputTokens: 1,
		}
	}

	result, err := database.WriteSessionBatchContext(
		coretest.NewUsageCountdownContext(10), []db.SessionBatchWrite{{
			Session: db.Session{
				ID: "usage-cancel", Project: "project-a",
				Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent,
			},
			UsageEvents: events, DataVersion: db.CurrentDataVersion(),
		}},
	)

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, result.WrittenSessions)
	session, readErr := database.GetSessionFull(t.Context(), "usage-cancel")
	require.NoError(t, readErr)
	assert.Nil(t, session)
}

func TestWriteSessionBatchKeepsMessageAggregatePrecedenceAfterSanitization(
	t *testing.T,
) {
	database := coretest.Open(t)
	const sessionID = "aggregate-precedence"
	overLimit := db.MaxPlausibleTokens + 1
	message := coretest.AsstMsg(sessionID, 0, "answer")
	message.OutputTokens = overLimit
	message.HasOutputTokens = true
	message.ContextTokens = overLimit
	message.HasContextTokens = true

	result, err := database.WriteSessionBatchContext(
		t.Context(), []db.SessionBatchWrite{{
			Session: db.Session{
				ID: sessionID, Project: "project-a",
				Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent,
				TotalOutputTokens: overLimit, HasTotalOutputTokens: true,
				PeakContextTokens: overLimit, HasPeakContextTokens: true,
			},
			Messages: []db.Message{message},
			UsageEvents: []db.UsageEvent{
				{
					SessionID: sessionID, Source: "message",
					InputTokens:          db.MaxPlausibleTokens,
					CacheReadInputTokens: 1,
					OutputTokens:         1_000_000,
				},
				{
					SessionID: sessionID, Source: "message",
					OutputTokens: 1_000_001,
				},
			},
			DataVersion: db.CurrentDataVersion(),
		}},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.WrittenSessions)

	stored, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, db.MaxPlausibleTokens, stored.TotalOutputTokens)
	assert.True(t, stored.HasTotalOutputTokens)
	assert.Equal(t, db.MaxPlausibleTokens, stored.PeakContextTokens)
	assert.True(t, stored.HasPeakContextTokens)
}
