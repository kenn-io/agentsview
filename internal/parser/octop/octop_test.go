package octop

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/octopfixture"
)

const threadID = "thr_01KTEST"

func parseAll(t *testing.T, root string) []parser.ParseResult {
	t.Helper()
	provider, ok := parsertest.NewProvider(
		NewProviderFactory, parser.AgentOctop, parser.ProviderConfig{Roots: []string{root}},
	)
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "devbox"})
	require.NoError(t, err)
	results := make([]parser.ParseResult, 0, len(outcome.Results))
	for _, result := range outcome.Results {
		results = append(results, result.Result)
	}
	return results
}

// parseMessages stores rows as {messageID, role, json} and parses the thread.
func parseMessages(t *testing.T, rows ...[3]string) parser.ParseResult {
	t.Helper()
	root := t.TempDir()
	db := octopfixture.Create(t, root)
	db.AddThread(t, threadID, "Workspace files")
	for i, row := range rows {
		db.AddMessage(t, threadID, row[0], row[1], row[2], i+1)
	}
	results := parseAll(t, root)
	require.Len(t, results, 1)
	return results[0]
}

func TestParseTurnWithToolCallAndUsage(t *testing.T) {
	t.Parallel()
	got := parseMessages(t,
		[3]string{"m1", "human", `{"type":"human","data":{"content":"List the files"}}`},
		[3]string{"m2", "ai", `{"type":"ai","data":{"content":"Checking now.",
			"additional_kwargs":{"reasoning_content":"List them first."},
			"response_metadata":{"model_name":"deepseek-chat"},
			"tool_calls":[{"name":"execute","args":{"command":"ls"},"id":"call_1","type":"tool_call"}],
			"usage_metadata":{"input_tokens":1000,"output_tokens":50,
				"input_token_details":{"cache_read":400,"cache_creation":100},
				"output_token_details":{"reasoning":20}}}}`},
		[3]string{"m3", "tool", `{"type":"tool","data":{"content":"","tool_call_id":"call_1","status":"error"}}`},
	)

	session := got.Session
	assert.Equal(t, "octop:"+threadID, session.ID)
	assert.Equal(t, "Workspace files", session.SessionName)
	assert.Equal(t, "List the files", session.FirstMessage)
	assert.Equal(t, "devbox", session.Machine)
	assert.Equal(t, 1, session.UserMessageCount, "the tool result is not a prompt")
	assert.Equal(t, time.Unix(octopfixture.Epoch, 0).UTC(), session.StartedAt)
	assert.Equal(t, time.Unix(octopfixture.Epoch+3, 0).UTC(), session.EndedAt,
		"a message newer than last_active ends the session")
	assert.Equal(t, 50, session.TotalOutputTokens)

	require.Len(t, got.Messages, 3)
	reply := got.Messages[1]
	assert.Equal(t, "[Thinking]\nList them first.\n[/Thinking]\nChecking now.", reply.Content)
	assert.Equal(t, "List them first.", reply.ThinkingText)
	assert.Equal(t, "deepseek-chat", reply.Model)
	assert.JSONEq(t, `{"input_tokens":500,"output_tokens":50,"reasoning_tokens":20,
		"cache_read_input_tokens":400,"cache_creation_input_tokens":100}`, string(reply.TokenUsage))
	assert.Equal(t, 1000, reply.ContextTokens)
	require.Len(t, reply.ToolCalls, 1)
	assert.Equal(t, "call_1", reply.ToolCalls[0].ToolUseID)
	assert.Equal(t, "Bash", reply.ToolCalls[0].Category)
	assert.JSONEq(t, `{"command":"ls"}`, reply.ToolCalls[0].InputJSON)

	// A tool that printed nothing still finished.
	require.Len(t, got.Messages[2].ToolResults, 1)
	assert.Equal(t, "call_1", got.Messages[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "errored", got.Messages[2].ToolResults[0].Status)
}

func TestParseAssistantContentForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, data, thinking, content string
	}{
		{
			"inline think tag", `{"content":"<think>Say hi.</think>Hello."}`,
			"Say hi.", "[Thinking]\nSay hi.\n[/Thinking]\nHello.",
		},
		{
			"thinking and tool_use blocks",
			`{"content":[{"type":"thinking","thinking":"Say hi."},{"type":"text","text":"Hello."},{"type":"tool_use","name":"ls"}]}`,
			"Say hi.", "[Thinking]\nSay hi.\n[/Thinking]\nHello.",
		},
		{"plain strings in a list", `{"content":["Hello.","Bye."]}`, "", "Hello.\nBye."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseMessages(t, [3]string{"m1", "ai", `{"type":"ai","data":` + tc.data + `}`})
			require.Len(t, got.Messages, 1)
			assert.Equal(t, tc.thinking, got.Messages[0].ThinkingText)
			assert.Equal(t, tc.content, got.Messages[0].Content)
			assert.False(t, got.Messages[0].HasToolUse)
		})
	}
}

func TestParseServiceTierCacheTokens(t *testing.T) {
	t.Parallel()
	got := parseMessages(t, [3]string{"m1", "ai", `{"type":"ai","data":{"content":"Hi.","usage_metadata":
		{"input_tokens":1000,"output_tokens":5,"input_token_details":{"priority_cache_read":400,"priority":600}}}}`})
	require.Len(t, got.Messages, 1)
	assert.JSONEq(t, `{"input_tokens":600,"output_tokens":5,"reasoning_tokens":0,
		"cache_read_input_tokens":400,"cache_creation_input_tokens":0}`, string(got.Messages[0].TokenUsage))
}

func TestParseImagePrompt(t *testing.T) {
	t.Parallel()
	got := parseMessages(t, [3]string{"m1", "human", `{"type":"human","data":{"content":[
		{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"inbound/shot.png"}}]}}`})
	require.Len(t, got.Messages, 1)
	assert.Equal(t, "[image unavailable]\n\nWhat is this?", got.Messages[0].Content)
	assert.Equal(t, "What is this?", got.Session.FirstMessage)
}

func TestScheduledAnnouncementIsNotAPrompt(t *testing.T) {
	t.Parallel()
	got := parseMessages(t,
		[3]string{"cron:1:human", "human", `{"type":"human","data":{"content":"Ran task: daily report"}}`},
		[3]string{"cron:1:assistant", "ai", `{"type":"ai","data":{"content":"Nothing new."}}`},
	)
	require.Len(t, got.Messages, 2)
	assert.True(t, got.Messages[0].IsSystem)
	assert.Zero(t, got.Session.UserMessageCount)
	assert.Empty(t, got.Session.FirstMessage)
}

func TestSkipsUnpublishedAndEmptyThreads(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := octopfixture.Create(t, root)
	const hello = `{"type":"human","data":{"content":"Hello"}}`
	db.AddThread(t, "thr_empty", "Never used")
	db.AddThread(t, "thr_importing", "Half copied")
	db.AddMessage(t, "thr_importing", "m1", "human", hello, 1)
	db.Run(t, `UPDATE thread_history_projection SET status = 'running' WHERE thread_id = 'thr_importing'`)
	db.AddThread(t, "thr_ready", "Ready")
	db.AddMessage(t, "thr_ready", "m1", "human", hello, 1)

	results := parseAll(t, root)
	require.Len(t, results, 1)
	assert.Equal(t, "octop:thr_ready", results[0].Session.ID)
}

func TestDatabaseWithoutMessageTableHasNoSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := octopfixture.Create(t, root)
	db.Run(t, `DROP TABLE thread_messages`)
	assert.Empty(t, parseAll(t, root))
}
