package db

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

func sessionPushFixture(id string) (SessionPushReceipt, SessionBatchWrite) {
	return SessionPushReceipt{
		SessionID: id, SourceOrigin: "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PayloadHash: strings.Repeat("a", 64),
	}, SessionBatchWrite{
		Session:     Session{ID: id, Project: "project", Machine: "source-machine", Agent: "claude", MessageCount: 1, UserMessageCount: 1},
		Messages:    []Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "first snapshot", ContentLength: 14}},
		UsageEvents: []UsageEvent{{SessionID: id, Source: "session", Model: "model", InputTokens: 10, OutputTokens: 3}},
		DataVersion: CurrentDataVersion(), ReplaceMessages: true,
	}
}

func TestSessionPushRejectsArchiveOnly(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.EnableArchiveOnly(ctx))
	receipt, write := sessionPushFixture("snapshot")
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.ErrorIs(t, err, ErrArchiveOnly)
	assert.False(t, created)
	stored, err := d.GetSession(ctx, "snapshot")
	require.NoError(t, err)
	assert.Nil(t, stored)
	reserved, err := d.SessionPushReservations(ctx, []string{"snapshot"})
	require.NoError(t, err)
	assert.Empty(t, reserved)
}

func TestSessionPushRejectsArchiveAwaitingRebuild(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.Writer().ExecContext(t.Context(), "PRAGMA user_version = 175")
	require.NoError(t, err)
	receipt, write := sessionPushFixture("snapshot")
	_, err = d.ApplySessionPush(t.Context(), receipt, write)
	require.ErrorIs(t, err, ErrSessionPushNeedsUpgrade)
	stored, err := d.GetSession(t.Context(), "snapshot")
	require.NoError(t, err)
	assert.Nil(t, stored)
	_, err = d.Writer().ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", SessionPushDataVersion))
	require.NoError(t, err)
	created, err := d.ApplySessionPush(t.Context(), receipt, write)
	require.NoError(t, err)
	assert.True(t, created)
}

func TestSessionPushTranscriptsArchiveInvalidatesDiscardedToolSignals(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(policy)
			d.SetToolResultImages(config.ToolResultImagesDrop)
			receipt, write := sessionPushFixture("snapshot")
			write.Messages = []Message{{SessionID: "snapshot", Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read", InputJSON: `{"path":"sample"}`, ResultContent: "error: failed"}}}}
			write.Messages[0].Content = "answer\x00 retained"
			write.Messages[0].ToolCalls = append(write.Messages[0].ToolCalls, testImageMessage("snapshot").ToolCalls[0])
			write.Signals = SessionSignalUpdate{ToolFailureSignalCount: 1, ToolRetryCount: 1, QualitySignals: QualitySignals{Version: CurrentQualitySignalVersion}}
			created, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			require.True(t, created)
			stored, err := d.GetSessionFull(t.Context(), "snapshot")
			require.NoError(t, err)
			require.NotNil(t, stored)
			messages, err := d.GetAllMessages(t.Context(), "snapshot")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "answer retained", messages[0].Content)
			require.Len(t, messages[0].ToolCalls, 2)
			if policy == config.ArchiveContentTranscripts {
				assert.Empty(t, messages[0].ToolCalls[0].ResultContent)
				assert.Empty(t, messages[0].ToolCalls[1].ResultContent)
				assert.Zero(t, stored.ToolFailureSignalCount)
				assert.Zero(t, stored.ToolRetryCount)
				assert.Zero(t, stored.QualitySignalVersion)
			} else {
				assert.Equal(t, "error: failed", messages[0].ToolCalls[0].ResultContent)
				assert.Contains(t, messages[0].ToolCalls[1].ResultContent, `"type":"agentsview_image"`)
				assert.NotContains(t, messages[0].ToolCalls[1].ResultContent, "data:image/")
				assert.Equal(t, 1, stored.ToolFailureSignalCount)
				assert.Equal(t, 1, stored.ToolRetryCount)
				assert.Equal(t, CurrentQualitySignalVersion, stored.QualitySignalVersion)
			}
			requireSessionPushReceipt(t, d, "snapshot")
		})
	}
}

func requireSessionPushReceipt(t *testing.T, d *DB, id string) {
	t.Helper()
	var origin, hash string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(),
		`SELECT source_origin, payload_hash FROM session_push_receipts WHERE session_id = ?`, id,
	).Scan(&origin, &hash))
	assert.Equal(t, "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", origin)
	assert.Equal(t, strings.Repeat("a", 64), hash)
}

func TestSessionPushCreatesAndRetryPreservesCuration(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	receipt, write := sessionPushFixture("snapshot")
	started := "2026-08-10T10:00:00Z"
	write.Session.StartedAt = &started
	write.Messages = []Message{testImageMessage("snapshot")}
	write.Messages[0].Content = "first snapshot"
	write.Session.UserMessageCount = 0
	write.Messages[0].Timestamp = started
	write.Messages[0].Model = "model"
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC"}
	usage, err := d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Zero(t, usage.Totals.InputTokens)
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	require.True(t, created)
	usage, err = d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 10, usage.Totals.InputTokens)
	requireSessionPushReceipt(t, d, "snapshot")
	messages, err := d.GetAllMessages(ctx, "snapshot")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "first snapshot", messages[0].Content)
	require.NoError(t, d.RenameSession(ctx, "snapshot", Ptr("local title")))
	_, err = d.StarSession(ctx, "snapshot")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "snapshot", messages[0].ID, Ptr("local note"))
	require.NoError(t, err)
	before, err := d.GetSessionFull(ctx, "snapshot")
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", before.Machine)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesOffload)
	created, err = d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	assert.False(t, created)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	after, err := d.GetSessionFull(ctx, "snapshot")
	require.NoError(t, err)
	assert.Equal(t, before, after, "retry must not touch any session metadata")
	afterMessages, err := d.GetAllMessages(ctx, "snapshot")
	require.NoError(t, err)
	assert.Equal(t, messages, afterMessages, "retry must preserve message IDs")
	pins, err := d.ListPinnedMessages(ctx, "snapshot", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, Ptr("local note"), pins[0].Note)
	stars, err := d.ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	assert.Contains(t, stars, "snapshot")
}

func TestSessionPushWriteFailuresRollBack(t *testing.T) {
	for _, tc := range []struct {
		name, table, message string
	}{
		{"usage", "usage_events", "usage write failed"},
		{"parent", "session_external_parents", "parent write failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			receipt, write := sessionPushFixture("snapshot")
			if tc.name == "parent" {
				receipt.ExternalParentSessionID = new("parent")
			}
			require.NoError(t, d.SetSyncState(t.Context(), "artifact_origin_id", "receiver-origin"))
			require.NoError(t, d.SetSyncState(t.Context(), "artifact_local_machine_name", "local"))
			_, err := d.Writer().ExecContext(t.Context(), `CREATE TRIGGER fail_pushed_write BEFORE INSERT ON `+tc.table+` BEGIN SELECT RAISE(ABORT, '`+tc.message+`'); END`)
			require.NoError(t, err)
			created, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.ErrorContains(t, err, tc.message)
			assert.False(t, created)
			for _, table := range []string{"sessions", "messages", "usage_events", "session_external_parents", "session_push_receipts", "artifact_export_queue"} {
				var count int
				require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
				assert.Zero(t, count, table)
			}
			_, err = d.Writer().ExecContext(t.Context(), "DROP TRIGGER fail_pushed_write")
			require.NoError(t, err)
			created, err = d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			assert.True(t, created, "rollback must not reserve the receipt")
		})
	}
}

func TestSessionPushParentWithExistingLinks(t *testing.T) {
	for _, mode := range []string{"sender", "receiver", "receiver wins"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "local-spawner", "project")
			insertSession(t, d, "launcher", "project")
			require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "local-spawner", Ordinal: 0, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Task", SubagentSessionID: "snapshot"}}}}))
			receipt, write := sessionPushFixture("snapshot")
			if mode != "sender" {
				_, err := d.SetSessionExternalParent(ctx, "snapshot", "launcher")
				require.NoError(t, err)
			}
			switch mode {
			case "sender":
				receipt.ExternalParentSessionID = new("launcher")
			case "receiver wins":
				insertSession(t, d, "source-parent", "project")
				_, err := d.SetSessionExternalParent(ctx, "source-parent", "snapshot")
				require.NoError(t, err)
				receipt.ExternalParentSessionID = new("source-parent")
			}
			created, err := d.ApplySessionPush(ctx, receipt, write)
			require.NoError(t, err)
			require.True(t, created)
			link, err := d.GetSessionExternalParent(ctx, "snapshot")
			require.NoError(t, err)
			assert.Equal(t, "launcher", link.ParentSessionID)
			assert.True(t, link.Applied)
			session, err := d.GetSession(ctx, "snapshot")
			require.NoError(t, err)
			assert.Equal(t, Ptr("launcher"), session.ParentSessionID)
		})
	}
}

func TestSessionPushRejectsParentCycleWithoutSaving(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesOffload)
	insertSession(t, d, "parent", "proj")
	_, err := d.SetSessionExternalParent(ctx, "parent", "snapshot")
	require.NoError(t, err)
	receipt, write := sessionPushFixture("snapshot")
	write.Messages = []Message{testImageMessage("snapshot")}
	receipt.ExternalParentSessionID = new("parent")
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.ErrorIs(t, err, ErrSessionPushConflict)
	assert.False(t, created)
	session, err := d.GetSession(ctx, "snapshot")
	require.NoError(t, err)
	assert.Nil(t, session)
	reserved, err := d.SessionPushReservations(ctx, []string{"snapshot"})
	require.NoError(t, err)
	assert.False(t, reserved["snapshot"])
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestLoadSessionPushDataExactLiveSession(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"parent", "trashed"} {
		_, write := sessionPushFixture(id)
		write.Session.FirstMessage = Ptr("first snapshot")
		write.Session.SessionName = Ptr("agent title")
		_, err := d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{write})
		require.NoError(t, err)
	}
	require.NoError(t, d.RenameSession(ctx, "parent", Ptr("local title")))
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	for _, id := range []string{"missing", "pare", "trashed"} {
		session, data, err := d.LoadSessionPushData(ctx, id, smallArtifactExportLoadLimits())
		require.NoError(t, err)
		assert.Nil(t, session)
		assert.Empty(t, data.Messages)
	}
	session, data, err := d.LoadSessionPushData(ctx, "parent", smallArtifactExportLoadLimits())
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "parent", session.ID)
	assert.Equal(t, Ptr("local title"), session.DisplayName, "keep agent and local names separate for export")
	assert.Equal(t, Ptr("agent title"), session.SessionName)
	require.Len(t, data.Messages, 1)
	assert.Equal(t, "parent", data.Messages[0].SessionID)
	require.Len(t, data.UsageEvents, 1)
	assert.Equal(t, "parent", data.UsageEvents[0].SessionID)
	limits := smallArtifactExportLoadLimits()
	limits.MessageBytes = 1
	_, _, err = d.LoadSessionPushData(ctx, "parent", limits)
	require.ErrorIs(t, err, ErrArtifactExportLimit)
}

func TestSessionPushRejectsDirectTranscriptMutation(t *testing.T) {
	for _, mode := range []string{"batch", "append", "replace", "replace content", "incremental", "usage", "plan", "total", "staged"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			receipt, write := sessionPushFixture("reserved")
			_, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			if strings.HasPrefix(mode, "staged") {
				require.NoError(t, d.UpsertParserCheckpoint(t.Context(), ParserCheckpoint{SessionID: "reserved", Agent: "claude", FilePath: "fixture", Offset: 10}, ParserCheckpointBlobs{Cursor: []byte("cursor"), HashState: []byte("hash")}))
			}
			before, err := d.GetSessionFull(t.Context(), "reserved")
			require.NoError(t, err)
			checkpoint, hasCheckpoint, err := d.GetParserCheckpoint(t.Context(), "reserved")
			require.NoError(t, err)
			blobs, hasBlobs, err := d.GetParserCheckpointBlobs(t.Context(), "reserved")
			require.NoError(t, err)
			switch mode {
			case "batch":
				_, replacement := sessionPushFixture("reserved")
				replacement.Messages[0].Content = "ordinary source replacement"
				_, err = d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{replacement})
			case "append":
				err = d.InsertMessages(t.Context(), []Message{{SessionID: "reserved", Ordinal: 1, Role: "assistant", Content: "new content"}})
			case "replace":
				err = d.ReplaceSessionMessages(t.Context(), "reserved", []Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}})
			case "replace content":
				err = d.ReplaceSessionContent(t.Context(), "reserved", []Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}}, SessionSignalUpdate{}, nil)
			case "incremental":
				err = d.UpdateSessionIncremental(t.Context(), "reserved", IncrementalSessionUpdate{MsgCount: 99})
			case "usage":
				err = d.ReplaceSessionUsageEvents(t.Context(), "reserved", []UsageEvent{{SessionID: "reserved", Source: "session", Model: "model", InputTokens: 999}})
			case "plan":
				err = d.ReplaceSessionPlanUsage(t.Context(), "reserved", &SessionPlanUsage{HasPlanUsage: true, DataStatus: "available"})
			case "total":
				err = d.ReplaceSessionUsageTotal(t.Context(), "reserved", &SessionUsageTotal{Source: "claude_cost_state", Models: []SessionUsageTotalModel{{Model: "model", InputTokens: 999}}})
			case "staged":
				messages := []Message{{SessionID: "reserved", Ordinal: 0, Role: "user", Content: "replacement"}}
				err = d.ReplaceSessionContentStaged(t.Context(), "reserved", messages, newScratchStagedResults(t), nil, nil)
			}
			require.ErrorIs(t, err, ErrSessionPushConflict)
			messages, err := d.GetAllMessages(t.Context(), "reserved")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "first snapshot", messages[0].Content)
			requireSessionPushReceipt(t, d, "reserved")
			after, err := d.GetSessionFull(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, before, after)
			afterCheckpoint, afterHasCheckpoint, err := d.GetParserCheckpoint(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, hasCheckpoint, afterHasCheckpoint)
			assert.Equal(t, checkpoint, afterCheckpoint)
			afterBlobs, afterHasBlobs, err := d.GetParserCheckpointBlobs(t.Context(), "reserved")
			require.NoError(t, err)
			assert.Equal(t, hasBlobs, afterHasBlobs)
			assert.Equal(t, blobs, afterBlobs)
		})
	}
}

func TestSessionPushLauncherParentEditableAfterNativeSpawnReference(t *testing.T) {
	for _, action := range []string{"clear", "move"} {
		t.Run(action, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "first-parent", "proj")
			insertSession(t, d, "second-parent", "proj")
			receipt, write := sessionPushFixture("child")
			receipt.ExternalParentSessionID = new("first-parent")
			_, err := d.ApplySessionPush(ctx, receipt, write)
			require.NoError(t, err)
			link, err := d.GetSessionExternalParent(ctx, "child")
			require.NoError(t, err)
			require.True(t, link.Applied)
			_, err = d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{{Session: Session{ID: "spawner", Agent: "claude", Machine: "local", MessageCount: 1}, Messages: []Message{{SessionID: "spawner", Role: "assistant", HasToolUse: true, ToolCalls: []ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "child"}}}}, ReplaceMessages: true}})
			require.NoError(t, err)
			if action == "clear" {
				_, err = d.ClearSessionExternalParent(ctx, "child")
			} else {
				_, err = d.SetSessionExternalParent(ctx, "child", "second-parent")
			}
			require.NoError(t, err)
			child, err := d.GetSessionFull(ctx, "child")
			require.NoError(t, err)
			require.NotNil(t, child)
			if action == "clear" {
				assert.Nil(t, child.ParentSessionID)
			} else {
				assert.Equal(t, new("second-parent"), child.ParentSessionID)
			}
		})
	}
}

// A push carries the links the parser recorded, as an export does. The
// receiver derives prompt links from the pushed messages itself.
func TestLoadSessionPushDataCarriesStructuredPRLinks(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	recorded, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
	require.True(t, ok)
	require.NoError(t, d.UpsertSession(t.Context(), Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude", PRLinks: []PRLink{recorded},
	}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", []Message{
		{SessionID: "session", Ordinal: 1, Role: "user", Content: "review https://github.com/o/r/pull/8"},
	}))

	session, _, err := d.LoadSessionPushData(t.Context(), "session", smallArtifactExportLoadLimits())

	require.NoError(t, err)
	require.NotNil(t, session)
	require.Len(t, session.PRLinks, 1)
	assert.Equal(t, "https://github.com/o/r/pull/1", session.PRLinks[0].URL)
}

func TestSessionPushKeepsAcceptedPlanVisible(t *testing.T) {
	const prompt = "Implement the following plan:\n\n# Plan\n- step"
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, tc := range []struct {
			name      string
			subtype   string
			automated bool
		}{
			{"accepted", parser.SourceSubtypeAcceptedPlan, false},
			{"pasted", "", true},
		} {
			t.Run(string(policy)+"/"+tc.name, func(t *testing.T) {
				d := testDB(t)
				d.SetArchiveContent(policy)
				receipt, write := sessionPushFixture("snapshot")
				write.Session.FirstMessage = Ptr(prompt)
				write.Messages[0].Content = prompt
				write.Messages[0].ContentLength = len(prompt)
				write.Messages[0].SourceSubtype = tc.subtype
				created, err := d.ApplySessionPush(t.Context(), receipt, write)
				require.NoError(t, err)
				require.True(t, created)
				stored, err := d.GetSession(t.Context(), "snapshot")
				require.NoError(t, err)
				require.NotNil(t, stored)
				assert.Equal(t, tc.automated, stored.IsAutomated)
			})
		}
	}
}
