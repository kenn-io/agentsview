package db

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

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
		t.Run(strconv.FormatBool(active), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := testDBAtPath(t, path, "legacy")
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
			var checkpoint string
			var toolCheckpoint string
			if active {
				require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "hello"}}))
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "no-project", Machine: "local", Agent: "codex"}))
				touch := export.ProjectReference{DisplayLabel: "local", Identity: &export.ProjectIdentity{Kind: export.ProjectKindMachineRoot, Key: "local", RootKey: "private-root"}}
				require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "no-project", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []ToolCall{{ToolName: "Read", ToolUseID: "call", RepositoryTouches: []export.ProjectReference{touch}}}}}))
				_, err := d.getWriter().ExecContext(ctx, `DELETE FROM session_project_identity_snapshots WHERE session_id = 'no-project'`)
				require.NoError(t, err)
				var hasSnapshot bool
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_project_identity_snapshots WHERE session_id = 'no-project')`).Scan(&hasSnapshot))
				require.False(t, hasSnapshot)
				var savedTouch string
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id = 'no-project'`).Scan(&savedTouch))
				require.Contains(t, savedTouch, "private-root")
				before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
				require.NoError(t, err)
				checkpoint = before.Checkpoint
				_, _, toolCheckpoint = toolSummaryChanges(t, d, ConversationExportOptions{ToolSummaries: true, Repositories: true})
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
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = 'chat'`).Scan(&exact))
			require.False(t, exact)
			if active {
				after, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: checkpoint})
				require.NoError(t, err)
				require.NotEmpty(t, after.Changes)
				summaries, _, _ := toolSummaryChanges(t, d, ConversationExportOptions{ToolSummaries: true, Repositories: true, Checkpoint: toolCheckpoint})
				require.Contains(t, summaries, "chat")
				require.Contains(t, summaries, "no-project")
				require.Empty(t, summaries["no-project"].Repositories)
			} else {
				var count int
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM conversation_session_changes`).Scan(&count))
				require.Zero(t, count)
			}
		})
	}
	for _, sessionJournal := range []bool{false, true} {
		t.Run("daemonless-session-journal-"+strconv.FormatBool(sessionJournal), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := testDBAtPath(t, path, "legacy")
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
			require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "hello"}}))
			_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			_, err = d.getWriter().ExecContext(ctx, `UPDATE sessions SET project = 'renamed' WHERE id = 'chat'`)
			require.NoError(t, err)
			var before int
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT revision FROM conversation_session_changes WHERE session_id = 'chat'`).Scan(&before))
			require.NoError(t, d.Close())
			conn, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND (sql LIKE '%conversation_tool_changes%' OR sql LIKE '%conversation_session_changes%' OR sql LIKE '%path_exact%')`)
			require.NoError(t, err)
			defer rows.Close()
			var triggers []string
			for rows.Next() {
				var name string
				require.NoError(t, rows.Scan(&name))
				triggers = append(triggers, name)
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			for _, name := range triggers {
				_, err = conn.ExecContext(ctx, `DROP TRIGGER "`+strings.ReplaceAll(name, `"`, `""`)+`"`)
				require.NoError(t, err)
			}
			_, err = conn.ExecContext(ctx, `DROP TABLE conversation_tool_changes; ALTER TABLE session_project_identity_snapshots DROP COLUMN path_exact`)
			require.NoError(t, err)
			if !sessionJournal {
				_, err = conn.ExecContext(ctx, `DROP TABLE conversation_session_changes`)
				require.NoError(t, err)
			}
			require.NoError(t, conn.Close())
			require.NoError(t, UpgradeExportSchemaInPlace(ctx, path, &SchemaUpgradeRequiredError{Table: "session_project_identity_snapshots", Column: "path_exact"}))
			if sessionJournal {
				conn, err = sql.Open("sqlite3", path)
				require.NoError(t, err)
				var after int
				require.NoError(t, conn.QueryRowContext(ctx, `SELECT revision FROM conversation_session_changes WHERE session_id = 'chat'`).Scan(&after))
				require.Greater(t, after, before)
				require.NoError(t, conn.Close())
			}
		})
	}
}
