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

// TestAntigravityCLINudgeUpgradeReparsesInPlace proves version 214 reparses
// Antigravity CLI sessions in place without changing source or session
// identities, demoting the headless no-tool-call nudge to a system row so
// user_message_count and is_automated recover.
func TestAntigravityCLINudgeUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	require.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI},
		db.ScopedDataVersionProviders(213, 214))

	const (
		id       = "eeeeeeee-ffff-0000-1111-222222222222"
		previous = 213
	)
	corpus := filepath.Join(
		"..", "parser", "testdata", "data-version-corpus", "antigravity-cli",
	)
	dbBytes, err := os.ReadFile(filepath.Join(corpus, "conversations", id+".db"))
	require.NoError(t, err)

	root := t.TempDir()
	source := filepath.Join(root, "conversations", id+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
	require.NoError(t, os.WriteFile(source, dbBytes, 0o600))

	sessionID := string(parser.AgentAntigravityCLI) + ":" + id
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	// Reproduce version 213 rows, where the no-tool-call nudge counted as a
	// second user turn and kept automated classification false.
	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(),
		`UPDATE messages SET is_system = 0, dialogue_is_content = 1 WHERE session_id = ? AND ordinal = 2`,
		sessionID)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(),
		`UPDATE sessions SET user_message_count = 2, is_automated = 0, data_version = ? WHERE id = ?`,
		previous, sessionID)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 213`)
	require.NoError(t, err)
	require.NoError(t, archive.Close())

	_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "version 214 must reparse Antigravity CLI in place")

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })

	before, err := reopened.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, 2, before.UserMessageCount)
	assert.False(t, before.IsAutomated)

	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)

	assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
	after, err := reopened.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, sessionID, after.ID)
	assert.Equal(t, 1, after.UserMessageCount)
	assert.True(t, after.IsAutomated)

	msgs, err := reopened.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.True(t, msgs[2].IsSystem)
	assert.Nil(t, msgs[2].DialogueText)
}
