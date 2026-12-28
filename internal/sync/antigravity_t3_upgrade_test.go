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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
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

			const generated = "Configure T3 Code interaction mode"
			store := dbtest.SetAntigravityTitleFor(t, root, id, generated)
			sessionID := string(agent) + ":" + id
			assertListed := func(database *archivedb.DB) {
				t.Helper()
				page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10, ExcludeAutomated: true})
				require.NoError(t, err)
				if assert.Len(t, page.Sessions, 1) {
					assert.Equal(t, sessionID, page.Sessions[0].ID)
					assert.Equal(t, new(request), page.Sessions[0].FirstMessage)
					assert.Nil(t, page.Sessions[0].DisplayName)
				}
			}
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, database.Close()) })
			cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			assertListed(database)
			messages := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, messages, 1)
			oldName := strings.ReplaceAll(messages[0].Content, "\n", " ")[:300] + "..."
			engine.Close()
			require.NoError(t, database.Close())

			// Restore the old name without changing the source fingerprint.
			archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, archive.Close()) })
			_, err = archive.ExecContext(t.Context(), "UPDATE sessions SET data_version = 286, is_automated = 0, first_message = ?, session_name = ? WHERE id = ?", oldName, generated, sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(), "PRAGMA user_version = 286")
			require.NoError(t, err)
			require.NoError(t, archive.Close())

			reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
			upgraded := sync.NewEngine(t.Context(), reopened, cfg)
			t.Cleanup(upgraded.Close)
			require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)
			assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
			assertListed(reopened)

			const clean = "Add refund totals to receipts"
			changeTitle := func(title string) {
				t.Helper()
				dbtest.SetAntigravityTitleFor(t, root, id, title)
				require.NoError(t, upgraded.SyncPathsContext(t.Context(), []string{store}))
			}
			changeTitle(clean)
			assert.Equal(t, new(clean), nativeStoredTitle(t, reopened, sessionID))
			changeTitle(generated)
			assertListed(reopened)

			annotation := filepath.Join(root, "annotations", id+".pbtxt")
			require.NoError(t, os.MkdirAll(filepath.Dir(annotation), 0o755))
			for _, title := range []string{clean, generated} {
				require.NoError(t, os.WriteFile(annotation, []byte(`title:"`+title+`"`), 0o600))
				require.NoError(t, upgraded.SyncPathsContext(t.Context(), []string{annotation}))
				if title == clean {
					assert.Equal(t, new(clean), nativeStoredTitle(t, reopened, sessionID))
				} else {
					assertListed(reopened)
				}
			}
			require.NoError(t, reopened.RenameSession(t.Context(), sessionID, new("Receipt work")))
			changeTitle(clean)
			changeTitle(generated)
			session, err := reopened.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, new("Receipt work"), session.DisplayName)
		})
	}
}

func TestAntigravityT3TitleOutsideT3(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbtest.WriteAntigravityTitleTranscript(t, root, "Adjust the sidebar")
	const title = "Fix the T3 Code sidebar"
	dbtest.SetAntigravityTitle(t, root, title)
	archive := dbtest.OpenTestDB(t)
	engine := newNativeTitleEngine(t, archive, parser.AgentAntigravity, root)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, new(title), nativeStoredTitle(t, archive, "antigravity:"+dbtest.AntigravityTitleID))
}
