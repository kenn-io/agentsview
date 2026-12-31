package server_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sessionwatch"
)

func TestHandleSessionTiming_OK(t *testing.T) {
	for _, measured := range []bool{false, true} {
		name := "unknown"
		if measured {
			name = "measured"
		}
		t.Run(name, func(t *testing.T) {
			te := setup(t)
			seedTimingFixture(t, te.db, "timing-handler-ok", measured)
			w := te.get(t, "/api/v1/sessions/timing-handler-ok/timing")
			assertStatus(t, w, http.StatusOK)
			assertTimingPayload(t, w.Body.Bytes(), "timing-handler-ok", measured)
		})
	}
}

func TestHandleSessionTiming_NotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions/missing/timing")
	assertStatus(t, w, http.StatusNotFound)
}

func TestHandleSessionTiming_SSEInitialAndUpdate(t *testing.T) {
	t.Cleanup(sessionwatch.SetTimingsForTest(25*time.Millisecond, 50*time.Millisecond))
	te := setup(t)
	const sessionID = "timing-handler-sse"
	seedTimingFixture(t, te.db, sessionID, false)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := newFlushRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions/"+sessionID+"/watch", nil)
	done := make(chan struct{})
	go func() { defer close(done); te.handler.ServeHTTP(w, req) }()
	t.Cleanup(func() { cancel(); <-done })
	te.waitForSSEEvent(t, w, "session.timing", 3*time.Second)
	initial := timingSSEPayloads(w)
	require.Len(t, initial, 1)
	assertTimingPayload(t, []byte(initial[0]), sessionID, false)

	messages, err := te.db.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	messages[1].ToolCalls[0].ResultEvents = timingExecutionEvents()
	require.NoError(t, te.db.ReplaceSessionMessages(t.Context(), sessionID, messages))
	require.Eventually(t, func() bool { return len(timingSSEPayloads(w)) >= 2 }, 3*time.Second, 10*time.Millisecond)
	updates := timingSSEPayloads(w)
	assertTimingPayload(t, []byte(updates[len(updates)-1]), sessionID, true)
	assert.True(t, hasSSEEvent(w, "session_updated"))
}

func timingSSEPayloads(w *flushRecorder) []string {
	var payloads []string
	for _, event := range parseSSE(w.BodyString()) {
		if event.Event == "session.timing" {
			payloads = append(payloads, event.Data)
		}
	}
	return payloads
}

func assertTimingPayload(t *testing.T, payload []byte, sessionID string, measured bool) {
	t.Helper()
	var raw map[string]any
	require.NoError(t, json.Unmarshal(payload, &raw))
	assert.Contains(t, raw, "activity")
	assert.Contains(t, raw, "activity_totals")
	var got db.SessionTiming
	require.NoError(t, json.Unmarshal(payload, &got))
	assert.Equal(t, sessionID, got.SessionID)
	assert.Equal(t, 1, got.TurnCount)
	require.Len(t, got.PromptSkills, 2)
	assert.Equal(t, new(0), got.PromptSkills[0].PromptOrdinal)
	require.Len(t, got.PromptSkills[0].Skills, 2)
	assert.Equal(t, "review", got.PromptSkills[0].Skills[0].SkillName)
	assert.Nil(t, got.PromptSkills[0].Skills[0].ToolCall)
	assert.Equal(t, "check", got.PromptSkills[0].Skills[1].SkillName)
	require.NotNil(t, got.PromptSkills[0].Skills[1].ToolCall)
	assert.Equal(t, "tu_1", got.PromptSkills[0].Skills[1].ToolCall.ToolUseID)
	assert.Equal(t, new(2), got.PromptSkills[1].PromptOrdinal)
	require.Len(t, got.PromptSkills[1].Skills, 1)
	assert.Equal(t, "ship", got.PromptSkills[1].Skills[0].SkillName)
	assert.Equal(t, 1, got.ToolCallCount)
	assert.Equal(t, int64(6000), got.TotalDurationMs)
	tool, unattributed := int64(0), int64(6000)
	if measured {
		tool, unattributed = 2000, 4000
	}
	assert.Equal(t, tool, got.ToolDurationMs)
	assert.Equal(t, map[string]any{"tool_ms": float64(tool), "unattributed_ms": float64(unattributed)}, raw["activity_totals"])
	assert.Equal(t, db.ActivityTotals{ToolMs: tool, UnattributedMs: unattributed}, got.ActivityTotals)
	require.Len(t, got.Activity, 2)
	assert.Positive(t, got.Activity[0].MessageID)
	assert.Equal(t, 0, got.Activity[0].Ordinal)
	assert.Equal(t, "2026-04-26T10:00:00Z", got.Activity[0].StartedAt)
	assert.Equal(t, int64(6000), got.Activity[0].DurationMs)
	assert.Equal(t, tool, got.Activity[0].ToolMs)
	assert.Equal(t, unattributed, got.Activity[0].UnattributedMs)
	assert.False(t, got.Activity[0].Running)
	require.Len(t, got.Turns, 1)
	require.Len(t, got.Turns[0].Calls, 1)
	assert.Equal(t, "tu_1", got.Turns[0].Calls[0].ToolUseID)
	if measured {
		assert.Equal(t, new(int64(2000)), got.Turns[0].Calls[0].DurationMs)
	} else {
		assert.Nil(t, got.Turns[0].Calls[0].DurationMs)
	}
}

func timingExecutionEvents() []db.ToolResultEvent {
	return []db.ToolResultEvent{
		{ToolUseID: "tu_1", Source: "tool_execution", Status: "started", Timestamp: "2026-04-26T10:00:02Z"},
		{ToolUseID: "tu_1", Source: "tool_execution", Status: "completed", Timestamp: "2026-04-26T10:00:04Z"},
	}
}

func seedTimingFixture(t *testing.T, d *archivedb.DB, sessionID string, measured bool) {
	t.Helper()
	const (
		startedAt = "2026-04-26T10:00:00Z"
		endedAt   = "2026-04-26T10:00:06Z"
	)
	dbtest.SeedSession(t, d, sessionID, "timing-test",
		func(s *db.Session) {
			s.MessageCount = 3
			s.UserMessageCount = 2
			s.StartedAt = new(string(startedAt))
			s.EndedAt = new(string(endedAt))
		})

	msgs := []db.Message{
		{
			SessionID:     sessionID,
			Ordinal:       0,
			Role:          "user",
			Content:       "go",
			DirectSkills:  db.SkillInvocations{{SkillName: "review"}},
			ContentLength: 2,
			Timestamp:     "2026-04-26T10:00:00Z",
		},
		{
			SessionID:     sessionID,
			Ordinal:       1,
			Role:          "assistant",
			Content:       "running",
			ContentLength: 7,
			Timestamp:     "2026-04-26T10:00:01Z",
			HasToolUse:    true,
			ToolCalls: []db.ToolCall{
				{
					ToolName:  "Bash",
					SkillName: "check",
					Category:  "Bash",
					ToolUseID: "tu_1",
					InputJSON: "{}",
				},
			},
		},
		{
			SessionID:     sessionID,
			Ordinal:       2,
			Role:          "user",
			Content:       "ok",
			DirectSkills:  db.SkillInvocations{{SkillName: "ship"}},
			ContentLength: 2,
			Timestamp:     "2026-04-26T10:00:06Z",
		},
	}
	if measured {
		msgs[1].ToolCalls[0].ResultEvents = timingExecutionEvents()
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, msgs))
}

func TestHandleSessionTimingWithoutCallsMatchesContract(t *testing.T) {
	t.Parallel()
	te := setup(t)
	dbtest.SeedSession(t, te.db, "timing-no-calls", "timing-test")
	w := te.get(t, "/api/v1/sessions/timing-no-calls/timing")
	assertStatus(t, w, http.StatusOK)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Contains(t, body, "slowest_call")
	assert.Nil(t, body["slowest_call"])
	spec := server.OpenAPISpec(server.VersionInfo{})
	schema := spec.Paths["/api/v1/sessions/{id}/timing"].Get.Responses["200"].Content["application/json"].Schema
	result := &huma.ValidateResult{}
	huma.Validate(spec.Components.Schemas, schema, &huma.PathBuffer{}, huma.ModeReadFromServer, body, result)
	assert.Empty(t, result.Errors)
}
