package sync_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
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

func TestIncrementalSync_ClaudeWebSearchEarlierAbsentUsageRowMatchesFullParse(t *testing.T) {
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"search twice"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"first"}}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},"toolUseResult":{"query":"first","searchCount":2}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s2","name":"WebSearch","input":{"query":"second"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s2","content":"more hits"}]},"toolUseResult":{"query":"second","searchCount":3}}`,
	}
	for _, archive := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(archive), func(t *testing.T) {
			env, _ := testClaudeSplitMatchesFullParse(t, archive, lines, 3)
			msgs, err := env.DB.GetAllMessages(t.Context(), "split")
			require.NoError(t, err)
			require.NotEmpty(t, msgs)
			assert.Equal(t, int64(5), gjson.GetBytes(msgs[len(msgs)-1].TokenUsage, "server_tool_use.web_search_requests").Int())
		})
	}
}

func TestIncrementalSync_ClaudeWebSearchResponseContinuationWithDifferentToolMatchesFullParse(t *testing.T) {
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"search then run"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"first"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},"toolUseResult":{"query":"first","searchCount":2}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "ws-continue-other.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Sync 2 continues msg_1 with a Bash tool call and no new WebSearch result.
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_b1","name":"Bash","input":{"command":"echo ok"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
	))
	env.Engine.SyncPaths([]string{path})

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "ws-continue-other.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "ws-continue-other")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "ws-continue-other")
	require.NoError(t, err)
	require.Len(t, incMsgs, 3)
	require.Len(t, fullMsgs, 3)
	assert.Equal(t, int64(2), gjson.GetBytes(incMsgs[1].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, int64(2), gjson.GetBytes(incMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int())
	assert.Equal(t, gjson.GetBytes(fullMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int(), gjson.GetBytes(incMsgs[2].TokenUsage, "server_tool_use.web_search_requests").Int())
}

func TestIncrementalSync_ClaudeHookBeforeFilteredTrailingToolResultAppends(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	// Sync 1 ends with a paired tool_result at 10:00:05Z (omitted from messages).
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"run tool"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "trailing-tool-gap.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Sync 2 appends a hook timestamped at 10:00:03Z (before omitted u2 at 10:00:05Z).
	logs.Take()
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"h1","parentUuid":"a1","timestamp":"2026-07-30T10:00:03Z","attachment":{"type":"hook_success","hookName":"pre-result","hookEvent":"PreToolUse","stdout":"ok"}}`,
	))
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "trailing-tool-gap.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "trailing-tool-gap")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "trailing-tool-gap")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	// The omitted result keeps its position number, so the appended hook
	// takes the next one. The visible rows still have the same order.
	for i := range fullMsgs {
		assert.Equal(t, fullMsgs[i].Role, incMsgs[i].Role)
		assert.Equal(t, fullMsgs[i].SourceSubtype, incMsgs[i].SourceSubtype)
		assert.Equal(t, fullMsgs[i].Content, incMsgs[i].Content)
	}

	incSess, err := env.DB.GetSession(t.Context(), "trailing-tool-gap")
	require.NoError(t, err)
	fullSess, err := freshEnv.DB.GetSession(t.Context(), "trailing-tool-gap")
	require.NoError(t, err)
	assert.Equal(t, fullSess.EndedAt, incSess.EndedAt)
}

func TestIncrementalSync_ClaudeDelayedPromptBeforeExistingHookMatchesFullParse(t *testing.T) {
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"start"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"attachment","uuid":"h1","parentUuid":"a1","timestamp":"2026-07-30T10:00:05Z","attachment":{"type":"hook_success","hookName":"stop","hookEvent":"Stop","stdout":"late"}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "delayed-prompt.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Append a delayed user prompt timestamped before the stored hook h1.
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:03Z","message":{"content":"delayed prompt"}}`,
	))
	env.Engine.SyncPaths([]string{path})

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "delayed-prompt.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "delayed-prompt")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "delayed-prompt")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	for i := range fullMsgs {
		assert.Equal(t, fullMsgs[i].Ordinal, incMsgs[i].Ordinal)
		assert.Equal(t, fullMsgs[i].Role, incMsgs[i].Role)
		assert.Equal(t, fullMsgs[i].SourceSubtype, incMsgs[i].SourceSubtype)
	}
}

func TestIncrementalSync_ClaudeTrashedMainWithSurvivingForkSkipsParentlessHookAndPREndedAt(t *testing.T) {
	env := syncenv.Setup(t)
	// Four user turns on the main branch after a1 produce a real DAG fork session.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"root"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"shared reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":"main 1"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r1"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:04Z","message":{"content":"main 2"}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"2026-07-30T10:00:05Z","message":{"id":"msg_3","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r2"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u4","parentUuid":"a3","timestamp":"2026-07-30T10:00:06Z","message":{"content":"main 3"}}`,
		`{"type":"assistant","uuid":"a4","parentUuid":"u4","timestamp":"2026-07-30T10:00:07Z","message":{"id":"msg_4","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r3"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u5","parentUuid":"a4","timestamp":"2026-07-30T10:00:08Z","message":{"content":"main 4"}}`,
		`{"type":"assistant","uuid":"a5","parentUuid":"u5","timestamp":"2026-07-30T10:00:09Z","message":{"id":"msg_5","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r4"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"uf1","parentUuid":"a1","timestamp":"2026-07-30T10:00:10Z","message":{"content":"fork prompt"}}`,
		`{"type":"assistant","uuid":"af1","parentUuid":"uf1","timestamp":"2026-07-30T10:00:11Z","message":{"id":"msg_f1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"fork end"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "fork-trashed-main.jsonl", initial)
	require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Find the surviving fork session ID and soft-delete the main session.
	page, err := env.DB.ListSessions(t.Context(), db.SessionFilter{IncludeChildren: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	var forkID string
	for _, s := range page.Sessions {
		if s.ID != "fork-trashed-main" {
			forkID = s.ID
		}
	}
	require.NotEmpty(t, forkID)
	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "fork-trashed-main"))

	forkBefore, err := env.DB.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	msgsBefore, err := env.DB.GetAllMessages(t.Context(), forkID)
	require.NoError(t, err)

	// Append a parentless hook and a pr-link with later timestamps.
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"h-orphan","timestamp":"2026-07-30T10:00:20Z","attachment":{"type":"hook_success","hookName":"main-only","hookEvent":"Stop","stdout":"main"}}`,
		`{"type":"pr-link","prNumber":77,"prUrl":"https://github.com/owner/repo/pull/77","prRepository":"owner/repo","timestamp":"2026-07-30T10:00:22Z"}`,
	))
	env.Engine.SyncPaths([]string{path})

	forkAfter, err := env.DB.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	msgsAfter, err := env.DB.GetAllMessages(t.Context(), forkID)
	require.NoError(t, err)
	assert.Len(t, msgsAfter, len(msgsBefore), "parentless hook must not leak into surviving fork")
	assert.Equal(t, forkBefore.EndedAt, forkAfter.EndedAt, "PR-link append must not advance surviving fork ended_at")
}

func TestIncrementalSync_ClaudeToolPRLinkAfterBranchPushMatchesFullParseOrder(t *testing.T) {
	env := syncenv.Setup(t)
	// Sync 1 has structured PR #1 and a branch_push PR #42.
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"push branch"}}`,
		`{"type":"pr-link","prNumber":1,"prUrl":"https://github.com/owner/repo/pull/1","prRepository":"owner/repo","timestamp":"2026-07-30T10:00:01Z"}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:02Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"git push -u origin feat/demo"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"To https://github.com/owner/repo.git\n * [new branch] feat/demo -> feat/demo\nremote: https://github.com/owner/repo/pull/42"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:04Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"pushed"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "tool-after-push-pr.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	// Attach branch-push PR #42 directly (simulating branch push enrichment).
	_, err := env.DB.Writer().Exec(t.Context(),
		`INSERT INTO branch_pushes (session_id, repo, branch, call_at, pr_links) VALUES (?, ?, ?, ?, ?)`,
		"tool-after-push-pr", "owner/repo", "feat/demo", "2026-07-30T10:00:02Z",
		`[{"host":"github.com","repository":"owner/repo","number":42,"url":"https://github.com/owner/repo/pull/42"}]`,
	)
	require.NoError(t, err)
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		return db.RefreshSessionPromptPRLinksTx(t.Context(), tx, "tool-after-push-pr")
	}))
	assert.Equal(t, []string{
		"https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/42",
	}, storedPRURLs(t, env.DB, "tool-after-push-pr"))

	// Sync 2 appends a tool-derived PR #83. Group order must be structured (#1),
	// tools (#83), then branch pushes (#42).
	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:05Z","message":{"content":"inspect 83"}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"2026-07-30T10:00:06Z","message":{"id":"msg_3","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"command":"gh pr view 83 -R owner/repo"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	))
	env.Engine.SyncPaths([]string{path})

	assert.Equal(t, []string{
		"https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/83",
		"https://github.com/owner/repo/pull/42",
	}, storedPRURLs(t, env.DB, "tool-after-push-pr"))
}

func TestIncrementalSync_ClaudeLateHookBeforeClockSkewedPromptAfterOmittedResult(t *testing.T) {
	env := syncenv.Setup(t)
	// u2 (omitted tool_result) is at 10:00:05Z while the following prompt u3 has
	// a clock-skewed earlier timestamp 10:00:02Z. A hook at 10:00:03Z sorts
	// before u2 (ordinal 2), not after u3 (ordinal 4).
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"run tool"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"user","uuid":"u3","parentUuid":"u2","timestamp":"2026-07-30T10:00:02Z","message":{"content":"skewed prompt"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u3","timestamp":"2026-07-30T10:00:06Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "skewed-gap.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"h1","parentUuid":"a1","timestamp":"2026-07-30T10:00:03Z","attachment":{"type":"hook_success","hookName":"mid","hookEvent":"PreToolUse","stdout":"ok"}}`,
	))
	env.Engine.SyncPaths([]string{path})

	finalBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	freshEnv := syncenv.Setup(t)
	freshEnv.WriteClaudeSession(t, "proj", "skewed-gap.jsonl", string(finalBytes))
	require.Equal(t, 1, freshEnv.Engine.SyncAll(t.Context(), nil).Synced)

	incMsgs, err := env.DB.GetAllMessages(t.Context(), "skewed-gap")
	require.NoError(t, err)
	fullMsgs, err := freshEnv.DB.GetAllMessages(t.Context(), "skewed-gap")
	require.NoError(t, err)
	require.Len(t, incMsgs, len(fullMsgs))
	for i := range fullMsgs {
		assert.Equal(t, fullMsgs[i].Ordinal, incMsgs[i].Ordinal)
		assert.Equal(t, fullMsgs[i].SourceSubtype, incMsgs[i].SourceSubtype)
	}
	assert.Equal(t, 2, incMsgs[2].Ordinal)
	assert.Equal(t, "hook_success", incMsgs[2].SourceSubtype)
}

func TestIncrementalSync_ClaudePermanentlyDeletedMainWithSurvivingForkSkipsParentlessHook(t *testing.T) {
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"root"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"shared reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:02Z","message":{"content":"main 1"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:03Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r1"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:04Z","message":{"content":"main 2"}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"2026-07-30T10:00:05Z","message":{"id":"msg_3","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r2"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u4","parentUuid":"a3","timestamp":"2026-07-30T10:00:06Z","message":{"content":"main 3"}}`,
		`{"type":"assistant","uuid":"a4","parentUuid":"u4","timestamp":"2026-07-30T10:00:07Z","message":{"id":"msg_4","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r3"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u5","parentUuid":"a4","timestamp":"2026-07-30T10:00:08Z","message":{"content":"main 4"}}`,
		`{"type":"assistant","uuid":"a5","parentUuid":"u5","timestamp":"2026-07-30T10:00:09Z","message":{"id":"msg_5","model":"claude-sonnet-4-5","content":[{"type":"text","text":"r4"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"uf1","parentUuid":"a1","timestamp":"2026-07-30T10:00:10Z","message":{"content":"fork prompt"}}`,
		`{"type":"assistant","uuid":"af1","parentUuid":"uf1","timestamp":"2026-07-30T10:00:11Z","message":{"id":"msg_f1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"fork end"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "fork-purged-main.jsonl", initial)
	require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)

	page, err := env.DB.ListSessions(t.Context(), db.SessionFilter{IncludeChildren: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	var forkID string
	for _, s := range page.Sessions {
		if s.ID != "fork-purged-main" {
			forkID = s.ID
		}
	}
	require.NotEmpty(t, forkID)
	// Permanently delete the main session (emptying Trash), leaving only the fork row.
	require.NoError(t, env.DB.DeleteSession(t.Context(), "fork-purged-main"))

	forkBefore, err := env.DB.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	msgsBefore, err := env.DB.GetAllMessages(t.Context(), forkID)
	require.NoError(t, err)

	appendClaudeSplitLines(t, path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"h-orphan","timestamp":"2026-07-30T10:00:20Z","attachment":{"type":"hook_success","hookName":"main-only","hookEvent":"Stop","stdout":"main"}}`,
		`{"type":"pr-link","prNumber":77,"prUrl":"https://github.com/owner/repo/pull/77","prRepository":"owner/repo","timestamp":"2026-07-30T10:00:22Z"}`,
	))
	env.Engine.SyncPaths([]string{path})

	forkAfter, err := env.DB.GetSession(t.Context(), forkID)
	require.NoError(t, err)
	msgsAfter, err := env.DB.GetAllMessages(t.Context(), forkID)
	require.NoError(t, err)
	assert.Len(t, msgsAfter, len(msgsBefore), "parentless hook must not leak into surviving fork after Trash empty")
	assert.Equal(t, forkBefore.EndedAt, forkAfter.EndedAt, "PR-link append must not advance surviving fork ended_at after Trash empty")
}

func TestPlanClaudeLateHookSpliceGapStartsAtGapOrdinal(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"run tool"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"echo hi"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"tr1","parentUuid":"a1","timestamp":"2026-07-30T10:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"hi"}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"tr1","timestamp":"2026-07-30T10:00:06Z","message":{"content":"next prompt"}}`,
	)
	path := env.WriteClaudeSession(t, "proj", "gap-splice-from.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	// Stored ordinals are 0 (u1), 1 (a1), [omitted gap 2 (tr1 @ 10:00:04Z)], 3 (u2 @ 10:00:06Z).
	// Placing a hook at 10:00:03Z lands in the gap at ordinal 2, so SpliceFrom must be 2.
	inc, ok := env.DB.GetSessionForIncremental(t.Context(), path, string(parser.AgentClaude))
	require.True(t, ok)
	hookTS, ok := db.ParseStoredTimestamp("2026-07-30T10:00:03Z")
	require.True(t, ok)
	plan, planOK, err := env.DB.PlanClaudeLateHookSplice(t.Context(), inc.ID, inc.NextOrdinal, []time.Time{hookTS}, 32)
	require.NoError(t, err)
	require.True(t, planOK)
	assert.Equal(t, 2, plan.SpliceFrom, "SpliceFrom must start at the omitted-row gap ordinal")
	assert.Equal(t, []int{2}, plan.HookOrdinals)

	// Verify late-hook splice never passes re-emitted stored tail rows into SignalMaintainer.
	maintainerCalled := false
	spliceFrom := plan.SpliceFrom
	maintained, err := env.DB.WriteSessionIncrementalWithToolResultImages(
		t.Context(),
		inc.ID,
		nil,
		db.IncrementalSessionUpdate{
			FileSize:           inc.FileSize + 1,
			FileMtime:          inc.FileMtime + 1,
			NextOrdinal:        inc.NextOrdinal + 1,
			LastEntryUUID:      inc.LastEntryUUID,
			LateHookSpliceFrom: &spliceFrom,
			LateHookMessages: []db.Message{{
				SessionID:     inc.ID,
				Ordinal:       2,
				Role:          "user",
				Content:       "hook ok",
				Timestamp:     "2026-07-30T10:00:03Z",
				IsSystem:      true,
				SourceSubtype: "hook_success",
			}},
			SignalMaintainer: func(context.Context, db.SignalQuery, []db.Message) (*db.SignalDelta, error) {
				maintainerCalled = true
				return nil, nil
			},
		},
		config.ToolResultImagesKeep,
	)
	require.NoError(t, err)
	assert.False(t, maintained)
	assert.False(t, maintainerCalled, "late-hook splice must not feed stored tail rows into incremental signal maintenance")
}

func TestGetSessionForIncrementalRejectsSubagentLabelledInFileFork(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	path := env.WriteClaudeSession(t, "proj", "subproc-branch.jsonl", `{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"hi"}}`+"\n")
	parentID := "subproc-branch"
	forkID := "subproc-branch-11111111-2222-4333-8444-555555555555"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               forkID,
		Project:          "proj",
		Machine:          "local",
		Agent:            string(parser.AgentClaude),
		ParentSessionID:  &parentID,
		RelationshipType: string(parser.RelSubagent),
		FilePath:         &path,
	}))
	_, ok := env.DB.GetSessionForIncremental(t.Context(), path, string(parser.AgentClaude))
	assert.False(t, ok, "surviving in-file fork labelled subagent must not take incremental path")

	// Control: a genuine standalone subagent file (stem == id) remains eligible.
	standalonePath := env.WriteClaudeSession(t, "proj", "agent-standalone.jsonl", `{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","message":{"content":"hi"}}`+"\n")
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               "agent-standalone",
		Project:          "proj",
		Machine:          "local",
		Agent:            string(parser.AgentClaude),
		ParentSessionID:  &parentID,
		RelationshipType: string(parser.RelSubagent),
		FilePath:         &standalonePath,
	}))
	_, ok = env.DB.GetSessionForIncremental(t.Context(), standalonePath, string(parser.AgentClaude))
	assert.True(t, ok, "standalone Claude subagent transcript must remain eligible for incremental sync")
}
