package codex

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/codexcloud/mirror"
)

func TestCollectCodexCloudRecordsRejectsDamagedTurnIDs(t *testing.T) {
	t.Parallel()

	t.Run("token_usage_turn_id", func(t *testing.T) {
		t.Parallel()
		_, err := collectCodexCloudRecords([]mirror.Record{
			{Kind: mirror.KindThread, Data: jsontext.Value(`{"id":"thr-1"}`)},
			{Kind: mirror.KindTokenUsage, Data: jsontext.Value(`{"join_id":"j-1","turn_id":"turn-\ud83d","total":{"input":10,"output":5}}`)},
		})
		require.Error(t, err)
	})

	t.Run("turn_completed_turn_id", func(t *testing.T) {
		t.Parallel()
		_, err := collectCodexCloudRecords([]mirror.Record{
			{Kind: mirror.KindThread, Data: jsontext.Value(`{"id":"thr-1"}`)},
			{Kind: mirror.KindTurnCompleted, Data: jsontext.Value(`{"join_id":"j-1","turn_id":"turn-\ud83d"}`)},
		})
		require.Error(t, err)
	})

	t.Run("thread_parent_id", func(t *testing.T) {
		t.Parallel()
		_, err := collectCodexCloudRecords([]mirror.Record{
			{Kind: mirror.KindThread, Data: jsontext.Value(`{"id":"thr-1","parentThreadId":"p-\ud83d"}`)},
		})
		require.Error(t, err)
	})

	t.Run("plan_usage_row_thread_id", func(t *testing.T) {
		t.Parallel()
		_, err := collectCodexCloudRecords([]mirror.Record{
			{Kind: mirror.KindThread, Data: jsontext.Value(`{"id":"thr-1"}`)},
			{Kind: mirror.KindPlanUsageRow, Data: jsontext.Value(`{"row":{"thread_id":"thr-\ud83d","data_status":"available","weekly_limit_percent":3.5}}`)},
		})
		require.Error(t, err)
	})

	t.Run("plan_usage_outcome_root", func(t *testing.T) {
		t.Parallel()
		_, err := collectCodexCloudRecords([]mirror.Record{
			{Kind: mirror.KindThread, Data: jsontext.Value(`{"id":"thr-1"}`)},
			{Kind: mirror.KindPlanUsageOutcome, Data: jsontext.Value(`{"kind":"counted_under","root":"thread-\ud83d"}`)},
		})
		require.Error(t, err)
	})
}

func TestCodexCloudToolCallSanitizesDamagedInputJSON(t *testing.T) {
	t.Parallel()

	raw := jsontext.Value(`{"type":"mcpToolCall","id":"c-1","server":"fs","tool":"read","arguments":{"path":"a\ud83db"}}`)
	call, _ := codexCloudToolCall(codexCloudItem{
		Type:      "mcpToolCall",
		ID:        "c-1",
		Server:    "fs",
		Tool:      "read",
		Arguments: jsontext.Value(`{"path":"a\ud83db"}`),
	}, raw)
	assert.True(t, jsontext.Value(call.InputJSON).IsValid(), "got %q", call.InputJSON)
}
