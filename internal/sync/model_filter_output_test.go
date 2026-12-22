package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestModelFilterReplyOutput(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	vscode, pi := t.TempDir(), t.TempDir()
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {vscode}, parser.AgentPi: {pi}}})
	t.Cleanup(engine.Close)
	writeChat := func(id string, n, split int) {
		var requests []string
		for i := range n {
			model := "gpt-4o"
			if i >= split {
				model = "gpt-4.1"
			}
			requests = append(requests, fmt.Sprintf(`{"requestId":"r%d","message":{"text":"hello"},"response":[{"value":"answer"}],"timestamp":%d,"modelId":"copilot/%s","result":{"metadata":{"promptTokens":100,"outputTokens":1000,"resolvedModel":"%s"}}}`, i, 1755340000000+i*1000, model, model))
		}
		body := fmt.Sprintf(`{"version":3,"sessionId":"%s","creationDate":1755340000000,"lastMessageDate":1755340010000,"requests":[%s]}`, id, strings.Join(requests, ","))
		dbtest.WriteTestFile(t, filepath.Join(vscode, "workspaceStorage", "workspace", "chatSessions", id+".json"), []byte(body))
	}
	writeChat("large", 8, 8)
	writeChat("small", 2, 2)
	var chat strings.Builder
	fmt.Fprintln(&chat, `{"type":"session","version":3,"id":"medium","timestamp":"2025-08-16T10:00:00Z","cwd":"/project"}`)
	for i := range 3 {
		fmt.Fprintf(&chat, `{"type":"message","id":"u%[1]d","timestamp":"2025-08-16T10:0%[1]d:01Z","message":{"role":"user","content":"hello"}}
{"type":"message","id":"a%[1]d","timestamp":"2025-08-16T10:0%[1]d:02Z","message":{"role":"assistant","model":"gpt-4o","provider":"openai","content":[{"type":"text","text":"answer"}],"usage":{"input":100,"output":1000}}}
`, i)
	}
	dbtest.WriteTestFile(t, filepath.Join(pi, "encoded-cwd", "medium.jsonl"), []byte(chat.String()))
	require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
	check := func(model string, messages, tokens int, ranking ...int) {
		t.Helper()
		filter := db.AnalyticsFilter{From: "2025-08-15", To: "2025-08-17", Timezone: "UTC", Model: model}
		summary, err := database.GetAnalyticsSummary(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, messages, summary.TotalMessages)
		assert.Equal(t, tokens, summary.TotalOutputTokens)
		usage, err := database.GetDailyUsage(ctx, db.UsageFilter{From: filter.From, To: filter.To, Model: model})
		require.NoError(t, err)
		assert.Equal(t, tokens, usage.Totals.OutputTokens)
		top, err := database.GetAnalyticsTopSessions(ctx, filter, "output_tokens")
		require.NoError(t, err)
		var got []int
		for _, row := range top.Sessions {
			got = append(got, row.OutputTokens)
		}
		assert.Equal(t, ranking, got)
	}
	check("gpt-4o", 26, 13000, 8000, 3000, 2000)
	writeChat("large", 8, 5)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	check("gpt-4.1", 6, 3000, 3000)
	check("gpt-4o,gpt-4.1", 26, 13000, 8000, 3000, 2000)
	require.NoError(t, os.RemoveAll(vscode))
	require.NoError(t, os.RemoveAll(pi))
	check("gpt-4o,gpt-4.1", 26, 13000, 8000, 3000, 2000)
}

func TestModelFilterUsageWithoutReply(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}}})
	t.Cleanup(engine.Close)
	for id, extra := range map[string]string{"prompt-only": "", "hidden": `,{"requestId":"hidden","message":{"text":"again"},"timestamp":1755340001000,"result":{"metadata":{"resolvedModel":"gpt-4.1","outputTokens":77}}}`} {
		body := fmt.Sprintf(`{"version":3,"sessionId":"%s","creationDate":1755340000000,"lastMessageDate":1755340010000,"requests":[{"requestId":"visible","message":{"text":"hello"},"response":[{"value":"answer"}],"timestamp":1755340000000,"result":{"metadata":{"promptTokens":100,"resolvedModel":"gpt-4o"}}}%s]}`, id, extra)
		dbtest.WriteTestFile(t, filepath.Join(root, "workspaceStorage", "workspace", "chatSessions", id+".json"), []byte(body))
	}
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	filter := db.AnalyticsFilter{From: "2025-08-15", To: "2025-08-17", Timezone: "UTC", Model: "gpt-4.1"}
	top, err := database.GetAnalyticsTopSessions(ctx, filter, "output_tokens")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 1)
	assert.Equal(t, 77, top.Sessions[0].OutputTokens)
}

func TestModelFilterPoolsideOutput(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPoolside: {root}}})
	t.Cleanup(engine.Close)
	var chat strings.Builder
	fmt.Fprintln(&chat, `{"id":"start","timestamp":"2026-07-08T07:20:50Z","type":"session.start","session_start":{"working_directories":["/project"]}}`)
	for i, model := range []string{"poolside/laguna-m.1", "poolside/laguna-s-2.1"} {
		fmt.Fprintf(&chat, `{"id":"q%[1]d","timestamp":"2026-07-08T07:21:%[1]d0Z","type":"session.input","session_input":{"prompt":"help"}}
{"id":"i%[1]d","step_id":"s%[1]d","timestamp":"2026-07-08T07:21:%[1]d1Z","type":"tool_call.inference.start","tool_call_inference_start":{"chat_completion_request":{"model":"%[2]s"}}}
{"id":"a%[1]d","step_id":"s%[1]d","timestamp":"2026-07-08T07:21:%[1]d2Z","type":"assistant_message.start","assistant_message_start":{}}
{"id":"b%[1]d","step_id":"s%[1]d","timestamp":"2026-07-08T07:21:%[1]d3Z","type":"assistant_message.end","assistant_message_end":{"assistant_message":"answer"}}
{"id":"o%[1]d","step_id":"s%[1]d","timestamp":"2026-07-08T07:21:%[1]d4Z","type":"tool_call.inference.end","tool_call_inference_end":{"input_tokens":800,"output_tokens":%[3]d}}
`, i, model, 120+i*180)
	}
	dbtest.WriteTestFile(t, filepath.Join(root, "trajectories", "trajectory-standalone_019e658b-56c3-7cb2-a9d1-8af2ea649438.ndjson"), []byte(chat.String()))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	for model, want := range map[string]int{"poolside/laguna-m.1": 120, "poolside/laguna-s-2.1": 300} {
		filter := db.AnalyticsFilter{From: "2026-07-08", To: "2026-07-08", Timezone: "UTC", Model: model}
		summary, err := database.GetAnalyticsSummary(ctx, filter)
		require.NoError(t, err)
		usage, err := database.GetDailyUsage(ctx, db.UsageFilter{From: filter.From, To: filter.To, Timezone: "UTC", Model: model})
		require.NoError(t, err)
		assert.Equal(t, want, usage.Totals.OutputTokens)
		assert.Equal(t, want, summary.TotalOutputTokens)
	}
}
