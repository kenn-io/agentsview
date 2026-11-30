package db

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func smallArtifactExportLoadLimits() ArtifactExportLoadLimits {
	return ArtifactExportLoadLimits{
		Messages: 2, UsageEvents: 2,
		MessageToolCalls: 2, ToolResultEvents: 2,
		SessionToolCalls: 3, SessionResultEvents: 3,
		MessageBytes: 1 << 20, UsageBytes: 1 << 20,
	}
}

func TestLoadArtifactExportDataCardinalityBoundaries(t *testing.T) {
	t.Run("messages", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{
			artifactExportLoadMessage(0),
			artifactExportLoadMessage(1),
		}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		assert.Len(t, data.Messages, 2)

		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{
			artifactExportLoadMessage(0),
			artifactExportLoadMessage(1),
			artifactExportLoadMessage(2),
		}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("usage events", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", []UsageEvent{
			artifactExportLoadUsageEvent(0),
			artifactExportLoadUsageEvent(1),
		}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		assert.Len(t, data.UsageEvents, 2)

		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", []UsageEvent{
			artifactExportLoadUsageEvent(0),
			artifactExportLoadUsageEvent(1),
			artifactExportLoadUsageEvent(2),
		}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("tool calls per message", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "calls",
			ToolCalls: []ToolCall{
				artifactExportLoadToolCall(0),
				artifactExportLoadToolCall(1),
			},
		}}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		assert.Len(t, data.Messages[0].ToolCalls, 2)

		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "calls",
			ToolCalls: []ToolCall{
				artifactExportLoadToolCall(0),
				artifactExportLoadToolCall(1),
				artifactExportLoadToolCall(2),
			},
		}}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("tool calls per session", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{
			{
				SessionID: "session", Ordinal: 0, Role: "assistant", Content: "first",
				ToolCalls: []ToolCall{
					artifactExportLoadToolCall(0),
					artifactExportLoadToolCall(1),
				},
			},
			{
				SessionID: "session", Ordinal: 1, Role: "assistant", Content: "second",
				ToolCalls: []ToolCall{artifactExportLoadToolCall(0)},
			},
		}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		require.Len(t, data.Messages, 2)
		assert.Len(t, data.Messages[0].ToolCalls, 2)
		assert.Len(t, data.Messages[1].ToolCalls, 1)

		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{
			{
				SessionID: "session", Ordinal: 0, Role: "assistant", Content: "first",
				ToolCalls: []ToolCall{
					artifactExportLoadToolCall(0),
					artifactExportLoadToolCall(1),
				},
			},
			{
				SessionID: "session", Ordinal: 1, Role: "assistant", Content: "second",
				ToolCalls: []ToolCall{
					artifactExportLoadToolCall(0),
					artifactExportLoadToolCall(1),
				},
			},
		}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("result events per call", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		call := artifactExportLoadToolCall(0)
		call.ResultEvents = []ToolResultEvent{
			artifactExportLoadResultEvent(0),
			artifactExportLoadResultEvent(1),
		}
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "results",
			ToolCalls: []ToolCall{call},
		}}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		require.Len(t, data.Messages[0].ToolCalls, 1)
		assert.Len(t, data.Messages[0].ToolCalls[0].ResultEvents, 2)

		call.ResultEvents = append(
			call.ResultEvents, artifactExportLoadResultEvent(2),
		)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "results",
			ToolCalls: []ToolCall{call},
		}}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("result events per session", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		first := artifactExportLoadToolCall(0)
		first.ResultEvents = []ToolResultEvent{
			artifactExportLoadResultEvent(0),
			artifactExportLoadResultEvent(1),
		}
		second := artifactExportLoadToolCall(1)
		second.ResultEvents = []ToolResultEvent{artifactExportLoadResultEvent(0)}
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "results",
			ToolCalls: []ToolCall{first, second},
		}}))
		data, err := database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		require.Len(t, data.Messages[0].ToolCalls, 2)
		assert.Len(t, data.Messages[0].ToolCalls[0].ResultEvents, 2)
		assert.Len(t, data.Messages[0].ToolCalls[1].ResultEvents, 1)

		second.ResultEvents = append(
			second.ResultEvents, artifactExportLoadResultEvent(1),
		)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "assistant", Content: "results",
			ToolCalls: []ToolCall{first, second},
		}}))
		_, err = database.LoadArtifactExportData(
			t.Context(), "session", smallArtifactExportLoadLimits(),
		)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
}

func TestLoadArtifactExportDataRawByteBoundaries(t *testing.T) {
	t.Run("repository references", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{SessionID: "session", Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read"}}}}))
		refs := append(testTouch("app"), testTouch("lib")...)
		refs = append(refs, testTouch("other")...)
		encoded, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: refs})
		require.NoError(t, err)
		_, err = database.getWriter().ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches=? WHERE session_id='session'`, encoded)
		require.NoError(t, err)
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 512
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
	t.Run("prompt dialogue bytes", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		content := strings.Repeat("x", 600)
		message := Message{SessionID: "session", Role: "user", Content: content, DialogueText: &content}
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{message}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 1000
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Equal(t, &content, data.Messages[0].DialogueText)
		different := content[:500]
		message.DialogueText = &different
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{message}))
		data, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Equal(t, &different, data.Messages[0].DialogueText)
	})
	t.Run("mixed prompt at byte limit", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		content := "first\n[Thinking]\nplan\n[/Thinking]\nlast"
		dialogue := "first\nlast"
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Role: "user", Content: content,
			ThinkingText: "plan", DialogueText: &dialogue, HasThinking: true,
		}}))
		limits := smallArtifactExportLoadLimits()
		// Four role bytes, 38 content bytes, and four thinking bytes.
		limits.MessageBytes = 46
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		assert.Equal(t, content, data.Messages[0].Content)
		assert.Equal(t, "plan", data.Messages[0].ThinkingText)
		assert.Equal(t, &dialogue, data.Messages[0].DialogueText)
		limits.MessageBytes = 45
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
	t.Run("dialogue projection is omitted", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		dialogue := strings.Repeat("x", 1024)
		content := dialogue + " [Thinking] ponder"
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Role: "assistant", Content: content, DialogueText: new(dialogue),
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 1200
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		message := data.Messages[0]
		loadedBytes := len(message.Role) + len(message.Content)
		if message.DialogueText != nil {
			loadedBytes += len(*message.DialogueText)
		}
		assert.LessOrEqual(t, int64(loadedBytes), limits.MessageBytes)
		assert.Equal(t, content, message.Content)
		assert.Nil(t, message.DialogueText)
	})

	t.Run("message data", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "user", Content: "abcd",
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 8
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		assert.Len(t, data.Messages, 1)

		limits.MessageBytes = 7
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("prompt source data", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "user", Content: "abcd",
			PromptSource: "typed",
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 13
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		assert.Len(t, data.Messages, 1)

		limits.MessageBytes = 12
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("usage data", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "session", []UsageEvent{{
			SessionID: "session", Source: "src", Model: "model",
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.UsageBytes = 8
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		assert.Len(t, data.UsageEvents, 1)

		limits.UsageBytes = 7
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("tool call data", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0,
			ToolCalls: []ToolCall{{
				ToolName: "Read", Category: "file", InputJSON: "abcd",
			}},
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 12
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		assert.Len(t, data.Messages[0].ToolCalls, 1)

		limits.MessageBytes = 11
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("result event data", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0,
			ToolCalls: []ToolCall{{
				ResultEvents: []ToolResultEvent{{
					Source: "src", Status: "ok", Content: "abc",
				}},
			}},
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 8
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		require.Len(t, data.Messages[0].ToolCalls, 1)
		assert.Len(t, data.Messages[0].ToolCalls[0].ResultEvents, 1)

		limits.MessageBytes = 7
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})

	t.Run("message and nested aggregate", func(t *testing.T) {
		database := artifactExportLoadTestDB(t)
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
			SessionID: "session", Ordinal: 0, Role: "user", Content: "a",
			ToolCalls: []ToolCall{{
				ToolName: "Read", Category: "file",
				ResultEvents: []ToolResultEvent{{
					Source: "src", Status: "ok", Content: "zz",
				}},
			}},
		}}))
		limits := smallArtifactExportLoadLimits()
		limits.MessageBytes = 20
		data, err := database.LoadArtifactExportData(t.Context(), "session", limits)
		require.NoError(t, err)
		require.Len(t, data.Messages, 1)
		require.Len(t, data.Messages[0].ToolCalls, 1)
		assert.Len(t, data.Messages[0].ToolCalls[0].ResultEvents, 1)

		limits.MessageBytes = 19
		_, err = database.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
}

func TestLoadArtifactExportDataDoesNotHydrateMismatchedNestedRows(t *testing.T) {
	database := artifactExportLoadTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "foreign", Project: "project", Machine: "local", Agent: "claude",
	}))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{
		SessionID: "session", Ordinal: 0, Role: "user", Content: "message",
	}}))
	message, err := database.GetMessageByOrdinal(t.Context(), "session", 0)
	require.NoError(t, err)
	require.NotNil(t, message)
	_, err = database.getWriter().Exec(t.Context(), `
		INSERT INTO tool_calls(
			message_id, session_id, tool_name, category, input_json, call_index
		) VALUES (?, 'foreign', 'Read', 'file', ?, 0)`,
		message.ID, strings.Repeat("x", 2<<20),
	)
	require.NoError(t, err)

	data, err := database.LoadArtifactExportData(
		t.Context(), "session", smallArtifactExportLoadLimits(),
	)
	require.NoError(t, err)
	require.Len(t, data.Messages, 1)
	assert.Empty(t, data.Messages[0].ToolCalls,
		"nested rows from a different stored session must not bypass preflight")
}

func TestLoadArtifactExportDataAllocationIsBoundedByLimit(t *testing.T) {
	limits := smallArtifactExportLoadLimits()
	makeDatabase := func(t *testing.T, count int) *DB {
		t.Helper()
		database := artifactExportLoadTestDB(t)
		messages := make([]Message, count)
		for i := range messages {
			messages[i] = artifactExportLoadMessage(i)
		}
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", messages))
		return database
	}
	small := makeDatabase(t, 3)
	large := makeDatabase(t, 10_000)

	smallAllocs := testing.AllocsPerRun(5, func() {
		_, err := small.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
	largeAllocs := testing.AllocsPerRun(5, func() {
		_, err := large.LoadArtifactExportData(t.Context(), "session", limits)
		require.ErrorIs(t, err, ErrArtifactExportLimit)
	})
	assert.LessOrEqual(t, largeAllocs, smallAllocs+50,
		"preflight allocation must remain bounded by limit, not session cardinality")
}

func artifactExportLoadTestDB(t *testing.T) *DB {
	t.Helper()
	database := testDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude",
	}))
	return database
}

func artifactExportLoadMessage(ordinal int) Message {
	return Message{
		SessionID: "session", Ordinal: ordinal, Role: "user", Content: "message",
	}
}

func artifactExportLoadUsageEvent(index int) UsageEvent {
	return UsageEvent{
		SessionID: "session", Source: "source", Model: "model",
		DedupKey: "event-" + strconv.Itoa(index),
	}
}

func artifactExportLoadToolCall(index int) ToolCall {
	return ToolCall{
		SessionID: "session", ToolName: "Read", Category: "file",
		ToolUseID: "call-" + strconv.Itoa(index), CallIndex: index,
	}
}

func artifactExportLoadResultEvent(index int) ToolResultEvent {
	return ToolResultEvent{
		Source: "tool", Status: "completed", Content: "result",
		EventIndex: index,
	}
}
