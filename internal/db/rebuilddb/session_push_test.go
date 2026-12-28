package rebuilddb

import (
	"os"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionPushConflictsDoNotOverwrite(t *testing.T) {
	for _, kind := range []string{"hash", "origin", "unowned", "trash", "excluded", "inherited-trash", "machine-adopted"} {
		t.Run(kind, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			id := "snapshot"
			if kind == "inherited-trash" {
				d = upgradedCodexTrash(t)
				id = legacyTrashMissingPage
			}
			receipt, write := coretest.SessionPushFixture(id)
			write.Messages = []db.Message{coretest.TestImageMessage(id)}
			write.Messages[0].Content = "first snapshot"
			write.Session.UserMessageCount = 0
			switch kind {
			case "inherited-trash":
				write.Session.Agent = "codex"
			case "unowned", "excluded":
				_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
				require.NoError(t, err)
			default:
				created, err := d.ApplySessionPush(ctx, receipt, write)
				require.NoError(t, err)
				require.True(t, created)
			}
			switch kind {
			case "machine-adopted":
				_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET machine='different-owner' WHERE id=?`, id)
				require.NoError(t, err)
			case "hash":
				receipt.PayloadHash = strings.Repeat("b", 64)
				write.Messages[0].Content = "changed snapshot"
			case "origin":
				receipt.SourceOrigin = "archive-b"
			case "trash":
				require.NoError(t, d.SoftDeleteSession(ctx, id))
			case "excluded":
				require.NoError(t, d.DeleteSession(ctx, id))
			}
			before, err := d.GetArtifactExportSession(ctx, id)
			require.NoError(t, err)
			dir := t.TempDir()
			d.SetAssetsDir(dir)
			d.SetToolResultImages(config.ToolResultImagesOffload)
			created, err := d.ApplySessionPush(ctx, receipt, write)
			require.ErrorIs(t, err, db.ErrSessionPushConflict)
			assert.False(t, created)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries, "a rejected or unchanged push must not publish image objects")
			after, err := d.GetArtifactExportSession(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			messages, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			if kind == "excluded" || kind == "inherited-trash" {
				assert.Empty(t, messages)
			} else {
				require.Len(t, messages, 1)
				assert.Equal(t, "first snapshot", messages[0].Content)
			}
			if kind == "inherited-trash" || kind == "excluded" {
				var receipts int
				require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM session_push_receipts WHERE session_id=?`, id).Scan(&receipts))
				assert.Zero(t, receipts)
			}
		})
	}
}

func TestSessionPushRebuildPreservesReceiptsAndCuration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	for _, id := range []string{"live", "trashed", "purged"} {
		receipt, write := coretest.SessionPushFixture(id)
		if id == "live" {
			receipt.ExternalParentSessionID = new("launcher")
		}
		created, err := source.ApplySessionPush(ctx, receipt, write)
		require.NoError(t, err)
		require.True(t, created)
		require.NoError(t, source.RenameSession(ctx, id, coretest.Ptr("local title")))
		_, err = annotationdb.New(source.DB).StarSession(ctx, id)
		require.NoError(t, err)
		messages, err := source.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		_, err = annotationdb.New(source.DB).PinMessage(ctx, id, messages[0].ID, coretest.Ptr("saved note"))
		require.NoError(t, err)
	}
	require.NoError(t, source.SoftDeleteSession(ctx, "trashed"))
	require.NoError(t, source.DeleteSession(ctx, "purged"))
	path := source.Path()
	require.NoError(t, source.Close())
	destination := testDB(t)
	require.NoError(t, destination.CopySyncStateFrom(ctx, path))
	// Receipts precede session restoration and include purged IDs.
	for _, id := range []string{"live", "trashed", "purged"} {
		coretest.RequireSessionPushReceipt(t, destination.DB, id)
	}
	require.NoError(t, destination.CopyExcludedSessionsFrom(ctx, path))
	_, err := destination.CopyTrashedDataFrom(ctx, path)
	require.NoError(t, err)
	_, err = destination.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	link, err := destination.GetSessionExternalParent(ctx, "live")
	require.NoError(t, err)
	assert.Equal(t, "launcher", link.ParentSessionID)
	for _, id := range []string{"live", "trashed"} {
		session, err := destination.GetArtifactExportSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, coretest.Ptr("local title"), session.DisplayName)
		pins, err := annotationdb.New(destination.DB).ListPinnedMessages(ctx, id, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, coretest.Ptr("saved note"), pins[0].Note)
	}
	stars, err := annotationdb.New(destination.DB).ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	assert.Contains(t, stars, "live")
}

func TestSessionPushQueuedCleanupPreservesSnapshot(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		name := "immediate"
		if rebuild {
			name = "rebuilt-queue"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			receipt, write := coretest.SessionPushFixture("child")
			write.Session.ParentSessionID = coretest.Ptr("historical-absent-parent")
			write.Session.RelationshipType = "subagent"
			_, err := d.ApplySessionPush(t.Context(), receipt, write)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "native-parent", Agent: "claude", Machine: "local"}))
			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "native-parent", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Task", SubagentSessionID: "child"}}}}))
			captured, err := listingdb.New(d.DB).SubagentChildSessionIDs(t.Context(), []string{"native-parent"})
			require.NoError(t, err)
			assert.Empty(t, captured, "receipt-owned children never become cleanup targets")
			// A persisted queue may predate the receipt fence; it must also be safe.
			require.NoError(t, d.QueueSubagentParentCleanupRepairs(t.Context(), []string{"child"}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "native-parent", nil))
			if rebuild {
				path := d.Path()
				require.NoError(t, d.Close())
				d = testDB(t)
				require.NoError(t, projectdb.New(d.DB).CopyArchiveIdentityFrom(t.Context(), path))
				require.NoError(t, d.CopyAttachedArchiveStateFrom(t.Context(), path))
				require.NoError(t, d.CopySyncStateFrom(t.Context(), path))
				_, err = d.CopyOrphanedDataFrom(t.Context(), path)
				require.NoError(t, err)
			}
			before, err := d.GetSessionFull(t.Context(), "child")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.Equal(t, coretest.Ptr("historical-absent-parent"), before.ParentSessionID)
			_, err = d.RepairQueuedSubagentParentsContext(t.Context(), nil)
			require.NoError(t, err)
			after, err := d.GetSessionFull(t.Context(), "child")
			require.NoError(t, err)
			assert.Equal(t, before, after, "repair must preserve the entire accepted row")
			coretest.RequireSessionPushReceipt(t, d.DB, "child")
		})
	}
}
