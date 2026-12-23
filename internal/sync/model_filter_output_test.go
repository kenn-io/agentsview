package sync

import (
	"fmt"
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
	vscode := t.TempDir()
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {vscode}}})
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
	writeChat("mixed", 3, 2)
	writeChat("small", 1, 1)
	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)
	check := func(model string, messages, tokens int, ranking ...int) {
		t.Helper()
		filter := db.AnalyticsFilter{From: "2025-08-15", To: "2025-08-17", Timezone: "UTC", Model: model}
		summary, err := database.GetAnalyticsSummary(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, messages, summary.TotalMessages)
		assert.Equal(t, tokens, summary.TotalOutputTokens)
		heatmap, err := database.GetAnalyticsHeatmap(ctx, filter, "output_tokens")
		require.NoError(t, err)
		require.Len(t, heatmap.Entries, 3)
		assert.Equal(t, tokens, heatmap.Entries[1].Value)
		top, err := database.GetAnalyticsTopSessions(ctx, filter, "output_tokens")
		require.NoError(t, err)
		var got []int
		for _, row := range top.Sessions {
			got = append(got, row.OutputTokens)
		}
		assert.Equal(t, ranking, got)
	}
	check("gpt-4o", 6, 3000, 2000, 1000)
	check("gpt-4.1", 2, 1000, 1000)
	check("gpt-4o,gpt-4.1", 8, 4000, 3000, 1000)
}

func TestModelFilterUsageWithoutReply(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}}})
	t.Cleanup(engine.Close)
	const body = `{"version":3,"sessionId":"hidden","creationDate":1755340000000,"lastMessageDate":1755340010000,"requests":[
		{"requestId":"visible","message":{"text":"hello"},"response":[{"value":"answer"}],"timestamp":1755340000000,"result":{"metadata":{"promptTokens":100,"resolvedModel":"gpt-4o"}}},
		{"requestId":"hidden","message":{"text":"again"},"timestamp":1755340001000,"result":{"metadata":{"resolvedModel":"gpt-4o","outputTokens":77}}}
	]}`
	dbtest.WriteTestFile(t, filepath.Join(root, "workspaceStorage", "workspace", "chatSessions", "hidden.json"), []byte(body))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	filter := db.AnalyticsFilter{From: "2025-08-15", To: "2025-08-17", Timezone: "UTC", Model: "gpt-4o"}
	top, err := database.GetAnalyticsTopSessions(ctx, filter, "output_tokens")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 1)
	assert.Equal(t, 77, top.Sessions[0].OutputTokens)
}
