package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func writeOpenCodeV1ThinkingDB(t *testing.T, root, sessionID string) string {
	t.Helper()
	dbPath := filepath.Join(root, "opencode.db")
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.Close()) }()

	_, err = writer.ExecContext(t.Context(), `
CREATE TABLE project (
	id TEXT PRIMARY KEY,
	worktree TEXT NOT NULL,
	time_created INTEGER NOT NULL DEFAULT 0,
	time_updated INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE session (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	parent_id TEXT,
	title TEXT,
	directory TEXT NOT NULL DEFAULT '',
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL
);
CREATE TABLE message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL
);
CREATE TABLE part (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL
);
INSERT INTO project VALUES ('prj_1', '/workspace/project-a', 1700000000000, 1700000000000);
INSERT INTO session VALUES (?, 'prj_1', NULL, 'V1 reasoning', '/workspace/project-a', 1700000000000, 1700000020000);
INSERT INTO message VALUES
	('msg_u', ?, 1700000000000, 1700000000000, '{"role":"user"}'),
	('msg_a', ?, 1700000010000, 1700000020000, '{"role":"assistant"}');
INSERT INTO part VALUES
	('prt_u', 'msg_u', ?, 1700000000000, 1700000000000, '{"type":"text","text":"Explain the plan"}'),
	('prt_r1', 'msg_a', ?, 1700000010000, 1700000010000, '{"type":"reasoning","text":"First check constraints."}'),
	('prt_r2', 'msg_a', ?, 1700000011000, 1700000011000, '{"type":"reasoning","text":"Then outline the fix."}'),
	('prt_t', 'msg_a', ?, 1700000012000, 1700000012000, '{"type":"text","text":"Here is the plan."}');
`, sessionID, sessionID, sessionID, sessionID, sessionID, sessionID, sessionID)
	require.NoError(t, err)
	return dbPath
}

func writeOpenCodeV2ThinkingDB(t *testing.T, root, sessionID string) string {
	t.Helper()
	schema, err := os.ReadFile("../parser/testdata/opencode_v2/beta.sql")
	require.NoError(t, err)
	dbPath := filepath.Join(root, "opencode.db")
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.Close()) }()

	_, err = writer.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `DELETE FROM session_message; DELETE FROM session_v2;`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_v2
 (id, project_id, slug, directory, version, time_created, time_updated, time_idle)
 SELECT ?, id, 'thinking', '/workspace/project-a', '2.4.0',
 1700000000000, 1700000002000, 1700000002000 FROM project LIMIT 1`, sessionID)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_v2_u', ?, 'user', 1, 1700000000000, 1700000000000,
  '{"text":"Check reasoning","files":[],"time":{"created":1700000000000}}'),
 ('msg_v2_a', ?, 'assistant', 2, 1700000001000, 1700000002000,
  '{"agent":"build","model":{"id":"synthetic-model","providerID":"openai"},"content":[{"type":"reasoning","text":"Inspect v2 reasoning."},{"type":"reasoning","text":"Verify answer."},{"type":"text","text":"Done."}],"cost":0,"tokens":{"input":100,"output":20,"reasoning":10,"cache":{"read":0,"write":0}},"time":{"created":1700000001000,"completed":1700000002000}}')`, sessionID, sessionID)
	require.NoError(t, err)
	return dbPath
}

// Archives imported before version 217 left thinking_text empty on OpenCode
// messages while keeping inline [Thinking] markers in content. The scoped
// upgrade reparses unchanged OpenCode-family sources in place to populate
// thinking_text, while preserving session identities, inline content, and
// archived sessions whose sources are no longer available.
func TestOpenCodeThinkingUpgradeReparsesUnchangedSources(t *testing.T) {
	t.Parallel()

	const (
		previous   = 216
		v1ID       = "ses_v1_think"
		v2ID       = "ses_v2_think"
		missingID  = "ses_missing_src"
		v1Session  = "opencode:" + v1ID
		v2Session  = "opencode:" + v2ID
		missSessID = "opencode:" + missingID
	)

	require.ElementsMatch(t,
		[]parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
		db.ScopedDataVersionProviders(previous, previous+1),
		"every provider sharing the OpenCode parser reparses in place")

	v1Root := t.TempDir()
	v2Root := t.TempDir()
	missingRoot := t.TempDir()
	writeOpenCodeV1ThinkingDB(t, v1Root, v1ID)
	writeOpenCodeV2ThinkingDB(t, v2Root, v2ID)
	missingDBPath := writeOpenCodeV1ThinkingDB(t, missingRoot, missingID)

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {v1Root, v2Root, missingRoot},
		},
		Machine: "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	v1Before, err := database.GetSessionFull(t.Context(), v1Session)
	require.NoError(t, err)
	require.NotNil(t, v1Before)
	v2Before, err := database.GetSessionFull(t.Context(), v2Session)
	require.NoError(t, err)
	require.NotNil(t, v2Before)
	v1HashBefore, ok := database.GetSessionFileHash(t.Context(), v1Session)
	require.True(t, ok)
	v2HashBefore, ok := database.GetSessionFileHash(t.Context(), v2Session)
	require.True(t, ok)

	v1MsgsBefore, err := database.GetAllMessages(t.Context(), v1Session)
	require.NoError(t, err)
	require.Len(t, v1MsgsBefore, 2)
	v2MsgsBefore, err := database.GetAllMessages(t.Context(), v2Session)
	require.NoError(t, err)
	require.Len(t, v2MsgsBefore, 2)

	engine.Close()
	require.NoError(t, database.Close())

	// Model a version 216 archive without touching the available sources:
	// thinking_text was empty, inline [Thinking] markers and has_thinking were
	// already stored, and one session's source has since disappeared.
	require.NoError(t, os.Remove(missingDBPath))
	conn, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE messages SET thinking_text = ''`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET data_version = ?`, previous)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 216`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "version 217 must reparse OpenCode-family sources in place")

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Zero(t, upgraded.SyncAll(t.Context(), nil).Failed)

	// Available v1 session reparses in place and populates thinking_text.
	v1After, err := reopened.GetSessionFull(t.Context(), v1Session)
	require.NoError(t, err)
	require.NotNil(t, v1After)
	assert.Equal(t, v1Before.ID, v1After.ID)
	assert.Equal(t, v1Before.FilePath, v1After.FilePath)
	v1HashAfter, ok := reopened.GetSessionFileHash(t.Context(), v1Session)
	require.True(t, ok)
	assert.Equal(t, v1HashBefore, v1HashAfter)
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), v1Session))
	v1MsgsAfter, err := reopened.GetAllMessages(t.Context(), v1Session)
	require.NoError(t, err)
	require.Len(t, v1MsgsAfter, 2)
	assert.Equal(t, v1MsgsBefore[1].Content, v1MsgsAfter[1].Content)
	assert.True(t, v1MsgsAfter[1].HasThinking)
	assert.Equal(t, "First check constraints.\n\nThen outline the fix.", v1MsgsAfter[1].ThinkingText)

	// Available v2 session reparses in place and populates thinking_text.
	v2After, err := reopened.GetSessionFull(t.Context(), v2Session)
	require.NoError(t, err)
	require.NotNil(t, v2After)
	assert.Equal(t, v2Before.ID, v2After.ID)
	assert.Equal(t, v2Before.FilePath, v2After.FilePath)
	v2HashAfter, ok := reopened.GetSessionFileHash(t.Context(), v2Session)
	require.True(t, ok)
	assert.Equal(t, v2HashBefore, v2HashAfter)
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), v2Session))
	v2MsgsAfter, err := reopened.GetAllMessages(t.Context(), v2Session)
	require.NoError(t, err)
	require.Len(t, v2MsgsAfter, 2)
	assert.Equal(t, v2MsgsBefore[1].Content, v2MsgsAfter[1].Content)
	assert.True(t, v2MsgsAfter[1].HasThinking)
	assert.Equal(t, "Inspect v2 reasoning.\n\nVerify answer.", v2MsgsAfter[1].ThinkingText)

	// Missing-source session stays archived with its inline content and old data_version.
	missingAfter, err := reopened.GetSessionFull(t.Context(), missSessID)
	require.NoError(t, err)
	require.NotNil(t, missingAfter)
	assert.Equal(t, previous, reopened.GetSessionDataVersion(t.Context(), missSessID))
	missingMsgs, err := reopened.GetAllMessages(t.Context(), missSessID)
	require.NoError(t, err)
	require.Len(t, missingMsgs, 2)
	assert.Contains(t, missingMsgs[1].Content, "[Thinking]\nFirst check constraints.\n[/Thinking]")
	assert.True(t, missingMsgs[1].HasThinking)

	page, err := reopened.ListSessions(t.Context(), db.SessionFilter{Limit: 10, Agent: string(parser.AgentOpenCode)})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 3, "scoped upgrade must not create duplicate sessions")
}
