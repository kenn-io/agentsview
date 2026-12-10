package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestHarnessMessageUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent parser.AgentType
		path  string
	}{
		{parser.AgentClaude, "claude/project/harness_messages.jsonl"},
		{parser.AgentCodex, "codex/2026/01/01/rollout-2026-01-01T10-00-00-aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa.jsonl"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			testHarnessMessageUpgrade(t, tc.agent, tc.path)
		})
	}
}

func testHarnessMessageUpgrade(t *testing.T, agent parser.AgentType, fixture string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", fixture))
	require.NoError(t, err)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	if agent == parser.AgentCodex {
		project = root
	}
	source := filepath.Join(project, filepath.Base(fixture))
	require.NoError(t, os.WriteFile(source, data, 0o600))
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sessions, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 1)
	id := sessions.Sessions[0].ID
	engine.Close()
	require.NoError(t, database.Close())

	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE messages SET source_subtype = '' WHERE session_id = ?`, id)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE sessions SET user_message_count = 5, data_version = 214 WHERE id = ?`, id)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 214`)
	require.NoError(t, err)
	require.NoError(t, archive.Close())

	reopened, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)
	after, err := reopened.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, 5, after.UserMessageCount)
	assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), id))
	messages, err := reopened.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 5)
	assert.Empty(t, messages[0].SourceSubtype)
	for _, i := range []int{1, 2, 3, 4} {
		assert.Equal(t, parser.SourceSubtypeHarnessMessage, messages[i].SourceSubtype, "message %d", i)
		assert.NotEmpty(t, messages[i].Content)
	}
	found, err := reopened.Search(t.Context(), db.SearchFilter{Query: "Delivery", Limit: 10})
	require.NoError(t, err)
	assert.NotEmpty(t, found.Results)
}
