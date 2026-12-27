package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestAntigravityT3SessionNameUpgrade(t *testing.T) {
	t.Parallel()
	agents := []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI}
	require.ElementsMatch(t, agents, db.ScopedDataVersionProviders(286, 287))
	const id = "12345678-aaaa-bbbb-cccc-dddddddddddd"
	rel := filepath.Join("brain", id, ".system_generated", "logs", "transcript.jsonl")
	data, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "antigravity", rel))
	require.NoError(t, err)

	for _, agent := range agents {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			source := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			copyAntigravityCLITestSchemaTemplate(t, source)
			transcript := filepath.Join(root, rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
			require.NoError(t, os.WriteFile(transcript, data, 0o600))

			sessionID := string(agent) + ":" + id
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := db.OpenIsolated(t.Context(), archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, database.Close()) })
			cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			messages := fetchMessages(t, database, sessionID)
			require.Len(t, messages, 1)
			oldName := strings.ReplaceAll(messages[0].Content, "\n", " ")[:300] + "..."
			engine.Close()
			require.NoError(t, database.Close())

			// Restore the old name without changing the source fingerprint.
			archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, archive.Close()) })
			_, err = archive.ExecContext(t.Context(), "UPDATE sessions SET data_version = 286, first_message = ? WHERE id = ?", oldName, sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(), "PRAGMA user_version = 286")
			require.NoError(t, err)
			require.NoError(t, archive.Close())

			reopened, err := db.OpenIsolated(t.Context(), archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
			upgraded := sync.NewEngine(t.Context(), reopened, cfg)
			t.Cleanup(upgraded.Close)
			require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)
			after, err := reopened.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
			assert.Equal(t, new("Show the refund total on the receipt"), after.FirstMessage)
		})
	}
}
