package db_test

import (
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func claudeSnapshotMessage(sessionID string, ordinal, output int, msgID, reqID string) db.Message {
	return db.Message{
		SessionID:       sessionID,
		Ordinal:         ordinal,
		Role:            "assistant",
		Model:           "claude-opus-4-6",
		HasOutputTokens: true,
		OutputTokens:    output,
		ClaudeMessageID: msgID,
		ClaudeRequestID: reqID,
		TokenUsage:      jsontext.Value(`{"output_tokens":` + strconv.Itoa(output) + `}`),
	}
}

// TestClaudeResponseOutputMaximaReadsRequestedResponses checks that the
// append lookup keeps the largest stored count for each requested response
// and ignores the rest of the session's history.
func TestClaudeResponseOutputMaximaReadsRequestedResponses(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.InsertSession(t, d, "claude:maxima", "proj", func(s *db.Session) {
		s.Agent = "claude-code"
	})
	coretest.InsertSession(t, d, "claude:other", "proj", func(s *db.Session) {
		s.Agent = "claude-code"
	})
	coretest.InsertMessages(t, d,
		claudeSnapshotMessage("claude:maxima", 0, 460, "msg-a", "req-1"),
		claudeSnapshotMessage("claude:maxima", 1, 465, "msg-a", "req-1"),
		claudeSnapshotMessage("claude:maxima", 2, 300, "msg-a", "req-2"),
		claudeSnapshotMessage("claude:maxima", 3, 100, "msg-b", "req-1"),
		claudeSnapshotMessage("claude:other", 0, 999, "msg-a", "req-1"),
	)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", []db.ClaudeResponseUsageKey{
		{MessageID: "msg-a", RequestID: "req-1"},
		{MessageID: "msg-b", RequestID: "req-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[db.ClaudeResponseUsageKey]int{
		{MessageID: "msg-a", RequestID: "req-1"}: 465,
		{MessageID: "msg-b", RequestID: "req-1"}: 100,
	}, got)

	// Responses the caller did not ask for are not scanned into the map,
	// and a requested response with no stored rows stays absent.
	got, err = d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", []db.ClaudeResponseUsageKey{
		{MessageID: "msg-c", RequestID: "req-1"},
	})
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestClaudeResponseOutputMaximaBatchesResponsesOverVarLimit shrinks the batch
// size and the reader's SQLite bind-variable limit so a small fixture crosses
// the batch boundary. Every response keeps the largest count across its stored
// rows, while a single lookup for all of them would bind too many variables.
func TestClaudeResponseOutputMaximaBatchesResponsesOverVarLimit(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	const (
		batchSize = 4
		varLimit  = batchSize + 4 // one batch plus the session id, not two
		total     = 3 * batchSize
	)
	t.Cleanup(db.SetClaudeResponseOutputMaximaChunkForTest(batchSize))
	coretest.ForceReaderVarLimit(t, d, varLimit)
	coretest.InsertSession(t, d, "claude:batch", "proj", func(s *db.Session) {
		s.Agent = "claude-code"
	})
	keys := make([]db.ClaudeResponseUsageKey, 0, total)
	messages := make([]db.Message, 0, 2*total)
	for i := range total {
		msgID := fmt.Sprintf("msg-%04d", i)
		keys = append(keys, db.ClaudeResponseUsageKey{MessageID: msgID, RequestID: "req-1"})
		messages = append(messages,
			claudeSnapshotMessage("claude:batch", 2*i, i+1, msgID, "req-1"),
			claudeSnapshotMessage("claude:batch", 2*i+1, i+100, msgID, "req-1"),
		)
	}
	coretest.InsertMessages(t, d, messages...)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:batch", keys)
	require.NoError(t, err)
	require.Len(t, got, total)
	for i, key := range keys {
		assert.Equal(t, i+100, got[key], "response %d", i)
	}
	// The first response of the second and third batches keep their maxima.
	assert.Equal(t, batchSize+100, got[keys[batchSize]])
	assert.Equal(t, 2*batchSize+100, got[keys[2*batchSize]])

	// With the batch size covering every response, one IN (...) binds all of
	// them plus the session id and hits the reader's variable limit.
	t.Cleanup(db.SetClaudeResponseOutputMaximaChunkForTest(total))
	_, err = d.ClaudeResponseOutputMaxima(ctx, "claude:batch", keys)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many SQL variables")
}
