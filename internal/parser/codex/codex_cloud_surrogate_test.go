package codex

import (
	"encoding/json/jsontext"
	"strings"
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

func TestCodexRolloutSanitizesDamagedToolInputJSON(t *testing.T) {
	t.Parallel()

	lines := []string{
		`{"timestamp":"2026-07-08T03:20:40.000Z","type":"session_meta","payload":{"id":"codex-surrogate-tools","cwd":"/workspace/app"}}`,
		`{"timestamp":"2026-07-08T03:20:41.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"run tools"}]}}`,
		`{"timestamp":"2026-07-08T03:20:42.000Z","type":"response_item","payload":{"type":"web_search_call","id":"ws-1","action":{"type":"search","query":"a\ud83db"}}}`,
		`{"timestamp":"2026-07-08T03:20:43.000Z","type":"response_item","payload":{"type":"local_shell_call","call_id":"ls-1","action":{"type":"exec","command":["echo","a\ud83db"]}}}`,
		`{"timestamp":"2026-07-08T03:20:44.000Z","type":"response_item","payload":{"type":"image_generation_call","id":"img-1","prompt":"a\ud83db","status":"completed"}}`,
		`{"timestamp":"2026-07-08T03:20:45.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"cmd-1","exit_code":1,"command":["sh","-c","echo a\ud83db"]}}}`,
	}

	sess, msgs := runCodexParserTest(t, "rollout-surrogate-tools.jsonl", strings.Join(lines, "\n")+"\n", false)
	require.NotNil(t, sess)

	gotByTool := make(map[string]string)
	for _, msg := range msgs {
		for _, tc := range msg.ToolCalls {
			assert.True(t, jsontext.Value(tc.InputJSON).IsValid(),
				"tool %s (%s) produced invalid JSON: %q", tc.ToolName, tc.ToolUseID, tc.InputJSON)
			assert.Contains(t, tc.InputJSON, "a\ufffdb",
				"tool %s (%s) did not replace lone surrogate: %q", tc.ToolName, tc.ToolUseID, tc.InputJSON)
			gotByTool[tc.ToolName] = tc.InputJSON
		}
	}

	assert.Contains(t, gotByTool, "web_search")
	assert.Contains(t, gotByTool, "local_shell")
	assert.Contains(t, gotByTool, "image_generation")
	assert.Contains(t, gotByTool, "exec_command")
}
