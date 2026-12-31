package db_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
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

func TestStagedAppendSkipsComparison(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")
	msgs := []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "hi"},
		{SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "hello"},
	}
	coretest.InsertMessages(t, d, msgs[0])
	rejectMessageDeletes(t, d)
	// The rewrite must reach the delete before trying to insert any events.
	staged := &failInsertStagedResults{coretest.NewScratchStagedResults(t)}
	err := d.ReplaceSessionContentStaged(t.Context(), "s1", msgs, staged, nil, nil)
	require.ErrorContains(t, err, "unexpected delete")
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
	publish := func(withTouch bool, output string) error {
		t.Helper()
		staged := coretest.NewScratchStagedResults(t)
		staged.AddEvent(t, "call_1", output)
		call := db.ToolCall{SessionID: sessionID, ToolUseID: "call_1", ToolName: "exec_command", Category: "Bash", CallIndex: 0}
		if withTouch {
			call.RepositoryTouches = coretest.TestTouch("app")
		}
		return database.ReplaceSessionContentStaged(
			t.Context(), sessionID, []db.Message{{
				SessionID: sessionID, Ordinal: 0, Role: "assistant",
				Content: "running", HasToolUse: true,
				ToolCalls: []db.ToolCall{call},
			}}, staged, map[string]bool{},
			func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
				return db.SessionSignalUpdate{}, nil, nil
			},
		)
	}

	require.NoError(t, publish(false, "same output"))
	first, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.NotNil(t, first.TranscriptRevision)
	firstRevision := *first.TranscriptRevision

	rejectMessageDeletes(t, database)
	require.NoError(t, publish(true, "same output"))
	require.ErrorContains(t, publish(true, "same outpuT"), "unexpected delete")
	second, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.NotNil(t, second.TranscriptRevision)
	require.Equal(t, firstRevision, *second.TranscriptRevision,
		"an identical staged verification must not bump transcript revision")
	require.Equal(t, map[int]string{0: "app"}, coretest.SavedTouchLabels(t, database, sessionID))
}

type fullAfterComparison struct {
	*coretest.ScratchStagedResults
	synchronous int
	inserts     int
}

func (s *fullAfterComparison) InsertEventsTx(ctx context.Context, tx db.StagedWriteTx, id string, positions map[string]db.StagedToolCallPosition) error {
	s.inserts++
	if s.inserts == 1 {
		if err := tx.QueryRowContext(ctx, "PRAGMA codex_staging.synchronous").Scan(&s.synchronous); err != nil {
			return err
		}
	}
	if s.inserts == 2 {
		// Force a real allocation failure after the comparison succeeded.
		_, err := tx.ExecContext(ctx, `PRAGMA codex_staging.max_page_count=1;
			CREATE TABLE codex_staging.overflow AS SELECT zeroblob(131072)`)
		return err
	}
	return s.ScratchStagedResults.InsertEventsTx(ctx, tx, id, positions)
}

func TestStagedFullAfterComparison(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	const id = "codex:late-full"
	coretest.InsertSession(t, d, id, "project")
	coretest.InsertMessages(t, d, db.Message{SessionID: id, Role: "assistant", Content: "old"})
	staged := &fullAfterComparison{ScratchStagedResults: coretest.NewScratchStagedResults(t)}
	staged.AddEvent(t, "call", "new output")
	msgs := []db.Message{{
		SessionID: id, Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", Category: "Read"}},
	}}
	err := d.ReplaceSessionContentStaged(t.Context(), id, msgs, staged, nil, nil)
	assert.Zero(t, staged.synchronous)
	require.NoError(t, err)
	require.Equal(t, 3, staged.inserts)
	saved, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "new output", saved[0].ToolCalls[0].ResultEvents[0].Content)
}

type limitedStagedResults struct {
	*coretest.ScratchStagedResults
}

func (s limitedStagedResults) InsertEventsTx(ctx context.Context, tx db.StagedWriteTx, id string, positions map[string]db.StagedToolCallPosition) error {
	// Limit the attached database to the pages it already uses.
	if _, err := tx.ExecContext(ctx, "PRAGMA codex_staging.max_page_count=1"); err != nil {
		return err
	}
	return s.ScratchStagedResults.InsertEventsTx(ctx, tx, id, positions)
}

func TestStagedComparisonFullKeepsUnchangedRevisionAndSavesChanges(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	const id = "codex:limited"
	coretest.InsertSession(t, d, id, "project")
	msgs := []db.Message{{
		SessionID: id, Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", Category: "Read"}},
	}}
	publish := func(output string) string {
		t.Helper()
		staged := limitedStagedResults{coretest.NewScratchStagedResults(t)}
		staged.AddEvent(t, "call", output)
		require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), id, msgs, staged, nil, nil))
		session, err := d.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session.TranscriptRevision)
		return *session.TranscriptRevision
	}
	output := strings.Repeat("a", 128<<10)
	first := publish(output)
	require.Equal(t, first, publish(output))
	require.NotEqual(t, first, publish(output+"b"))
	saved, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, output+"b", saved[0].ToolCalls[0].ResultEvents[0].Content)
}

func rejectMessageDeletes(t *testing.T, database *db.DB) {
	t.Helper()
	_, err := database.Writer().Exec(t.Context(), `CREATE TRIGGER reject_message_delete BEFORE DELETE ON messages
		BEGIN SELECT RAISE(ABORT, 'unexpected delete'); END`)
	require.NoError(t, err)
}

func TestStagedForkComparison(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	ctx := t.Context()
	const prefix = "remote:"
	const sessionID = prefix + "codex:child"
	blocked := map[string]bool{"Bash": true}
	key := func(id string) string { return db.StagedToolCallKey(id, 0) }
	write := db.SessionBatchWrite{
		Session:        db.Session{ID: sessionID, Agent: "codex", Project: "project", Machine: "remote", MessageCount: 1},
		CodexForkState: &db.CodexForkState{ParentID: prefix + "codex:parent", ParentKnown: true},
		StagedToolKeys: map[string]string{key("read"): key("read"), key("exec"): key("exec")},
		Messages: []db.Message{{SessionID: sessionID, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{
			{ToolUseID: "inherited", ToolName: "Read", Category: "Read", ResultEvents: []db.ToolResultEvent{{Content: "parent output", Source: "function_call_output"}}},
			{ToolUseID: "read", ToolName: "Read", Category: "Read"},
			{ToolUseID: "exec", ToolName: "exec_command", Category: "Bash"},
		}}},
	}
	publish := func(output string) {
		t.Helper()
		sink, err := sessionwrite.NewCodexStagingSink(ctx, t.TempDir(), blocked)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sink.Close()) })
		sink.IDPrefix = prefix
		sink.AppendMessage(parser.ParsedMessage{Role: parser.RoleAssistant, ToolCalls: []parser.ParsedToolCall{
			{ToolUseID: "read", ToolName: "Read", Category: "Read"},
			{ToolUseID: "exec", ToolName: "exec_command", Category: "Bash"},
		}})
		// Only the assembled multi-agent summary needs sanitizing.
		sink.AppendToolResultEvent(ctx, "read", nil, parser.ParsedToolResultEvent{AgentID: "a\x01b", Content: output})
		sink.AppendToolResultEvent(ctx, "read", nil, parser.ParsedToolResultEvent{AgentID: "other", Content: "second"})
		sink.AppendToolResultEvent(ctx, "exec", nil, parser.ParsedToolResultEvent{Content: "blocked"})
		require.NoError(t, sink.Err())
		require.NoError(t, database.WriteSessionBatchStaged(ctx, write, sink, blocked, nil))
		require.Equal(t, 1, sink.ValidationStats().ControlCharsStripped)
	}
	publish("first")
	// Leave SQLite's temporary database no room for comparison tables.
	_, err := database.Writer().Exec(ctx, "PRAGMA temp.max_page_count=1")
	require.NoError(t, err)
	rejectMessageDeletes(t, database)
	publish("first")
	_, err = database.Writer().Exec(ctx, "DROP TRIGGER reject_message_delete")
	require.NoError(t, err)
	publish("firsT")

	var inherited, changed, blanked int
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT
		sum(tool_use_id='inherited' AND content='parent output'),
		sum(tool_use_id='read' AND content='firsT' AND subagent_session_id LIKE 'remote:%'),
		sum(tool_use_id='exec' AND content='' AND content_length=7)
		FROM tool_result_events WHERE session_id=?`, sessionID).Scan(&inherited, &changed, &blanked))
	require.Equal(t, 1, inherited)
	require.Equal(t, 1, changed)
	require.Equal(t, 1, blanked)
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

func TestReplaceSessionContentStagedWithCheckpointUsesPrefixedSessionID(t *testing.T) {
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

	err = database.ReplaceSessionContentStagedWithCheckpoint(
		t.Context(), storedID, msgs, staged,
		map[string]bool{},
		func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
			return db.SessionSignalUpdate{}, nil, nil
		},
		cp, blobs,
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
	context.Context, db.StagedWriteTx, string, map[string]db.StagedToolCallPosition,
) error {
	return errors.New("injected staged failure")
}
