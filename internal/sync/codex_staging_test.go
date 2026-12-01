package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// requireNoStagedGCGuards fails when a staged GC guard is still held. The
// guard count is process state, so a test that discards a staged result
// without releasing it breaks every later test that measures the GC target.
func requireNoStagedGCGuards(t *testing.T) {
	t.Helper()
	stagedGCMu.Lock()
	defer stagedGCMu.Unlock()
	require.Zero(t, stagedGCRefs,
		"an earlier test left a staged GC guard held; release a discarded "+
			"processFile result with releaseStaged and a worker job with releaseAll")
}

func TestDrainResultsReleasesStagedScratchAndGCGuard(t *testing.T) {
	requireNoStagedGCGuards(t)
	dir := t.TempDir()
	sink, err := newCodexStagingSink(t.Context(), dir, nil)
	require.NoError(t, err)

	// SetGCPercent(-1) disables GC rather than querying it on this
	// toolchain, so drive the restore check with an explicit baseline and
	// read each transition from SetGCPercent's return value.
	debug.SetGCPercent(200)
	t.Cleanup(func() { debug.SetGCPercent(100) })
	guard := beginStagedColdSync()
	t.Cleanup(guard)
	require.Equal(t, stagedColdSyncGCPercent,
		debug.SetGCPercent(stagedColdSyncGCPercent),
		"the staged parse must lower the GC target")

	results := make(chan syncJob, 1)
	results <- syncJob{
		staged:          sink,
		stagedGCRelease: guard,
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
		sink, err := newCodexStagingSink(t.Context(), dir, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sink.Close() })
		guard := beginStagedColdSync()
		t.Cleanup(guard)
		results <- syncJob{
			staged: sink, stagedGCRelease: guard,
			results: []parser.ParseResult{{
				Session: parser.ParsedSession{ID: id, Agent: parser.AgentCodex},
			}},
		}
	}
	close(results)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := 0
	stats := engine.collectAndBatchWithOptions(
		ctx, results, 2, 2, nil, syncWriteDefault,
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

func TestCodexStagingBlockedContentNeverEntersScratch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sink, err := newCodexStagingSink(t.Context(), dir, map[string]bool{"Bash": true})
	require.NoError(t, err)
	defer func() { require.NoError(t, sink.Close()) }()

	sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{
		ToolUseID: "call_secret",
		ToolName:  "exec_command",
		Category:  "Bash",
	}}})
	const secret = "AKIA7QHWN2DKR4FYPLJM blocked payload"
	sink.AppendToolResultEvent(t.Context(), "call_secret", nil, parser.ParsedToolResultEvent{
		ToolUseID: "call_secret",
		Source:    "function_call_output",
		Content:   secret,
	})
	require.NoError(t, sink.Err())

	var content string
	var length, blanked int
	require.NoError(t, sink.scratch.QueryRowContext(t.Context(),
		`SELECT content, content_length, blanked FROM stage_events LIMIT 1`,
	).Scan(&content, &length, &blanked))
	require.Empty(t, content)
	require.Equal(t, len(secret), length)
	require.Equal(t, 1, blanked)

	raw, err := os.ReadFile(sink.path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret,
		"blocked raw content must not be recoverable from scratch storage")
}

// TestCodexStagingDropsOrphanResultEvents pins the staged sink's
// bounded-memory contract for tool-result events whose call never
// registered a message-model position. parser.ParseResult carries no
// ToolCallUpdates field, so every full-parse consumer discards such
// events; the staged sink must not retain their content on the way to
// being discarded, since that content is an uncloned reference into the
// source line's backing buffer and can be arbitrarily large.
func TestCodexStagingDropsOrphanResultEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sink, err := newCodexStagingSink(t.Context(), dir, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, sink.Close()) }()

	large := strings.Repeat("orphan output ", 1000)
	sink.AppendToolResultEvent(t.Context(), "call_never_registered", nil,
		parser.ParsedToolResultEvent{
			ToolUseID: "call_never_registered",
			Source:    "function_call_output",
			Content:   large,
		},
	)
	require.NoError(t, sink.Err())

	assert.Empty(t, sink.ToolCallUpdates(),
		"an orphan event must not be retained in the collecting "+
			"sink's toolCallUpdates, which no full-parse consumer reads")

	var rowCount int
	require.NoError(t, sink.scratch.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM stage_events`,
	).Scan(&rowCount))
	assert.Zero(t, rowCount, "an orphan event must not be staged either")
}

func TestStagedCodexParseOutcomeCopiesFingerprintHash(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b04"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp", "user", "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hi", "2024-01-01T10:00:01Z"),
	)), 0o644))

	cfg := parser.ProviderConfig{Roots: []string{root}, Machine: "local"}
	provider, ok := parser.NewProvider(parser.AgentCodex, cfg)
	require.True(t, ok)
	source, found, err := provider.FindSource(
		t.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(t, err)
	require.True(t, found)

	staged, err := newCodexStagingSink(t.Context(), "", map[string]bool{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = staged.Close() })

	outcome, err := stagedCodexParseOutcome(
		t.Context(), cfg, source,
		parser.SourceFingerprint{Hash: "sha256:abc"},
		staged,
	)
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "sha256:abc",
		outcome.Results[0].Result.Session.File.Hash,
		"the staged path must persist the fingerprint hash the collecting path would")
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
	assertCodexStagedParity(t, uuid, codexParityTranscript(uuid))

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
		path, []byte(codexParityTranscript(uuid)), 0o644,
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

// codexParityTranscript is the deterministic dual-path fixture: a session
// meta, one token-counted turn with a secret-bearing output, a
// status-errored output, and a status-less content-failure output.
// writeCodexParityRoot writes the dual-path fixture into a fresh codex
// session root and returns the root path.
func writeCodexParityRoot(t *testing.T, uuid string) string {
	t.Helper()
	return writeCodexTranscriptRoot(t, uuid, codexParityTranscript(uuid))
}

func writeCodexTranscriptRoot(t *testing.T, uuid, transcript string) string {
	t.Helper()
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(
		path, []byte(transcript), 0o644,
	))
	return root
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

func codexParityTranscript(uuid string) string {
	return testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON("user", "run the suite", "2024-01-01T10:00:02Z"),
		testjsonl.CodexMsgJSON(
			"assistant", "running", "2024-01-01T10:00:03Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_a", nil, "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a",
			"build passed AKIA7QHWN2DKR4FYPLJM",
			"2024-01-01T10:00:05Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:06Z", 120, 40, 80,
		),
		testjsonl.CodexMsgJSON("user", "again", "2024-01-01T10:00:07Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_b", nil, "2024-01-01T10:00:08Z",
		),
		// A status-carrying output keeps the failure classification
		// status-driven: the staged in-memory model omits event content
		// (content heuristics arrive with the streaming signal reducer),
		// so parity here pins the status-based path.
		`{"timestamp":"2024-01-01T10:00:09Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_b","status":"errored","output":[{"type":"input_text","text":"command not found"}]}}`,
		// A status-less output whose failure lives only in the content
		// heuristics: the streaming reducer must classify it identically.
		testjsonl.CodexMsgJSON("user", "third", "2024-01-01T10:00:10Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_c", nil, "2024-01-01T10:00:11Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_c",
			"bash: python3: command not found",
			"2024-01-01T10:00:12Z",
		),
	)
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
	sortFindings(findingsL)
	sortFindings(findingsS)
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
			syncCodexParityEngine(t, database, writeCodexTranscriptRoot(t, uuid, testjsonl.JoinJSONL(lines...)), 1)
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
		t, legacyDB, writeCodexTranscriptRoot(t, uuid, transcript), 0,
	)
	syncCodexParityEngine(
		t, stagedDB, writeCodexTranscriptRoot(t, uuid, transcript), 1,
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
				parser.AgentCodex: {writeCodexTranscriptRoot(t, uuid, transcript)},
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

// assertCodexStagedParity runs one transcript through the collecting and
// staging parse paths and asserts the parser projections and stored DB
// projections agree field by field. It is shared by the deterministic
// parity test and the perturbation table so every variant gets the full
// dual-path comparison.
func assertCodexStagedParity(t *testing.T, uuid, content string) {
	t.Helper()

	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg := parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	}
	provider, ok := parser.NewProvider(parser.AgentCodex, cfg)
	require.True(t, ok)
	source, found, err := provider.FindSource(
		t.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(t, err)
	require.True(t, found)

	// Legacy collecting parse.
	legacySink := parser.NewCodexCollectingSink(0)
	legacySess, legacyMsgs, legacyCursor, legacyHash, legacyAnchor, legacyRetry, err := parser.ParseCodexSessionStreaming(t.Context(), cfg, source, legacySink)
	require.NoError(t, err)
	require.NotNil(t, legacySess)

	// Staging parse.
	stagedSink, err := newCodexStagingSink(t.Context(), "", map[string]bool{})
	require.NoError(t, err)
	defer func() { require.NoError(t, stagedSink.Close()) }()
	stagedSess, stagedMsgs, stagedCursor, stagedHash, stagedAnchor, stagedRetry, err := parser.ParseCodexSessionStreaming(t.Context(), cfg, source, stagedSink)
	require.NoError(t, err)
	require.NotNil(t, stagedSess)

	// Parser-level parity: metadata, cursor, hash state, anchor digest.
	assert.Equal(t, legacyCursor, stagedCursor)
	assert.Equal(t, legacyHash, stagedHash)
	assert.Equal(t, legacyAnchor, stagedAnchor)
	assert.Equal(t, legacyRetry, stagedRetry)
	assert.Equal(t, legacySess.ID, stagedSess.ID)
	assert.Equal(t, legacySess.MessageCount, stagedSess.MessageCount)
	require.Len(t, stagedMsgs, len(legacyMsgs))
	for i := range legacyMsgs {
		assert.Equal(t, legacyMsgs[i].Role, stagedMsgs[i].Role)
		assert.Equal(t, legacyMsgs[i].Content, stagedMsgs[i].Content)
		assert.Equal(t, legacyMsgs[i].HasToolUse, stagedMsgs[i].HasToolUse)
		assert.Equal(t, legacyMsgs[i].ContextTokens,
			stagedMsgs[i].ContextTokens)
		require.Len(t, stagedMsgs[i].ToolCalls,
			len(legacyMsgs[i].ToolCalls))
		for j := range legacyMsgs[i].ToolCalls {
			lc, sc := legacyMsgs[i].ToolCalls[j],
				stagedMsgs[i].ToolCalls[j]
			assert.Equal(t, lc.ToolUseID, sc.ToolUseID)
			assert.Equal(t, lc.Category, sc.Category)
			require.Len(t, sc.ResultEvents, len(lc.ResultEvents))
			for k := range lc.ResultEvents {
				le, se := lc.ResultEvents[k], sc.ResultEvents[k]
				assert.Equal(t, le.AgentID, se.AgentID)
				assert.Equal(t, le.Status, se.Status)
				assert.Equal(t, le.Source, se.Source)
				assert.NotEqual(t, le.Content, se.Content,
					"staged events carry placeholders, never content")
			}
		}
	}

	// Database projections.
	dbLegacy := openTestDB(t)
	dbStaged := openTestDB(t)
	writeSessionRow := func(database *db.DB, sess *parser.ParsedSession) db.Session {
		var started *string
		if !sess.StartedAt.IsZero() {
			s := sess.StartedAt.Format(time.RFC3339Nano)
			started = &s
		}
		row := db.Session{
			ID:               sess.ID,
			Project:          sess.Project,
			Machine:          sess.Machine,
			Agent:            string(sess.Agent),
			FirstMessage:     &sess.FirstMessage,
			StartedAt:        started,
			MessageCount:     sess.MessageCount,
			UserMessageCount: sess.UserMessageCount,
			IsAutomated:      false,
		}
		require.NoError(t, database.UpsertSession(t.Context(), row))
		return row
	}
	rowL := writeSessionRow(dbLegacy, legacySess)
	rowS := writeSessionRow(dbStaged, stagedSess)

	legacyDBMsgs := toDBMessages(pendingWrite{
		sess: *legacySess, msgs: legacyMsgs,
	}, nil)
	stagedDBMsgs := toDBMessages(pendingWrite{
		sess: *stagedSess, msgs: stagedMsgs,
	}, nil)

	updateL, findingsL := computeSignalsAndSecrets(rowL, legacyDBMsgs)
	require.NoError(t, dbLegacy.ReplaceSessionContent(t.Context(),
		rowL.ID, legacyDBMsgs, updateL, findingsL,
	))

	positions := stagedToolCallPositions(stagedDBMsgs)
	// The publish transaction resolves each summary once and runs this
	// closure before commit, so the content-failure-aware signals and
	// findings persist atomically with the rows they describe.
	require.NoError(t, dbStaged.ReplaceSessionContentStaged(
		t.Context(), rowS.ID, stagedDBMsgs, stagedSink,
		map[string]bool{},
		func(verdicts map[string]db.StagedToolVerdict) (
			db.SessionSignalUpdate, []db.SecretFinding, error,
		) {
			update, findings := computeSignalsAndSecretsWithContentFailures(
				rowS, stagedDBMsgs, verdicts,
			)
			combined := append(
				append([]db.SecretFinding(nil), findings...),
				stagedSink.Findings(rowS.ID, positions)...,
			)
			update.SecretLeakCount = definiteFindingCount(combined)
			return update, combined, nil
		},
	))

	msgsL, err := dbLegacy.GetAllMessages(t.Context(), rowL.ID)
	require.NoError(t, err)
	msgsS, err := dbStaged.GetAllMessages(t.Context(), rowS.ID)
	require.NoError(t, err)
	require.Len(t, msgsS, len(msgsL))
	for i := range msgsL {
		require.Equal(t, msgsL[i].Ordinal, msgsS[i].Ordinal)
		assert.Equal(t, msgsL[i].Role, msgsS[i].Role)
		assert.Equal(t, msgsL[i].Content, msgsS[i].Content)
		assert.Equal(t, msgsL[i].HasToolUse, msgsS[i].HasToolUse)
		assert.Equal(t, msgsL[i].ContextTokens, msgsS[i].ContextTokens)
		assert.Equal(t, msgsL[i].OutputTokens, msgsS[i].OutputTokens)
		require.Len(t, msgsS[i].ToolCalls, len(msgsL[i].ToolCalls))
		for j := range msgsL[i].ToolCalls {
			lc, sc := msgsL[i].ToolCalls[j], msgsS[i].ToolCalls[j]
			assert.Equal(t, lc.ToolUseID, sc.ToolUseID)
			assert.Equal(t, lc.Category, sc.Category)
			assert.Equal(t, lc.InputJSON, sc.InputJSON)
			assert.Equal(t, lc.ResultContent, sc.ResultContent,
				"summaries must match byte for byte")
			assert.Equal(t, lc.ResultContentLength, sc.ResultContentLength)
			assert.Equal(t, lc.ObservedOutcome, sc.ObservedOutcome)
			assert.Equal(t, lc.ObservedRepeat, sc.ObservedRepeat)
			assert.Equal(t, lc.SequenceEnding, sc.SequenceEnding)
			require.Len(t, sc.ResultEvents, len(lc.ResultEvents))
			for k := range lc.ResultEvents {
				le, se := lc.ResultEvents[k], sc.ResultEvents[k]
				assert.Equal(t, le.ToolUseID, se.ToolUseID)
				assert.Equal(t, le.AgentID, se.AgentID)
				assert.Equal(t, le.Source, se.Source)
				assert.Equal(t, le.Status, se.Status)
				assert.Equal(t, le.Content, se.Content)
				assert.Equal(t, le.ContentLength, se.ContentLength)
				assert.Equal(t, le.EventIndex, se.EventIndex)
			}
		}
	}

	// Findings parity.
	findingsStored, err := dbStaged.SessionSecretFindings(
		t.Context(), rowS.ID,
	)
	require.NoError(t, err)
	findingsLegacy, err := dbLegacy.SessionSecretFindings(
		t.Context(), rowL.ID,
	)
	require.NoError(t, err)
	sortFindings(findingsLegacy)
	sortFindings(findingsStored)
	require.Len(t, findingsStored, len(findingsLegacy))
	for i := range findingsLegacy {
		assert.Equal(t, findingsLegacy[i].RuleName,
			findingsStored[i].RuleName)
		assert.Equal(t, findingsLegacy[i].LocationKind,
			findingsStored[i].LocationKind)
		assert.Equal(t, findingsLegacy[i].MessageOrdinal,
			findingsStored[i].MessageOrdinal)
		assert.Equal(t, findingsLegacy[i].CallIndex,
			findingsStored[i].CallIndex)
		assert.Equal(t, findingsLegacy[i].EventIndex,
			findingsStored[i].EventIndex)
		assert.Equal(t, findingsLegacy[i].MatchStart,
			findingsStored[i].MatchStart)
	}

	assert.Equal(t, updateL.ToolObservations, computeSignalsFromMessages(rowS, msgsS).ToolObservations)

	// Signals parity: call_b fails by event status (kept in the staged
	// model) and call_c by content heuristics (folded in through the
	// streaming reducer), so both classification paths must agree.
	sessL, err := dbLegacy.GetSessionFull(t.Context(), rowL.ID)
	require.NoError(t, err)
	sessS, err := dbStaged.GetSessionFull(t.Context(), rowS.ID)
	require.NoError(t, err)
	assert.Equal(t, sessL.ToolFailureSignalCount,
		sessS.ToolFailureSignalCount)
	assert.Equal(t, sessL.ConsecutiveFailureMax,
		sessS.ConsecutiveFailureMax)
	assert.Equal(t, sessL.FinalFailureStreak, sessS.FinalFailureStreak)
	assert.Equal(t, sessL.SecretLeakCount, sessS.SecretLeakCount)
}

// TestCodexStagedBlockedCategorySignalParity pins the blocked-category
// parity: a blocked Bash call whose status-less output contains a failure
// marker must not be classified as a content failure. The legacy path
// blanks the summary before computing signals, so the staged summary
// resolver must evaluate its verdict against empty content too.
func TestCodexStagedBlockedCategorySignalParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b09"
	blocked := map[string]bool{"Bash": true}
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "run it", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_a", nil, "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a", "command not found", "2024-01-01T10:00:03Z",
		),
	)

	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg := parser.ProviderConfig{Roots: []string{root}, Machine: "local"}
	provider, ok := parser.NewProvider(parser.AgentCodex, cfg)
	require.True(t, ok)
	source, found, err := provider.FindSource(
		t.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(t, err)
	require.True(t, found)

	// Legacy collecting parse: the blocked map blanks Bash content, so the
	// status-less "command not found" output is not a content failure.
	legacySink := parser.NewCodexCollectingSink(0)
	legacySess, legacyMsgs, _, _, _, _, err := parser.ParseCodexSessionStreaming(t.Context(), cfg, source, legacySink)
	require.NoError(t, err)
	require.NotNil(t, legacySess)
	legacyDBMsgs := toDBMessages(pendingWrite{
		sess: *legacySess, msgs: legacyMsgs,
	}, blocked)
	legacyUpdate, _ := computeSignalsAndSecrets(
		db.Session{ID: legacySess.ID}, legacyDBMsgs,
	)

	// Staging parse with the same blocked map; resolving summaries records
	// the per-call content-failure verdicts the publish transaction folds.
	stagedSink, err := newCodexStagingSink(t.Context(), "", blocked)
	require.NoError(t, err)
	defer func() { require.NoError(t, stagedSink.Close()) }()
	stagedSess, stagedMsgs, _, _, _, _, err := parser.ParseCodexSessionStreaming(t.Context(), cfg, source, stagedSink)
	require.NoError(t, err)
	require.NotNil(t, stagedSess)
	stagedDBMsgs := toDBMessages(pendingWrite{
		sess: *stagedSess, msgs: stagedMsgs,
	}, blocked)
	for _, m := range stagedDBMsgs {
		for _, tc := range m.ToolCalls {
			if tc.ToolUseID == "" {
				continue
			}
			_, _, err := stagedSink.ResolveSummary(
				t.Context(), tc.ToolUseID,
			)
			require.NoError(t, err)
		}
	}
	stagedUpdate, _ := computeSignalsAndSecretsWithContentFailures(
		db.Session{ID: stagedSess.ID}, stagedDBMsgs,
		stagedSink.ContentFailures(),
	)

	assert.Equal(t, legacyUpdate.ToolFailureSignalCount,
		stagedUpdate.ToolFailureSignalCount,
		"blocked-category failure signals must match the legacy path")
	assert.Zero(t, legacyUpdate.ToolFailureSignalCount,
		"a blocked output with a failure marker must never be a content failure")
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
				root := writeCodexTranscriptRoot(t, uuid, content)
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

func sortFindings(findings []db.SecretFinding) {
	sort.Slice(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		if a.MessageOrdinal != b.MessageOrdinal {
			return a.MessageOrdinal < b.MessageOrdinal
		}
		if a.LocationKind != b.LocationKind {
			return a.LocationKind < b.LocationKind
		}
		if a.MatchStart != b.MatchStart {
			return a.MatchStart < b.MatchStart
		}
		if a.MatchIndex != b.MatchIndex {
			return a.MatchIndex < b.MatchIndex
		}
		return a.RuleName < b.RuleName
	})
}

func TestCodexStagedStableSnapshotCountsMalformedTail(t *testing.T) {
	t.Parallel()
	for _, threshold := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(threshold, 10), func(t *testing.T) {
			t.Parallel()
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d02"
			root := writeCodexTranscriptRoot(t, uuid, testjsonl.JoinJSONL(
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

func TestCodexStagedParseCancellation(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d03"
	fixture := testjsonl.NewSessionBuilder().AddCodexMeta("2026-07-10T07:00:00Z", uuid, "/workspace/project-a", "codex_cli_rs").AddCodexMessage("2026-07-10T07:00:01Z", "user", "run the command")
	for i := range 3000 {
		id := fmt.Sprintf("call_%d", i)
		fixture.AddRaw(testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", id, nil, "2026-07-10T07:00:02Z"))
		fixture.AddRaw(testjsonl.CodexFunctionCallOutputJSON(id, "command finished", "2026-07-10T07:00:03Z"))
	}
	root := writeCodexTranscriptRoot(t, uuid, fixture.String())
	paths, err := filepath.Glob(filepath.Join(root, "2024", "01", "01", "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	info, err := os.Stat(paths[0])
	require.NoError(t, err)
	stage := t.TempDir()
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", Ephemeral: true, StagedCodexParseMinBytes: 1,
		CodexStagingDir: stage, DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				observed <- false
				return
			case <-ticker.C:
				entries, _ := os.ReadDir(stage)
				for _, entry := range entries {
					scratch, err := sql.Open("sqlite3", "file:"+filepath.Join(stage, entry.Name())+"?mode=ro")
					if err != nil {
						continue
					}
					var count int
					err = scratch.QueryRowContext(ctx, "SELECT COUNT(*) FROM stage_events").Scan(&count)
					_ = scratch.Close()
					if err == nil && count > 0 {
						cancel()
						observed <- true
						return
					}
				}
			}
		}
	}()
	result := engine.processFile(ctx, parser.DiscoveredFile{Agent: parser.AgentCodex, Path: paths[0], SourceSize: info.Size()})
	defer result.releaseStaged()
	defer result.retentionLease.Release()
	cancel()
	require.True(t, <-observed, "cancel after the parser stores its first result event")
	require.ErrorIs(t, result.err, context.Canceled)
	entries, err := os.ReadDir(stage)
	require.NoError(t, err)
	assert.Empty(t, entries, "cancellation releases scratch storage")
}

func TestCodexStagingSkillFrontmatterFallbackParity(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b99"

	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/work", "codex_cli_rs", "2026-09-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "inspect nix skill", "2026-09-01T10:00:01Z"),
		// Call 1: grep before cat — resolved via per-session backfill once call 2 parses frontmatter.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep", `{"cmd":"grep usage `+nixPath+`"}`, "2026-09-01T10:00:02Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_grep", "Chunk ID: a\nProcess exited with code 0\nOutput:\n12:usage notes\n", "2026-09-01T10:00:03Z"),
		// Call 2: cat with frontmatter — populates per-session cache for nixPath.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:04Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_cat", "Chunk ID: b\nProcess exited with code 0\nOutput:\n---\nname: nix-deploy\ndescription: deploy\n---\n# Deploy\n", "2026-09-01T10:00:05Z"),
		// Call 3: tail after cat — hits per-session cache immediately.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_tail", `{"cmd":"tail -n 5 `+nixPath+`"}`, "2026-09-01T10:00:06Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_tail", "Chunk ID: c\nProcess exited with code 0\nOutput:\ndone\n", "2026-09-01T10:00:07Z"),
		// Call 4: unresolved shell var recovers from its own frontmatter without entering the path cache.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_dyn_ok", `{"cmd":"cat \"$p/SKILL.md\""}`, "2026-09-01T10:00:08Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_dyn_ok", "Chunk ID: d\nProcess exited with code 0\nOutput:\n---\nname: dynamic-skill\n---\n", "2026-09-01T10:00:09Z"),
		// Call 5: later unresolved shell var without frontmatter stays empty.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_dyn_empty", `{"cmd":"cat \"$p/SKILL.md\""}`, "2026-09-01T10:00:10Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_dyn_empty", "Chunk ID: e\nProcess exited with code 0\nOutput:\nplain output\n", "2026-09-01T10:00:11Z"),
		// Call 6: multi-event call where a later event supersedes earlier frontmatter with non-frontmatter.
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_superseded", `{"cmd":"cat \"$q/SKILL.md\""}`, "2026-09-01T10:00:12Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_superseded", "Chunk ID: f1\nProcess exited with code 0\nOutput:\n---\nname: stale-skill\n---\n", "2026-09-01T10:00:13Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_superseded", "Chunk ID: f2\nProcess exited with code 1\nOutput:\nfailed\n", "2026-09-01T10:00:14Z"),
	)

	root := t.TempDir()
	day := filepath.Join(root, "2026", "09", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl"),
		[]byte(body), 0o644,
	))

	wantSkills := []string{"nix-deploy", "nix-deploy", "nix-deploy", "dynamic-skill", "", ""}
	for _, tc := range []struct {
		name    string
		blocked []string
	}{
		{name: "unblocked"},
		{name: "blocked_bash", blocked: []string{"Bash"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(minBytes int64) []string {
				database := openTestDB(t)
				engine := NewEngine(t.Context(), database, EngineConfig{
					AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
					Machine:                           "local",
					DisableFilesystemProjectDiscovery: true,
					BlockedResultCategories:           tc.blocked,
					StagedCodexParseMinBytes:          minBytes,
					CodexStagingDir:                   t.TempDir(),
				})
				t.Cleanup(engine.Close)
				stats := engine.SyncAll(t.Context(), nil)
				require.Zero(t, stats.Failed)
				require.Equal(t, 1, stats.Synced)

				msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
				require.NoError(t, err)
				var skills []string
				for _, m := range msgs {
					for _, call := range m.ToolCalls {
						skills = append(skills, call.SkillName)
					}
				}
				return skills
			}

			collecting := run(1 << 30) // force collecting path
			staged := run(1)           // force staged streaming path
			assert.Equal(t, wantSkills, collecting, "collecting path")
			assert.Equal(t, wantSkills, staged, "staged path must match collecting path")
		})
	}
}

func TestCodexIncrementalLateToolResultResolvesAndBackfillsSkillName(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122baa"

	chunk1 := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/work", "codex_cli_rs", "2026-09-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "inspect nix skill", "2026-09-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep", `{"cmd":"grep usage `+nixPath+`"}`, "2026-09-01T10:00:02Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_grep", "Chunk ID: a\nProcess exited with code 0\nOutput:\n12:usage notes\n", "2026-09-01T10:00:03Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:04Z"),
	)
	chunk2 := testjsonl.CodexFunctionCallOutputJSON(
		"call_cat",
		"Chunk ID: b\nProcess exited with code 0\nOutput:\n---\nname: nix-deploy\n---\n",
		"2026-09-01T10:00:05Z",
	) + "\n"

	for _, tc := range []struct {
		name    string
		blocked []string
	}{
		{name: "unblocked"},
		{name: "blocked_bash", blocked: []string{"Bash"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			day := filepath.Join(root, "2026", "09", "01")
			require.NoError(t, os.MkdirAll(day, 0o755))
			path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
				Machine:                           "local",
				DisableFilesystemProjectDiscovery: true,
				BlockedResultCategories:           tc.blocked,
			})
			t.Cleanup(engine.Close)

			stats := engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)

			// Append late tool output in a second sync batch.
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(chunk2)
			require.NoError(t, err)
			require.NoError(t, f.Close())

			stats = engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, 1, stats.Synced)

			msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
			require.NoError(t, err)
			var skills []string
			for _, m := range msgs {
				for _, call := range m.ToolCalls {
					skills = append(skills, call.SkillName)
				}
			}
			assert.Equal(t, []string{"nix-deploy", "nix-deploy"}, skills)
		})
	}
}

func TestCodexStagedSkillFallbackWithOrdinalCompactionCachePrecedenceAndCwd(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	nixCwd := "/nix/store/2wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md"
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122cab"
	const childID = "019df406-3bd3-7343-b3d8-f8d5996c428b"

	notification := "<subagent_notification>\n" +
		`{"agent_path":"` + childID + `","status":{"completed":"done"}}` + "\n" +
		"</subagent_notification>"
	spawnEnd := `{"timestamp":"2026-09-01T10:00:03Z","type":"event_msg","payload":{"type":"collab_agent_spawn_end","call_id":"call_spawn","sender_thread_id":"parent","new_thread_id":"` + childID + `","new_agent_nickname":"Helper","new_agent_role":"explorer","status":"pending_init"}}`

	// Notification reserves an ordinal before wait_agent claims it, so Finalize
	// compacts ordinals for all later tool calls. Also exercises:
	// - cache-hit precedence (call_cat1 sets "alpha" before call_cat2's "beta")
	// - session cwd cache sharing (relative cat SKILL.md + absolute grep <nixCwd>/SKILL.md)
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, nixCwd, "codex_cli_rs", "2026-09-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "inspect skills", "2026-09-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", `{"agent_type":"explorer","message":"check"}`, "2026-09-01T10:00:02Z"),
		spawnEnd,
		testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Helper"}`, "2026-09-01T10:00:04Z"),
		testjsonl.CodexMsgJSON("user", notification, "2026-09-01T10:00:05Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "call_wait", `{"targets":["`+childID+`"],"timeout_ms":10000}`, "2026-09-01T10:00:06Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep_nix", `{"cmd":"grep usage `+nixPath+`"}`, "2026-09-01T10:00:07Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_grep_nix", "Process exited with code 0\nOutput:\n12:usage\n", "2026-09-01T10:00:08Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat1", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:09Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_cat1", "Process exited with code 0\nOutput:\n---\nname: alpha\n---\n", "2026-09-01T10:00:10Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat2", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:11Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_cat2", "Process exited with code 0\nOutput:\n---\nname: beta\n---\n", "2026-09-01T10:00:12Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep_rel", `{"cmd":"grep usage `+nixCwd+`/SKILL.md"}`, "2026-09-01T10:00:13Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_grep_rel", "Process exited with code 0\nOutput:\n5:usage\n", "2026-09-01T10:00:14Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat_rel", `{"cmd":"cat SKILL.md"}`, "2026-09-01T10:00:15Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_cat_rel", "Process exited with code 0\nOutput:\n---\nname: cwd-skill\n---\n", "2026-09-01T10:00:16Z"),
	)

	run := func(minBytes int64) []string {
		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:                           "local",
			StagedCodexParseMinBytes:          minBytes,
			DisableFilesystemProjectDiscovery: true,
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
			}
		}
		return skills
	}

	want := []string{"", "", "alpha", "alpha", "alpha", "cwd-skill", "cwd-skill"}
	assert.Equal(t, want, run(1<<30), "collecting path")
	assert.Equal(t, want, run(1), "staged path must match collecting path")
}

func TestCodexIncrementalSkillFallbackEdgeCases(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"

	t.Run("archive_content transcripts resolves late Nix skill without storing payloads", func(t *testing.T) {
		const uuid = "019eb791-cf7d-75c1-8439-9ed74c122cac"
		chunk1 := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(uuid, "/work", "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "inspect nix skill", "2026-09-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep", `{"cmd":"grep usage `+nixPath+`"}`, "2026-09-01T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_grep", "Process exited with code 0\nOutput:\n12:usage\n", "2026-09-01T10:00:03Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:04Z"),
		)
		chunk2 := testjsonl.CodexFunctionCallOutputJSON(
			"call_cat",
			"Process exited with code 0\nOutput:\n---\nname: transcripts-nix\n---\n",
			"2026-09-01T10:00:05Z",
		) + "\n"

		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		database.SetArchiveContent(config.ArchiveContentTranscripts)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:                           "local",
			ArchiveContent:                    config.ArchiveContentTranscripts,
			DisableFilesystemProjectDiscovery: true,
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
				assert.Empty(t, call.InputJSON, "transcripts archive must omit input_json")
				assert.Empty(t, call.ResultContent, "transcripts archive must omit result_content")
			}
		}
		assert.Equal(t, []string{"transcripts-nix", "transcripts-nix"}, skills)
	})

	t.Run("late superseding non-frontmatter event clears provisional fallback but keeps static folder name", func(t *testing.T) {
		const uuid = "019eb791-cf7d-75c1-8439-9ed74c122cad"
		chunk1 := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(uuid, "/work", "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "read skills", "2026-09-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_nix", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_nix", "Process exited with code 0\nOutput:\n---\nname: provisional\n---\n", "2026-09-01T10:00:03Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_named", `{"cmd":"cat /skills/static-skill/SKILL.md"}`, "2026-09-01T10:00:04Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_named", "Process exited with code 0\nOutput:\nbody\n", "2026-09-01T10:00:05Z"),
		)
		chunk2 := testjsonl.JoinJSONL(
			testjsonl.CodexFunctionCallOutputJSON("call_nix", "Process exited with code 1\nOutput:\nerror\n", "2026-09-01T10:00:06Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_named", "Process exited with code 1\nOutput:\nerror\n", "2026-09-01T10:00:07Z"),
		)

		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:                           "local",
			DisableFilesystemProjectDiscovery: true,
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
			}
		}
		assert.Equal(t, []string{"", "static-skill"}, skills)
	})

	t.Run("incremental relative and absolute SKILL.md calls share session cwd cache", func(t *testing.T) {
		const uuid = "019eb791-cf7d-75c1-8439-9ed74c122cae"
		nixCwd := "/nix/store/2wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md"
		chunk1 := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(uuid, nixCwd, "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "inspect relative skill", "2026-09-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_grep", `{"cmd":"grep usage `+nixCwd+`/SKILL.md"}`, "2026-09-01T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_grep", "Process exited with code 0\nOutput:\n12:usage\n", "2026-09-01T10:00:03Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_cat", `{"cmd":"cat SKILL.md"}`, "2026-09-01T10:00:04Z"),
		)
		chunk2 := testjsonl.CodexFunctionCallOutputJSON(
			"call_cat",
			"Process exited with code 0\nOutput:\n---\nname: repo-root-skill\n---\n",
			"2026-09-01T10:00:05Z",
		) + "\n"

		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:                           "local",
			DisableFilesystemProjectDiscovery: true,
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
			}
		}
		assert.Equal(t, []string{"repo-root-skill", "repo-root-skill"}, skills)
	})
}

func TestClaudeIncrementalLateToolResultBackfillsEarlierGrepSkillName(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	const sessionID = "claude-late-nix-skill"

	chunk1 := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-09-01T10:00:00Z","uuid":"u1","sessionId":"`+sessionID+`","cwd":"/work","message":{"role":"user","content":"inspect nix skill"}}`,
		`{"type":"assistant","timestamp":"2026-09-01T10:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"`+sessionID+`","cwd":"/work","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu_grep","name":"Bash","input":{"command":"grep usage `+nixPath+`"}}]}}`,
		`{"type":"user","timestamp":"2026-09-01T10:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"`+sessionID+`","cwd":"/work","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_grep","content":"12:usage"}]}}`,
		`{"type":"assistant","timestamp":"2026-09-01T10:00:03Z","uuid":"a2","parentUuid":"u2","sessionId":"`+sessionID+`","cwd":"/work","message":{"id":"m2","role":"assistant","content":[{"type":"tool_use","id":"tu_cat","name":"Bash","input":{"command":"cat `+nixPath+`"}}]}}`,
	)
	chunk2 := `{"type":"user","timestamp":"2026-09-01T10:00:04Z","uuid":"u3","parentUuid":"a2","sessionId":"` + sessionID + `","cwd":"/work","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_cat","content":"---\nname: claude-late-nix\n---\n"}]}}` + "\n"

	root := t.TempDir()
	projDir := filepath.Join(root, "-work")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	path := filepath.Join(projDir, sessionID+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:                           "local",
		DisableFilesystemProjectDiscovery: true,
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(chunk2)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	var skills []string
	for _, m := range msgs {
		for _, call := range m.ToolCalls {
			skills = append(skills, call.SkillName)
		}
	}
	assert.Equal(t, []string{"claude-late-nix", "claude-late-nix"}, skills)
}

func TestIncrementalSkillFallbackMatchesFullParseAcrossBatches(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"

	t.Run("superseding sole naming result clears dependent grep while preserving variable-root and disk-resolved names", func(t *testing.T) {
		const sessionID = "claude-supersede-parity"
		localDir := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(localDir, "SKILL.md"),
			[]byte("---\nname: disk-skill\n---\n"),
			0o644,
		))

		chunk1 := testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2026-09-01T10:00:00Z","uuid":"u1","sessionId":"`+sessionID+`","cwd":`+strconv.Quote(localDir)+`,"message":{"role":"user","content":"check skills"}}`,
			`{"type":"assistant","timestamp":"2026-09-01T10:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"`+sessionID+`","cwd":`+strconv.Quote(localDir)+`,"message":{"id":"m1","role":"assistant","content":[`+
				`{"type":"tool_use","id":"tu_grep","name":"Bash","input":{"command":"grep usage `+nixPath+`"}},`+
				`{"type":"tool_use","id":"tu_nix","name":"Bash","input":{"command":"cat `+nixPath+`"}},`+
				`{"type":"tool_use","id":"tu_varroot","name":"Bash","input":{"command":"cat \"$HOME/.claude/skills/foo/SKILL.md\""}},`+
				`{"type":"tool_use","id":"tu_disk","name":"Bash","input":{"command":`+strconv.Quote("cat "+filepath.ToSlash(filepath.Join(localDir, "SKILL.md")))+`}}`+
				`]}}`,
			`{"type":"user","timestamp":"2026-09-01T10:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"`+sessionID+`","cwd":`+strconv.Quote(localDir)+`,"message":{"role":"user","content":[`+
				`{"type":"tool_result","tool_use_id":"tu_grep","content":"12:usage"},`+
				`{"type":"tool_result","tool_use_id":"tu_nix","content":"---\nname: provisional\n---\n"},`+
				`{"type":"tool_result","tool_use_id":"tu_varroot","content":"ok"},`+
				`{"type":"tool_result","tool_use_id":"tu_disk","content":"ok"}`+
				`]}}`,
		)
		chunk2 := testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2026-09-01T10:00:03Z","uuid":"u3","parentUuid":"u2","sessionId":"` + sessionID + `","cwd":` + strconv.Quote(localDir) + `,"message":{"role":"user","content":[` +
				`{"type":"tool_result","tool_use_id":"tu_nix","is_error":true,"content":"failed"},` +
				`{"type":"tool_result","tool_use_id":"tu_varroot","is_error":true,"content":"failed"},` +
				`{"type":"tool_result","tool_use_id":"tu_disk","is_error":true,"content":"failed"}` +
				`]}}`,
		)

		root := t.TempDir()
		projDir := filepath.Join(root, "-work")
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		path := filepath.Join(projDir, sessionID+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
			}
		}
		assert.Equal(t, []string{"", "", "foo", "disk-skill"}, skills)
	})

	t.Run("split syncs reading the same Nix path keep first-seen cache precedence", func(t *testing.T) {
		const uuid = "019eb791-cf7d-75c1-8439-9ed74c122caf"
		chunk1 := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(uuid, "/work", "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "read nix skill", "2026-09-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_1", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_1", "Process exited with code 0\nOutput:\n---\nname: alpha\n---\n", "2026-09-01T10:00:03Z"),
		)
		chunk2 := testjsonl.JoinJSONL(
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_2", `{"cmd":"cat `+nixPath+`"}`, "2026-09-01T10:00:04Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_2", "Process exited with code 0\nOutput:\n---\nname: beta\n---\n", "2026-09-01T10:00:05Z"),
		)

		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs:                         map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:                           "local",
			DisableFilesystemProjectDiscovery: true,
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		var skills []string
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				skills = append(skills, call.SkillName)
			}
		}
		assert.Equal(t, []string{"alpha", "alpha"}, skills)
	})

	t.Run("local on-disk bare cat SKILL.md keeps disk frontmatter name after superseding error", func(t *testing.T) {
		const uuid = "019eb791-cf7d-75c1-8439-9ed74c122cb0"
		localDir := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(localDir, "SKILL.md"),
			[]byte("---\nname: local-disk-skill\n---\n"),
			0o644,
		))
		chunk1 := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(uuid, localDir, "codex_cli_rs", "2026-09-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "read bare skill", "2026-09-01T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call_bare", `{"cmd":"cat SKILL.md"}`, "2026-09-01T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_bare", "Process exited with code 0\nOutput:\n---\nname: local-disk-skill\n---\n", "2026-09-01T10:00:03Z"),
		)
		chunk2 := testjsonl.CodexFunctionCallOutputJSON("call_bare", "Process exited with code 1\nOutput:\nfailed\n", "2026-09-01T10:00:04Z") + "\n"

		root := t.TempDir()
		day := filepath.Join(root, "2026", "09", "01")
		require.NoError(t, os.MkdirAll(day, 0o755))
		path := filepath.Join(day, "rollout-2026-09-01T10-00-00-"+uuid+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(chunk1), 0o644))

		database := openTestDB(t)
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(chunk2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		stats := engine.SyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.Equal(t, 1, stats.Synced)

		msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "local-disk-skill", msgs[1].ToolCalls[0].SkillName)
	})
}
