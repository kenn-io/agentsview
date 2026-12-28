package syncfixture

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/dbtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type compressedRolloutLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *compressedRolloutLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *compressedRolloutLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// CaptureCompressedRolloutLog sends the standard logger to a buffer until the test ends.
func CaptureCompressedRolloutLog(t *testing.T) *compressedRolloutLog {
	t.Helper()
	buf := &compressedRolloutLog{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

const PaginationThread = "11111111-1111-4111-8111-111111111111"

var PaginationRollouts = []string{
	PaginationThread,
	"22222222-2222-4222-8222-222222222222",
	"33333333-3333-4333-8333-333333333333",
	"44444444-4444-4444-8444-444444444444",
	"55555555-5555-4555-8555-555555555555",
}

func CodexUserEntryJSON(timestamp, text string) string {
	return `{"type":"response_item","timestamp":"` + timestamp +
		`","payload":{"type":"message","role":"user","content":` +
		`[{"type":"input_text","text":"` + text + `"}]}}`
}

func CodexAssistantEntryJSON(timestamp, text string) string {
	return fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}}`, timestamp, text)
}

func CodexTokenCountJSON(timestamp string, input, output int) string {
	return fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":%d}}}}`, timestamp, input, output)
}

// WriteCodexRollout writes one rollout file into the dated Codex layout and
// returns its path.
func WriteCodexRollout(t *testing.T, root, day, name, content string) string {
	t.Helper()
	dir := filepath.Join(root, "2026", "09", day)
	require.NoError(t, os.MkdirAll(dir, 0o755), "mkdir codex day dir")
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600), "write rollout")
	return path
}

// CodexRevertMeta returns a page session_meta; an empty base omits history_base.
func CodexRevertMeta(timestamp, base string, ordinal int) string {
	return codexRevertMetaFor(PaginationThread, timestamp, base, ordinal)
}

// codexRevertMetaFor writes the header as id. The current shape passes the
// thread id; the older Codex Desktop shape passes the page's own rollout id
// while session_id still names the thread.
func codexRevertMetaFor(id, timestamp, base string, ordinal int) string {
	extra := map[string]any{"session_id": PaginationThread, "history_mode": "paginated"}
	if base != "" {
		extra["history_base"] = map[string]any{"thread_id": base, "end_ordinal_exclusive": ordinal}
	}
	return testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work/project", "codex_cli_rs", timestamp, extra)
}

func WriteCodexUsagePage(t *testing.T, root string, page int, crossDay, previousRollout bool) string {
	t.Helper()
	return WriteCodexUsagePageAs(t, root, page, crossDay, previousRollout, false)
}

func WriteCodexUsagePageAs(t *testing.T, root string, page int, crossDay, previousRollout, legacy bool) string {
	t.Helper()
	headerID := PaginationThread
	if legacy && page > 0 {
		headerID = PaginationRollouts[page]
	}
	day := 24 + page
	timestamp := fmt.Sprintf("2026-09-%02dT04:00:00Z", day)
	base := ""
	if page > 0 {
		base = PaginationThread
		if previousRollout {
			base = PaginationRollouts[page-1]
		}
	}
	identity := PaginationThread
	if page > 0 {
		identity += "_" + PaginationRollouts[page]
	}
	dirDay := "24"
	if crossDay {
		dirDay = fmt.Sprintf("%02d", day)
	}
	return WriteCodexRollout(t, root, dirDay,
		fmt.Sprintf("rollout-2026-09-%02dT12-00-00-%s.jsonl", day, identity),
		testjsonl.JoinJSONL(
			codexRevertMetaFor(headerID, timestamp, base, page*5),
			fmt.Sprintf(`{"type":"turn_context","timestamp":%q,"payload":{"model":"gpt-5","turn_id":"turn-%d"}}`, timestamp, page),
			CodexUserEntryJSON(timestamp, fmt.Sprintf("Request %d", page)),
			CodexAssistantEntryJSON(timestamp, fmt.Sprintf("Response %d", page)),
			CodexTokenCountJSON(timestamp, (page+1)*100, (page+1)*10),
		))
}

func DailyOutputTokens(t *testing.T, database *archivedb.DB) (map[string]int, int) {
	t.Helper()
	usage, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From: "2026-09-24", To: "2026-09-28", Timezone: "Asia/Shanghai",
	})
	require.NoError(t, err)
	got := make(map[string]int)
	for _, day := range usage.Daily {
		got[day.Date] = day.OutputTokens
	}
	return got, usage.Totals.OutputTokens
}

func WriteCodexTranscriptRoot(t *testing.T, uuid, transcript string) string {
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

func CodexParityTranscript(uuid string) string {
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

// AssertCodexStagedParity runs one transcript through the collecting and
// staging parse paths and asserts the parser projections and stored DB
// projections agree field by field. It is shared by the deterministic
// parity test and the perturbation table so every variant gets the full
// dual-path comparison.
func AssertCodexStagedParity(t *testing.T, uuid, content string) {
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
	provider, ok := providers.New(parser.AgentCodex, cfg)
	require.True(t, ok)
	source, found, err := provider.FindSource(
		t.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(t, err)
	require.True(t, found)

	// Legacy collecting parse.
	legacySink := codex.NewCodexCollectingSink(0)
	legacySess, legacyMsgs, legacyCursor, legacyHash, legacyAnchor, legacyRetry, err := codex.ParseCodexSessionStreaming(t.Context(), NewCodexTestProvider(t, cfg), cfg.Machine, source, legacySink)
	require.NoError(t, err)
	require.NotNil(t, legacySess)

	// Staging parse.
	stagedSink, err := sessionwrite.NewCodexStagingSink(t.Context(), "", map[string]bool{})
	require.NoError(t, err)
	defer func() { require.NoError(t, stagedSink.Close()) }()
	stagedSess, stagedMsgs, stagedCursor, stagedHash, stagedAnchor, stagedRetry, err := codex.ParseCodexSessionStreaming(t.Context(), NewCodexTestProvider(t, cfg), cfg.Machine, source, stagedSink)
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
		require.NotNil(t, stagedMsgs)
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
	dbLegacy := dbtest.OpenTestDB(t)
	dbStaged := dbtest.OpenTestDB(t)
	writeSessionRow := func(database *archivedb.DB, sess *parser.ParsedSession) db.Session {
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

	legacyDBMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
		Sess: *legacySess, Msgs: legacyMsgs,
	}, nil)
	stagedDBMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
		Sess: *stagedSess, Msgs: stagedMsgs,
	}, nil)

	updateL, findingsL := sessionwrite.ComputeSignalsAndSecrets(rowL, legacyDBMsgs)
	require.NoError(t, dbLegacy.ReplaceSessionContent(t.Context(),
		rowL.ID, legacyDBMsgs, updateL, findingsL,
	))

	positions := sessionwrite.StagedToolCallPositions(stagedDBMsgs)
	// The publish transaction resolves each summary once and runs this
	// closure before commit, so the content-failure-aware signals and
	// findings persist atomically with the rows they describe.
	require.NoError(t, dbStaged.ReplaceSessionContentStaged(
		t.Context(), rowS.ID, stagedDBMsgs, stagedSink,
		map[string]bool{},
		func(verdicts map[string]db.StagedToolVerdict) (
			db.SessionSignalUpdate, []db.SecretFinding, error,
		) {
			update, findings := sessionwrite.ComputeSignalsAndSecretsWithContentFailures(
				rowS, stagedDBMsgs, verdicts,
			)
			combined := append(
				append([]db.SecretFinding(nil), findings...),
				stagedSink.Findings(rowS.ID, positions)...,
			)
			update.SecretLeakCount = sessionwrite.DefiniteFindingCount(combined)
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
	SortFindings(findingsLegacy)
	SortFindings(findingsStored)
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

	assert.Equal(t, updateL.ToolObservations, sessionwrite.ComputeSignalsFromMessages(rowS, msgsS).ToolObservations)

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

func SortFindings(findings []db.SecretFinding) {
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

// NewCodexTestProvider builds the Codex provider a staged parse reads through.
func NewCodexTestProvider(tb testing.TB, cfg parser.ProviderConfig) parser.Provider {
	tb.Helper()
	provider, ok := providers.New(parser.AgentCodex, cfg)
	require.True(tb, ok)
	return provider
}
