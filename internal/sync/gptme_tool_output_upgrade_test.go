package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestGptmeToolOutputUpgradeReparsesUnchangedSource(t *testing.T) {
	t.Parallel()
	const (
		sessionID       = "gptme:2026-10-20-tool-output"
		previousVersion = 240
	)
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-tool-output", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	content := []byte(`{"role":"user","content":"/shell ls"}
{"role":"system","content":"hello.py"}
`)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	infoBefore, err := os.Stat(path)
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.Open(t.Context(), archivePath)
	require.NoError(t, err)
	config := EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	}
	engine := NewEngine(t.Context(), database, config)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	hashBefore, ok := database.GetSessionFileHash(t.Context(), sessionID)
	require.True(t, ok)
	require.NotEmpty(t, hashBefore)
	engine.Close()
	require.NoError(t, database.Close())

	// Recreate the archive before gptme output was stored.
	conn, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ? AND source_subtype = ?", sessionID, parser.SourceSubtypeToolResult)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "UPDATE sessions SET data_version = ? WHERE id = ?", previousVersion, sessionID)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 240")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	assert.Equal(t, []parser.AgentType{parser.AgentGptme}, db.ScopedDataVersionProviders(previousVersion, previousVersion+1))
	reopened, err := db.Open(t.Context(), archivePath)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	upgraded := NewEngine(t.Context(), reopened, config)
	defer upgraded.Close()
	require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced,
		"the version bump must bypass freshness checks on unchanged sources")

	after, err := reopened.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, before.ID, after.ID)
	assert.Equal(t, before.FilePath, after.FilePath)
	hashAfter, ok := reopened.GetSessionFileHash(t.Context(), sessionID)
	require.True(t, ok)
	assert.Equal(t, hashBefore, hashAfter)
	messages, err := reopened.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "hello.py", messages[1].Content)
	assert.Equal(t, parser.SourceSubtypeToolResult, messages[1].SourceSubtype)
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), sessionID))
	page, err := reopened.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 1)
	infoAfter, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, infoBefore.ModTime(), infoAfter.ModTime())
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, unchanged)
	assert.Equal(t, 0, upgraded.SyncAll(t.Context(), nil).Synced, "the repaired source is fresh")
}
