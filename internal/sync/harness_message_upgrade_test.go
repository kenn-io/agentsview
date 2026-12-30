package sync_test

import (
	"database/sql"
	"fmt"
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
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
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

	messages := reparseStaleSession(t, archivePath, cfg, source, id, 219)
	require.Len(t, messages, 5)
	assert.Empty(t, messages[0].SourceSubtype)
	for _, i := range []int{1, 2, 3, 4} {
		assert.Equal(t, parser.SourceSubtypeHarnessMessage, messages[i].SourceSubtype, "message %d", i)
		assert.NotEmpty(t, messages[i].Content)
	}
}

func reparseStaleSession(t *testing.T, archivePath string, cfg sync.EngineConfig, source, id string, version int) []db.Message {
	t.Helper()
	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE messages SET source_subtype = '', source_type = '' WHERE session_id = ?`, id)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE sessions SET data_version = ? WHERE id = ?`, version, id)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", version))
	require.NoError(t, err)
	require.NoError(t, archive.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)
	after, err := reopened.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), id))
	messages, err := reopened.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	return messages
}

func TestForkMessageUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent parser.AgentType
		dir   string
	}{
		{parser.AgentCommandCode, "project"}, {parser.AgentPi, "encoded-cwd"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			project := filepath.Join(root, tc.dir)
			require.NoError(t, os.Mkdir(project, 0o700))
			files := []string{"fork.jsonl"}
			if tc.agent == parser.AgentPi {
				files = append(files, "session-123.jsonl")
			}
			for _, file := range files {
				data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", string(tc.agent), tc.dir, file))
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(project, file), data, 0o600))
			}
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local"}
			engine := sync.NewEngine(t.Context(), database, cfg)
			stats := engine.SyncAll(t.Context(), nil)
			engine.Close()
			require.NoError(t, database.Close())
			require.Equal(t, len(files), stats.Synced)
			messages := reparseStaleSession(t, archivePath, cfg, filepath.Join(project, "fork.jsonl"), string(tc.agent)+":fork", 251)
			require.Len(t, messages, 2)
			assert.Equal(t, parser.SourceTypeInherited, messages[0].SourceType)
			assert.NotEqual(t, parser.SourceTypeInherited, messages[1].SourceType)
		})
	}
}
