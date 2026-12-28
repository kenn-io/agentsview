package db_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSessionPushRejectsArchiveOnly(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	require.NoError(t, d.EnableArchiveOnly(ctx))
	receipt, write := coretest.SessionPushFixture("snapshot")
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.ErrorIs(t, err, db.ErrArchiveOnly)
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
	d := coretest.Open(t)
	_, err := d.Writer().ExecContext(t.Context(), "PRAGMA user_version = 175")
	require.NoError(t, err)
	receipt, write := coretest.SessionPushFixture("snapshot")
	_, err = d.ApplySessionPush(t.Context(), receipt, write)
	require.ErrorIs(t, err, db.ErrSessionPushNeedsUpgrade)
	stored, err := d.GetSession(t.Context(), "snapshot")
	require.NoError(t, err)
	assert.Nil(t, stored)
	_, err = d.Writer().ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", db.SessionPushDataVersion))
	require.NoError(t, err)
	created, err := d.ApplySessionPush(t.Context(), receipt, write)
	require.NoError(t, err)
	assert.True(t, created)
}

func TestSessionPushTranscriptsArchiveInvalidatesDiscardedToolSignals(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy), func(t *testing.T) {
			d := coretest.Open(t)
			d.SetArchiveContent(policy)
			d.SetToolResultImages(config.ToolResultImagesDrop)
			receipt, write := coretest.SessionPushFixture("snapshot")
			write.Messages = []db.Message{{SessionID: "snapshot", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", InputJSON: `{"path":"sample"}`, ResultContent: "error: failed"}}}}
			write.Messages[0].Content = "answer\x00 retained"
			write.Messages[0].ToolCalls = append(write.Messages[0].ToolCalls, coretest.TestImageMessage("snapshot").ToolCalls[0])
			write.Signals = db.SessionSignalUpdate{ToolFailureSignalCount: 1, ToolRetryCount: 1, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}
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
				assert.Equal(t, db.CurrentQualitySignalVersion, stored.QualitySignalVersion)
			}
			coretest.RequireSessionPushReceipt(t, d, "snapshot")
		})
	}
}

func TestSessionPushWriteFailuresRollBack(t *testing.T) {
	for _, tc := range []struct {
		name, table, message string
	}{
		{"usage", "usage_events", "usage write failed"},
		{"parent", "session_external_parents", "parent write failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := coretest.Open(t)
			receipt, write := coretest.SessionPushFixture("snapshot")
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
			d := coretest.Open(t)
			ctx := t.Context()
			coretest.InsertSession(t, d, "local-spawner", "project")
			coretest.InsertSession(t, d, "launcher", "project")
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "local-spawner", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Task", SubagentSessionID: "snapshot"}}}}))
			receipt, write := coretest.SessionPushFixture("snapshot")
			if mode != "sender" {
				_, err := d.SetSessionExternalParent(ctx, "snapshot", "launcher")
				require.NoError(t, err)
			}
			switch mode {
			case "sender":
				receipt.ExternalParentSessionID = new("launcher")
			case "receiver wins":
				coretest.InsertSession(t, d, "source-parent", "project")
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
			assert.Equal(t, coretest.Ptr("launcher"), session.ParentSessionID)
		})
	}
}

func TestSessionPushRejectsParentCycleWithoutSaving(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesOffload)
	coretest.InsertSession(t, d, "parent", "proj")
	_, err := d.SetSessionExternalParent(ctx, "parent", "snapshot")
	require.NoError(t, err)
	receipt, write := coretest.SessionPushFixture("snapshot")
	write.Messages = []db.Message{coretest.TestImageMessage("snapshot")}
	receipt.ExternalParentSessionID = new("parent")
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.ErrorIs(t, err, db.ErrSessionPushConflict)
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

func TestSessionPushLauncherParentEditableAfterNativeSpawnReference(t *testing.T) {
	for _, action := range []string{"clear", "move"} {
		t.Run(action, func(t *testing.T) {
			d := coretest.Open(t)
			ctx := t.Context()
			coretest.InsertSession(t, d, "first-parent", "proj")
			coretest.InsertSession(t, d, "second-parent", "proj")
			receipt, write := coretest.SessionPushFixture("child")
			receipt.ExternalParentSessionID = new("first-parent")
			_, err := d.ApplySessionPush(ctx, receipt, write)
			require.NoError(t, err)
			link, err := d.GetSessionExternalParent(ctx, "child")
			require.NoError(t, err)
			require.True(t, link.Applied)
			_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: db.Session{ID: "spawner", Agent: "claude", Machine: "local", MessageCount: 1}, Messages: []db.Message{{SessionID: "spawner", Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "child"}}}}, ReplaceMessages: true}})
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
				d := coretest.Open(t)
				d.SetArchiveContent(policy)
				receipt, write := coretest.SessionPushFixture("snapshot")
				write.Session.FirstMessage = coretest.Ptr(prompt)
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
