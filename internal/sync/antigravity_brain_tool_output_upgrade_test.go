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
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// TestAntigravityBrainToolOutputUpgradeReparsesInPlace pins that version 199
// reparses Antigravity sources in place, so sessions stored before tool
// outputs were paired with their calls gain the results without changing
// source or session identity.
func TestAntigravityBrainToolOutputUpgradeReparsesInPlace(t *testing.T) {
	t.Parallel()
	scope := db.ScopedDataVersionProviders(198, 199)
	require.ElementsMatch(t, []parser.AgentType{
		parser.AgentAntigravity,
		parser.AgentAntigravityCLI,
	}, scope)

	const (
		id       = "dddddddd-eeee-ffff-0000-111111111111"
		previous = 198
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

			// Reproduce version 198 rows, whose calls had no paired output,
			// without changing the source.
			archive, err := sql.Open(db.SQLiteArchiveDriverName, archivePath)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(),
				`UPDATE tool_calls SET result_content = NULL, result_content_length = NULL WHERE session_id = ?`,
				sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(),
				`UPDATE sessions SET data_version = ? WHERE id = ?`,
				previous, sessionID)
			require.NoError(t, err)
			_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 198`)
			require.NoError(t, err)
			require.NoError(t, archive.Close())

			_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
			require.NoError(t, err)
			assert.False(t, fullRebuild, "version 199 must reparse Antigravity in place")

			reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
			upgraded := sync.NewEngine(t.Context(), reopened, cfg)
			t.Cleanup(upgraded.Close)
			require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced)

			assert.Equal(t, source, reopened.GetSessionFilePath(t.Context(), sessionID))
			results := map[string]string{}
			for _, msg := range syncenv.FetchMessages(t, reopened, sessionID) {
				for _, call := range msg.ToolCalls {
					results[call.ToolUseID] = call.ResultContent
				}
			}
			assert.Equal(t, "Showing lines 1-1 of 1\n1: alpha", results["call_a"])
			assert.Equal(t, "Showing lines 1-1 of 1\n1: bravo", results["call_b"])
		})
	}
}
