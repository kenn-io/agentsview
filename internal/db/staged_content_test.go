package db_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/parser"
)

func TestStagedToolCallKeyIsSQLiteTextSafeAndUnambiguous(t *testing.T) {
	t.Parallel()
	key := db.StagedToolCallKey("call_a", 0)
	require.NotContains(t, key, "\x00")
	require.True(t, strings.HasPrefix(key, "6:call_a:"))

	keys := map[string]struct{}{
		db.StagedToolCallKey("a", 12):   {},
		db.StagedToolCallKey("a1", 2):   {},
		db.StagedToolCallKey("a:1", 2):  {},
		db.StagedToolCallKey("a", 1):    {},
		db.StagedToolCallKey("a", 2):    {},
		db.StagedToolCallKey("a:1", 20): {},
	}
	require.Len(t, keys, 6)
}

// TestStagedSessionHasStoredMessagesTx pins the fast-path check a cold
// staged import uses to skip both of stagedSessionContentDigestTx's
// full-table scans: a session with no message rows yet must report false,
// and gains true as soon as any message row exists, regardless of whether
// that row carries a tool call.
func TestStagedSessionHasStoredMessagesTx(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")

	tx, err := d.Writer().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	has, err := db.StagedSessionHasStoredMessagesTxForTest(t.Context(), tx, "s1")
	require.NoError(t, err)
	require.False(t, has, "a session with no stored messages must report false")
	require.NoError(t, tx.Rollback())

	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "user", Content: "hi",
	})

	tx, err = d.Writer().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	has, err = db.StagedSessionHasStoredMessagesTxForTest(t.Context(), tx, "s1")
	require.NoError(t, err)
	require.True(t, has, "a session with a stored message must report true")

	has, err = db.StagedSessionHasStoredMessagesTxForTest(t.Context(), tx, "codex:never-synced")
	require.NoError(t, err)
	require.False(t, has, "an unrelated session id must not report true")
	require.NoError(t, tx.Rollback())
}

func TestStagedSessionContentDigestIncludesReasoningEffort(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s-effort", "proj")
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s-effort", Ordinal: 0, Role: "assistant", Content: "answer",
		Model: "model", ReasoningEffort: "high",
	})

	tx, err := d.Writer().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()

	before, err := db.StagedSessionContentDigestTxForTest(t.Context(), tx, "s-effort")
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `
		UPDATE messages SET reasoning_effort = 'medium'
		WHERE session_id = 's-effort' AND ordinal = 0`)
	require.NoError(t, err)
	after, err := db.StagedSessionContentDigestTxForTest(t.Context(), tx, "s-effort")
	require.NoError(t, err)
	require.NotEqual(t, before, after,
		"effort-only staged changes must invalidate the content digest")
}

// TestReplaceSessionContentStagedAttachLifecycle pins the ATTACH/DETACH
// contract: two consecutive staged publishes on the single-connection
// writer pool must both succeed, and after each one the writer connection
// must be free of the codex_staging schema.
func TestReplaceSessionContentStagedAttachLifecycle(t *testing.T) {
	t.Parallel()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "staged.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	sessionID := "codex:test-session"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               sessionID,
		Agent:            "codex",
		Project:          "project",
		Machine:          "local",
		MessageCount:     1,
		UserMessageCount: 1,
	}))

	publish := func(toolUseID, content string) {
		t.Helper()
		staged := coretest.NewScratchStagedResults(t)
		staged.AddEvent(t, toolUseID, content)
		msgs := []db.Message{{
			SessionID:  sessionID,
			Ordinal:    0,
			Role:       "assistant",
			Content:    "running",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: toolUseID,
				ToolName:  "exec_command",
				Category:  "Bash",
				CallIndex: 0,
			}},
		}}
		require.NoError(t, database.ReplaceSessionContentStaged(
			t.Context(), sessionID, msgs, staged,
			map[string]bool{},
			func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
				return db.SessionSignalUpdate{}, nil, nil
			},
		))
	}

	// Two consecutive publishes on the same single-connection writer.
	publish("call_a", "first output")
	publish("call_b", "second output")

	// The writer connection must be clean after each publish: a leftover
	// codex_staging attachment is what made the second publish fail.
	rows, err := database.Writer().Query(t.Context(), "PRAGMA database_list")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		require.NoError(t, rows.Scan(&seq, &name, &file))
		require.NotEqual(t, "codex_staging", name,
			"staging schema must be detached after publish")
	}
	require.NoError(t, rows.Err())

	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, "call_b", msgs[0].ToolCalls[0].ToolUseID)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
	require.Equal(t, "second output",
		msgs[0].ToolCalls[0].ResultEvents[0].Content)
}

func TestReplaceSessionContentStagedIdenticalPublishKeepsRevision(t *testing.T) {
	t.Parallel()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "staged-idempotent.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const sessionID = "codex:idempotent"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Agent: "codex", Project: "project", Machine: "local",
		MessageCount: 1,
	}))
	publish := func(withTouch bool) {
		t.Helper()
		staged := coretest.NewScratchStagedResults(t)
		staged.AddEvent(t, "call_1", "same output")
		call := db.ToolCall{SessionID: sessionID, ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0}
		if withTouch {
			call.RepositoryTouches = coretest.TestTouch("app")
		}
		require.NoError(t, database.ReplaceSessionContentStaged(
			t.Context(), sessionID, []db.Message{{
				SessionID: sessionID, Ordinal: 0, Role: "assistant",
				Content: "running", HasToolUse: true,
				ToolCalls: []db.ToolCall{call},
			}}, staged, map[string]bool{},
			func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
				return db.SessionSignalUpdate{}, nil, nil
			},
		))
	}

	publish(false)
	first, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.NotNil(t, first.TranscriptRevision)
	firstRevision := *first.TranscriptRevision

	publish(true)
	second, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.NotNil(t, second.TranscriptRevision)
	require.Equal(t, firstRevision, *second.TranscriptRevision,
		"an identical staged verification must not bump transcript revision")
	require.Equal(t, map[int]string{0: "app"}, coretest.SavedTouchLabels(t, database, sessionID))
}

func TestReplaceSessionContentStagedIdenticalPublishRefreshesDerivedState(
	t *testing.T,
) {
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "staged-derived.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const sessionID = "codex:derived"
	firstMessage := "Warmup"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Agent: "codex", Project: "project", Machine: "local",
		FirstMessage: &firstMessage, MessageCount: 1, UserMessageCount: 1,
	}))

	publish := func(outcome, rules string, finding bool) {
		t.Helper()
		staged := coretest.NewScratchStagedResults(t)
		staged.AddEvent(t, "call_1", "same output")
		require.NoError(t, database.ReplaceSessionContentStaged(
			t.Context(), sessionID, []db.Message{{
				SessionID: sessionID, Ordinal: 0, Role: "assistant",
				Content: "running", HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					SessionID: sessionID, ToolUseID: "call_1",
					ToolName: "exec_command", Category: "Bash", CallIndex: 0,
				}},
			}}, staged, map[string]bool{},
			func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
				update := db.SessionSignalUpdate{
					Outcome: outcome, OutcomeConfidence: "high",
					SecretsRulesVersion: rules,
					QualitySignals:      db.QualitySignals{Version: db.CurrentQualitySignalVersion},
				}
				if !finding {
					return update, nil, nil
				}
				update.SecretLeakCount = 1
				return update, []db.SecretFinding{{
					SessionID: sessionID, RuleName: "refreshed-secret",
					Confidence: "definite", LocationKind: "message",
					MessageOrdinal: 0, MatchEnd: 4,
					RedactedMatch: "****", RulesVersion: rules,
				}}, nil
			},
		))
	}

	publish("old", "old-rules", false)
	first, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.NotNil(t, first.TranscriptRevision)
	firstRevision := *first.TranscriptRevision

	var firstMessageID, firstCallID, firstEventID int64
	require.NoError(t, database.Reader().QueryRow(t.Context(), `
		SELECT m.id, tc.id, tre.id
		FROM messages m
		JOIN tool_calls tc ON tc.message_id = m.id
		JOIN tool_result_events tre
		  ON tre.session_id = tc.session_id
		 AND tre.tool_call_message_ordinal = m.ordinal
		 AND tre.call_index = tc.call_index
		WHERE m.session_id = ?`, sessionID,
	).Scan(&firstMessageID, &firstCallID, &firstEventID))

	// Simulate metadata-only drift and stale post-processing while preserving
	// the normalized transcript and its revision.
	_, err = database.Writer().Exec(t.Context(), `
		UPDATE sessions
		SET outcome = 'stale', quality_signal_version = 0,
		    secrets_rules_version = 'stale-rules',
		    last_write_incremental = 1, is_automated = 0
		WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(t.Context(), `
		INSERT INTO secret_findings (
			session_id, rule_name, confidence, location_kind,
			message_ordinal, match_start, match_end, match_index,
			redacted_match, rules_version
		) VALUES (?, 'stale-secret', 'definite', 'message', 0, 0, 1, 0,
		          '*', 'stale-rules')`, sessionID)
	require.NoError(t, err)

	publish("completed", "fresh-rules", true)

	after, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.TranscriptRevision)
	require.Equal(t, firstRevision, *after.TranscriptRevision,
		"metadata-only staged repair must preserve transcript revision")
	require.Equal(t, "completed", after.Outcome)
	require.Equal(t, db.CurrentQualitySignalVersion, after.QualitySignalVersion)
	require.Equal(t, "fresh-rules", after.SecretsRulesVersion)
	require.Equal(t, 1, after.SecretLeakCount)
	require.True(t, after.IsAutomated,
		"unchanged staged publish must refresh automation from stored messages")
	require.False(t, after.LastWriteIncremental,
		"unchanged staged publish must clear the incremental marker")

	var messageID, callID, eventID int64
	require.NoError(t, database.Reader().QueryRow(t.Context(), `
		SELECT m.id, tc.id, tre.id
		FROM messages m
		JOIN tool_calls tc ON tc.message_id = m.id
		JOIN tool_result_events tre
		  ON tre.session_id = tc.session_id
		 AND tre.tool_call_message_ordinal = m.ordinal
		 AND tre.call_index = tc.call_index
		WHERE m.session_id = ?`, sessionID,
	).Scan(&messageID, &callID, &eventID))
	require.Equal(t, firstMessageID, messageID)
	require.Equal(t, firstCallID, callID)
	require.Equal(t, firstEventID, eventID)

	var findingName, findingRules string
	require.NoError(t, database.Reader().QueryRow(t.Context(), `
		SELECT rule_name, rules_version FROM secret_findings
		WHERE session_id = ?`, sessionID,
	).Scan(&findingName, &findingRules))
	require.Equal(t, "refreshed-secret", findingName)
	require.Equal(t, "fresh-rules", findingRules)
}

func TestWriteSessionBatchStagedWithCheckpointUsesPrefixedSessionID(t *testing.T) {
	t.Parallel()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "staged-prefix.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const storedID = "host:codex:native"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               storedID,
		Agent:            "codex",
		Project:          "project",
		Machine:          "local",
		MessageCount:     1,
		UserMessageCount: 1,
	}))

	staged := coretest.NewScratchStagedResults(t)
	staged.AddEvent(t, "call_1", "output")
	msgs := []db.Message{{
		SessionID:  storedID,
		Ordinal:    0,
		Role:       "assistant",
		Content:    "running",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			SessionID: storedID,
			ToolUseID: "call_1",
			ToolName:  "exec_command",
			Category:  "Bash",
			CallIndex: 0,
		}},
	}}
	cp := &db.ParserCheckpoint{
		SessionID:        "codex:native",
		Agent:            "codex",
		FilePath:         "/sessions/rollout.jsonl",
		FileInode:        1,
		FileDevice:       1,
		FileMTime:        1,
		FileChangeTime:   1,
		Offset:           8,
		TailAnchorDigest: "anchor",
		Hash:             "hash",
		NextOrdinal:      0,
		Version:          db.ParserCheckpointVersion,
	}
	blobs := &db.ParserCheckpointBlobs{
		SessionID: "codex:native",
		Cursor:    []byte("cursor"),
		HashState: []byte("state"),
	}

	err = database.WriteSessionBatchStaged(t.Context(), db.SessionBatchWrite{
		Session:  db.Session{ID: storedID, Agent: "codex", Project: "project", Machine: "local", MessageCount: 1},
		Messages: msgs, Checkpoint: cp, CheckpointBlobs: blobs, ReplaceMessages: true,
	}, staged,
		map[string]bool{},
		func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
			return db.SessionSignalUpdate{}, nil, nil
		},
	)
	require.NoError(t, err)

	var nativeCount, prefixedCount int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM parser_checkpoints WHERE session_id = ?`,
		"codex:native",
	).Scan(&nativeCount))
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM parser_checkpoints WHERE session_id = ?`,
		storedID,
	).Scan(&prefixedCount))
	require.Zero(t, nativeCount,
		"the checkpoint must not be stored under the parser-native id")
	require.Equal(t, 1, prefixedCount,
		"the checkpoint must be stored under the rewritten session id")
}

// TestReplaceSessionContentStagedRollbackDetaches pins the failure path:
// an aborted publish must still detach the scratch schema so the next
// publish on the same writer connection can attach again.
func TestReplaceSessionContentStagedRollbackDetaches(t *testing.T) {
	t.Parallel()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "staged.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	sessionID := "codex:test-session"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:               sessionID,
		Agent:            "codex",
		Project:          "project",
		Machine:          "local",
		MessageCount:     1,
		UserMessageCount: 1,
	}))

	failing := &failInsertStagedResults{ScratchStagedResults: coretest.NewScratchStagedResults(t)}
	failing.AddEvent(t, "call_a", "content")
	msgs := []db.Message{{
		SessionID:  sessionID,
		Ordinal:    0,
		Role:       "assistant",
		Content:    "running",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call_a",
			ToolName:  "exec_command",
			Category:  "Bash",
			CallIndex: 0,
		}},
	}}
	err = database.ReplaceSessionContentStaged(
		t.Context(), sessionID, msgs, failing,
		map[string]bool{},
		func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
			return db.SessionSignalUpdate{}, nil, nil
		},
	)
	require.Error(t, err)

	// The aborted publish must have detached the staging schema.
	rows, err := database.Writer().Query(t.Context(), "PRAGMA database_list")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		require.NoError(t, rows.Scan(&seq, &name, &file))
		require.NotEqual(t, "codex_staging", name)
	}
	require.NoError(t, rows.Err())

	// And a follow-up publish must succeed on the same writer pool.
	staged := coretest.NewScratchStagedResults(t)
	staged.AddEvent(t, "call_b", "second")
	require.NoError(t, database.ReplaceSessionContentStaged(
		t.Context(), sessionID, msgs, staged,
		map[string]bool{},
		func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
			return db.SessionSignalUpdate{}, nil, nil
		},
	))
}

type failInsertStagedResults struct {
	*coretest.ScratchStagedResults
}

func (f *failInsertStagedResults) InsertEventsTx(
	context.Context, *sql.Tx, string, map[string]db.StagedToolCallPosition,
) error {
	return errors.New("injected staged failure")
}

func TestWriteSessionBatchStagedPreservesLostPinsInTrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "staged-pins.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const sessionID = "codex:staged-rewind"
	seedStaged := coretest.NewScratchStagedResults(t)
	seedStaged.AddEvent(t, "call_1", "output 1")
	seedWrite := db.SessionBatchWrite{
		Session: db.Session{
			ID:                   sessionID,
			Agent:                "codex",
			Project:              "project",
			Machine:              "local",
			MessageCount:         2,
			UserMessageCount:     1,
			TotalOutputTokens:    300,
			HasTotalOutputTokens: true,
		},
		Messages: []db.Message{
			{
				SessionID: sessionID, Ordinal: 0, Role: "user", Content: "first prompt",
				ContentLength: len("first prompt"), Timestamp: "2026-10-05T10:00:00Z",
			},
			{
				SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "pinned staged reply",
				ContentLength: len("pinned staged reply"), Timestamp: "2026-10-05T10:01:00Z",
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0,
				}},
			},
		},
		UsageEvents: []db.UsageEvent{
			{
				Source: "codex", Model: "gpt-5", DedupKey: "turn-1",
				InputTokens: 1000, OutputTokens: 100, OccurredAt: "2026-10-05T10:00:00Z",
			},
			{
				Source: "codex", Model: "gpt-5", DedupKey: "turn-2",
				InputTokens: 2000, OutputTokens: 200, OccurredAt: "2026-10-05T10:01:00Z",
			},
		},
		ReplaceMessages:              true,
		KeepTrashedCopyOnlyOnPinLoss: true,
	}
	require.NoError(t, database.WriteSessionBatchStaged(ctx, seedWrite, seedStaged, map[string]bool{}, nil))

	stored, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	ann := annotationdb.New(database)
	note := "keep staged note"
	_, err = ann.PinMessage(ctx, sessionID, stored[1].ID, &note)
	require.NoError(t, err)

	// Rewind drops the pinned reply via staged publish.
	rewoundStaged := coretest.NewScratchStagedResults(t)
	rewoundWrite := db.SessionBatchWrite{
		Session: db.Session{
			ID:                   sessionID,
			Agent:                "codex",
			Project:              "project",
			Machine:              "local",
			MessageCount:         1,
			UserMessageCount:     1,
			TotalOutputTokens:    100,
			HasTotalOutputTokens: true,
		},
		Messages: []db.Message{
			{
				SessionID: sessionID, Ordinal: 0, Role: "user", Content: "first prompt",
				ContentLength: len("first prompt"), Timestamp: "2026-10-05T10:00:00Z",
			},
		},
		UsageEvents: []db.UsageEvent{
			{
				Source: "codex", Model: "gpt-5", DedupKey: "turn-1",
				InputTokens: 1000, OutputTokens: 100, OccurredAt: "2026-10-05T10:00:00Z",
			},
		},
		ReplaceMessages:              true,
		KeepTrashedCopyOnlyOnPinLoss: true,
	}
	require.NoError(t, database.WriteSessionBatchStaged(ctx, rewoundWrite, rewoundStaged, map[string]bool{}, nil))

	trashed := coretest.TrashedSessionIDs(t, listingdb.New(database))
	require.Len(t, trashed, 1, "losing a pin during staged replace must preserve the prior session in Trash")
	copyID := trashed[0]
	assert.True(t, strings.HasPrefix(copyID, sessionID+":replaced:"), copyID)

	copyPins, err := ann.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 1)
	assert.Equal(t, 1, copyPins[0].Ordinal)
	require.NotNil(t, copyPins[0].Note)
	assert.Equal(t, note, *copyPins[0].Note)

	// While trashed, the copy keeps its full history (excluded from usage);
	// restoring it deduplicates the shared turn-1 against the live session and
	// keeps only turn-2 on the restored copy.
	restored, err := database.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), restored)
	copyEvents, err := usagedb.New(database).GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyEvents, 1)
	assert.Equal(t, "turn-2", copyEvents[0].DedupKey)

	// Re-publishing the exact same live transcript with updated usage events
	// takes the unchanged-content metadata shortcut and must still reconcile
	// restored copies while preserving live message IDs and transcript revision.
	beforeLiveMsgs, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, beforeLiveMsgs, 1)
	var beforeRev int64
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT transcript_revision FROM sessions WHERE id = ?`, sessionID).Scan(&beforeRev))

	unchangedUsageWrite := rewoundWrite
	unchangedUsageWrite.Session.TotalOutputTokens = 300
	unchangedUsageWrite.UsageEvents = append(slices.Clone(rewoundWrite.UsageEvents), db.UsageEvent{
		Source: "codex", Model: "gpt-5", DedupKey: "turn-2",
		InputTokens: 2000, OutputTokens: 200, OccurredAt: "2026-10-05T10:01:00Z",
	})
	require.NoError(t, database.WriteSessionBatchStaged(ctx, unchangedUsageWrite, coretest.NewScratchStagedResults(t), map[string]bool{}, nil))

	afterLiveMsgs, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, afterLiveMsgs, 1)
	assert.Equal(t, beforeLiveMsgs[0].ID, afterLiveMsgs[0].ID)
	var afterRev int64
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT transcript_revision FROM sessions WHERE id = ?`, sessionID).Scan(&afterRev))
	assert.Equal(t, beforeRev, afterRev)

	copyEvents, err = usagedb.New(database).GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	assert.Empty(t, copyEvents, "unchanged-content staged usage update must reconcile restored copies")
}

func TestWriteSessionBatchStagedPreservesPinDroppedByImagePromptDuplicate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "staged-image-pins.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const sessionID = "codex:staged-image-dup"
	seedStaged := coretest.NewScratchStagedResults(t)
	seedStaged.AddEvent(t, "call_1", "output 1")
	seedWrite := db.SessionBatchWrite{
		Session: db.Session{
			ID:               sessionID,
			Agent:            "codex",
			Project:          "project",
			Machine:          "local",
			MessageCount:     2,
			UserMessageCount: 1,
		},
		Messages: []db.Message{
			{
				SessionID: sessionID, Ordinal: 0, Role: "user", Content: "check this error",
				ContentLength: len("check this error"), Timestamp: "2026-10-05T10:00:00Z",
			},
			{
				SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "reply 1",
				ContentLength: len("reply 1"), Timestamp: "2026-10-05T10:01:00Z",
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0,
				}},
			},
		},
		ReplaceMessages:              true,
		KeepTrashedCopyOnlyOnPinLoss: true,
	}
	require.NoError(t, database.WriteSessionBatchStaged(ctx, seedWrite, seedStaged, map[string]bool{}, nil))

	stored, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	ann := annotationdb.New(database)
	note := "keep prompt pin"
	_, err = ann.PinMessage(ctx, sessionID, stored[0].ID, &note)
	require.NoError(t, err)

	// Append an image-bearing prompt with the same stripped text. RestoreLegacyPinByRankTx
	// compares prompts with leading image lines removed, so the group size grows from 1 to 2
	// and the pin cannot be restored on the live session; staged replace must keep a Trash copy.
	imagePrompt := parser.PrependUserImageLines("check this error", parser.ImageUnavailable)
	nextStaged := coretest.NewScratchStagedResults(t)
	nextStaged.AddEvent(t, "call_1", "output 1")
	nextWrite := db.SessionBatchWrite{
		Session: db.Session{
			ID:               sessionID,
			Agent:            "codex",
			Project:          "project",
			Machine:          "local",
			MessageCount:     3,
			UserMessageCount: 2,
		},
		Messages: []db.Message{
			seedWrite.Messages[0],
			seedWrite.Messages[1],
			{
				SessionID: sessionID, Ordinal: 2, Role: "user", Content: imagePrompt,
				ContentLength: len(imagePrompt), Timestamp: "2026-10-05T10:00:00Z",
			},
		},
		ReplaceMessages:              true,
		KeepTrashedCopyOnlyOnPinLoss: true,
	}
	require.NoError(t, database.WriteSessionBatchStaged(ctx, nextWrite, nextStaged, map[string]bool{}, nil))

	livePins, err := ann.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	assert.Empty(t, livePins, "ambiguous prompt group drops the pin on the live session")

	trashed := coretest.TrashedSessionIDs(t, listingdb.New(database))
	require.Len(t, trashed, 1, "dropping a prompt pin due to an image-bearing duplicate must preserve the prior session in Trash")
	copyPins, err := ann.ListPinnedMessages(ctx, trashed[0], "")
	require.NoError(t, err)
	require.Len(t, copyPins, 1)
	assert.Equal(t, 0, copyPins[0].Ordinal)
	require.NotNil(t, copyPins[0].Note)
	assert.Equal(t, note, *copyPins[0].Note)
}

func TestWriteSessionBatchStagedUndatedPromptWithDatedImageDuplicatePreservesPin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		prependShift   bool
		duplicateUUID  string
		wantLivePin    bool
		wantTrashedPin bool
	}{
		{name: "dated image duplicate without UUID keeps live pin", wantLivePin: true},
		{name: "dated image duplicate with native UUID keeps live pin", duplicateUUID: "native-u2", wantLivePin: true},
		{name: "shifted context with two native UUID duplicates creates trash copy", prependShift: true, duplicateUUID: "native-u2", wantTrashedPin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := coretest.Open(t)
			const sessionID = "codex-staged-undated-image-prompt"

			seedStaged := coretest.NewScratchStagedResults(t)
			seedStaged.AddEvent(t, "call_1", "output 1")
			seedWrite := db.SessionBatchWrite{
				Session: db.Session{
					ID:               sessionID,
					Agent:            "codex",
					Project:          "project",
					Machine:          "local",
					MessageCount:     2,
					UserMessageCount: 1,
				},
				Messages: []db.Message{
					{
						SessionID: sessionID, Ordinal: 0, Role: "user", Content: "check this error",
						ContentLength: len("check this error"),
					},
					{
						SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "reply 1",
						ContentLength: len("reply 1"), Timestamp: "2026-10-05T10:01:00Z",
						HasToolUse: true,
						ToolCalls: []db.ToolCall{{
							ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0,
						}},
					},
				},
				ReplaceMessages:              true,
				KeepTrashedCopyOnlyOnPinLoss: true,
			}
			require.NoError(t, database.WriteSessionBatchStaged(ctx, seedWrite, seedStaged, map[string]bool{}, nil))

			stored, err := database.GetAllMessages(ctx, sessionID)
			require.NoError(t, err)
			require.Len(t, stored, 2)
			ann := annotationdb.New(database)
			note := "keep undated prompt pin"
			_, err = ann.PinMessage(ctx, sessionID, stored[0].ID, &note)
			require.NoError(t, err)

			imagePrompt := parser.PrependUserImageLines("check this error", parser.ImageUnavailable)
			nextStaged := coretest.NewScratchStagedResults(t)
			nextStaged.AddEvent(t, "call_1", "output 1")
			var nextMsgs []db.Message
			if tc.prependShift {
				orig := seedWrite.Messages[0]
				orig.Ordinal = 1
				orig.SourceUUID = "native-u1"
				reply := seedWrite.Messages[1]
				reply.Ordinal = 2
				nextMsgs = []db.Message{
					{
						SessionID: sessionID, Ordinal: 0, Role: "user", Content: "prepended context",
						ContentLength: len("prepended context"), Timestamp: "2026-10-05T10:00:00Z",
					},
					orig,
					reply,
					{
						SessionID: sessionID, Ordinal: 3, Role: "user", Content: imagePrompt,
						ContentLength: len(imagePrompt), Timestamp: "2026-10-05T10:02:00Z",
						SourceUUID: tc.duplicateUUID,
					},
				}
			} else {
				nextMsgs = []db.Message{
					seedWrite.Messages[0],
					seedWrite.Messages[1],
					{
						SessionID: sessionID, Ordinal: 2, Role: "user", Content: imagePrompt,
						ContentLength: len(imagePrompt), Timestamp: "2026-10-05T10:02:00Z",
						SourceUUID: tc.duplicateUUID,
					},
				}
			}
			nextWrite := db.SessionBatchWrite{
				Session: db.Session{
					ID:               sessionID,
					Agent:            "codex",
					Project:          "project",
					Machine:          "local",
					MessageCount:     len(nextMsgs),
					UserMessageCount: 2,
				},
				Messages:                     nextMsgs,
				ReplaceMessages:              true,
				KeepTrashedCopyOnlyOnPinLoss: true,
			}
			require.NoError(t, database.WriteSessionBatchStaged(ctx, nextWrite, nextStaged, map[string]bool{}, nil))

			livePins, err := ann.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			trashed := coretest.TrashedSessionIDs(t, listingdb.New(database))
			if tc.wantLivePin {
				require.Len(t, livePins, 1)
				assert.Equal(t, 0, livePins[0].Ordinal)
				assert.Empty(t, trashed)
			} else {
				assert.Empty(t, livePins)
				require.Len(t, trashed, 1, "ambiguous undated prompt replacement must preserve a Trash copy")
				copyPins, err := ann.ListPinnedMessages(ctx, trashed[0], "")
				require.NoError(t, err)
				require.Len(t, copyPins, 1)
				assert.Equal(t, 0, copyPins[0].Ordinal)
				require.NotNil(t, copyPins[0].Note)
				assert.Equal(t, note, *copyPins[0].Note)
			}
		})
	}
}

func TestWriteSessionBatchStagedReconcilesRestoredCopyOnReinstatementAndRewind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "staged-reconcile.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	const sessionID = "codex:staged-reconcile"
	turn1Ev := db.UsageEvent{
		Source: "codex", Model: "gpt-5", DedupKey: "turn-1",
		InputTokens: 1000, OutputTokens: 100, OccurredAt: "2026-10-06T10:00:00Z",
	}
	turn2Ev := db.UsageEvent{
		Source: "codex", Model: "gpt-5", DedupKey: "turn-2",
		InputTokens: 2000, OutputTokens: 200, OccurredAt: "2026-10-06T10:01:00Z",
	}
	fullMsgs := []db.Message{
		{
			SessionID: sessionID, Ordinal: 0, Role: "user", Content: "first prompt",
			ContentLength: len("first prompt"), Timestamp: "2026-10-06T10:00:00Z",
		},
		{
			SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "pinned staged reply",
			ContentLength: len("pinned staged reply"), Timestamp: "2026-10-06T10:01:00Z",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0,
			}},
		},
	}
	buildWrite := func(msgs []db.Message, evs []db.UsageEvent, out int) db.SessionBatchWrite {
		return db.SessionBatchWrite{
			Session: db.Session{
				ID:                   sessionID,
				Agent:                "codex",
				Project:              "project",
				Machine:              "local",
				MessageCount:         len(msgs),
				UserMessageCount:     1,
				TotalOutputTokens:    out,
				HasTotalOutputTokens: out > 0,
			},
			Messages:                     msgs,
			UsageEvents:                  evs,
			ReplaceMessages:              true,
			KeepTrashedCopyOnlyOnPinLoss: true,
		}
	}

	seedStaged := coretest.NewScratchStagedResults(t)
	seedStaged.AddEvent(t, "call_1", "output 1")
	require.NoError(t, database.WriteSessionBatchStaged(ctx, buildWrite(fullMsgs, []db.UsageEvent{turn1Ev, turn2Ev}, 300), seedStaged, map[string]bool{}, nil))

	stored, err := database.GetAllMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	ann := annotationdb.New(database)
	note := "keep staged reply"
	_, err = ann.PinMessage(ctx, sessionID, stored[1].ID, &note)
	require.NoError(t, err)

	// Rewind turn 2 -> Trash copy keeps turn-1 and turn-2.
	require.NoError(t, database.WriteSessionBatchStaged(
		ctx, buildWrite(fullMsgs[:1], []db.UsageEvent{turn1Ev}, 100),
		coretest.NewScratchStagedResults(t), map[string]bool{}, nil,
	))
	trashed := coretest.TrashedSessionIDs(t, listingdb.New(database))
	require.Len(t, trashed, 1)
	copyID := trashed[0]

	// Restore copy -> turn-1 is stripped, turn-2 stays on copy (total = 300).
	_, err = database.RestoreSession(ctx, copyID)
	require.NoError(t, err)

	usage := usagedb.New(database)
	filter := usagedb.UsageFilter{From: "2026-10-06", To: "2026-10-06", Timezone: "UTC"}
	daily, err := usage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens)

	// Reinstate turn-2 on live via staged write (no pins lost on live!).
	// Restored copy must reconcile and strip turn-2 so total stays 300.
	reinstateStaged := coretest.NewScratchStagedResults(t)
	reinstateStaged.AddEvent(t, "call_1", "output 1")
	require.NoError(t, database.WriteSessionBatchStaged(
		ctx, buildWrite(fullMsgs, []db.UsageEvent{turn1Ev, turn2Ev}, 300),
		reinstateStaged, map[string]bool{}, nil,
	))
	copyEvents, err := usage.GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	assert.Empty(t, copyEvents, "reinstating turn-2 via staged write must strip shared usage from the restored copy")
	daily, err = usage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens)

	// Rewind both turns off live via staged write -> restored copy must
	// re-hydrate turn-1 and turn-2 so total remains 300.
	require.NoError(t, database.WriteSessionBatchStaged(
		ctx, buildWrite(fullMsgs[:1], nil, 0),
		coretest.NewScratchStagedResults(t), map[string]bool{}, nil,
	))
	copyEvents, err = usage.GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyEvents, 2, "removing shared turns from live must re-hydrate them on the restored copy")
	daily, err = usage.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens)
}
