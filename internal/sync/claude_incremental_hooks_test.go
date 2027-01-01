package sync_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestIncrementalSync_ClaudeLateHookSplicesWithoutFullParse(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"run tests"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go test"}}],"usage":{"input_tokens":100,"output_tokens":20}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:06Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"tests passed"}],"usage":{"input_tokens":120,"output_tokens":30}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "late-hook.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Pin the tail assistant message to verify pins survive shifting.
	// Note: u2 is a pure tool_result paired onto a1 and omitted from stored rows,
	// so stored ordinals are 0 (u1), 1 (a1), 3 (a2).
	msgsBefore, err := env.DB.GetAllMessages(t.Context(), "late-hook")
	require.NoError(t, err)
	require.Len(t, msgsBefore, 3)
	require.Equal(t, 3, msgsBefore[2].Ordinal)
	_, err = env.DB.PinMessage(t.Context(), "late-hook", msgsBefore[2].ID, nil)
	require.NoError(t, err)

	// Append a late hook record timestamped between u2 (10:00:04Z) and a2 (10:00:06Z).
	logs.Take()
	lateHook := `{"type":"attachment","uuid":"h1","parentUuid":"u2","timestamp":"2026-07-30T10:00:05Z","attachment":{"type":"hook_success","hookName":"post-tool","hookEvent":"PostToolUse","command":"echo ok","stdout":"hook ran"}}`
	appendClaudeSplitLines(t, path, lateHook)
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude", "late hook record must stay incremental")

	// Append another message after the late hook splice to prove the cursor and
	// checkpoint stay consistent for subsequent incremental appends.
	logs.Take()
	followUp := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:08Z","message":{"content":"thanks"}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"2026-07-30T10:00:09Z","message":{"id":"msg_3","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"welcome"}],"usage":{"input_tokens":130,"output_tokens":10}}}`,
	)
	appendClaudeSplitLines(t, path, followUp)
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude", "follow-up append after late hook must stay incremental")

	// Compare incremental result against a fresh full parse of the identical file.
	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "late-hook.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incSess, err := env.DB.GetSessionFull(t.Context(), "late-hook")
	require.NoError(t, err)
	fullSess, err := freshEnv.DB.GetSessionFull(t.Context(), "late-hook")
	require.NoError(t, err)
	require.NotNil(t, incSess)
	require.NotNil(t, fullSess)

	assert.True(t, incSess.LastWriteIncremental)
	assert.Equal(t, fullSess.MessageCount, incSess.MessageCount)
	assert.Equal(t, fullSess.UserMessageCount, incSess.UserMessageCount)
	assert.Equal(t, fullSess.TotalOutputTokens, incSess.TotalOutputTokens)
	assert.Equal(t, fullSess.PeakContextTokens, incSess.PeakContextTokens)
	assert.Equal(t, fullSess.TerminationStatus, incSess.TerminationStatus)
	assert.Equal(t, fullSess.FirstMessage, incSess.FirstMessage)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "late-hook")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "late-hook")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	require.Len(t, incMsgs, 6)
	assert.Equal(t, "hook_success", incMsgs[2].SourceSubtype)
	assert.Equal(t, "tests passed", incMsgs[3].Content)
	for i := range fullMsgs {
		assert.Equal(t, fullMsgs[i].Ordinal, incMsgs[i].Ordinal, "ordinal %d", i)
		assert.Equal(t, fullMsgs[i].Role, incMsgs[i].Role, "role %d", i)
		assert.Equal(t, fullMsgs[i].Content, incMsgs[i].Content, "content %d", i)
		assert.Equal(t, fullMsgs[i].SourceSubtype, incMsgs[i].SourceSubtype, "subtype %d", i)
		assert.Equal(t, fullMsgs[i].IsSystem, incMsgs[i].IsSystem, "is_system %d", i)
		assert.Equal(t, fullMsgs[i].Timestamp, incMsgs[i].Timestamp, "timestamp %d", i)
	}

	// Verify the pin moved with "tests passed" to ordinal 4.
	pins, err := env.DB.ListPinnedMessages(t.Context(), "late-hook", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 4, pins[0].Ordinal)
}

func TestIncrementalSync_ClaudeLateHookBeforeStartFallsBack(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:05Z","message":{"content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:06Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "late-hook-start.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	logs.Take()
	// Timestamp earlier than ordinal 0 must fall back so started_at is updated.
	earlyHook := `{"type":"attachment","uuid":"h0","timestamp":"2026-07-30T10:00:01Z","attachment":{"type":"hook_success","hookName":"session-start","hookEvent":"SessionStart","stdout":"ready"}}`
	appendClaudeSplitLines(t, path, earlyHook)
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse claude "+path+": late hook record")

	msgs, err := env.DB.GetAllMessages(t.Context(), "late-hook-start")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, "hook_success", msgs[0].SourceSubtype)
}

func TestIncrementalSync_ClaudeWebSearchIncrementalAndSplitFallback(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)

	// Single-search response split across two syncs must update incrementally.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"search the web"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"first"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "ws-inc.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	logs.Take()
	appendClaudeSplitLines(t, path,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},"toolUseResult":{"query":"first","searchCount":2}}`,
	)
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude", "single-search response should update incrementally")

	sess, err := env.DB.GetSessionFull(t.Context(), "ws-inc")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, sess.LastWriteIncremental)
	assert.Equal(t, 5, sess.TotalOutputTokens, "updating web search count must not double-count output tokens")

	msgs, err := env.DB.GetAllMessages(t.Context(), "ws-inc")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, int64(2), gjson.GetBytes(msgs[1].TokenUsage, "server_tool_use.web_search_requests").Int())
	var storedWS int
	require.NoError(t, env.DB.Reader().QueryRowContext(
		t.Context(), `SELECT usage_web_search_requests FROM messages WHERE session_id = ? AND ordinal = 1`, "ws-inc",
	).Scan(&storedWS))
	assert.Equal(t, 2, storedWS)

	// A second search under the SAME claude_message_id (msg_1) must fall back
	// to a full parse so both searches sum to 5 across both rows of msg_1.
	logs.Take()
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s2","name":"WebSearch","input":{"query":"second"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s2","content":"more hits"}]},"toolUseResult":{"query":"second","searchCount":3}}`,
	))
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse claude "+path+": web search count")

	msgs, err = env.DB.GetAllMessages(t.Context(), "ws-inc")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, int64(5), gjson.GetBytes(msgs[1].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, int64(5), gjson.GetBytes(msgs[2].TokenUsage, "server_tool_use.web_search_requests").Int())
}

func TestIncrementalSync_ClaudeLateHookStopsAtTailCap(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	var lines []string
	prev := ""
	for i := range 260 {
		ts := fmt.Sprintf("2026-07-30T10:%02d:%02dZ", i/60, i%60)
		u := fmt.Sprintf("u%d", i)
		parent := ""
		if prev != "" {
			parent = fmt.Sprintf(`,"parentUuid":%q`, prev)
		}
		if i%2 == 0 {
			lines = append(lines, fmt.Sprintf(`{"type":"user","uuid":%q%s,"timestamp":%q,"message":{"content":"msg %d"}}`, u, parent, ts, i))
		} else {
			lines = append(lines, fmt.Sprintf(`{"type":"assistant","uuid":%q%s,"timestamp":%q,"message":{"id":"msg_%d","model":"claude-sonnet-4-5","content":[{"type":"text","text":"reply %d"}],"usage":{"input_tokens":10,"output_tokens":1}}}`, u, parent, ts, i, i))
		}
		prev = u
	}
	path := env.WriteClaudeSession(t, "proj", "late-hook-cap.jsonl", testjsonl.JoinJSONL(lines...))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	logs.Take()
	// Hook timestamped right after ordinal 0 (>256 messages back) must fall back.
	veryOldHook := `{"type":"attachment","uuid":"h-old","timestamp":"2026-07-30T10:00:00.500Z","attachment":{"type":"hook_success","hookName":"old","hookEvent":"PostToolUse","stdout":"old"}}`
	appendClaudeSplitLines(t, path, veryOldHook)
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse claude "+path+": late hook record")

	msgs, err := env.DB.GetAllMessages(t.Context(), "late-hook-cap")
	require.NoError(t, err)
	require.Len(t, msgs, 261)
	assert.Equal(t, "hook_success", msgs[1].SourceSubtype)
}
