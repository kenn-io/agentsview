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
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// TestAntigravityVisibleDialogueUpgradeReparsesInPlace pins that version 203
// reparses Antigravity sources in place, preserving session and message
// identities while publishing new visible-dialogue revisions that replace
// visible_text_unavailable gaps.
func TestAntigravityVisibleDialogueUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	scope := db.ScopedDataVersionProviders(202, 203)
	require.ElementsMatch(t, []parser.AgentType{
		parser.AgentAntigravity,
		parser.AgentAntigravityCLI,
	}, scope)

	const (
		id       = "ffffffff-0000-1111-2222-333333333333"
		previous = 202
	)
	corpus := filepath.Join(
		"..", "parser", "testdata", "data-version-corpus", "antigravity-cli",
	)
	dbBytes, err := os.ReadFile(filepath.Join(corpus, "conversations", id+".db"))
	require.NoError(t, err)
	transcriptRel := filepath.Join(
		"brain", id, ".system_generated", "logs", "transcript.jsonl",
	)
	transcriptBytes, err := os.ReadFile(filepath.Join(corpus, transcriptRel))
	require.NoError(t, err)

	for _, agent := range []parser.AgentType{
		parser.AgentAntigravity,
		parser.AgentAntigravityCLI,
	} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			source := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			require.NoError(t, os.WriteFile(source, dbBytes, 0o600))
			transcript := filepath.Join(root, transcriptRel)
			require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
			require.NoError(t, os.WriteFile(transcript, transcriptBytes, 0o600))

			sessionID := string(agent) + ":" + id
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			require.NoError(t, database.Close())

			// Reproduce version 202 rows, whose messages carried no
			// DialogueText classification, before initializing conversation
			// export so the archive holds visible_text_unavailable entries.
			archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(),
				`UPDATE messages SET dialogue_text = NULL, dialogue_is_content = 0 WHERE session_id = ?`,
				sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(),
				`UPDATE sessions SET data_version = ? WHERE id = ?`,
				previous, sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 202`)
			require.NoError(t, err)
			require.NoError(t, archive.Close())

			_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
			require.NoError(t, err)
			assert.False(t, fullRebuild, "version 203 must reparse Antigravity in place")

			reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reopened.Close()) })

			before, err := reopened.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
			require.NoError(t, err)
			require.Len(t, before.Changes, 3)
			beforeIDs := make(map[int]string, len(before.Changes))
			for _, change := range before.Changes {
				assert.Equal(t, "visible_text_unavailable", change.Gap)
				assert.Zero(t, change.TextBytes)
				beforeIDs[change.Ordinal] = change.MessageID
			}

			upgraded := sync.NewEngine(t.Context(), reopened, cfg)
			t.Cleanup(upgraded.Close)
			require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)

			assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
			delta, err := reopened.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{
				TextMode:   "visible",
				Checkpoint: before.Checkpoint,
			})
			require.NoError(t, err)
			require.Len(t, delta.Changes, 3)

			type exportedMessage struct {
				text string
				gap  string
			}
			got := make([]exportedMessage, 0, len(delta.Changes))
			for _, change := range delta.Changes {
				assert.Equal(t, beforeIDs[change.Ordinal], change.MessageID,
					"in-place reparse must preserve conversation message IDs")
				assert.NotEqual(t, "visible_text_unavailable", change.Gap)
				body, err := reopened.GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{
					TextMode:   "visible",
					DatabaseID: delta.DatabaseID,
					SessionID:  sessionID,
					MessageID:  change.MessageID,
					Revision:   change.Revision,
				})
				require.NoError(t, err)
				text := ""
				if body.Text != nil {
					text = *body.Text
				}
				got = append(got, exportedMessage{text: text, gap: body.Gap})
			}
			assert.Equal(t, []exportedMessage{
				{text: "/plan Check the test suite", gap: "identity_unavailable"},
				{text: "", gap: "no_visible_text"},
				{text: "All tests pass.", gap: "identity_unavailable"},
			}, got)
		})
	}
}
