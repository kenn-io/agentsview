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
	// u2 is a pure tool_result paired onto a1 and omitted from stored rows,
	// so stored ordinals are 0 (u1), 1 (a1), 3 (a2).
	msgsBefore, err := env.DB.GetAllMessages(t.Context(), "late-hook")
	require.NoError(t, err)
	require.Len(t, msgsBefore, 3)
	require.Equal(t, 3, msgsBefore[2].Ordinal)
	_, err = env.DB.PinMessage(t.Context(), "late-hook", msgsBefore[2].ID, nil)
	require.NoError(t, err)

	// Append a late hook record timestamped between u2 (10:00:04Z) and a2 (10:00:06Z).
	logs.Take()
	lateHook := `{"type":"attachment","uuid":"h1","parentUuid":"a1","timestamp":"2026-07-30T10:00:05Z","attachment":{"type":"hook_success","hookName":"post-tool","hookEvent":"PostToolUse","command":"echo ok","stdout":"hook ran"}}`
	appendClaudeSplitLines(t, path, lateHook)
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude", "late hook record must stay incremental")

	// Immediately after the splice, ended_at must stay 10:00:06Z (never move backward to 10:00:05Z).
	midSess, err := env.DB.GetSessionFull(t.Context(), "late-hook")
	require.NoError(t, err)
	require.NotNil(t, midSess)
	require.NotNil(t, midSess.EndedAt)
	assert.Equal(t, "2026-07-30T10:00:06Z", *midSess.EndedAt)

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
	assert.Equal(t, fullSess.EndedAt, incSess.EndedAt)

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

func TestIncrementalSync_ClaudeLateHookBeforeOmittedToolResultMatchesFullParse(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"run tests"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go test"}}],"usage":{"input_tokens":100,"output_tokens":20}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:06Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"tests passed"}],"usage":{"input_tokens":120,"output_tokens":30}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "late-hook-pre-tr.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Hook at 10:00:03Z sorts BEFORE the omitted tool_result u2 (10:00:04Z),
	// so its ordinal must be 2 (with u2 omitted at 3 and a2 shifted to 4).
	logs.Take()
	preHook := `{"type":"attachment","uuid":"h0","parentUuid":"a1","timestamp":"2026-07-30T10:00:03Z","attachment":{"type":"hook_success","hookName":"pre-tool","hookEvent":"PreToolUse","stdout":"pre"}}`
	appendClaudeSplitLines(t, path, preHook)
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "late-hook-pre-tr.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "late-hook-pre-tr")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "late-hook-pre-tr")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	for i := range fullMsgs {
		assert.Equal(t, fullMsgs[i].Ordinal, incMsgs[i].Ordinal, "ordinal %d", i)
		assert.Equal(t, fullMsgs[i].Content, incMsgs[i].Content, "content %d", i)
	}
	assert.Equal(t, []int{0, 1, 2, 4}, []int{incMsgs[0].Ordinal, incMsgs[1].Ordinal, incMsgs[2].Ordinal, incMsgs[3].Ordinal})
}

func TestIncrementalSync_ClaudeLateHookForDiscardedRetryFallsBack(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	// Small-gap retry on u1: a1 is discarded by DAG selection, a2 is kept.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"discarded retry"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u1","timestamp":"2026-07-30T10:00:05Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"kept reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "discarded-retry-hook.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	logs.Take()
	// Hook parented to discarded retry a1 must NOT reappear.
	retryHook := `{"type":"attachment","uuid":"h_retry","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","attachment":{"type":"hook_success","hookName":"post","hookEvent":"PostToolUse","stdout":"from retry"}}`
	appendClaudeSplitLines(t, path, retryHook)
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse claude "+path+": late hook record")

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "discarded-retry-hook.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "discarded-retry-hook")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "discarded-retry-hook")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	require.Len(t, incMsgs, 2)
	assert.Equal(t, "kept reply", incMsgs[1].Content)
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

func TestIncrementalSync_ClaudeWebSearchCrossSyncCombinedBatchMatchesFullParse(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	// Sync 1 stores a1 (msg_1, toolu_s1) with web_search_requests: 0.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"search twice"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"first"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "ws-combined.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Sync 2 appends toolu_s1's result (2) together with a2 (msg_1, toolu_s2) and toolu_s2's result (3).
	// Both a1 and a2 must receive the combined response total 5, matching a full import.
	logs.Take()
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},"toolUseResult":{"query":"first","searchCount":2}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s2","name":"WebSearch","input":{"query":"second"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s2","content":"more hits"}]},"toolUseResult":{"query":"second","searchCount":3}}`,
	))
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "ws-combined.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "ws-combined")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "ws-combined")
	require.NoError(t, err)
	require.Len(t, incMsgs, 3)
	require.Len(t, fullMsgs, 3)
	assert.Equal(t, int64(5), gjson.GetBytes(incMsgs[1].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, int64(5), gjson.GetBytes(incMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, gjson.GetBytes(fullMsgs[1].TokenUsage, "server_tool_use.web_search_requests").Int(), gjson.GetBytes(incMsgs[1].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, gjson.GetBytes(fullMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int(), gjson.GetBytes(incMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int())
}

func TestIncrementalSync_ClaudeMixedPRLinksMatchFullParseOrder(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	// Initial session has a tool-derived PR #42.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"inspect PR"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"gh pr view 42 -R owner/repo"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"PR #42"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "mixed-pr-order.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{"https://github.com/owner/repo/pull/42"}, storedPRURLs(t, env.DB, "mixed-pr-order"))

	// Append structured PR #1 and prompt PR #10 together. Full-parse order is
	// structured (#1), then prompts (#10), then tool-derived (#42).
	logs.Take()
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"pr-link","prNumber":1,"prUrl":"https://github.com/owner/repo/pull/1","prRepository":"owner/repo","timestamp":"2026-07-30T10:00:04Z"}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:05Z","message":{"content":"Also check https://github.com/owner/repo/pull/10"}}`,
	))
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "mixed-pr-order.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	assert.Equal(t, storedPRURLs(t, freshEnv.DB, "mixed-pr-order"), storedPRURLs(t, env.DB, "mixed-pr-order"))
	assert.Equal(t, []string{
		"https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/10",
		"https://github.com/owner/repo/pull/42",
	}, storedPRURLs(t, env.DB, "mixed-pr-order"))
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
