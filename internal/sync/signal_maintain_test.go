package sync

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// signalSnapshot captures the session signal columns for parity
// comparisons between the incremental maintainer and an authoritative
// full recompute.
type signalSnapshot struct {
	ToolFailureSignalCount   int
	ToolRetryCount           int
	EditChurnCount           int
	ConsecutiveFailureMax    int
	Outcome                  string
	OutcomeConfidence        string
	EndedWithRole            string
	FinalFailureStreak       int
	CompactionCount          int
	MidTaskCompactionCount   int
	ContextPressureMax       *float64
	HealthScore              *int
	HealthGrade              *string
	HasToolCalls             bool
	HasContextData           bool
	SecretLeakCount          int
	QualitySignalVersion     int
	ShortPromptCount         int
	UnstructuredStart        bool
	MissingSuccessCriteria   int
	MissingVerificationCount int
	DuplicatePromptCount     int
	NoCodeContextCount       int
	RunawayToolLoopCount     int
}

func snapshotSessionSignals(s *db.Session) signalSnapshot {
	return signalSnapshot{
		ToolFailureSignalCount:   s.ToolFailureSignalCount,
		ToolRetryCount:           s.ToolRetryCount,
		EditChurnCount:           s.EditChurnCount,
		ConsecutiveFailureMax:    s.ConsecutiveFailureMax,
		Outcome:                  s.Outcome,
		OutcomeConfidence:        s.OutcomeConfidence,
		EndedWithRole:            s.EndedWithRole,
		FinalFailureStreak:       s.FinalFailureStreak,
		CompactionCount:          s.CompactionCount,
		MidTaskCompactionCount:   s.MidTaskCompactionCount,
		ContextPressureMax:       s.ContextPressureMax,
		HealthScore:              s.HealthScore,
		HealthGrade:              s.HealthGrade,
		HasToolCalls:             s.HasToolCalls,
		HasContextData:           s.HasContextData,
		SecretLeakCount:          s.SecretLeakCount,
		QualitySignalVersion:     s.QualitySignalVersion,
		ShortPromptCount:         s.ShortPromptCount,
		UnstructuredStart:        s.UnstructuredStart,
		MissingSuccessCriteria:   s.MissingSuccessCriteriaCount,
		MissingVerificationCount: s.MissingVerificationCount,
		DuplicatePromptCount:     s.DuplicatePromptCount,
		NoCodeContextCount:       s.NoCodeContextCount,
		RunawayToolLoopCount:     s.RunawayToolLoopCount,
	}
}

const signalMaintainUUID = "019eb791-cf7d-75c1-8439-9ed74c122a01"

// TestIncrementalSignalMaintainerParityWithFullResync drives a Codex
// session through a full sync, an incremental late-tool-output append, and
// an authoritative full reparse, then proves the maintained signal columns
// and secret findings equal the full recompute. It also gates the delta
// path: zero GetAllMessages calls and secret-scan bytes bounded by the
// delta content.
func TestIncrementalSignalMaintainerParityWithFullResync(t *testing.T) {
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+signalMaintainUUID+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			signalMaintainUUID, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
		testjsonl.CodexMsgJSON(
			"assistant", "I will run the command.",
			"2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_0", nil, "2024-01-01T10:00:03Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sessionID := "codex:" + signalMaintainUUID

	// Baseline: the full sync seeded the compact state.
	_, ok, err := database.GetSessionSignalState(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, ok, "full sync must seed the compact signal state")

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_1", nil, "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_0",
			"command not found AKIA7QHWN2DKR4FYPLJM",
			"2024-01-01T10:00:05Z",
		),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	loadsBefore := database.MessagesLoads.Load()
	scanBytesBefore := sessionwrite.SecretScanBytes()
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	engine.FlushSignals()

	// Delta gates: the maintained append must not load unbounded session history,
	// and the secret scan must stay within the delta's own content.
	assert.Equal(t, loadsBefore, database.MessagesLoads.Load(),
		"maintained delta must not call GetAllMessages")
	assert.LessOrEqual(t, sessionwrite.SecretScanBytes()-scanBytesBefore,
		int64(len(appended)),
		"secret scan bytes must not exceed the delta content")

	sess, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.True(t, sess.LastWriteIncremental,
		"the append must take the incremental path")
	require.Equal(t, db.CurrentQualitySignalVersion, sess.QualitySignalVersion,
		"maintenance must keep the signal version current")

	findings, err := database.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.Len(t, findings, 1, "the AWS key in the output must be found")
	assert.Equal(t, "tool_result_event", findings[0].LocationKind)

	assert.Equal(t, 1, sess.ToolFailureSignalCount, "failure detection reads the deduplicated event content")
	incrementalSignals := snapshotSessionSignals(sess)
	observations := func() []db.ToolObservation {
		messages, err := database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		var facts []db.ToolObservation
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				require.NotNil(t, call.ObservedOutcome)
				require.NotNil(t, call.ObservedRepeat)
				facts = append(facts, db.ToolObservation{MessageOrdinal: message.Ordinal, CallIndex: call.CallIndex, Outcome: *call.ObservedOutcome, Repeat: *call.ObservedRepeat, SequenceEnding: call.SequenceEnding})
			}
		}
		return facts
	}
	incrementalObservations := observations()
	// Authoritative rebuild: rewrite the file in place (same size),
	// drop the checkpoint, and bump the mtime so the engine takes the
	// full-parse replacement path.
	rewritten := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			signalMaintainUUID, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "heylo", "2024-01-01T10:00:01Z"),
		testjsonl.CodexMsgJSON(
			"assistant", "I will run the command.",
			"2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_0", nil, "2024-01-01T10:00:03Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_1", nil, "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_0",
			"command not found AKIA7QHWN2DKR4FYPLJM",
			"2024-01-01T10:00:05Z",
		),
	)
	require.Len(t, rewritten, len(initial)+len(appended))
	require.NoError(t, database.DeleteParserCheckpoint(t.Context(), sessionID))
	require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))
	future := time.Now().Add(2 * time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	sess, err = database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.False(t, sess.LastWriteIncremental,
		"the same-size rewrite must take the full replacement path")

	fullFindings, err := database.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	assert.Equal(t, findings, fullFindings,
		"incremental findings must match the authoritative full resync")
	assert.Equal(t, incrementalSignals, snapshotSessionSignals(sess),
		"incremental signals must match the authoritative full resync")
	assert.Equal(t, incrementalObservations, observations(), "per-call observations must match full resync")

	// The full resync reseeds the state; a follow-up append must fold
	// again without a decline.
	appended2 := testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON(
		"call_1", "second result", "2024-01-01T10:00:06Z",
	))
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended2)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	loadsBefore = database.MessagesLoads.Load()
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, loadsBefore, database.MessagesLoads.Load(),
		"post-resync append must fold incrementally")
	sess, err = database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, db.CurrentQualitySignalVersion, sess.QualitySignalVersion)
}

// TestIncrementalSignalMaintainerHandlesCommittedUsageUpdate proves the
// real Codex late-output shape (function_call_output followed by token_count)
// stays on the bounded delta path. The usage belongs to an assistant message
// committed before the checkpoint, so maintenance must fold its token-derived
// state without loading the historical transcript.
func TestIncrementalSignalMaintainerHandlesCommittedUsageUpdate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+signalMaintainUUID+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			signalMaintainUUID, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", "2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "first turn", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON(
			"assistant", "first response", "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:03Z", 1000, 20, 100,
		),
		testjsonl.CodexMsgJSON(
			"user", "run the command", "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_usage", nil,
			"2024-01-01T10:00:05Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_usage", "command complete", "2024-01-01T10:00:06Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:07Z", 500, 30, 50,
		),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	loadsBefore := database.MessagesLoads.Load()
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, loadsBefore, database.MessagesLoads.Load(),
		"late result plus committed usage must not load session history")

	sessionID := "codex:" + signalMaintainUUID
	incrementalSession, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, incrementalSession)
	require.True(t, incrementalSession.LastWriteIncremental)
	require.Equal(t, db.CurrentQualitySignalVersion,
		incrementalSession.QualitySignalVersion)
	require.Equal(t, 1, incrementalSession.CompactionCount,
		"the committed usage update must contribute token-drop compaction state")

	incrementalMessages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	var usageMessage *db.Message
	for i := range incrementalMessages {
		if len(incrementalMessages[i].ToolCalls) > 0 &&
			incrementalMessages[i].ToolCalls[0].ToolUseID == "call_usage" {
			usageMessage = &incrementalMessages[i]
			break
		}
	}
	require.NotNil(t, usageMessage)
	require.True(t, usageMessage.HasContextTokens)
	require.Equal(t, 500, usageMessage.ContextTokens)

	// A fresh authoritative import of the complete file must produce the
	// same observable signal state and message token metadata.
	fullDatabase := openTestDB(t)
	fullEngine := NewEngine(t.Context(), fullDatabase, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(fullEngine.Close)
	require.Equal(t, 1, fullEngine.SyncAll(t.Context(), nil).Synced)
	fullSession, err := fullDatabase.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, fullSession)
	require.Equal(t, snapshotSessionSignals(fullSession),
		snapshotSessionSignals(incrementalSession))
	fullMessages, err := fullDatabase.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, fullMessages, incrementalMessages)
}

// TestIncrementalSignalMaintainerDeclinesForUserMessage verifies the
// fallback contract: a delta carrying a user message is not folded — the
// debounced full recompute runs (loading history) and keeps signals
// current.
func TestIncrementalSignalMaintainerDeclinesForUserMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+signalMaintainUUID+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			signalMaintainUUID, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sessionID := "codex:" + signalMaintainUUID

	appended := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
		"user", "please fix the failing test", "2024-01-01T10:00:02Z",
	))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	loadsBefore := database.MessagesLoads.Load()
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, loadsBefore, database.MessagesLoads.Load())
	engine.FlushSignals()
	assert.Greater(t, database.MessagesLoads.Load(), loadsBefore,
		"a user-message delta must fall back to the full recompute")
	sess, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, db.CurrentQualitySignalVersion, sess.QualitySignalVersion,
		"the fallback recompute must keep the signal version current")
	require.Equal(t, 2, sess.MessageCount)
}

func TestFullSignalRecomputeRetriesWhenTranscriptRevisionChanges(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d77"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "start", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON(
			"assistant", "old answer", "2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	sessionID := "codex:" + uuid
	hookCalls := 0
	_, err := engine.writer.RecomputeSignalsFromDBWithHook(
		t.Context(), sessionID,
		func(attempt int) {
			hookCalls++
			if attempt != 0 {
				return
			}
			appended := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
				"assistant", "new answer", "2024-01-01T10:00:03Z",
			))
			f, openErr := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, openErr)
			_, writeErr := f.WriteString(appended)
			require.NoError(t, writeErr)
			require.NoError(t, f.Close())
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		},
	)
	require.NoError(t, err)
	require.GreaterOrEqual(t, hookCalls, 2,
		"a changed revision must force a fresh snapshot attempt")

	sess, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.TranscriptRevision)
	stored, ok, err := database.GetSessionSignalState(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, *sess.TranscriptRevision, stored.TranscriptRevision)

	var state signals.IncrementalState
	require.NoError(t, state.UnmarshalBinary(stored.State))
	require.Equal(t, "new answer", state.LastContent,
		"the current revision must never be stamped onto the stale snapshot")
}

func TestFullSignalRecomputeRetriesWhenMetadataChanges(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d88"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "start", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON(
			"assistant", "answer", "2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	sessionID := "codex:" + uuid
	before, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.TranscriptRevision)
	originalRevision := *before.TranscriptRevision

	hookCalls := 0
	_, err = engine.writer.RecomputeSignalsFromDBWithHook(
		t.Context(), sessionID,
		func(attempt int) {
			hookCalls++
			if attempt != 0 {
				return
			}
			current, loadErr := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, loadErr)
			require.NotNil(t, current)
			endedAt := "2026-08-18T12:00:00Z"
			current.EndedAt = &endedAt
			current.IsAutomated = true
			current.MessageCount = 7
			current.PeakContextTokens = 12345
			current.HasPeakContextTokens = true
			require.NoError(t, database.UpsertSession(t.Context(), *current))
			afterMetadata, loadErr := database.GetSessionFull(
				t.Context(), sessionID,
			)
			require.NoError(t, loadErr)
			require.NotNil(t, afterMetadata)
			require.NotNil(t, afterMetadata.TranscriptRevision)
			require.Equal(t, originalRevision, *afterMetadata.TranscriptRevision,
				"metadata-only update must leave transcript revision unchanged")
		},
	)
	require.NoError(t, err)
	require.GreaterOrEqual(t, hookCalls, 2,
		"metadata-only input changes must force a fresh snapshot attempt")

	after, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.TranscriptRevision)
	require.Equal(t, originalRevision, *after.TranscriptRevision)
	require.Equal(t, 7, after.MessageCount)
	require.True(t, after.IsAutomated)
	require.Equal(t, 12345, after.PeakContextTokens)
	stored, ok, err := database.GetSessionSignalState(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, originalRevision, stored.TranscriptRevision)
}

func TestIncrementalSignalMaintainerExpiredToolPayloads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+signalMaintainUUID+".jsonl")
	const id = "codex:" + signalMaintainUUID
	const ts = "2024-01-01T10:00:00Z"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(signalMaintainUUID, "/workspace/project", "codex_cli_rs", ts),
		testjsonl.CodexMsgJSON("user", "hello", ts),
		testjsonl.CodexMsgJSON("assistant", "Running a check.", ts))
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	d := openTestDB(t)
	d.ToolPayloadRetentionDays = 30
	engine := NewEngine(ctx, d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call", `{"cmd":"make check"}`, ts),
		testjsonl.CodexFunctionCallOutputJSON("call", "command not found AKIA7QHWN2DKR4FYPLJM", ts))
	require.NoError(t, os.WriteFile(path, []byte(initial+appended), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.FlushSignals()
	sess, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.True(t, sess.LastWriteIncremental)
	findings, err := d.SessionSecretFindings(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, findings)
	msgs, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[2].ToolCalls, 1)
	assert.Empty(t, msgs[2].ToolCalls[0].InputJSON)
	assert.Empty(t, msgs[2].ToolCalls[0].ResultContent)
	require.NoError(t, engine.BackfillSignalComputer()(ctx, id))
	rebuilt, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, rebuilt)
	assert.Equal(t, snapshotSessionSignals(rebuilt), snapshotSessionSignals(sess))
}

func TestSignalsAcrossToolExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := openTestDB(t)
	const id = "codex:expiry"
	const rendering = "[Bash]\n$ make check"
	const secret = "AKIA7QHWN2DKR4FYPLJM"
	const resultSecret = "AKIA7QHWN2DKR4FYPLJN"
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: id, Agent: "codex", Project: "example", Machine: "local", MessageCount: 1}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{
		SessionID: id, Role: "assistant", Timestamp: "2024-01-01T10:00:00Z", Content: rendering + "\n" + secret, HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call", ToolName: "Bash", Category: "Bash", Rendering: rendering,
			InputJSON: `{"command":"make check"}`, ResultContent: "output: " + resultSecret,
		}},
	}}))
	engine := NewEngine(ctx, d, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	d.ToolPayloadRetentionDays = 30
	checkOffsets := func(want map[string]string) {
		t.Helper()
		findings, err := d.SessionSecretFindings(ctx, id)
		require.NoError(t, err)
		require.Len(t, findings, len(want))
		got := make(map[string]string)
		for _, f := range findings {
			source, ok, err := d.SecretFindingSource(ctx, f)
			require.NoError(t, err)
			require.True(t, ok)
			require.LessOrEqual(t, f.MatchEnd, len(source))
			got[f.LocationKind] = source[f.MatchStart:f.MatchEnd]
		}
		assert.Equal(t, want, got)
	}
	check := func(want map[string]string) {
		t.Helper()
		require.NoError(t, engine.RecomputeSignals(ctx, id))
		checkOffsets(want)
		summary, err := engine.ScanSecrets(ctx, SecretScanInput{}, nil)
		require.NoError(t, err)
		require.Equal(t, 1, summary.Scanned)
		checkOffsets(want)
	}
	check(map[string]string{"message": secret, "tool_result": resultSecret})
	_, ok, err := d.GetSessionSignalState(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)
	n, err := d.ExpireToolPayloads(ctx, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, ok, err = d.GetSessionSignalState(ctx, id)
	require.NoError(t, err)
	assert.False(t, ok)
	pending, err := d.PendingSignalSessions(ctx, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	require.NoError(t, err)
	assert.Contains(t, pending, id)
	remaining := map[string]string{"message": secret}
	checkOffsets(remaining)
	check(remaining)
}

func TestClaudeAppendSignalsMatchFullRecompute(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	const stamp = "2026-01-01T00:00:00Z"
	const prompt = "Please fix the failing test in src/example.go"
	path := fx.writeClaudeSession(t, "proj", "signals.jsonl", prompt)
	require.Equal(t, 1, fx.engine.SyncAll(ctx, nil).Synced)
	id := fx.sessionIDFor(t, path)

	appendLines := func(lines ...string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = f.WriteString(testjsonl.JoinJSONL(lines...))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.NoError(t, fx.engine.SyncPathsContext(ctx, []string{path}))
	}
	check := func() signalSnapshot {
		t.Helper()
		stored, err := fx.db.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, stored)
		got := snapshotSessionSignals(stored)
		found, err := fx.db.SessionSecretFindings(ctx, id)
		require.NoError(t, err)
		require.NoError(t, fx.engine.RecomputeSignals(ctx, id))
		full, err := fx.db.GetSessionFull(ctx, id)
		require.NoError(t, err)
		want, err := fx.db.SessionSecretFindings(ctx, id)
		require.NoError(t, err)
		require.Equal(t, snapshotSessionSignals(full), got)
		require.Equal(t, want, found)
		return got
	}
	call := func(id, name string) string {
		return testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": id, "name": name, "input": map[string]string{"command": "go test"},
		}}, stamp)
	}
	usage := func(id string, tokens int) string {
		return testjsonl.NewSessionBuilder().AddClaudeAssistantUsage(stamp, "analyzing", testjsonl.ClaudeAssistantUsage{
			MessageID: id, Model: "claude-3-5-sonnet", InputTokens: tokens, OutputTokens: 10,
		}).String()
	}
	loads := fx.db.MessagesLoads.Load()
	appendLines(usage("m1", 10000), usage("m2", 1000), call("first", "Bash"))
	appendLines(testjsonl.ClaudeToolResultUserJSON("first", "command not found AKIA7QHWN2DKR4FYPLJM", stamp))
	fx.engine.FlushSignals()
	require.Equal(t, loads, fx.db.MessagesLoads.Load(), "new calls and late results must use the stored signal state")
	got := check()
	require.Equal(t, 1, got.ToolFailureSignalCount)
	require.Equal(t, 1, got.SecretLeakCount)
	require.Equal(t, 1, got.CompactionCount)

	loads = fx.db.MessagesLoads.Load()
	appendLines(call("read", "Read"), `{"type":"user","isCompactSummary":true,"message":{"content":"summarized"},"timestamp":"2026-01-01T00:00:00Z"}`)
	appendLines(call("second", "Bash"), call("reread", "Read"), testjsonl.ClaudeAssistantJSON("key AKIA9XKQV3ZTN8WMB2RC", stamp))
	fx.engine.FlushSignals()
	require.Equal(t, loads, fx.db.MessagesLoads.Load())
	got = check()
	require.Equal(t, 1, got.CompactionCount)
	require.Equal(t, 1, got.MidTaskCompactionCount)
	require.Equal(t, 2, got.SecretLeakCount)

	appendLines(testjsonl.ClaudeUserJSON(prompt, stamp))
	fx.engine.FlushSignals()
	require.Equal(t, 1, check().DuplicatePromptCount)

	// Rewrite an earlier result in place. A stale seed would keep its finding.
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = bytes.ReplaceAll(data, []byte("AKIA7QHWN2DKR4FYPLJM"), []byte("removed"))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, fx.engine.SyncPathsContext(ctx, []string{path}))
	appendLines(testjsonl.ClaudeAssistantJSON("finished", stamp))
	fx.engine.FlushSignals()
	require.Equal(t, 1, check().SecretLeakCount)
}
