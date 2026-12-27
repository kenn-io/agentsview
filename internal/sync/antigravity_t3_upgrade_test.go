package sync_test

import (
	"bytes"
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

	// A built-in automation prefix in the request shouldn't hide a T3 session.
	const request = "Implement the following plan: Show the refund total on the receipt"
	data = bytes.Replace(data, []byte("Show the refund total on the receipt"), []byte(request), 1)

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
			assertListed := func(database *db.DB) {
				t.Helper()
				page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10, ExcludeAutomated: true})
				require.NoError(t, err)
				if assert.Len(t, page.Sessions, 1) {
					assert.Equal(t, sessionID, page.Sessions[0].ID)
					assert.Equal(t, new(request), page.Sessions[0].FirstMessage)
				}
			}
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := db.OpenIsolated(t.Context(), archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, database.Close()) })
			cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			assertListed(database)
			messages := fetchMessages(t, database, sessionID)
			require.Len(t, messages, 1)
			oldName := strings.ReplaceAll(messages[0].Content, "\n", " ")[:300] + "..."
			engine.Close()
			require.NoError(t, database.Close())

			// Restore the old name without changing the source fingerprint.
			archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, archive.Close()) })
			_, err = archive.ExecContext(t.Context(), "UPDATE sessions SET data_version = 286, is_automated = 0, first_message = ? WHERE id = ?", oldName, sessionID)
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
			assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
			assertListed(reopened)
		})
	}
}
