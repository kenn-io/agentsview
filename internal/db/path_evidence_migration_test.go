package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacySnapshotPathEvidenceRemainsUnknown(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "legacy")
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "legacy", Project: "app", Machine: "local", Agent: "codex", Cwd: "/old/app"}))
	require.NoError(t, d.Close())
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS conversation_project_update; ALTER TABLE session_project_identity_snapshots DROP COLUMN path_exact`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	d, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	var exact bool
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = 'legacy'`).Scan(&exact))
	require.False(t, exact)
}

func TestPathExactRepublishesConversation(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	_, err := d.getWriter().ExecContext(ctx, `DROP TRIGGER conversation_project_update; CREATE TRIGGER conversation_project_update AFTER UPDATE ON session_project_identity_snapshots BEGIN SELECT 1; END`)
	require.NoError(t, err)
	require.NoError(t, ensureConversationSchemaLocked(ctx, d.getWriter()))
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "hello"}}))
	before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1 WHERE session_id = 'chat'`)
	require.NoError(t, err)
	after, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.NoError(t, err)
	require.NotEmpty(t, after.Changes)
}

func TestPathExactMigrationRepublishesActiveConversation(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprint(active), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := testDBAtPath(t, path, "legacy")
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
			var checkpoint string
			if active {
				require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "hello"}}))
				before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
				require.NoError(t, err)
				checkpoint = before.Checkpoint
			}
			require.NoError(t, d.Close())
			conn, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS conversation_project_update; ALTER TABLE session_project_identity_snapshots DROP COLUMN path_exact`)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			d, err = Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			if active {
				after, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: checkpoint})
				require.NoError(t, err)
				require.NotEmpty(t, after.Changes)
			} else {
				var count int
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM conversation_session_changes`).Scan(&count))
				require.Zero(t, count)
			}
		})
	}
}
