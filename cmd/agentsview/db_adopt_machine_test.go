package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestDBAdoptMachinePreservesUsageClassificationRepair(t *testing.T) {
	isolateDirectCLISources(t)
	dir := testDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("archive_content = 'usage'\n"), 0o600))
	path := filepath.Join(dir, "sessions.db")
	database, err := db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "codex:example", Agent: "codex", Machine: "oldhost.example", Project: "project"}))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 203 WHERE id = 'codex:example'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `PRAGMA user_version = 203`)
		return err
	}))
	require.NoError(t, database.Close())
	_, err = executeCommand(newRootCommand(), "db", "adopt-machine", "oldhost.example")
	require.NoError(t, err)
	database, err = db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.Equal(t, 203, database.GetSessionDataVersion(t.Context(), "codex:example"))
}

func TestDBAdoptMachineRepairsSelectedHistoryAndBareCodebuffLookup(t *testing.T) {
	isolateDirectCLISources(t)
	dir := testDataDir(t)
	database, err := db.Open(t.Context(), filepath.Join(dir, "sessions.db"))
	require.NoError(t, err)
	const sessionID = "codebuff:project:1704067200"
	for id, machine := range map[string]string{
		sessionID: "oldhost.example", "older-session": "olderhost.example", "peer-session": "peer.example",
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Machine: machine, Project: "project", Agent: "codebuff", UserMessageCount: 2,
		}))
	}
	require.NoError(t, database.Close())
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	// Startup records the installation without claiming unowned history.
	database, err = openDB(t.Context(), cfg)
	require.NoError(t, err)
	history, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, "oldhost.example", history.Machine)
	require.NoError(t, database.Close())
	output, err := executeCommand(newRootCommand(), "db", "adopt-machine", "--list")
	require.NoError(t, err)
	assert.Contains(t, output, "oldhost.example")
	assert.Contains(t, output, "peer.example")
	_, err = executeCommand(newRootCommand(), "db", "adopt-machine", "misspelled.example")
	require.ErrorContains(t, err, "not recorded")
	_, err = executeCommand(newRootCommand(), "db", "adopt-machine", "oldhost.example", "olderhost.example")
	require.NoError(t, err)
	database, err = openDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	for _, id := range []string{sessionID, "older-session"} {
		session, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, cfg.InstallationID, session.Machine)
	}
	peer, err := database.GetSession(t.Context(), "peer-session")
	require.NoError(t, err)
	assert.Equal(t, "peer.example", peer.Machine)
	resolved, err := resolveBareCodebuffID(t.Context(), service.NewDirectBackend(database, nil), &cfg, "1704067200", "local")
	require.NoError(t, err)
	assert.Equal(t, sessionID, resolved)
}

func TestDBAdoptMachineRequiresExplicitSelection(t *testing.T) {
	cmd := newDBAdoptMachineCommand()
	cmd.SetArgs(nil)
	require.ErrorContains(t, cmd.Execute(), "select one or more")
}
