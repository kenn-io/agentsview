package annotationdb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

func TestUsageOnlyStoragePolicyOwnsDirectAndBatchWrites(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.Equal(t, config.ArchiveContentUsage, database.ArchiveContent())

	privateTitle := "private conversation title · Aug 31 10:00"
	privatePrompt := "You are a code reviewer. Review the code changes shown below."
	startedAt := "2026-08-31T10:00:00Z"
	session := db.Session{
		ID: "direct", Project: "project", Agent: "claude", Machine: "local",
		FirstMessage: &privatePrompt, DisplayName: &privateTitle,
		SessionName: &privateTitle, PreserveSessionName: true,
		GroupKey:     "job-a",
		StartedAt:    &startedAt,
		MessageCount: 4, UserMessageCount: 1,
		SecretLeakCount: 2, SecretsRulesVersion: "private-rules",
		ToolFailureSignalCount: 3, Outcome: "failure",
		QualitySignalVersion: db.CurrentQualitySignalVersion,
	}
	require.NoError(t, database.UpsertSession(t.Context(), session))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), session.ID, []db.Message{
		{SessionID: session.ID, Ordinal: 0, Role: "user", Content: privatePrompt},
		{SessionID: session.ID, Ordinal: 1, Role: "tool", Content: "private tool output"},
		{SessionID: session.ID, Ordinal: 2, Role: "assistant", Model: "model-a", Content: "private response"},
		{SessionID: session.ID, Ordinal: 3, Role: "assistant", Model: "model-a", Content: "private billed response", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`)},
	}))
	require.NoError(t, database.UpdateSessionSignals(t.Context(),
		session.ID, db.SessionSignalUpdate{
			ToolFailureSignalCount: 4,
			Outcome:                "failure",
			QualitySignals: db.QualitySignals{
				ShortPromptCount: 3,
			},
		},
	))
	require.NoError(t, database.ReplaceSessionSecretFindings(t.Context(),
		session.ID,
		[]db.SecretFinding{{
			SessionID: session.ID,
			RuleName:  "private-secret-rule",
		}},
		1,
		"private-rules",
	))

	assertUsageOnlyStoredSession(t, database, session.ID, []int{0, 2, 3})
	replacementTitle := "title added after the initial import · Aug 31 10:00"
	require.NoError(t, database.RefreshSessionName(t.Context(), session.ID, &replacementTitle))
	require.NoError(t, database.RenameSession(t.Context(), session.ID, &replacementTitle))
	stored, err := database.GetSessionFull(t.Context(), session.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, stored.IsAutomated,
		"classification must be derived before private prompt text is discarded")
	assert.Nil(t, stored.SessionName)
	assert.Nil(t, stored.DisplayName)

	batchSession := session
	batchSession.ID = "batch"
	batchSession.IsAutomated = true
	result, err := database.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: batchSession,
		Messages: []db.Message{
			{SessionID: batchSession.ID, Ordinal: 0, Role: "user", Content: "private batch prompt"},
			{SessionID: batchSession.ID, Ordinal: 1, Role: "assistant", Model: "model-b", Content: "private batch response", TokenUsage: []byte(`{"input_tokens":20,"output_tokens":4}`)},
		},
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assertUsageOnlyStoredSession(t, database, batchSession.ID, []int{0, 1})

	incrementalSession := session
	incrementalSession.ID = "incremental"
	incrementalSession.FirstMessage = nil
	incrementalSession.IsAutomated = false
	incrementalSession.MessageCount = 0
	incrementalSession.UserMessageCount = 0
	require.NoError(t, database.UpsertSession(t.Context(), incrementalSession))
	_, err = database.WriteSessionIncremental(t.Context(),
		incrementalSession.ID,
		[]db.Message{{
			SessionID: incrementalSession.ID, Ordinal: 0,
			Role: "user", Content: privatePrompt,
		}},
		db.IncrementalSessionUpdate{MsgCount: 1, UserMsgCount: 1},
	)
	require.NoError(t, err)
	assertUsageOnlyStoredSession(t, database, incrementalSession.ID, []int{0})
	incrementalStored, err := database.GetSessionFull(
		t.Context(), incrementalSession.ID,
	)
	require.NoError(t, err)
	require.NotNil(t, incrementalStored)
	assert.True(t, incrementalStored.IsAutomated,
		"incremental classification must use text before it is discarded")

	_, err = database.WriteSessionIncremental(t.Context(),
		incrementalSession.ID,
		[]db.Message{{
			SessionID: incrementalSession.ID, Ordinal: 1,
			Role: "user", Content: "a second interactive turn",
		}},
		db.IncrementalSessionUpdate{MsgCount: 2, UserMsgCount: 2},
	)
	require.NoError(t, err)
	incrementalStored, err = database.GetSessionFull(
		t.Context(), incrementalSession.ID,
	)
	require.NoError(t, err)
	require.NotNil(t, incrementalStored)
	assert.False(t, incrementalStored.IsAutomated,
		"a second user turn conclusively demotes text-derived automation")
}

func assertUsageOnlyStoredSession(
	t *testing.T, database *Annotation, sessionID string, wantOrdinals []int,
) {
	t.Helper()

	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.FirstMessage)
	assert.Nil(t, session.DisplayName)
	assert.Nil(t, session.SessionName)
	assert.Zero(t, session.SecretLeakCount)
	assert.Empty(t, session.SecretsRulesVersion)
	assert.Zero(t, session.ToolFailureSignalCount)
	assert.Empty(t, session.Outcome)
	assert.Equal(t, db.CurrentQualitySignalVersion, session.QualitySignalVersion)
	findings, err := database.SessionSecretFindings(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	assert.Empty(t, findings)

	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	ordinals := make([]int, len(messages))
	for index, message := range messages {
		ordinals[index] = message.Ordinal
		assert.Empty(t, message.Content)
		assert.Empty(t, message.ThinkingText)
		assert.Empty(t, message.ToolCalls)
		assert.Empty(t, message.ToolResults)
	}
	assert.Equal(t, wantOrdinals, ordinals)
}

// TestUsageArchiveClearsTextLeftByAnEarlierPolicy covers an archive that held
// full content before archive_content = "usage" was set and has not been
// rebuilt yet: every write path must drop the titles and pin notes the rows
// still carry, not only the fields the write itself supplies.
func TestUsageArchiveClearsTextLeftByAnEarlierPolicy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	full := New(coretest.OpenUnmanaged(t, path, "full"))
	title := "private title · Aug 31 10:00"
	prompt := "private prompt"
	startedAt := "2026-08-31T10:00:00Z"
	seed := func(id string) {
		require.NoError(t, full.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "project", Agent: "claude", Machine: "local",
			FirstMessage: &prompt, DisplayName: &title, SessionName: &title, GroupKey: id,
			StartedAt: &startedAt, MessageCount: 1,
		}))
		require.NoError(t, full.InsertMessages(t.Context(), []db.Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Model: "model-a",
			Content: "reply",
		}}))
		require.NoError(t, full.UpsertParserCheckpoint(t.Context(),
			db.ParserCheckpoint{SessionID: id, Agent: "codex", FilePath: "source.jsonl"},
			db.ParserCheckpointBlobs{Cursor: []byte("cursor"), HashState: []byte("source tail")},
		))
		require.NoError(t, full.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
			FullState: &db.SessionSignalState{State: []byte("last response")},
		}))

		rows, err := full.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		note := "quoted secret"
		_, err = full.PinMessage(t.Context(), id, rows[0].ID, &note)
		require.NoError(t, err)
		_, err = full.Writer().Exec(t.Context(), `INSERT INTO usage_events(session_id, source, model, input_tokens, output_tokens, occurred_at) VALUES (?, 'session', 'model-a', 10, 2, ?)`, id, startedAt)
		require.NoError(t, err)
	}
	seed("upsert")
	seed("replace")
	seed("incremental")
	seed("metadata-update")
	seed("batch")
	seed("identity")
	seed("rename")
	seed("display-rename")
	for _, id := range []string{"upsert", "metadata-update"} {
		require.NoError(t, full.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
			ToolFailureSignalCount: 3, Outcome: "failure",
			QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion - 1},
		}))
		require.NoError(t, full.ReplaceSessionSecretFindings(t.Context(), id,
			[]db.SecretFinding{{SessionID: id, RuleName: "aws-access-key"}},
			1, "rules-v1",
		))
	}
	require.NoError(t, full.Close())

	databaseCore, err := db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
	require.NoError(t, err)
	database := New(databaseCore)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "upsert", GroupKey: "upsert", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt, MessageCount: 1,
	}))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "replace", []db.Message{{
		SessionID: "replace", Ordinal: 0, Role: "assistant", Model: "model-a",
		Content: "reply",
	}}))
	_, err = database.WriteSessionIncremental(t.Context(), "incremental",
		[]db.Message{{
			SessionID: "incremental", Ordinal: 1, Role: "assistant",
			Model: "model-a", Content: "more",
		}},
		db.IncrementalSessionUpdate{MsgCount: 2},
	)
	require.NoError(t, err)
	require.NoError(t, database.UpdateSessionIncremental(t.Context(), "metadata-update",
		db.IncrementalSessionUpdate{MsgCount: 1},
	))
	_, err = database.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID: "batch", GroupKey: "batch", Project: "project", Agent: "claude", Machine: "local",
			StartedAt: &startedAt, MessageCount: 1,
		},
		UsageEvents: []db.UsageEvent{{SessionID: "batch", Source: "session", Model: "model-a", InputTokens: 10, OutputTokens: 2, OccurredAt: startedAt}},
		Messages: []db.Message{{
			SessionID: "batch", Ordinal: 0, Role: "assistant", Model: "model-a",
			Content: "reply",
		}},
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, projectdb.New(database.DB).UpsertSessionWithProjectIdentity(t.Context(),
		db.Session{
			ID: "identity", GroupKey: "identity", Project: "project", Agent: "claude",
			Machine: "local", StartedAt: &startedAt, MessageCount: 1,
		},
		export.ProjectIdentityObservation{
			SessionID: "identity", Project: "project", Machine: "local",
		},
		"project",
	))
	require.NoError(t, database.RefreshSessionName(t.Context(), "rename", &title))
	require.NoError(t, database.RenameSession(t.Context(), "display-rename", &title))

	for _, id := range []string{"upsert", "metadata-update"} {
		stored, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Zero(t, stored.ToolFailureSignalCount, id)
		assert.Empty(t, stored.Outcome, id)
		assert.Equal(t, db.CurrentQualitySignalVersion, stored.QualitySignalVersion, id)
		assert.Zero(t, stored.SecretLeakCount, id)
		assert.Empty(t, stored.SecretsRulesVersion, id)
		findings, err := database.SessionSecretFindings(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, findings, "the write settles findings the row carried: %s", id)
	}

	assertUsageOnlyGroup(t, New(database.DB), "project", "upsert", "replace", "incremental", "metadata-update", "batch", "identity", "rename", "display-rename")
	for _, id := range []string{
		"upsert", "replace", "incremental", "metadata-update", "batch", "identity", "rename", "display-rename",
	} {
		stored, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, stored, id)
		assert.Nil(t, stored.FirstMessage, id)
		assert.Nil(t, stored.DisplayName, id)
		assert.Nil(t, stored.SessionName, id)
		_, hasCheckpoint, err := database.GetParserCheckpointBlobs(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, hasCheckpoint, id)
		var stateCount int
		require.NoError(t, database.Reader().QueryRow(t.Context(),
			`SELECT COUNT(*) FROM session_signal_state WHERE session_id = ?`, id,
		).Scan(&stateCount))
		assert.Zero(t, stateCount, id)

		pins, err := database.ListPinnedMessages(t.Context(), id, "")
		require.NoError(t, err)
		for _, pin := range pins {
			assert.Nil(t, pin.Note, id)
		}
	}
}

func TestUsageOnlyTitleChangesRollBackWhenCleanupFails(t *testing.T) {
	for _, name := range []string{"refresh", "rename"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			title, prompt, note := "provider title · Aug 31 10:00", "original prompt", "pinned note"
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "title-update", Project: "project", Agent: "claude", Machine: "local",
				SessionName: &title, FirstMessage: &prompt, GroupKey: "job-a", StartedAt: new("2026-08-31T10:00:00Z"),
			}))
			require.NoError(t, database.RenameSession(t.Context(), "title-update", &title))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID: "title-update", Ordinal: 0, Role: "assistant", Content: "reply", Model: "model-a", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`),
			}}))
			messages, err := database.GetAllMessages(t.Context(), "title-update")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			_, err = database.PinMessage(t.Context(), "title-update", messages[0].ID, &note)
			require.NoError(t, err)
			before, err := database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			require.NotNil(t, before)
			_, err = database.Writer().Exec(t.Context(), `
				CREATE TRIGGER fail_title_cleanup
				BEFORE UPDATE OF note ON pinned_messages
				BEGIN SELECT RAISE(ABORT, 'injected note cleanup failure'); END`)
			require.NoError(t, err)

			database.SetArchiveContent(config.ArchiveContentUsage)
			update := database.RefreshSessionName
			if name == "rename" {
				update = database.RenameSession
			}
			require.ErrorContains(t, update(t.Context(), "title-update", &title), "injected note cleanup failure")
			after, err := database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			assert.Equal(t, before, after, "cleanup failure must roll back the entire title update")
			pins, err := database.ListPinnedMessages(t.Context(), "title-update", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, &note, pins[0].Note)

			_, err = database.Writer().Exec(t.Context(), "DROP TRIGGER fail_title_cleanup")
			require.NoError(t, err)
			require.NoError(t, update(t.Context(), "title-update", &title))
			after, err = database.GetSessionFull(t.Context(), "title-update")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Nil(t, after.FirstMessage)
			assert.Nil(t, after.DisplayName)
			assert.Nil(t, after.SessionName)
			assertUsageOnlyGroup(t, database, "project", "job-a")
			pins, err = database.ListPinnedMessages(t.Context(), "title-update", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Nil(t, pins[0].Note)
		})
	}
}

func assertUsageOnlyGroup(t *testing.T, database *Annotation, project string, keys ...string) {
	t.Helper()
	rows, err := usagedb.New(database.DB).GetTopSessionsByCost(t.Context(), usagedb.UsageFilter{ProjectLabels: []string{project}, TopSessionsByGroup: true}, 100)
	require.NoError(t, err)
	require.Len(t, rows, len(keys))
	byKey := make(map[string]usagedb.TopSessionEntry, len(rows))
	for _, row := range rows {
		byKey[row.GroupKey] = row
	}
	for _, key := range keys {
		require.Contains(t, byKey, key)
		assert.Empty(t, byKey[key].GroupLabel)
		assert.Equal(t, key, byKey[key].DisplayName)
	}
}
