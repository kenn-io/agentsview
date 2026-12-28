package rebuilddb

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/artifactdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCopyOrphanedDataCodexTrashIsNotAReparse(t *testing.T) {
	for _, trash := range []bool{false, true} {
		t.Run(fmt.Sprintf("trash=%t", trash), func(t *testing.T) {
			ctx := t.Context()
			source := testDB(t)
			path := "/history/rollout.jsonl"
			coretest.InsertSession(t, source.DB, "old", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.FilePath = &path
			})
			require.NoError(t, source.InsertMessages(ctx, []db.Message{{SessionID: "old", Ordinal: 0, Role: "user", Content: "retained history"}}))
			destination := testDB(t)
			coretest.InsertSession(t, destination.DB, "new", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.FilePath = &path
			})
			if trash {
				require.NoError(t, destination.SoftDeleteSession(ctx, "new"))
			}
			sourcePath := source.Path()
			require.NoError(t, source.Close())
			copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
			require.NoError(t, err)
			if trash {
				assert.Equal(t, 1, copied)
				messages, err := destination.GetAllMessages(ctx, "old")
				require.NoError(t, err)
				require.Len(t, messages, 1)
				assert.Equal(t, "retained history", messages[0].Content)
			} else {
				assert.Zero(t, copied)
				session, err := destination.GetSessionFull(ctx, "old")
				require.NoError(t, err)
				assert.Nil(t, session)
			}
		})
	}
}

func TestCopySyncStateQueuesBothRecordedLocalArtifactIdentities(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	require.NoError(t, source.SetSyncState(ctx, "artifact_origin_id", "origin-a"))
	require.NoError(t, source.SetSyncState(ctx, "artifact_local_machine_name", "previous-machine"))
	require.NoError(t, source.SetSyncState(ctx, "artifact_local_installation_id", "installation-a"))

	replacement := testDB(t)
	for _, machine := range []string{"local", "previous-machine", "installation-a", "other-machine"} {
		require.NoError(t, replacement.UpsertSession(ctx, db.Session{
			ID: machine, Machine: machine, Agent: "claude", Project: "project-a",
		}))
	}
	require.NoError(t, replacement.CopySyncStateFrom(t.Context(), source.Path()))
	queued, err := artifactdb.New(replacement.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	ids := make([]string, 0, len(queued))
	for _, item := range queued {
		ids = append(ids, item.SessionID)
	}
	assert.ElementsMatch(t, []string{"local", "previous-machine", "installation-a"}, ids)
}

func TestCopySyncStatePreservesArtifactImportAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	work := artifactImportTestWork("peer-a1b2c3", 2)
	require.NoError(t, artifactdb.New(source).EnqueueArtifactImport(ctx, work))
	attempt, err := artifactdb.New(source).ReserveArtifactImportAttemptGeneration(ctx)
	require.NoError(t, err)
	pending, err := artifactdb.New(source).PendingArtifactImports(
		ctx,
		attempt,
		10,
	)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	marked, err := artifactdb.New(source).MarkArtifactImportAttempted(
		ctx, pending[0], attempt,
	)
	require.NoError(t, err)
	require.True(t, marked)
	marked, err = artifactdb.New(source).MarkArtifactImportQuarantinePending(ctx, pending[0])
	require.NoError(t, err)
	require.True(t, marked)

	head := artifactdb.ArtifactPeerCheckpointHead{
		Origin:           work.Origin,
		Sequence:         2,
		CheckpointSHA256: strings.Repeat("d", 64),
		CheckpointSize:   99,
	}
	_, err = artifactdb.New(source).RecordArtifactPeerCheckpointHead(ctx, head)
	require.NoError(t, err)
	landing := artifactdb.ArtifactCheckpointLanding(head)
	sessionMap := map[string]string{
		head.Origin + "~one": strings.Repeat("e", 64),
	}
	imported := artifactdb.ArtifactImportedSession{
		Origin:            head.Origin,
		GID:               head.Origin + "~one",
		ManifestHash:      sessionMap[head.Origin+"~one"],
		ImportedSessionID: head.Origin + "~one",
	}
	require.NoError(t, artifactdb.New(source).RecordArtifactImportedSession(ctx, imported))
	require.NoError(t, artifactdb.New(source).BeginArtifactCheckpointStage(ctx, landing, 1))
	require.NoError(t, artifactdb.New(source).StageArtifactCheckpointSessions(
		ctx, landing, []artifactdb.ArtifactCheckpointSession{{
			GID: imported.GID, ManifestHash: imported.ManifestHash,
		}},
	))
	require.NoError(t, artifactdb.New(source).CompleteArtifactCheckpointStage(
		ctx, landing, 1,
	))
	require.NoError(t, artifactdb.New(source).RecordArtifactCheckpointLandingFromStage(
		ctx, landing,
	))
	partial := artifactdb.ArtifactCheckpointLanding{
		Origin: "peer-b2c3d4", Sequence: 1,
		CheckpointSHA256: strings.Repeat("f", 64),
		CheckpointSize:   88,
	}
	_, err = artifactdb.New(source).RecordArtifactPeerCheckpointHead(
		ctx, artifactdb.ArtifactPeerCheckpointHead(partial),
	)
	require.NoError(t, err)
	require.NoError(t, artifactdb.New(source).BeginArtifactCheckpointStage(ctx, partial, 2))
	require.NoError(t, artifactdb.New(source).StageArtifactCheckpointSessionPage(
		ctx, partial,
		[]artifactdb.ArtifactCheckpointSession{{
			GID:          partial.Origin + "~partial",
			ManifestHash: strings.Repeat("1", 64),
		}},
		0, 42,
	))
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))

	nextAttempt, err := artifactdb.New(destination.DB).ReserveArtifactImportAttemptGeneration(ctx)
	require.NoError(t, err)
	assert.Greater(t, nextAttempt, attempt)
	pending, err = artifactdb.New(destination.DB).PendingArtifactImports(
		ctx,
		nextAttempt,
		10,
	)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, work.Name, pending[0].Name)
	assert.True(t, pending[0].QuarantinePending)

	gotHead, found, err := artifactdb.New(destination.DB).GetArtifactPeerCheckpointHead(
		ctx, head.Origin,
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, head, gotHead)
	gotLanding, gotMap, found, err := artifactdb.New(destination.DB).GetArtifactCheckpointLanding(ctx, head.Origin)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, landing, gotLanding)
	assert.Equal(t, sessionMap, gotMap)
	gotProvenance, err := artifactdb.New(destination.DB).ArtifactImportedManifestHashes(
		ctx, head.Origin, []string{imported.GID},
	)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		imported.GID: imported.ManifestHash,
	}, gotProvenance)
	require.NoError(t, artifactdb.New(destination.DB).BeginArtifactCheckpointStage(ctx, partial, 2))
	progress, err := artifactdb.New(destination.DB).ArtifactCheckpointStageProgress(ctx, partial)
	require.NoError(t, err)
	assert.False(t, progress.Complete)
	assert.Equal(t, 1, progress.DecodedCount)
	assert.Equal(t, int64(42), progress.DecodeOffset)
}

func TestFullResyncPreservesImportedSessionUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	origin := "peer-a1b2c3"
	gid := origin + "~native-session"
	coretest.InsertSession(t, source, gid, "project", func(session *db.Session) {
		session.Machine = origin
	})
	ordinal := 2
	require.NoError(t, usagedb.New(source).ReplaceSessionUsageEvents(ctx, gid, []db.UsageEvent{{
		SessionID:                gid,
		MessageOrdinal:           &ordinal,
		Source:                   "artifact",
		Model:                    "example-model",
		InputTokens:              101,
		OutputTokens:             29,
		CacheCreationInputTokens: 11,
		CacheReadInputTokens:     7,
		ReasoningTokens:          5,
		CostStatus:               "reported",
		CostSource:               "provider",
		OccurredAt:               "2026-07-29T12:00:00Z",
		DedupKey:                 "imported-usage",
	}}))

	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))
	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	require.Equal(t, 1, copied)

	events, err := usagedb.New(destination.DB).GetUsageEvents(ctx, gid)
	require.NoError(t, err)
	require.Len(t, events, 1)
	events[0].ID = 0
	assert.Equal(t, db.UsageEvent{
		SessionID:                gid,
		MessageOrdinal:           &ordinal,
		Source:                   "artifact",
		Model:                    "example-model",
		InputTokens:              101,
		OutputTokens:             29,
		CacheCreationInputTokens: 11,
		CacheReadInputTokens:     7,
		ReasoningTokens:          5,
		CostStatus:               "reported",
		CostSource:               "provider",
		OccurredAt:               "2026-07-29T12:00:00Z",
		DedupKey:                 "imported-usage",
	}, events[0])
}

func TestCopySyncStateAcceptsDatabaseWithoutArtifactImportTables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "old.db")
	source, err := sql.Open("sqlite3", db.MakeDSN(sourcePath, false))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `CREATE TABLE pg_sync_state (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))
}

func TestCopySyncStateRejectsIncompatibleCheckpointStages(t *testing.T) {
	tests := []struct {
		name               string
		sourceEntries      []artifactdb.ArtifactCheckpointSession
		destinationEntries []artifactdb.ArtifactCheckpointSession
		sourceOffset       int64
		destinationOffset  int64
		complete           bool
	}{
		{
			name: "complete stages have different session sets",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~three", ManifestHash: strings.Repeat("3", 64)},
			},
			complete: true,
		},
		{
			name: "partial stages have different decoded prefixes",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			sourceOffset:      10,
			destinationOffset: 10,
		},
		{
			name: "partial stage count and cursor progress cross",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
			},
			sourceOffset:      10,
			destinationOffset: 20,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sourcePath := filepath.Join(dir, "source.db")
			source := coretest.OpenUnmanaged(t, sourcePath, "source")
			landing := artifactdb.ArtifactCheckpointLanding{
				Origin:           "peer-a1b2c3",
				Sequence:         4,
				CheckpointSHA256: strings.Repeat("a", 64),
				CheckpointSize:   91,
			}
			stageCheckpointForCopyTest(
				t, source, landing, tc.sourceEntries,
				tc.sourceOffset, tc.complete,
			)
			require.NoError(t, source.Close())

			destination := New(coretest.OpenUnmanaged(
				t, filepath.Join(dir, "destination.db"), "destination",
			))
			defer destination.Close()
			stageCheckpointForCopyTest(
				t, destination.DB, landing, tc.destinationEntries,
				tc.destinationOffset, tc.complete,
			)

			err := destination.CopySyncStateFrom(t.Context(), sourcePath)
			require.ErrorIs(t, err, artifactdb.ErrArtifactImportConflict)
		})
	}
}

func TestCopySyncStateMergesCompatibleCheckpointStagePrefix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	landing := artifactdb.ArtifactCheckpointLanding{
		Origin:           "peer-a1b2c3",
		Sequence:         4,
		CheckpointSHA256: strings.Repeat("a", 64),
		CheckpointSize:   91,
	}
	one := artifactdb.ArtifactCheckpointSession{
		GID: landing.Origin + "~one", ManifestHash: strings.Repeat("1", 64),
	}
	two := artifactdb.ArtifactCheckpointSession{
		GID: landing.Origin + "~two", ManifestHash: strings.Repeat("2", 64),
	}
	stageCheckpointForCopyTest(
		t, source, landing, []artifactdb.ArtifactCheckpointSession{one, two}, 20, false,
	)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	stageCheckpointForCopyTest(
		t, destination.DB, landing, []artifactdb.ArtifactCheckpointSession{one}, 10, false,
	)

	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))
	progress, err := artifactdb.New(destination.DB).ArtifactCheckpointStageProgress(ctx, landing)
	require.NoError(t, err)
	assert.False(t, progress.Complete)
	assert.Equal(t, 2, progress.DecodedCount)
	assert.Equal(t, int64(20), progress.DecodeOffset)
	var stagedCount int
	require.NoError(t, destination.Reader().QueryRowContext(ctx, `
		SELECT count(*)
		FROM artifact_checkpoint_stage_sessions
		WHERE origin = ? AND sequence = ?`,
		landing.Origin, landing.Sequence,
	).Scan(&stagedCount))
	assert.Equal(t, 2, stagedCount)
}

func TestCopyOrphanedDataPreservesHermesCronGroups(t *testing.T) {
	for _, legacySchema := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy schema=%t", legacySchema), func(t *testing.T) {
			ctx := t.Context()
			srcPath := filepath.Join(t.TempDir(), "old.db")
			src := coretest.OpenUnmanaged(t, srcPath, "src")
			cases := []struct {
				id, agent, stored string
			}{
				{"hermes:cron_job-a_20261009_120000", "hermes", ""},
				{"augure-desktop:cron_job.b-c_20261009_120000", "augure-desktop", ""},
				{"imported:hermes:cron_job-a_20261009_120000", "hermes", ""},
			}
			if !legacySchema {
				cases = append(cases, struct{ id, agent, stored string }{
					"hermes:cron_job-a_20261009_140000", "hermes", "retained-job",
				}, struct{ id, agent, stored string }{
					"hermes:20261009_140000_abcdef", "hermes", "retained-job",
				}, struct{ id, agent, stored string }{
					"imported:augure-desktop:cron_job-a_20261009_140000", "augure-desktop", "retained-job",
				})
			}
			for _, tc := range cases {
				require.NoError(t, src.UpsertSession(ctx, db.Session{ID: tc.id, Agent: tc.agent, Project: "hermes-cron", GroupKey: tc.stored}))
			}
			require.NoError(t, src.Close())
			if legacySchema {
				conn, err := sql.Open("sqlite3", srcPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx, db.UsageChangeJournalTriggerDropsSQL+`DROP TRIGGER IF EXISTS artifact_sessions_update_queue; ALTER TABLE sessions DROP COLUMN group_key`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			dst := testDB(t)
			count, err := dst.CopyOrphanedDataFrom(t.Context(), srcPath)
			require.NoError(t, err)
			assert.Equal(t, len(cases), count)
			for _, tc := range cases {
				session, err := dst.GetSession(ctx, tc.id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, tc.stored, session.GroupKey, tc.id)
			}
		})
	}
}

func TestCopyOrphanedDataPreservesSessionKindAndPromptSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "kind-orphan", "proj", func(s *db.Session) {
		s.SessionKind = "bg"
		s.MessageCount = 2
	})
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "kind-orphan", Ordinal: 0, Role: "user",
			Content: "first", PromptSource: "typed",
		},
		db.Message{
			SessionID: "kind-orphan", Ordinal: 1, Role: "user",
			Content: "second", PromptSource: "queued",
		},
	)
	require.NoError(t, srcDB.Close(), "close source")

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected one orphan")

	session, err := dstDB.GetSession(ctx, "kind-orphan")
	require.NoError(t, err, "get copied session")
	assert.Equal(t, "bg", session.SessionKind)

	msgs, err := dstDB.GetMessages(ctx, "kind-orphan", 0, 10, true)
	require.NoError(t, err, "get copied messages")
	require.Len(t, msgs, 2)
	assert.Equal(t, "typed", msgs[0].PromptSource)
	assert.Equal(t, "queued", msgs[1].PromptSource)
}

func TestCopyOrphanedDataSanitizesCopiedContent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "poison-orphan", "proj")
	coretest.InsertMessages(t, srcDB, coretest.UserMsg("poison-orphan", 0, "clean"))
	var messageID int64
	require.NoError(t, srcDB.Writer().QueryRowContext(ctx,
		`SELECT id FROM messages WHERE session_id = ? AND ordinal = 0`,
		"poison-orphan",
	).Scan(&messageID), "query source message id")

	messageContent := "message\x00body\x01\nkept"
	toolInput := "{\"cmd\":\"tool\x00input\x04\"}"
	emptyToolInput := "\x00\x04"
	toolResult := "tool\x00result\x02"
	emptyToolResult := "\x00\x04"
	eventContent := "event\x00content\x03"
	const (
		messageLengthExcess = 7
		toolLengthExcess    = 11
		eventLengthExcess   = 5
		emptyResultLength   = 7
	)
	_, err := srcDB.Writer().ExecContext(ctx,
		`UPDATE messages
		 SET content = ?, content_length = ?
		 WHERE id = ?`,
		messageContent, len(messageContent)+messageLengthExcess, messageID,
	)
	require.NoError(t, err, "plant poisoned message")
	_, err = srcDB.Writer().ExecContext(ctx,
		`INSERT INTO tool_calls (
			message_id, session_id, tool_name, category,
			tool_use_id, input_json, result_content_length,
			result_content, call_index
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		messageID, "poison-orphan", "Read", "file", "tool-1",
		toolInput, len(toolResult)+toolLengthExcess, toolResult, 0,
	)
	require.NoError(t, err, "plant poisoned tool call")
	_, err = srcDB.Writer().ExecContext(ctx,
		`INSERT INTO tool_calls (
			message_id, session_id, tool_name, category,
			tool_use_id, input_json, call_index
		) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		messageID, "poison-orphan", "Read", "file", "tool-empty",
		emptyToolInput, 1,
	)
	require.NoError(t, err, "plant empty-sanitized tool input")
	_, err = srcDB.Writer().ExecContext(ctx,
		`INSERT INTO tool_calls (
			message_id, session_id, tool_name, category,
			tool_use_id, result_content_length, result_content,
			call_index
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		messageID, "poison-orphan", "Read", "file", "tool-empty-result",
		emptyResultLength, emptyToolResult, 2,
	)
	require.NoError(t, err, "plant empty-sanitized tool result")
	_, err = srcDB.Writer().ExecContext(ctx,
		`INSERT INTO tool_result_events (
			session_id, tool_call_message_ordinal, call_index,
			tool_use_id, source, status, content, content_length,
			event_index
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"poison-orphan", 0, 0, "tool-1", "tool_result", "ok",
		eventContent, len(eventContent)+eventLengthExcess, 0,
	)
	require.NoError(t, err, "plant poisoned tool result event")
	// Dirty content only exists in archives written before
	// SanitizedSourceDataVersion; sources at or above it skip the
	// sanitize pass entirely.
	_, err = srcDB.Writer().ExecContext(ctx, fmt.Sprintf(
		"PRAGMA user_version = %d", db.SanitizedSourceDataVersion-1,
	))
	require.NoError(t, err, "downgrade source data version")
	require.NoError(t, srcDB.EnableArchiveOnly(ctx))
	require.NoError(t, srcDB.Close(), "close source")

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected one orphan")

	var gotMessage string
	var gotMessageLength int
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT content, content_length
		 FROM messages
		 WHERE session_id = ? AND ordinal = 0`,
		"poison-orphan",
	).Scan(&gotMessage, &gotMessageLength), "query copied message")
	wantMessage := db.SanitizeUTF8(messageContent)
	assert.Equal(t, wantMessage, gotMessage)
	assert.Equal(t, len(wantMessage)+messageLengthExcess, gotMessageLength)

	var gotToolInput string
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT input_json
		 FROM tool_calls
		 WHERE session_id = ? AND call_index = 0`,
		"poison-orphan",
	).Scan(&gotToolInput), "query copied tool input")
	assert.Equal(t, db.SanitizeUTF8(toolInput), gotToolInput)

	var gotEmptyToolInput sql.NullString
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT input_json
		 FROM tool_calls
		 WHERE session_id = ? AND call_index = 1`,
		"poison-orphan",
	).Scan(&gotEmptyToolInput), "query empty copied tool input")
	assert.False(t, gotEmptyToolInput.Valid)

	var gotToolResult string
	var gotToolResultLength int
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT result_content, result_content_length
		 FROM tool_calls
		 WHERE session_id = ? AND call_index = 0`,
		"poison-orphan",
	).Scan(&gotToolResult, &gotToolResultLength), "query copied tool call")
	wantToolResult := db.SanitizeUTF8(toolResult)
	assert.Equal(t, wantToolResult, gotToolResult)
	assert.Equal(t, len(wantToolResult)+toolLengthExcess, gotToolResultLength)

	var gotEmptyToolResult sql.NullString
	var gotEmptyToolResultLength sql.NullInt64
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT result_content, result_content_length
		 FROM tool_calls
		 WHERE session_id = ? AND call_index = 2`,
		"poison-orphan",
	).Scan(
		&gotEmptyToolResult,
		&gotEmptyToolResultLength,
	), "query empty copied tool call result")
	assert.False(t, gotEmptyToolResult.Valid)
	require.True(t, gotEmptyToolResultLength.Valid)
	assert.Equal(t, int64(emptyResultLength-len(emptyToolResult)),
		gotEmptyToolResultLength.Int64,
	)

	var gotEventContent string
	var gotEventLength int
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
		`SELECT content, content_length
		 FROM tool_result_events
		 WHERE session_id = ? AND event_index = 0`,
		"poison-orphan",
	).Scan(&gotEventContent, &gotEventLength), "query copied tool result event")
	wantEventContent := db.SanitizeUTF8(eventContent)
	assert.Equal(t, wantEventContent, gotEventContent)
	assert.Equal(t, len(wantEventContent)+eventLengthExcess, gotEventLength)
}

// TestCopySkipsSanitizeForSanitizedSource guards the resync fast
// path: each sanitize pass is skipped once the source data version
// proves ingest already sanitized that field — content/results at
// SanitizedSourceDataVersion, input_json at the later
// sanitizedInputSourceDataVersion — and skipped rows survive the
// copy verbatim.
func TestCopySkipsSanitizeForSanitizedSource(t *testing.T) {
	const rawContent = "nul\x00byte\x01kept"
	const rawToolInput = "{\"cmd\":\"a\x00b\x01\"}"
	const rawToolResult = "result\x00kept\x01"
	copies := []struct {
		name  string
		trash bool
		copy  func(dst *Rebuild, srcPath string) (int, error)
	}{
		{
			name: "orphaned",
			copy: func(dst *Rebuild, srcPath string) (int, error) {
				return dst.CopyOrphanedDataFrom(t.Context(), srcPath)
			},
		},
		{
			name:  "trashed",
			trash: true,
			copy: func(dst *Rebuild, srcPath string) (int, error) {
				ids, err := dst.CopyTrashedDataFrom(t.Context(), srcPath)
				return len(ids), err
			},
		},
	}
	versions := []struct {
		name          string
		sourceVersion int
		wantInput     string
	}{
		{
			// Ingest at v58 sanitized content and results but not
			// input_json, so only the input pass runs for it.
			name:          "content-sanitized source pays input pass",
			sourceVersion: db.SanitizedSourceDataVersion,
			wantInput:     db.SanitizeUTF8(rawToolInput),
		},
		{
			// A source at the input watermark is fully clean; every
			// pass is skipped and rows copy verbatim.
			name:          "fully sanitized source copies verbatim",
			sourceVersion: sanitizedInputSourceDataVersion,
			wantInput:     rawToolInput,
		},
	}
	for _, cp := range copies {
		for _, ver := range versions {
			t.Run(cp.name+"/"+ver.name, func(t *testing.T) {
				ctx := t.Context()
				dir := t.TempDir()
				srcPath := filepath.Join(dir, "old.db")
				srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
				coretest.InsertSession(t, srcDB, "sess", "proj")
				coretest.InsertMessages(t, srcDB, coretest.UserMsg("sess", 0, "clean"))
				_, err := srcDB.Writer().ExecContext(ctx,
					`UPDATE messages SET content = ? WHERE session_id = ?`,
					rawContent, "sess",
				)
				require.NoError(t, err, "plant raw content")
				var messageID int64
				require.NoError(t, srcDB.Writer().QueryRowContext(ctx,
					`SELECT id FROM messages WHERE session_id = ?`, "sess",
				).Scan(&messageID), "read message id")
				_, err = srcDB.Writer().ExecContext(ctx,
					`INSERT INTO tool_calls (
						message_id, session_id, tool_name, category,
						tool_use_id, input_json, result_content_length,
						result_content, call_index
					) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					messageID, "sess", "Bash", "execution", "tool-1",
					rawToolInput, len(rawToolResult), rawToolResult, 0,
				)
				require.NoError(t, err, "plant raw tool call")
				_, err = srcDB.Writer().ExecContext(ctx, fmt.Sprintf(
					"PRAGMA user_version = %d", ver.sourceVersion,
				))
				require.NoError(t, err, "set source data version")
				if cp.trash {
					require.NoError(t, srcDB.SoftDeleteSession(ctx, "sess"),
						"soft delete source session")
				}
				require.NoError(t, srcDB.Close(), "close source")

				dstDB := coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst")
				defer dstDB.Close()
				count, err := cp.copy(New(dstDB), srcPath)
				require.NoError(t, err, "copy from source")
				require.Equal(t, 1, count, "copied sessions")

				var got string
				require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
					`SELECT content FROM messages WHERE session_id = ?`,
					"sess",
				).Scan(&got), "query copied message")
				assert.Equal(t, rawContent, got,
					"content-sanitized source must copy content verbatim")

				var gotInput, gotResult string
				require.NoError(t, dstDB.Reader().QueryRowContext(ctx,
					`SELECT input_json, result_content
					 FROM tool_calls WHERE session_id = ?`,
					"sess",
				).Scan(&gotInput, &gotResult), "query copied tool call")
				assert.Equal(t, ver.wantInput, gotInput)
				assert.Equal(t, rawToolResult, gotResult,
					"tool result must copy verbatim for sanitized sources")
			})
		}
	}
}

func TestCopySessionMetadataAfterReparseKeepsOneRewindCopy(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	write := coretest.MessageCountWrite("rewind", 2)
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	msgs, err := source.GetAllMessages(ctx, "rewind")
	require.NoError(t, err)
	_, err = annotationdb.New(source.DB).PinMessage(ctx, "rewind", msgs[1].ID, coretest.Ptr("lost reply"))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "clone.db")
	_, err = source.Writer().ExecContext(ctx, "VACUUM INTO ?", path)
	require.NoError(t, err)
	cloneCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	clone := New(cloneCore)
	defer clone.Close()
	write = coretest.MessageCountWrite("rewind", 1)
	write.KeepTrashedCopyOnlyOnPinLoss = true
	_, err = clone.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	copies := coretest.TrashedSessionIDs(t, clone.DB)
	require.Len(t, copies, 1)
	require.NoError(t, clone.CopySessionMetadataFrom(ctx, source.Path()))
	assert.Equal(t, copies, coretest.TrashedSessionIDs(t, clone.DB))
}

func TestCopySessionMetadataDoesNotCarryRevisionCounters(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	_, err := source.Writer().ExecContext(t.Context(), `
		INSERT INTO archive_metadata (key, value) VALUES ('usage_pricing_revision', '42'), ('analytics_change_revision', '42')`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination"))
	defer destination.Close()
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	var revision string
	err = destination.Reader().QueryRowContext(t.Context(), `
		SELECT value FROM archive_metadata WHERE key = 'usage_pricing_revision'`).Scan(&revision)
	require.ErrorIs(t, err, sql.ErrNoRows)
	err = destination.Reader().QueryRowContext(t.Context(), `
		SELECT value FROM archive_metadata WHERE key = 'analytics_change_revision'`).Scan(&revision)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// A full resync keeps an imported Codex cloud chat's account key, so the
// rebuilt archive still reports the chat under its account.
func TestFullResyncPreservesImportedCodexCloudAccount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	gid := "peer-a1b2c3~codex-cloud:thread-1"
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: gid, Project: "project", Machine: "peer-a1b2c3", Agent: "codex-cloud",
		},
		CodexCloudAccount: "0f1e2d3c4b5a69788796a5b4c3d2e1f0",
	}})
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination"))
	defer destination.Close()
	copied, err := destination.CopyOrphanedDataFrom(ctx, sourcePath)
	require.NoError(t, err)
	require.Equal(t, 1, copied)

	var account string
	require.NoError(t, destination.Reader().QueryRowContext(ctx,
		`SELECT account_key FROM codex_cloud_accounts WHERE session_id = ?`, gid).Scan(&account))
	assert.Equal(t, "0f1e2d3c4b5a69788796a5b4c3d2e1f0", account)
}

func TestCopyOrphanedDataKeepsStartCwd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	coretest.InsertSession(t, source.DB, "orphan-start", "project", func(s *db.Session) { s.StartCwd = "/work/start" })
	destination := testDB(t)
	_, err := destination.CopyOrphanedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	var folder string
	require.NoError(t, destination.Reader().QueryRowContext(ctx, `SELECT start_cwd FROM sessions WHERE id = 'orphan-start'`).Scan(&folder))
	assert.Equal(t, "/work/start", folder)
}
