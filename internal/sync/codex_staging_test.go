package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// requireNoStagedGCGuards fails when a staged GC guard is still held. The
// guard count is process state, so a test that discards a staged result
// without releasing it breaks every later test that measures the GC target.
func requireNoStagedGCGuards(t *testing.T) {
	t.Helper()
	sessionwrite.StagedGCMu.Lock()
	defer sessionwrite.StagedGCMu.Unlock()
	require.Zero(t, sessionwrite.StagedGCRefs,
		"an earlier test left a staged GC guard held; release a discarded "+
			"processFile result with releaseStaged and a worker job with releaseAll")
}

func TestDrainResultsReleasesStagedScratchAndGCGuard(t *testing.T) {
	requireNoStagedGCGuards(t)
	dir := t.TempDir()
	sink, err := sessionwrite.NewCodexStagingSink(t.Context(), dir, nil)
	require.NoError(t, err)

	// SetGCPercent(-1) disables GC rather than querying it on this
	// toolchain, so drive the restore check with an explicit baseline and
	// read each transition from SetGCPercent's return value.
	debug.SetGCPercent(200)
	t.Cleanup(func() { debug.SetGCPercent(100) })
	guard := sessionwrite.BeginStagedColdSync()
	t.Cleanup(guard)
	require.Equal(t, sessionwrite.StagedColdSyncGCPercent,
		debug.SetGCPercent(sessionwrite.StagedColdSyncGCPercent),
		"the staged parse must lower the GC target")

	results := make(chan syncJob, 1)
	results <- syncJob{
		Staged:          sink,
		StagedGCRelease: guard,
	}
	drainResults(results, 1)

	require.Equal(t, 200, debug.SetGCPercent(200),
		"draining must restore the process GC target")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries,
		"draining must remove the staged scratch file")
}

func TestCancelledCollectorReleasesReceivedAndPendingStagedResults(t *testing.T) {
	requireNoStagedGCGuards(t)
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		Machine: "local", DiscardPendingWritesOnCancel: true,
	})
	t.Cleanup(engine.Close)
	dir := t.TempDir()
	previousGC := debug.SetGCPercent(200)
	t.Cleanup(func() { debug.SetGCPercent(previousGC) })
	results := make(chan syncJob, 2)
	for _, id := range []string{"pending", "received"} {
		sink, err := sessionwrite.NewCodexStagingSink(t.Context(), dir, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sink.Close() })
		guard := sessionwrite.BeginStagedColdSync()
		t.Cleanup(guard)
		results <- syncJob{
			Staged: sink, StagedGCRelease: guard,
			Results: []parser.ParseResult{{
				Session: parser.ParsedSession{ID: id, Agent: parser.AgentCodex},
			}},
		}
	}
	close(results)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := 0
	stats := engine.collectAndBatchWithOptions(
		ctx, results, 2, 2, nil, sessionwrite.ModeDefault,
		collectAndBatchOptions{observeResult: func(syncJob) {
			observed++
			if observed == 2 {
				cancel()
			}
		}},
	)
	assert.True(t, stats.Aborted)
	assert.Zero(t, stats.Synced)
	assert.Equal(t, 200, debug.SetGCPercent(200),
		"cancelling must release both staged GC guards")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "cancelling must remove both scratch databases")
}

func TestSyncSingleSessionStagedPublishesRealContent(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122c11"
	root := writeCodexParityRoot(t, uuid)
	stagingDir := t.TempDir()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
		CodexStagingDir:          stagingDir,
	})
	t.Cleanup(engine.Close)
	sessionID := "codex:" + uuid

	require.NoError(t, engine.SyncSingleSession(sessionID))
	msgs, err := database.GetAllMessages(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)

	found := false
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ToolUseID != "call_a" || len(tc.ResultEvents) == 0 {
				continue
			}
			found = true
			require.NotContains(t, tc.ResultEvents[0].Content, "staged:",
				"the single-session path must publish real output, "+
					"not staged placeholders")
			require.Contains(t, tc.ResultEvents[0].Content,
				"build passed")
		}
	}
	require.True(t, found, "call_a output must be stored")

	entries, err := os.ReadDir(stagingDir)
	require.NoError(t, err)
	assert.Empty(t, entries,
		"the single-session path must release its scratch file")
}

func TestParseDiffLargeCodexDoesNotStagePlaceholders(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122c12"
	root := writeCodexParityRoot(t, uuid)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	diff := NewDiffEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(diff.Close)
	report, err := diff.ParseDiff(t.Context(), ParseDiffOptions{
		Agents: []parser.AgentType{parser.AgentCodex},
	})
	require.NoError(t, err)
	require.Zero(t, report.Totals.Changed,
		"parse-diff must compare real content, not staged placeholders")
}

// TestCodexStreamingParseParityWithLegacy drives one Codex transcript
// through both the collecting parse (legacy full write) and the staging
// parse (scratch-backed write), then compares the stored message, tool
// call, and result-event projections field by field, plus findings and
// status- and content-driven signals.
func TestCodexStreamingParseParityWithLegacy(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	syncfixture.AssertCodexStagedParity(t, uuid, syncfixture.CodexParityTranscript(uuid))

	// The base fixture pins the absolute classification: call_b fails by
	// status and call_c by content heuristics, so both paths must see
	// exactly those two failures.
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(
		path, []byte(syncfixture.CodexParityTranscript(uuid)), 0o644,
	))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	sess, err := database.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, 2, sess.ToolFailureSignalCount)
	require.Equal(t, 2, sess.ConsecutiveFailureMax)
	require.Equal(t, 2, sess.FinalFailureStreak)
	require.Equal(t, 1, sess.SecretLeakCount)
}

// CodexParityTranscript is the deterministic dual-path fixture: a session
// meta, one token-counted turn with a secret-bearing output, a
// status-errored output, and a status-less content-failure output.
// writeCodexParityRoot writes the dual-path fixture into a fresh codex
// session root and returns the root path.
func writeCodexParityRoot(t *testing.T, uuid string) string {
	t.Helper()
	return syncfixture.WriteCodexTranscriptRoot(t, uuid, syncfixture.CodexParityTranscript(uuid))
}

// syncCodexParityEngine builds an engine over the fixture root with the
// given staged threshold and runs one cold sync.
func syncCodexParityEngine(
	t *testing.T, database *db.DB, root string, stagedMin int64,
) *Engine {
	t.Helper()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: stagedMin,
		FrictionEnabled:          true,
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	engine.FlushSignals()
	return engine
}

// TestCodexEngineStagedSyncParity syncs the same transcript through two
// real engines — one on the collecting path, one on the staged streaming
// path (threshold lowered to a byte) — and asserts the stored projections
// match exactly. This is the default-CI coverage for the staged wiring
// that the macro gates cannot provide.
func TestCodexEngineStagedSyncParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	legacyDB := openTestDB(t)
	stagedDB := openTestDB(t)
	legacyEngine := syncCodexParityEngine(
		t, legacyDB, writeCodexParityRoot(t, uuid), 0,
	)
	_, err := legacyEngine.BackfillFriction(t.Context())
	require.NoError(t, err)
	stagedEngine := syncCodexParityEngine(
		t, stagedDB, writeCodexParityRoot(t, uuid), 1,
	)
	sessionID := "codex:" + uuid

	assert.Zero(t, stagedDB.MessagesLoadCount(),
		"staged sync leaves friction to backfill instead of reloading history")
	_, err = stagedEngine.BackfillFriction(t.Context())
	require.NoError(t, err)

	msgsL, err := legacyDB.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	msgsS, err := stagedDB.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, msgsL, msgsS,
		"staged engine sync must match the collecting projection")

	sessL, err := legacyDB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	sessS, err := stagedDB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, sessL.ToolFailureSignalCount,
		sessS.ToolFailureSignalCount)
	require.Equal(t, sessL.ConsecutiveFailureMax,
		sessS.ConsecutiveFailureMax)
	require.Equal(t, sessL.FinalFailureStreak, sessS.FinalFailureStreak)
	require.Equal(t, sessL.SecretLeakCount, sessS.SecretLeakCount)

	findingsL, err := legacyDB.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	findingsS, err := stagedDB.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	syncfixture.SortFindings(findingsL)
	syncfixture.SortFindings(findingsS)
	require.Len(t, findingsS, len(findingsL))
	for i := range findingsL {
		require.Equal(t, findingsL[i].RuleName, findingsS[i].RuleName)
		require.Equal(t, findingsL[i].MessageOrdinal,
			findingsS[i].MessageOrdinal)
		require.Equal(t, findingsL[i].EventIndex, findingsS[i].EventIndex)
	}

	var callCOrdinal, callCCallIndex int
	callCFound := false
	for _, message := range msgsL {
		for callIndex, call := range message.ToolCalls {
			if call.ToolUseID == "call_c" {
				callCOrdinal, callCCallIndex, callCFound = message.Ordinal, callIndex, true
			}
		}
	}
	require.True(t, callCFound, "fixture contains the status-less failure call")

	frictionL, err := legacyDB.SessionFrictionFindings(t.Context(), sessionID)
	require.NoError(t, err)
	frictionS, err := stagedDB.SessionFrictionFindings(t.Context(), sessionID)
	require.NoError(t, err)
	hasErrorForCallC := func(findings []db.FrictionFinding) bool {
		for _, finding := range findings {
			if finding.Kind == string(friction.KindError) &&
				finding.MessageOrdinal != nil && *finding.MessageOrdinal == callCOrdinal &&
				finding.CallIndex != nil && *finding.CallIndex == callCCallIndex {
				return true
			}
		}
		return false
	}
	require.True(t, hasErrorForCallC(frictionL),
		"collecting sync persists the content-only failure as a friction error")
	assert.True(t, hasErrorForCallC(frictionS),
		"staged sync must persist the same status-less failure call as a friction error")
}

// Staged imports must preserve the archive's single-event summary dedup rule,
// while message readers still return the full display text.
func TestCodexStagedToolResultSummaryStorage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		outputs     []string
		wantStored  string
		wantDisplay string
		wantEvents  int
	}{
		{"single event", []string{"command finished"}, "", "command finished", 1},
		{"duplicate event", []string{"command finished", "command finished"}, "", "command finished", 1},
		{"multiple events", []string{"working", "command finished"}, "command finished", "command finished", 2},
		{"sanitized single event", []string{"before\x00after"}, "", "beforeafter", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d01"
			lines := []string{
				testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", "2026-07-10T07:00:00Z"),
				testjsonl.CodexMsgJSON("user", "run the command", "2026-07-10T07:00:01Z"),
				testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_a", nil, "2026-07-10T07:00:02Z"),
			}
			for _, output := range tc.outputs {
				lines = append(lines, testjsonl.CodexFunctionCallOutputJSON("call_a", output, "2026-07-10T07:00:03Z"))
			}
			database := openTestDB(t)
			syncCodexParityEngine(t, database, syncfixture.WriteCodexTranscriptRoot(t, uuid, testjsonl.JoinJSONL(lines...)), 1)
			var stored string
			var length, events int
			require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT COALESCE(result_content, ''), result_content_length FROM tool_calls WHERE session_id = ? AND tool_use_id = 'call_a'`, "codex:"+uuid).Scan(&stored, &length))
			assert.Equal(t, tc.wantStored, stored)
			assert.Equal(t, len(tc.wantDisplay), length)
			require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT COUNT(*) FROM tool_result_events WHERE session_id = ?`, "codex:"+uuid).Scan(&events))
			assert.Equal(t, tc.wantEvents, events)
			msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
			require.NoError(t, err)
			var calls []db.ToolCall
			for _, msg := range msgs {
				calls = append(calls, msg.ToolCalls...)
			}
			require.Len(t, calls, 1)
			assert.Equal(t, tc.wantDisplay, calls[0].ResultContent)
		})
	}
}

// TestCodexEngineStagedSanitizesToolResultContent protects the central
// persistence contract at the staged boundary. The expected string is a
// literal oracle: NUL, ESC, and C1 controls are removed while printable bytes
// remain, in both the event row and its denormalized tool-call summary.
func TestCodexEngineStagedSanitizesToolResultContent(t *testing.T) {
	t.Parallel()
	const (
		uuid       = "019eb791-cf7d-75c1-8439-9ed74c122b11"
		rawOutput  = "before\x00after\x1b[31mred\u0085done"
		wantOutput = "beforeafter[31mreddone"
	)
	transcript := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "run it", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_a", nil, "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a", rawOutput, "2024-01-01T10:00:03Z",
		),
		// Exact raw duplicates collapse before sanitization, while an event
		// differing only by stripped controls remains distinct. This pins the
		// collecting path's existing identity contract at the staged boundary.
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a", rawOutput, "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a", wantOutput, "2024-01-01T10:00:05Z",
		),
	)

	legacyDB := openTestDB(t)
	stagedDB := openTestDB(t)
	syncCodexParityEngine(
		t, legacyDB, syncfixture.WriteCodexTranscriptRoot(t, uuid, transcript), 0,
	)
	syncCodexParityEngine(
		t, stagedDB, syncfixture.WriteCodexTranscriptRoot(t, uuid, transcript), 1,
	)

	assertStored := func(t *testing.T, database *db.DB) []db.Message {
		t.Helper()

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var calls []db.ToolCall
		for _, msg := range msgs {
			calls = append(calls, msg.ToolCalls...)
		}
		require.Len(t, calls, 1)
		assert.Equal(t, wantOutput, calls[0].ResultContent)
		assert.Equal(t, len(wantOutput), calls[0].ResultContentLength)
		require.Len(t, calls[0].ResultEvents, 2)
		for _, event := range calls[0].ResultEvents {
			assert.Equal(t, wantOutput, event.Content)
			assert.Equal(t, len(wantOutput), event.ContentLength)
		}
		return msgs
	}

	legacyMsgs := assertStored(t, legacyDB)
	stagedMsgs := assertStored(t, stagedDB)
	assert.Equal(t, legacyMsgs, stagedMsgs)
}

// TestCodexEngineStagedSubagentEventIDPrefix pins the staged publish path's
// event-level id-prefix contract for a remote (IDPrefix-configured) sync.
// The collecting path prefixes a subagent result event's SubagentSessionID
// in memory through applyRemoteRewrites before the write; the staged path
// inserts straight from scratch storage and must apply the same prefix at
// publish time, or a large remote Codex import would persist an unprefixed
// native id that cannot resolve to the session it actually belongs to.
func TestCodexEngineStagedSubagentEventIDPrefix(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b13"
	transcript := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "wait for the subagent", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"wait", "call_wait", map[string]any{
				"ids": []string{"agent-1"},
			}, "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_wait", map[string]any{
				"status": map[string]any{
					"agent-1": map[string]any{
						"completed": "subagent finished",
					},
				},
			}, "2024-01-01T10:00:03Z",
		),
	)

	syncPrefixed := func(t *testing.T, stagedMin int64) *db.DB {
		t.Helper()
		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCodex: {syncfixture.WriteCodexTranscriptRoot(t, uuid, transcript)},
			},
			Machine:                  "remote",
			IDPrefix:                 "remote-host~",
			StagedCodexParseMinBytes: stagedMin,
		})
		t.Cleanup(engine.Close)
		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)
		return database
	}

	legacyDB := syncPrefixed(t, 0)
	stagedDB := syncPrefixed(t, 1)
	sessionID := "remote-host~codex:" + uuid

	assertPrefixed := func(t *testing.T, database *db.DB) db.ToolResultEvent {
		t.Helper()
		msgs, err := database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		var events []db.ToolResultEvent
		for _, msg := range msgs {
			for _, call := range msg.ToolCalls {
				events = append(events, call.ResultEvents...)
			}
		}
		require.Len(t, events, 1)
		return events[0]
	}

	legacyEvent := assertPrefixed(t, legacyDB)
	stagedEvent := assertPrefixed(t, stagedDB)
	const wantSubagentID = "remote-host~codex:agent-1"
	assert.Equal(t, wantSubagentID, legacyEvent.SubagentSessionID)
	assert.Equal(t, wantSubagentID, stagedEvent.SubagentSessionID,
		"staged publish must prefix the event's subagent session id "+
			"the same way the collecting path's applyRemoteRewrites does")
}

// TestCodexEngineResyncBulkStagedParity pins the bulk-write blocker: a
// full rebuild (ResyncAll) with the staged streaming path active must
// publish real tool outputs, never the staged placeholders, and must
// match the plain cold sync projection.
func TestCodexEngineResyncBulkStagedParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	sessionID := "codex:" + uuid

	legacyDB := openTestDB(t)
	syncCodexParityEngine(
		t, legacyDB, writeCodexParityRoot(t, uuid), 0,
	)

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {writeCodexParityRoot(t, uuid)},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
	})
	t.Cleanup(engine.Close)
	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "resync aborted: %v", stats.Warnings)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	msgsL, err := legacyDB.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	msgsS, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, msgsL, msgsS,
		"bulk resync must publish real tool outputs, not placeholders")
	for _, m := range msgsS {
		for _, tc := range m.ToolCalls {
			for _, ev := range tc.ResultEvents {
				require.NotContains(t, ev.Content, "staged:",
					"bulk resync wrote a staging placeholder")
			}
		}
	}
}

func TestCodexFrictionRespectsArchivePolicyAfterAppend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		policy     config.ArchiveContent
		wantErrors int
	}{
		{"transcript content failure", config.ArchiveContentTranscripts, 0},
		{"full content failure", config.ArchiveContentFull, 1},
	} {
		for _, stagedMin := range []int64{0, 1} {
			t.Run(fmt.Sprintf("%s/staged=%t", tc.name, stagedMin == 1), func(t *testing.T) {
				t.Parallel()
				const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b10"
				const sessionID = "codex:" + uuid
				const failureText = "command not found"
				output := testjsonl.CodexFunctionCallOutputJSON("call_a", failureText, "2024-01-01T10:00:03Z")
				content := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", "2024-01-01T10:00:00Z"),
					testjsonl.CodexMsgJSON("user", "run it", "2024-01-01T10:00:01Z"),
					testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_a", nil, "2024-01-01T10:00:02Z"),
					output,
				)
				root := syncfixture.WriteCodexTranscriptRoot(t, uuid, content)
				path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
				database := openTestDB(t)
				engine := NewEngine(t.Context(), database, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
					Machine:   "local", ArchiveContent: tc.policy, StagedCodexParseMinBytes: stagedMin,
					DisableFilesystemProjectDiscovery: true, FrictionEnabled: true,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				_, err := engine.BackfillFriction(t.Context())
				require.NoError(t, err)
				before, err := database.SessionFrictionFindings(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Len(t, before, tc.wantErrors)
				for _, finding := range before {
					assert.Equal(t, string(friction.KindError), finding.Kind)
					assert.Equal(t, failureText, finding.Text)
				}

				file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				_, err = file.WriteString(testjsonl.CodexMsgJSON("assistant", "Done for today.", "2024-01-01T10:00:04Z") + "\n")
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
				_, err = engine.BackfillFriction(t.Context())
				require.NoError(t, err)
				after, err := database.SessionFrictionFindings(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Len(t, after, tc.wantErrors)
				assert.Equal(t, before, after, "an unrelated append must not change retained failure evidence")
				messages, err := database.GetAllMessages(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				assert.Equal(t, "Done for today.", messages[len(messages)-1].Content,
					"the append must be stored before checking recomputed findings")
				var calls []db.ToolCall
				for _, message := range messages {
					calls = append(calls, message.ToolCalls...)
				}
				require.Len(t, calls, 1, "the original call survives the append")
				require.Len(t, calls[0].ResultEvents, 1)
				if tc.policy == config.ArchiveContentTranscripts {
					assert.Empty(t, calls[0].ResultContent)
					assert.Empty(t, calls[0].ResultEvents[0].Content)
				}
			})
		}
	}
}

func TestCodexStagedStableSnapshotCountsMalformedTail(t *testing.T) {
	t.Parallel()
	for _, threshold := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(threshold, 10), func(t *testing.T) {
			t.Parallel()
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d02"
			root := syncfixture.WriteCodexTranscriptRoot(t, uuid, testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", "2026-07-10T07:00:00Z"),
				testjsonl.CodexMsgJSON("user", "hello", "2026-07-10T07:00:01Z"),
			)+`{"type":`)
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
				Machine:   "local", Ephemeral: true, StableSourceSnapshots: true,
				StagedCodexParseMinBytes: threshold, DisableFilesystemProjectDiscovery: true,
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Equal(t, 1, stats.Synced)
			sess, err := database.GetSessionFull(t.Context(), "codex:"+uuid)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, 1, sess.ParserMalformedLines)
		})
	}
}

func TestCodexStagedRewindReusedCallID(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	const ts = "2024-01-01T10:00:00Z"
	const prompt = `{"type":"event_msg","payload":{"type":"user_message"}}`
	call := testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "same", nil, ts)
	transcript := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", ts),
		testjsonl.CodexMsgJSON("user", "first", ts), prompt, call,
		testjsonl.CodexFunctionCallOutputJSON("same", "old output", ts),
		`{"type":"event_msg","payload":{"type":"thread_rolled_back","num_turns":1}}`,
		testjsonl.CodexMsgJSON("user", "replacement", ts), prompt, call,
		testjsonl.CodexFunctionCallOutputJSON("same", "new output", ts),
	)
	load := func(threshold int64) []db.Message {
		database := openTestDB(t)
		syncCodexParityEngine(t, database, syncfixture.WriteCodexTranscriptRoot(t, uuid, transcript), threshold)
		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		return msgs
	}
	want := load(0)
	require.NotEmpty(t, want)
	calls := want[len(want)-1].ToolCalls
	require.Len(t, calls, 1)
	require.Equal(t, "new output", calls[0].ResultContent)
	require.Equal(t, want, load(1))
}

func TestCodexWaitOutcomeParity(t *testing.T) {
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b05"
	const sessionID = "codex:" + uuid
	const failed = `"a":{"errored":"review failed"}`
	const otherFailure = `"b":{"errored":"other failure"}`
	var baseline *db.FrictionFinding
	for _, tc := range []struct {
		statuses, first string
		notify          bool
	}{
		{failed + "," + otherFailure, "a", false},
		{otherFailure + "," + failed, "b", false},
		{failed + `,"b":{"completed":"ok"}`, "a", true},
	} {
		lines := []string{
			testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", "2024-01-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "check the change", "2024-01-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "call_wait", map[string]any{"ids": []string{"a", "b"}}, "2024-01-01T10:00:02Z"),
		}
		if tc.notify {
			lines = append(lines, testjsonl.CodexMsgJSON("user", `<subagent_notification>
{"agent_id":"a","status":{"errored":"review failed"}}
</subagent_notification>`, "2024-01-01T10:00:03Z"))
		}
		lines = append(lines, testjsonl.CodexFunctionCallOutputJSON("call_wait", `{"status":{`+tc.statuses+`}}`, "2024-01-01T10:00:04Z"))
		transcript := testjsonl.JoinJSONL(lines...)
		for _, threshold := range []int64{0, 1} {
			t.Run(fmt.Sprintf("%s/staged=%t", tc.statuses, threshold == 1), func(t *testing.T) {
				ctx := t.Context()
				database := openTestDB(t)
				engine := syncCodexParityEngine(t, database, syncfixture.WriteCodexTranscriptRoot(t, uuid, transcript), threshold)
				_, err := engine.BackfillFriction(ctx)
				require.NoError(t, err)
				session, err := database.GetSessionFull(ctx, sessionID)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, 1, session.ToolFailureSignalCount)
				msgs, err := database.GetAllMessages(ctx, sessionID)
				require.NoError(t, err)
				var events []db.ToolResultEvent
				for _, m := range msgs {
					for _, call := range m.ToolCalls {
						events = append(events, call.ResultEvents...)
					}
				}
				require.Len(t, events, 2)
				assert.Equal(t, tc.first, events[0].AgentID)
				groups, err := database.FrictionErrorGroups(ctx, sessionID, 10)
				require.NoError(t, err)
				assert.Len(t, groups, 1)
				findings, err := database.SessionFrictionFindings(ctx, sessionID)
				require.NoError(t, err)
				var failures []db.FrictionFinding
				for _, f := range findings {
					if f.Kind == string(friction.KindError) {
						failures = append(failures, f)
					}
				}
				require.Len(t, failures, 1)
				got := failures[0]
				assert.Equal(t, "review failed", got.Text)
				require.NotNil(t, got.ErrorGroupKey)
				if baseline == nil {
					baseline = &got
				}
				assert.Equal(t, baseline.Evidence, got.Evidence)
				assert.Equal(t, baseline.ErrorGroupKey, got.ErrorGroupKey)
			})
		}
	}
}
