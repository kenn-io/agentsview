package analyticsdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSkippedToolCallIndexesPreserveResultEventsAndObservations(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "gapped-sess", "proj")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{
		{
			SessionID: "gapped-sess", Ordinal: 0, Role: "assistant", Content: "first turn",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{
					SessionID: "gapped-sess", ToolName: "Read", Category: "Read",
					ToolUseID: "tu-1", CallIndex: 1, ResultContent: "result one",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "tu-1", Source: "tool_execution", Status: "errored", Content: "result one",
					}},
				},
				{
					SessionID: "gapped-sess", ToolName: "Read", Category: "Read",
					ToolUseID: "tu-3", CallIndex: 3, ResultContent: "result three",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "tu-3", Source: "tool_execution", Status: "completed", Content: "result three",
					}},
				},
			},
		},
		{
			SessionID: "gapped-sess", Ordinal: 1, Role: "assistant", Content: "second turn",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{
					SessionID: "gapped-sess", ToolName: "Bash", Category: "Bash",
					ToolUseID: "tu-2", CallIndex: 2, ResultContent: "turn two result",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "tu-2", Source: "tool_execution", Status: "completed", Content: "turn two result",
					}},
				},
			},
		},
	}))

	// Insert unowned gap rows (call_index 0 and 2 on ordinal 0) to verify
	// attachToolResultEventsBatch matches by stored (ordinal, call_index)
	// rather than list position.
	_, err := d.Writer().ExecContext(ctx, `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index, source, status, content, content_length, event_index)
		VALUES
			('gapped-sess', 0, 0, 'tool_execution', 'completed', 'gap zero', 8, 0),
			('gapped-sess', 0, 2, 'tool_execution', 'completed', 'gap two', 7, 0)`)
	require.NoError(t, err)

	require.NoError(t, d.UpdateSessionSignals(ctx, "gapped-sess", db.SessionSignalUpdate{
		ToolObservations: []db.ToolObservation{
			{MessageOrdinal: 0, CallIndex: 1, Outcome: "errored", Repeat: "none"},
			{MessageOrdinal: 0, CallIndex: 3, Outcome: "content", Repeat: "none"},
			{MessageOrdinal: 1, CallIndex: 2, Outcome: "content", Repeat: "none"},
		},
	}))

	msgs, err := d.GetAllMessages(ctx, "gapped-sess")
	require.NoError(t, err)
	require.Len(t, msgs, 2)

	require.Len(t, msgs[0].ToolCalls, 2)
	assert.Equal(t, 1, msgs[0].ToolCalls[0].CallIndex)
	assert.Equal(t, "result one", msgs[0].ToolCalls[0].ResultContent)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "result one", msgs[0].ToolCalls[0].ResultEvents[0].Content)
	require.NotNil(t, msgs[0].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, "errored", *msgs[0].ToolCalls[0].ObservedOutcome)

	assert.Equal(t, 3, msgs[0].ToolCalls[1].CallIndex)
	assert.Equal(t, "result three", msgs[0].ToolCalls[1].ResultContent)
	require.Len(t, msgs[0].ToolCalls[1].ResultEvents, 1)
	assert.Equal(t, "result three", msgs[0].ToolCalls[1].ResultEvents[0].Content)
	require.NotNil(t, msgs[0].ToolCalls[1].ObservedOutcome)
	assert.Equal(t, "content", *msgs[0].ToolCalls[1].ObservedOutcome)

	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, 2, msgs[1].ToolCalls[0].CallIndex)
	assert.Equal(t, "turn two result", msgs[1].ToolCalls[0].ResultContent)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "turn two result", msgs[1].ToolCalls[0].ResultEvents[0].Content)
	require.NotNil(t, msgs[1].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, "content", *msgs[1].ToolCalls[0].ObservedOutcome)

	singleFP, err := d.ToolCallFingerprint(ctx, "gapped-sess")
	require.NoError(t, err)
	batchFPs, err := d.ToolCallFingerprints(ctx, []string{"gapped-sess"})
	require.NoError(t, err)
	assert.Equal(t, singleFP, batchFPs["gapped-sess"])

	var wantFP strings.Builder
	for _, r := range []db.ToolCallFingerprintFields{
		{
			MessageOrdinal: 0, CallIndex: 1, ToolName: "Read", Category: "Read",
			ToolUseID: "tu-1", ResultContentLength: len("result one"),
			ObservedOutcome: "errored", ObservedRepeat: "none",
		},
		{
			MessageOrdinal: 0, CallIndex: 3, ToolName: "Read", Category: "Read",
			ToolUseID: "tu-3", ResultContentLength: len("result three"),
			ObservedOutcome: "content", ObservedRepeat: "none",
		},
		{
			MessageOrdinal: 1, CallIndex: 2, ToolName: "Bash", Category: "Bash",
			ToolUseID: "tu-2", ResultContentLength: len("turn two result"),
			ObservedOutcome: "content", ObservedRepeat: "none",
		},
	} {
		r.AppendTo(&wantFP)
	}
	assert.Equal(t, wantFP.String(), singleFP)

	timing, err := d.GetSessionTiming(ctx, "gapped-sess")
	require.NoError(t, err)
	require.NotNil(t, timing)
	require.Len(t, timing.Turns, 2)
	require.Len(t, timing.Turns[0].Calls, 2)
	assert.Equal(t, 1, timing.Turns[0].Calls[0].CallIndex)
	assert.Equal(t, 3, timing.Turns[0].Calls[1].CallIndex)
	require.Len(t, timing.Turns[1].Calls, 1)
	assert.Equal(t, 2, timing.Turns[1].Calls[0].CallIndex)

	// Legacy duplicate zero call_index rows must fingerprint identically to
	// the positional indexes ResolvedToolCallIndex publishes to mirrors.
	coretest.InsertSession(t, d.DB, "legacy-zero", "proj")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "legacy-zero", Ordinal: 0, Role: "assistant", Content: "work"})
	var legacyMsgID int64
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT id FROM messages WHERE session_id = 'legacy-zero' AND ordinal = 0`,
	).Scan(&legacyMsgID))
	_, err = d.Writer().ExecContext(ctx, `
		INSERT INTO tool_calls (message_id, session_id, tool_name, category, tool_use_id, call_index)
		VALUES (?, 'legacy-zero', 'Read', 'Read', 'a', 0),
		       (?, 'legacy-zero', 'Edit', 'Edit', 'b', 0)`, legacyMsgID, legacyMsgID)
	require.NoError(t, err)
	legacySingle, err := d.ToolCallFingerprint(ctx, "legacy-zero")
	require.NoError(t, err)
	legacyBatch, err := d.ToolCallFingerprints(ctx, []string{"legacy-zero"})
	require.NoError(t, err)
	assert.Equal(t, legacySingle, legacyBatch["legacy-zero"])
	var wantLegacy strings.Builder
	db.ToolCallFingerprintFields{MessageOrdinal: 0, CallIndex: 0, ToolName: "Read", Category: "Read", ToolUseID: "a"}.AppendTo(&wantLegacy)
	db.ToolCallFingerprintFields{MessageOrdinal: 0, CallIndex: 1, ToolName: "Edit", Category: "Edit", ToolUseID: "b"}.AppendTo(&wantLegacy)
	assert.Equal(t, wantLegacy.String(), legacySingle)
}
